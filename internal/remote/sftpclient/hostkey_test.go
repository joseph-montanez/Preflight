package sftpclient

import (
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"

	"preflight/internal/config"
)

// testPublicKey generates a fresh ed25519 public key for host-key tests.
func testPublicKey(t *testing.T) ssh.PublicKey {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	return signer.PublicKey()
}

// isolatedHome points USERPROFILE+HOME at a temp dir so KnownHostsPath
// resolves inside the test sandbox on every OS.
func isolatedHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("USERPROFILE", home)
	t.Setenv("HOME", home)
	return home
}

func writeKnownHosts(t *testing.T, home string, lines ...string) {
	t.Helper()
	dir := filepath.Join(home, ".ssh")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	content := ""
	if len(lines) > 0 {
		content = strings.Join(lines, "\n") + "\n"
	}
	if err := os.WriteFile(filepath.Join(dir, "known_hosts"), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func checkCallback(t *testing.T, client *Client) ssh.HostKeyCallback {
	t.Helper()
	cb, err := client.hostKeyCallback()
	if err != nil {
		t.Fatalf("hostKeyCallback: %v", err)
	}
	return cb
}

func TestHostKeyUnknownWithoutFile(t *testing.T) {
	home := isolatedHome(t)
	writeKnownHosts(t, home) // empty file
	key := testPublicKey(t)
	cb := checkCallback(t, New(config.Account{ID: "x"}, nil))
	err := cb("new.example:22", &net.TCPAddr{}, key)
	var typed *UnknownOrChangedKeyError
	if !errors.As(err, &typed) {
		t.Fatalf("expected UnknownOrChangedKeyError, got %v", err)
	}
	if typed.Result != "unknown" {
		t.Fatalf("Result = %q, want unknown", typed.Result)
	}
	if typed.Host != "new.example:22" {
		t.Fatalf("Host = %q", typed.Host)
	}
	if typed.Fingerprint == "" {
		t.Fatal("Fingerprint must be set")
	}
}

func TestHostKeyMissingFileIsUnknown(t *testing.T) {
	isolatedHome(t) // no .ssh at all
	key := testPublicKey(t)
	cb := checkCallback(t, New(config.Account{ID: "x"}, nil))
	if err := cb("absent.example:22", &net.TCPAddr{}, key); err == nil {
		t.Fatal("missing known_hosts must fail closed")
	} else {
		var typed *UnknownOrChangedKeyError
		if !errors.As(err, &typed) || typed.Result != "unknown" {
			t.Fatalf("got %v, want unknown-key typed error", err)
		}
	}
}

func TestHostKeyTrusted(t *testing.T) {
	home := isolatedHome(t)
	key := testPublicKey(t)
	writeKnownHosts(t, home, knownhosts.Line([]string{"trusted.example"}, key))
	cb := checkCallback(t, New(config.Account{ID: "x"}, nil))
	// Port 22 is stripped by knownhosts.Normalize, so host:port matches.
	if err := cb("trusted.example:22", &net.TCPAddr{}, key); err != nil {
		t.Fatalf("trusted key rejected: %v", err)
	}
	// A non-default port normalizes to [host]:port and must not match.
	if err := cb("trusted.example:2222", &net.TCPAddr{}, key); err == nil {
		t.Fatal("key for another port must not match")
	}
}

func TestHostKeyChanged(t *testing.T) {
	home := isolatedHome(t)
	stored := testPublicKey(t)
	presented := testPublicKey(t)
	writeKnownHosts(t, home, knownhosts.Line([]string{"stable.example"}, stored))
	cb := checkCallback(t, New(config.Account{ID: "x"}, nil))
	err := cb("stable.example:22", &net.TCPAddr{}, presented)
	var typed *UnknownOrChangedKeyError
	if !errors.As(err, &typed) {
		t.Fatalf("expected UnknownOrChangedKeyError, got %v", err)
	}
	if typed.Result != "changed" {
		t.Fatalf("Result = %q, want changed", typed.Result)
	}
	var keyErr *knownhosts.KeyError
	if !errors.As(typed.Err, &keyErr) || len(keyErr.Want) == 0 {
		t.Fatalf("underlying error must be a KeyError with expected keys, got %v", typed.Err)
	}
}

func TestHostKeyTrustOnceAndReject(t *testing.T) {
	home := isolatedHome(t)
	writeKnownHosts(t, home)
	key := testPublicKey(t)

	rejecting := New(config.Account{ID: "x"}, nil)
	err := checkCallback(t, rejecting)("once.example:22", &net.TCPAddr{}, key)
	var typed *UnknownOrChangedKeyError
	if !errors.As(err, &typed) {
		t.Fatalf("nil prompt must fail closed, got %v", err)
	}

	trusting := New(config.Account{ID: "x"}, nil)
	trusting.HostKeyPrompt = func(UnknownOrChangedKeyError) (bool, bool) { return true, false }
	if err := checkCallback(t, trusting)("once.example:22", &net.TCPAddr{}, key); err != nil {
		t.Fatalf("trust-once rejected: %v", err)
	}
	// Trust-once must not write to the file.
	data, _ := os.ReadFile(filepath.Join(home, ".ssh", "known_hosts"))
	if strings.Contains(string(data), "once.example") {
		t.Fatal("trust-once must not persist the key")
	}
}

func TestHostKeyPersist(t *testing.T) {
	home := isolatedHome(t)
	writeKnownHosts(t, home)
	key := testPublicKey(t)

	persisting := New(config.Account{ID: "x"}, nil)
	persisting.HostKeyPrompt = func(UnknownOrChangedKeyError) (bool, bool) { return false, true }
	if err := checkCallback(t, persisting)("persist.example:22", &net.TCPAddr{}, key); err != nil {
		t.Fatalf("persist rejected: %v", err)
	}
	// A fresh client with no prompt trusts the persisted key.
	plain := New(config.Account{ID: "x"}, nil)
	if err := checkCallback(t, plain)("persist.example:22", &net.TCPAddr{}, key); err != nil {
		t.Fatalf("persisted key rejected: %v", err)
	}
}

func TestHostKeyCorruptFileFailsClosed(t *testing.T) {
	home := isolatedHome(t)
	writeKnownHosts(t, home, "this is not a known_hosts line \x7f")
	if _, err := New(config.Account{ID: "x"}, nil).hostKeyCallback(); err == nil {
		t.Fatal("corrupt known_hosts must fail closed with an error")
	}
}

// TestHostKeyTestdataFixture loads the checked-in testdata/known_hosts
// and verifies the pinned key is trusted while any other key is unknown.
func TestHostKeyTestdataFixture(t *testing.T) {
	home := isolatedHome(t)
	data, err := os.ReadFile(filepath.Join("testdata", "known_hosts"))
	if err != nil {
		t.Fatal(err)
	}
	var fixtureLine string
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fixtureLine = line
	}
	if fixtureLine == "" {
		t.Fatal("testdata/known_hosts has no key line")
	}
	parts := strings.Fields(fixtureLine)
	if len(parts) < 3 {
		t.Fatalf("malformed fixture line: %q", fixtureLine)
	}
	key, _, _, _, err := ssh.ParseAuthorizedKey([]byte(parts[1] + " " + parts[2]))
	if err != nil {
		t.Fatalf("parse fixture key: %v", err)
	}
	writeKnownHosts(t, home, fixtureLine)
	cb := checkCallback(t, New(config.Account{ID: "x"}, nil))
	if err := cb(parts[0]+":22", &net.TCPAddr{}, key); err != nil {
		t.Fatalf("fixture key rejected: %v", err)
	}
	if err := cb(parts[0]+":22", &net.TCPAddr{}, testPublicKey(t)); err == nil {
		t.Fatal("different key for fixture host must fail")
	}
}
