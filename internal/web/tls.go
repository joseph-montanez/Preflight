package web

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// tlsFileNames for the generated self-signed cert next to the config.
const (
	generatedCertFile = "preflight-web.crt"
	generatedKeyFile  = "preflight-web.key"
)

// tlsConfig resolves the TLS certificate: configured cert/key when both
// are set, otherwise a generated self-signed ECDSA cert persisted next
// to the config file (reused across restarts). It returns the cert for
// serving and the SHA-256 fingerprint printed at startup.
func tlsConfig(configDir, certFile, keyFile string) (tls.Certificate, string, error) {
	certPath, keyPath := certFile, keyFile
	if strings.TrimSpace(certPath) == "" {
		certPath = filepath.Join(configDir, generatedCertFile)
		keyPath = filepath.Join(configDir, generatedKeyFile)
		if _, err := os.Stat(certPath); os.IsNotExist(err) {
			if err := generateSelfSigned(certPath, keyPath); err != nil {
				return tls.Certificate{}, "", err
			}
		}
	}
	cert, err := tls.LoadX509KeyPair(certPath, keyPath)
	if err != nil {
		return tls.Certificate{}, "", fmt.Errorf("web: load TLS cert/key: %w", err)
	}
	fp := ""
	if len(cert.Certificate) > 0 {
		sum := sha256.Sum256(cert.Certificate[0])
		fp = colonHex(sum[:])
	}
	return cert, fp, nil
}

// generateSelfSigned mints an ECDSA P-256 self-signed cert for
// localhost, loopback, LAN IPs, and the hostname, valid for ~10 years.
// The key file is written 0600.
func generateSelfSigned(certPath, keyPath string) error {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return fmt.Errorf("web: generate key: %w", err)
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return fmt.Errorf("web: serial: %w", err)
	}
	now := time.Now()
	tmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: "preflight-web"},
		NotBefore:    now.Add(-time.Hour),
		NotAfter:     now.AddDate(10, 0, 0),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:     []string{"localhost"},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1"), net.ParseIP("::1")},
	}
	for _, ip := range lanIPs() {
		tmpl.IPAddresses = append(tmpl.IPAddresses, ip)
	}
	if host, err := os.Hostname(); err == nil && host != "" {
		tmpl.DNSNames = append(tmpl.DNSNames, host)
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return fmt.Errorf("web: create cert: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(certPath), 0o755); err != nil {
		return err
	}
	certOut, err := os.OpenFile(certPath, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	if err := pem.Encode(certOut, &pem.Block{Type: "CERTIFICATE", Bytes: der}); err != nil {
		_ = certOut.Close()
		return err
	}
	_ = certOut.Close()
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return fmt.Errorf("web: marshal key: %w", err)
	}
	keyOut, err := os.OpenFile(keyPath, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if err := pem.Encode(keyOut, &pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}); err != nil {
		_ = keyOut.Close()
		return err
	}
	_ = keyOut.Close()
	return nil
}

// colonHex formats a fingerprint as upper-case colon-separated hex.
func colonHex(b []byte) string {
	parts := make([]string, len(b))
	for i, v := range b {
		parts[i] = fmt.Sprintf("%02X", v)
	}
	return strings.Join(parts, ":")
}

// lanIPs returns non-loopback interface IPs for the startup URL list.
func lanIPs() []net.IP {
	var out []net.IP
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil
	}
	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			var ip net.IP
			switch v := a.(type) {
			case *net.IPNet:
				ip = v.IP
			case *net.IPAddr:
				ip = v.IP
			}
			if ip == nil || ip.IsLoopback() {
				continue
			}
			out = append(out, ip)
		}
	}
	return out
}

// LANURLs builds the printable LAN URLs for scheme://port.
func LANURLs(port, scheme string) []string {
	return lanURLStrings(port, scheme)
}

// lanURLStrings builds the printable LAN URLs for scheme://port.
func lanURLStrings(port, scheme string) []string {
	urls := []string{fmt.Sprintf("%s://localhost:%s", scheme, port)}
	seen := map[string]bool{"localhost": true}
	for _, ip := range lanIPs() {
		host := ip.String()
		if ip.To4() == nil {
			host = "[" + host + "]"
		}
		if seen[host] {
			continue
		}
		seen[host] = true
		urls = append(urls, fmt.Sprintf("%s://%s:%s", scheme, host, port))
	}
	return urls
}

// portOf extracts the port from a host:port addr.
func portOf(addr string) string {
	_, port, err := net.SplitHostPort(addr)
	if err != nil {
		return strings.TrimPrefix(addr, ":")
	}
	return port
}

// fingerprintOf returns the SHA-256 fingerprint of the first cert in
// a PEM bundle (used by tests without touching the network).
func fingerprintOf(certPEM []byte) (string, error) {
	block, _ := pem.Decode(certPEM)
	if block == nil {
		return "", fmt.Errorf("web: no PEM block")
	}
	sum := sha256.Sum256(block.Bytes)
	return colonHex(sum[:]), nil
}
