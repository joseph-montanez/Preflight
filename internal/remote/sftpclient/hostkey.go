package sftpclient

import (
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

// UnknownOrChangedKeyError is returned when the server's host key is not
// in known_hosts (Result "unknown") or differs from the stored key
// (Result "changed"). It carries the host as seen on the wire, the
// presented key's SHA256 fingerprint, and the underlying knownhosts
// verdict. Verification stays fail-closed: callers reject unless a trust
// prompt explicitly approves.
type UnknownOrChangedKeyError struct {
	Host        string
	Fingerprint string
	Result      string // "unknown" or "changed"
	Err         error  // underlying knownhosts error
}

func (e *UnknownOrChangedKeyError) Error() string {
	return fmt.Sprintf("ssh: host key for %s %s (SHA256:%s): %v", e.Host, e.Result, e.Fingerprint, e.Err)
}

func (e *UnknownOrChangedKeyError) Unwrap() error { return e.Err }

// HostKeyPrompt decides whether an unknown or changed host key is
// accepted. It returns trustOnce (accept for this connection) and persist
// (append to known_hosts and accept). Either false means reject.
type HostKeyPrompt func(UnknownOrChangedKeyError) (trustOnce, persist bool)

// KnownHostsPath is the known_hosts file assumed for verification.
func KnownHostsPath() string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	return filepath.Join(home, ".ssh", "known_hosts")
}

// hostKeyCallback verifies server keys against the known_hosts file,
// consulting prompt for unknown/changed keys. A nil prompt (or a prompt
// that declines) keeps the failure closed.
func (c *Client) hostKeyCallback() (ssh.HostKeyCallback, error) {
	hostsFile := KnownHostsPath()
	var base ssh.HostKeyCallback
	if hostsFile == "" {
		base = func(hostname string, _ net.Addr, key ssh.PublicKey) error {
			return &UnknownOrChangedKeyError{Host: hostname, Fingerprint: ssh.FingerprintSHA256(key), Result: "unknown", Err: errors.New("no home directory for known_hosts lookup")}
		}
	} else if verify, err := knownhosts.New(hostsFile); err == nil {
		base = verify
	} else if errors.Is(err, os.ErrNotExist) {
		missing := err
		base = func(hostname string, _ net.Addr, key ssh.PublicKey) error {
			return &UnknownOrChangedKeyError{Host: hostname, Fingerprint: ssh.FingerprintSHA256(key), Result: "unknown", Err: missing}
		}
	} else {
		// An unreadable or corrupt known_hosts file fails closed: no
		// connection is trusted until the file is fixed.
		return nil, fmt.Errorf("read known_hosts %s: %w", hostsFile, err)
	}
	prompt := c.HostKeyPrompt
	return func(hostname string, remote net.Addr, key ssh.PublicKey) error {
		if err := base(hostname, remote, key); err == nil {
			return nil
		} else if typed := asHostKeyError(hostname, key, err); typed != nil {
			if prompt != nil {
				if trustOnce, persist := prompt(*typed); trustOnce || persist {
					if persist {
						// Persist first: a failed append must not be
						// silently trusted, so fall through to reject.
						if perr := appendKnownHost(hostsFile, hostname, key); perr != nil {
							return errors.Join(typed, fmt.Errorf("persist host key: %w", perr))
						}
					}
					return nil
				}
			}
			return typed
		} else {
			return err
		}
	}, nil
}

// asHostKeyError converts a knownhosts verdict into the typed error: a
// KeyError naming expected keys means the key changed, anything else
// means the host is unknown.
func asHostKeyError(hostname string, key ssh.PublicKey, err error) *UnknownOrChangedKeyError {
	var keyErr *knownhosts.KeyError
	result := "unknown"
	if errors.As(err, &keyErr) && len(keyErr.Want) > 0 {
		result = "changed"
	}
	return &UnknownOrChangedKeyError{
		Host:        hostname,
		Fingerprint: ssh.FingerprintSHA256(key),
		Result:      result,
		Err:         err,
	}
}

// appendKnownHost records the verified key in the known_hosts file,
// creating ~/.ssh when needed. knownhosts.Line normalizes the address
// (e.g. stripping the default :22) so later lookups match.
func appendKnownHost(hostsFile, hostname string, key ssh.PublicKey) error {
	if hostsFile == "" {
		return errors.New("no home directory for known_hosts")
	}
	if err := os.MkdirAll(filepath.Dir(hostsFile), 0o700); err != nil {
		return err
	}
	file, err := os.OpenFile(hostsFile, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	defer file.Close()
	_, err = fmt.Fprintln(file, knownhosts.Line([]string{hostname}, key))
	return err
}
