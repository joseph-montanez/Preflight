package main

import (
	"fmt"
	"net"
	"os"
	"strings"

	"preflight/internal/config"
	"preflight/internal/web"
)

// webOptions carries the -web flag overrides (memory-only, never
// written back to config.yaml).
type webOptions struct {
	addr     string
	tlsCert  string
	tlsKey   string
	token    string
	serveWeb bool
}

// webExclusiveErr guards -web against every job flag: the web tier
// serves and exits, it never runs a job in the same process.
func webExclusiveErr(o webOptions, manage, remote, upload, shell, git bool, run, projectID, scope string) error {
	if !o.serveWeb {
		return nil
	}
	if manage || remote || upload || shell || git || run != "" || projectID != "" || scope != "" {
		return fmt.Errorf("-web is mutually exclusive with -manage, -run, -remote, -upload, -shell, -git, -path, and -p")
	}
	return nil
}

// runWeb serves the Phase 1 web tier and exits (no job runs here).
func runWeb(configPath string, o webOptions) {
	cfg, err := config.LoadOrEmpty(configPath)
	fatalIf(err)
	fatalIf(cfg.ValidateTasks())

	// Flags override config in memory only — never written back.
	w := cfg.Web.WithDefaults()
	if strings.TrimSpace(o.addr) != "" {
		w.Addr = strings.TrimSpace(o.addr)
	}
	if strings.TrimSpace(o.tlsCert) != "" || strings.TrimSpace(o.tlsKey) != "" {
		if strings.TrimSpace(o.tlsCert) == "" || strings.TrimSpace(o.tlsKey) == "" {
			fatalIf(fmt.Errorf("-tls-cert and -tls-key must be set together"))
		}
		w.TLSCertFile = o.tlsCert
		w.TLSKeyFile = o.tlsKey
	}
	fatalIf(w.Validate())
	cfg.Web = w

	secrets, err := config.LoadSecrets(config.SecretsPath(configPath))
	fatalIf(err)

	token, generated := web.ResolveToken(o.token, os.Getenv("PREFLIGHT_WEB_TOKEN"), secrets.WebToken)

	useTLS := true
	if strings.TrimSpace(w.TLSCertFile) == "" && w.AllowPlainHTTP {
		useTLS = false
	}
	srv, err := web.New(configPath, cfg, secrets, token, useTLS, w.TLSCertFile, w.TLSKeyFile)
	fatalIf(err)

	ln, err := net.Listen("tcp", w.Addr)
	fatalIf(err)
	defer func() { _ = ln.Close() }()

	_, port, err := net.SplitHostPort(ln.Addr().String())
	fatalIf(err)
	scheme := srv.Scheme()
	urls := web.LANURLs(port, scheme)
	fmt.Fprintf(os.Stderr, "preflight web listening on:\n")
	for _, u := range urls {
		fmt.Fprintf(os.Stderr, "  %s\n", u)
	}
	if useTLS {
		fmt.Fprintf(os.Stderr, "cert SHA-256: %s\n", srv.Fingerprint)
	} else {
		fmt.Fprintf(os.Stderr, "WARNING: plain HTTP enabled (allow_plain_http); token and session cross the network unencrypted\n")
	}
	if generated {
		fmt.Fprintf(os.Stderr, "generated web token (this startup only):\n  %s/login?token=%s\n", urls[0], token)
	} else {
		fmt.Fprintf(os.Stderr, "open:\n  %s/login?token=<your-token>\n", urls[0])
	}

	if useTLS {
		fatalIf(srv.ServeTLS(ln))
	} else {
		fatalIf(srv.Serve(ln))
	}
}
