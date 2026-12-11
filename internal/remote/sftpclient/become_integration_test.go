package sftpclient

import (
	"bytes"
	"context"
	"errors"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"preflight/internal/config"
	"preflight/internal/domain"
)

// TestBecomeIntegration exercises ExecBecome against a real PAM-based sshd.
// It is skipped unless PREFLIGHT_BECOME_IT is set to host:port (see
// testdata/become-it/run.sh), because the property under test cannot be
// faked: pam_unix flushes the tty input queue (TCIFLUSH) immediately before
// reading the su password, so a blind pre-write hangs while a
// prompt-driven write succeeds.
//
// The container in testdata/become-it defines:
//
//	deploy/deploypw   unprivileged login user, key auth
//	root/rootpw       su target
func TestBecomeIntegration(t *testing.T) {
	address := os.Getenv("PREFLIGHT_BECOME_IT")
	if address == "" {
		t.Skip("set PREFLIGHT_BECOME_IT=host:port to run against testdata/become-it")
	}
	keyPath := os.Getenv("PREFLIGHT_BECOME_IT_KEY")
	if keyPath == "" {
		t.Fatal("PREFLIGHT_BECOME_IT_KEY must point at the private key")
	}
	host, port := splitHostPort(t, address)

	newClient := func(user string) *Client {
		client := New(config.Account{
			ID: "it", Protocol: "sftp", Host: host, Port: port,
			Auth: config.Auth{Type: "key", Username: user, KeyPath: keyPath},
		}, func(string) (string, error) { return "", errors.New("no prompt expected") })
		client.HostKeyPrompt = func(UnknownOrChangedKeyError) (bool, bool) { return true, false }
		if err := client.Connect(); err != nil {
			t.Fatalf("connect as %s: %v", user, err)
		}
		t.Cleanup(func() { _ = client.Close() })
		return client
	}

	spec := func(user string) domain.BecomeSpec {
		return domain.BecomeSpec{
			User:    user,
			Mode:    config.BecomeModeSu,
			Prompt:  regexp.MustCompile(config.DefaultBecomePrompt),
			Timeout: config.DefaultBecomeTimeout,
		}
	}

	t.Run("deploy becomes root with the password", func(t *testing.T) {
		client := newClient("deploy")
		var out bytes.Buffer
		err := client.ExecBecome(context.Background(), spec("root"), "rootpw", "id -u", &out, &out)
		if err != nil {
			t.Fatalf("ExecBecome: %v\noutput: %q", err, out.String())
		}
		if got := strings.TrimSpace(out.String()); got != "0" {
			t.Fatalf("expected uid 0, got %q (full output %q)", got, out.String())
		}
	})

	t.Run("wrong password fails and says why", func(t *testing.T) {
		client := newClient("deploy")
		var out bytes.Buffer
		err := client.ExecBecome(context.Background(), spec("root"), "wrong", "id -u", &out, &out)
		if err == nil {
			t.Fatalf("expected an auth failure, output: %q", out.String())
		}
		// su prints "Authentication failure" and exits non-zero; the message
		// must reach the caller rather than looking like a hang.
		combined := strings.ToLower(err.Error() + " " + out.String())
		if !strings.Contains(combined, "authentication") && !strings.Contains(combined, "incorrect") &&
			!strings.Contains(combined, "failure") {
			t.Fatalf("expected an auth-failure message, got error %v output %q", err, out.String())
		}
	})

	t.Run("exit status is propagated", func(t *testing.T) {
		// The old Shell()/exit design reported success here. This is the
		// regression guard for that: a failing step must read as failing.
		client := newClient("deploy")
		var out bytes.Buffer
		err := client.ExecBecome(context.Background(), spec("root"), "rootpw", "exit 7", &out, &out)
		if err == nil {
			t.Fatalf("expected a non-zero exit to surface, output: %q", out.String())
		}
		if code := exitStatus(err); code != 7 {
			t.Fatalf("exit status = %d (%v), want 7", code, err)
		}
	})

	t.Run("stdin-reading command does not hang", func(t *testing.T) {
		// exec </dev/null must be prepended for the whole payload, otherwise
		// cat would block on the pty until the context deadline.
		client := newClient("deploy")
		var out bytes.Buffer
		ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
		defer cancel()
		err := client.ExecBecome(ctx, spec("root"), "rootpw", "cat; echo after-cat", &out, &out)
		if errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("command hung on stdin; output: %q", out.String())
		}
		if err != nil {
			t.Fatalf("ExecBecome: %v\noutput: %q", err, out.String())
		}
		if !strings.Contains(out.String(), "after-cat") {
			t.Fatalf("expected the command to run to completion, got %q", out.String())
		}
	})

	t.Run("compound command keeps the redirect scope", func(t *testing.T) {
		// A trailing </dev/null would bind to the last command only, leaving
		// the first one reading the pty.
		client := newClient("deploy")
		var out bytes.Buffer
		ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
		defer cancel()
		err := client.ExecBecome(ctx, spec("root"), "rootpw", "cat | wc -l", &out, &out)
		if errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("compound command hung on stdin; output: %q", out.String())
		}
		if err != nil {
			t.Fatalf("ExecBecome: %v\noutput: %q", err, out.String())
		}
	})

	t.Run("captured output starts clean", func(t *testing.T) {
		// The prompt tail (su's trailing blank and the post-password newline)
		// must not prefix the command's output, and CRLF must be normalised.
		client := newClient("deploy")
		var out bytes.Buffer
		if err := client.ExecBecome(context.Background(), spec("root"), "rootpw", "echo hello", &out, &out); err != nil {
			t.Fatalf("ExecBecome: %v", err)
		}
		got := out.String()
		if strings.Contains(got, "\r") {
			t.Fatalf("CRLF was not normalised: %q", got)
		}
		if got != "hello\n" {
			t.Fatalf("output = %q, want %q", got, "hello\n")
		}
	})

	t.Run("same user short-circuits without a password", func(t *testing.T) {
		// pam_rootok path: deploy -> deploy needs no password, and asking for
		// one would fail here because the client is told to expect no prompt.
		client := newClient("deploy")
		var out bytes.Buffer
		if err := client.ExecBecome(context.Background(), spec("deploy"), "", "id -un", &out, &out); err != nil {
			t.Fatalf("ExecBecome: %v", err)
		}
		if got := strings.TrimSpace(out.String()); got != "deploy" {
			t.Fatalf("expected deploy, got %q", got)
		}
	})

	t.Run("missing target user reports su's message", func(t *testing.T) {
		client := newClient("deploy")
		var out bytes.Buffer
		err := client.ExecBecome(context.Background(), spec("nosuchuser"), "rootpw", "id -u", &out, &out)
		if err == nil {
			t.Fatal("expected an error for a missing user")
		}
		// su exits without prompting, so the captured preamble is the whole
		// explanation; discarding it would leave "no password prompt".
		if !strings.Contains(strings.ToLower(err.Error()), "nosuchuser") &&
			!strings.Contains(strings.ToLower(out.String()), "nosuchuser") {
			t.Fatalf("error should name the user, got %v output %q", err, out.String())
		}
	})

	t.Run("cancel is reported as canceled", func(t *testing.T) {
		client := newClient("deploy")
		var out bytes.Buffer
		ctx, cancel := context.WithCancel(context.Background())
		go func() {
			time.Sleep(150 * time.Millisecond)
			cancel()
		}()
		err := client.ExecBecome(ctx, spec("root"), "rootpw", "sleep 30", &out, &out)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
	})
}

// exitStatus mirrors taskrun's exit-code extraction.
func exitStatus(err error) int {
	type statusCoder interface{ ExitStatus() int }
	var sc statusCoder
	if errors.As(err, &sc) {
		return sc.ExitStatus()
	}
	return -1
}

// splitHostPort splits "host:port" without importing net/url.
func splitHostPort(t *testing.T, address string) (string, int) {
	t.Helper()
	idx := strings.LastIndex(address, ":")
	if idx < 0 {
		t.Fatalf("PREFLIGHT_BECOME_IT must be host:port, got %q", address)
	}
	port := 0
	for _, r := range address[idx+1:] {
		if r < '0' || r > '9' {
			t.Fatalf("bad port in %q", address)
		}
		port = port*10 + int(r-'0')
	}
	return address[:idx], port
}

// TestBecomeIntegrationRootok covers the pam_rootok path: su from uid 0 to
// another user is authorised without any password, so ExecBecome must take
// the plain-exec branch. Driving the prompt there would hit EOF and fail a
// command that would otherwise succeed.
func TestBecomeIntegrationRootok(t *testing.T) {
	address := os.Getenv("PREFLIGHT_BECOME_IT")
	if address == "" {
		t.Skip("set PREFLIGHT_BECOME_IT=host:port to run against testdata/become-it")
	}
	keyPath := os.Getenv("PREFLIGHT_BECOME_IT_KEY")
	if keyPath == "" {
		t.Fatal("PREFLIGHT_BECOME_IT_KEY must point at the private key")
	}
	host, port := splitHostPort(t, address)

	// The prompt must never be consulted: a failure here means the
	// pam_rootok branch was skipped.
	client := New(config.Account{
		ID: "it", Protocol: "sftp", Host: host, Port: port,
		Auth: config.Auth{Type: "key", Username: "root", KeyPath: keyPath},
	}, func(label string) (string, error) {
		t.Fatalf("root -> other user must not prompt, asked for %q", label)
		return "", nil
	})
	client.HostKeyPrompt = func(UnknownOrChangedKeyError) (bool, bool) { return true, false }
	if err := client.Connect(); err != nil {
		t.Fatalf("connect as root: %v", err)
	}
	defer client.Close()

	spec := domain.BecomeSpec{
		User:    "www-data-nobody",
		Mode:    config.BecomeModeSu,
		Prompt:  regexp.MustCompile(config.DefaultBecomePrompt),
		Timeout: config.DefaultBecomeTimeout,
	}
	var out bytes.Buffer
	if err := client.ExecBecome(context.Background(), spec, "", "id -un", &out, &out); err != nil {
		t.Fatalf("ExecBecome: %v\noutput: %q", err, out.String())
	}
	if got := strings.TrimSpace(out.String()); got != "www-data-nobody" {
		t.Fatalf("expected www-data-nobody, got %q", got)
	}
}
