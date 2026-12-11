package sftpclient

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"preflight/internal/config"
	"preflight/internal/domain"
	"preflight/internal/remote/keepalive"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"
)

type SecretPrompt func(label string) (string, error)

type Client struct {
	cfg    config.Account
	prompt SecretPrompt
	// HostKeyPrompt approves unknown or changed host keys: trust-once,
	// persist to known_hosts, or reject (nil/decline rejects). The TUI
	// sets it to a terminal prompt; a future web tier sets its own.
	HostKeyPrompt HostKeyPrompt
	sshClient     *ssh.Client
	sftp          *sftp.Client
	agentConn     net.Conn
	keepalive     *keepalive.Runner
}

func New(cfg config.Account, prompt SecretPrompt) *Client {
	return &Client{cfg: cfg, prompt: prompt}
}

func (c *Client) Connect() error {
	// Validate the keep-alive setting before prompting for secrets so a
	// config error never costs an interactive prompt or a dial.
	secs, enabled, err := c.cfg.EffectiveKeepAliveInterval()
	if err != nil {
		return err
	}
	auth, err := c.authMethods()
	if err != nil {
		return err
	}
	hostKeyCallback, err := c.hostKeyCallback()
	if err != nil {
		return err
	}
	sshConfig := &ssh.ClientConfig{
		User:            c.cfg.Auth.Username,
		Auth:            auth,
		HostKeyCallback: hostKeyCallback,
		Timeout:         15 * time.Second,
	}
	address := net.JoinHostPort(c.cfg.Host, fmt.Sprintf("%d", c.cfg.Port))
	if !enabled {
		c.sshClient, err = ssh.Dial("tcp", address, sshConfig)
		if err != nil {
			return err
		}
	} else {
		interval := time.Duration(secs) * time.Second
		dialer := &net.Dialer{
			Timeout: 15 * time.Second,
			KeepAliveConfig: net.KeepAliveConfig{
				Enable:   true,
				Idle:     interval,
				Interval: interval,
				Count:    config.KeepAliveCountMax,
			},
		}
		raw, err := dialer.Dial("tcp", address)
		if err != nil {
			return err
		}
		sshConn, chans, reqs, err := ssh.NewClientConn(raw, address, sshConfig)
		if err != nil {
			_ = raw.Close()
			return err
		}
		c.sshClient = ssh.NewClient(sshConn, chans, reqs)
	}
	c.sftp, err = sftp.NewClient(c.sshClient)
	if err != nil {
		_ = c.sshClient.Close()
		return err
	}
	if enabled {
		interval := time.Duration(secs) * time.Second
		sshClient := c.sshClient
		c.keepalive = keepalive.Start(interval, c.probe, func() {
			_ = sshClient.Close()
		})
	}
	return nil
}

// probe sends one SSH-level keep-alive. A refused reply still proves
// the server is alive, so only a transport error counts as a failure.
func (c *Client) probe() error {
	if c.sshClient == nil {
		return errors.New("SFTP client is not connected")
	}
	_, _, err := c.sshClient.SendRequest("keepalive@openssh.com", true, nil)
	return err
}

func (c *Client) authMethods() ([]ssh.AuthMethod, error) {
	switch strings.ToLower(c.cfg.Auth.Type) {
	case "key":
		key, err := os.ReadFile(config.ExpandPath(c.cfg.Auth.KeyPath))
		if err != nil {
			return nil, err
		}
		signer, err := ssh.ParsePrivateKey(key)
		if err != nil {
			var passphraseErr *ssh.PassphraseMissingError
			if errors.As(err, &passphraseErr) && c.cfg.Auth.PassphrasePrompt && c.prompt != nil {
				passphrase, promptErr := c.prompt("SSH key passphrase")
				if promptErr != nil {
					return nil, promptErr
				}
				signer, err = ssh.ParsePrivateKeyWithPassphrase(key, []byte(passphrase))
			}
		}
		if err != nil {
			return nil, err
		}
		return []ssh.AuthMethod{ssh.PublicKeys(signer)}, nil
	case "agent":
		socket := os.Getenv("SSH_AUTH_SOCK")
		if socket == "" {
			return nil, errors.New("SSH_AUTH_SOCK is not set")
		}
		conn, err := net.Dial("unix", socket)
		if err != nil {
			return nil, err
		}
		c.agentConn = conn
		agentClient := agent.NewClient(conn)
		return []ssh.AuthMethod{ssh.PublicKeysCallback(agentClient.Signers)}, nil
	case "password":
		password := ""
		if c.cfg.Auth.PasswordEnv != "" {
			password = os.Getenv(c.cfg.Auth.PasswordEnv)
		}
		if password == "" && c.prompt != nil {
			var err error
			password, err = c.prompt("SSH password")
			if err != nil {
				return nil, err
			}
		}
		if password == "" {
			return nil, errors.New("password auth selected but no password is available")
		}
		return []ssh.AuthMethod{ssh.Password(password)}, nil
	default:
		return nil, fmt.Errorf("unsupported SFTP auth type %q", c.cfg.Auth.Type)
	}
}

func (c *Client) Close() error {
	// Stop probing before tearing down the transport: the probe runs
	// on its own goroutine and must never fire on a closed client.
	if c.keepalive != nil {
		c.keepalive.Stop()
		c.keepalive = nil
	}
	var first error
	if c.sftp != nil {
		first = c.sftp.Close()
	}
	if c.sshClient != nil {
		if err := c.sshClient.Close(); first == nil {
			first = err
		}
	}
	if c.agentConn != nil {
		if err := c.agentConn.Close(); first == nil {
			first = err
		}
	}
	return first
}

func (c *Client) Stat(path string) (*domain.FileMeta, error) {
	info, err := c.sftp.Stat(path)
	if err != nil {
		return nil, err
	}
	return &domain.FileMeta{Size: info.Size(), ModTime: info.ModTime(), Mode: info.Mode(), Exists: true}, nil
}

func (c *Client) ReadDir(path string) ([]fs.FileInfo, error) {
	return c.sftp.ReadDir(path)
}

func (c *Client) OpenReader(path string) (io.ReadCloser, error) {
	return c.sftp.Open(path)
}

func (c *Client) OpenWriter(path string) (io.WriteCloser, error) {
	return c.sftp.Create(path)
}

func (c *Client) Remove(path string) error {
	return c.sftp.Remove(path)
}

func (c *Client) MkdirAll(path string) error {
	// Prefer the shell: `mkdir -p` is robust for deep trees, existing
	// directories, and servers whose SFTP subsystem reports generic
	// failures for recursive mkdir (e.g. chrooted homes).
	if c.sshClient != nil {
		session, err := c.sshClient.NewSession()
		if err == nil {
			quoted := shellQuote(path)
			output, runErr := session.CombinedOutput("mkdir -p -- " + quoted)
			_ = session.Close()
			if runErr == nil {
				return nil
			}
			// Fall through to the protocol-level fallback even when the
			// shell failed with output (e.g. servers that reject exec
			// channels entirely); keep the shell error for context only
			// if the fallback fails too.
			shellErr := fmt.Errorf("mkdir -p %s: %s", quoted, strings.TrimSpace(string(output)))
			if err2 := c.sftp.MkdirAll(path); err2 != nil {
				return errors.Join(shellErr, err2)
			}
			return nil
		}
	}
	// Fallback: the protocol-level recursive MkdirAll.
	return c.sftp.MkdirAll(path)
}

func (c *Client) Rename(oldPath, newPath string) error {
	return c.sftp.Rename(oldPath, newPath)
}

func (c *Client) Chtimes(path string, atime, mtime time.Time) error {
	return c.sftp.Chtimes(path, atime, mtime)
}

func (c *Client) FastHash(path string) (string, error) {
	if c.sshClient == nil {
		return "", errors.New("SFTP client is not connected")
	}
	session, err := c.sshClient.NewSession()
	if err != nil {
		return "", err
	}
	defer session.Close()
	quoted := shellQuote(path)
	output, err := session.Output("sha256sum -- " + quoted)
	if err != nil {
		return "", err
	}
	scanner := bufio.NewScanner(strings.NewReader(string(output)))
	if !scanner.Scan() {
		return "", errors.New("sha256sum returned no output")
	}
	fields := strings.Fields(scanner.Text())
	if len(fields) == 0 || len(fields[0]) != 64 {
		return "", fmt.Errorf("unexpected sha256sum output: %q", scanner.Text())
	}
	return strings.ToLower(fields[0]), nil
}

func shellQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", `'\''`) + "'"
}

// Exec runs a shell command on the remote host, streaming stdout and stderr
// as the command runs. A non-zero exit status returns the ssh exit error;
// callers report it with the status code. Canceling ctx aborts the
// in-flight command by closing the session, so a canceled task run cannot
// hang on a remote command.
func (c *Client) Exec(ctx context.Context, command string, stdout, stderr io.Writer) error {
	if c.sshClient == nil {
		return errors.New("SFTP client is not connected")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	session, err := c.sshClient.NewSession()
	if err != nil {
		return err
	}
	defer session.Close()
	// context.AfterFunc (no goroutine leak): fires only on cancel, and the
	// deferred stop deregisters it once Run returns.
	stop := context.AfterFunc(ctx, func() { _ = session.Close() })
	defer stop()
	session.Stdout, session.Stderr = sharedWriter(stdout, stderr)
	return session.Run(command)
}

// ExecBecome runs command as spec.User through su's interactive password
// prompt. The secret is written only after the prompt has been observed: su
// reads it from /dev/tty and pam_unix flushes that queue just before the
// read, so an early write is discarded and su hangs. A pty is required for
// the same reason (there must be a terminal for su to read).
//
// Two pam_rootok cases bypass the prompt entirely and take a plain Exec path:
// the login user already is the target, and the login user is root (uid 0
// authorises su with no password at all). Driving the prompt there would hit
// EOF and fail a command that would otherwise succeed.
//
// out receives both streams (a pty merges them); errout is unused.
func (c *Client) ExecBecome(ctx context.Context, spec domain.BecomeSpec, secret, command string, out, errout io.Writer) error {
	if c.sshClient == nil {
		return errors.New("SFTP client is not connected")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	loginUser := c.cfg.Auth.Username
	target := strings.TrimSpace(spec.User)
	if target == "" {
		return errors.New("become: target user is required")
	}
	payload := becomePayload(command)

	// Already that user: nothing to escalate, so no su and no pty.
	if strings.EqualFold(target, loginUser) {
		return c.Exec(ctx, payload, out, errout)
	}
	// pam_rootok authorises root -> any user without a password.
	if strings.EqualFold(loginUser, "root") {
		return c.Exec(ctx, becomeCommand("su", target, command), out, errout)
	}
	if secret == "" {
		// Resolve through the same prompt chain as SSH auth, using the
		// become label so a resolver can never answer with the SSH
		// password (see config.AccountSecret.Lookup).
		if c.prompt != nil {
			resolved, promptErr := c.prompt(config.BecomePromptLabel(target))
			if promptErr != nil {
				return promptErr
			}
			secret = resolved
		}
	}
	if secret == "" {
		return fmt.Errorf("become: no password available to su as %q", target)
	}

	session, err := c.sshClient.NewSession()
	if err != nil {
		return err
	}
	// kill is called by awaitPrompt on timeout and by the cancel hook. It
	// must be idempotent: the timeout path and the deferred close must not
	// race on the error.
	var closeOnce sync.Once
	kill := func() {
		closeOnce.Do(func() {
			// Closing the session alone does not unblock a pending read on
			// StdoutPipe: the local channel close waits for the server to
			// confirm, which happens only when the remote process exits.
			// Signalling the process makes the read fail now instead of
			// after an arbitrary-length command finishes. Errors are
			// ignored: not every server supports signals, and Close below
			// is the fallback.
			_ = session.Signal(ssh.SIGKILL)
			_ = session.Close()
		})
	}
	defer kill()
	stop := context.AfterFunc(ctx, kill)
	defer stop()

	// "dumb" keeps colour, pagers, and spinners out of the stream at the
	// source, instead of stripping them afterwards. ECHO=0 keeps the secret
	// out of the output; ONLCR=0 asks for bare LF line endings (servers do
	// not all honour it, hence the CRLF normalisation).
	if err := session.RequestPty("dumb", 80, 24, ssh.TerminalModes{
		ssh.ECHO:  0,
		ssh.ONLCR: 0,
	}); err != nil {
		return fmt.Errorf("become: allocate pty: %w", err)
	}
	stdout, err := session.StdoutPipe()
	if err != nil {
		return fmt.Errorf("become: attach stdout: %w", err)
	}
	stdin, err := session.StdinPipe()
	if err != nil {
		return fmt.Errorf("become: attach stdin: %w", err)
	}
	// Start (not Shell): the session then carries su's own exit status, so a
	// failing step is reported as failing instead of reporting the status of
	// an `exit` typed into a shell. su -l builds the target's login
	// environment, and no outer login-user shell runs at all, so there is no
	// MOTD, no profile noise, and no ~/.bash_history entry.
	if err := session.Start(becomeCommand("su", target, command)); err != nil {
		return fmt.Errorf("become: start su: %w", err)
	}

	capture, err := awaitPrompt(ctx, stdout, spec.Prompt, spec.Timeout, kill)
	if err != nil {
		return err
	}
	_ = capture // su's preamble is intentionally not forwarded to out
	if _, err := fmt.Fprintf(stdin, "%s\n", secret); err != nil {
		return fmt.Errorf("become: write password: %w", err)
	}
	// stdin stays open: closing it now races su's own read of the password.
	// Commands that read stdin are detached by the payload's </dev/null.
	copyErr := normalizeCopy(out, stdout, true)
	if ctxErr := ctx.Err(); ctxErr != nil {
		// The cancel hook already closed the session. Waiting would block
		// until the remote command finishes on its own, which for a long
		// step looks like a hang; report the cancel instead.
		return ctxErr
	}
	waitErr := session.Wait()
	if waitErr != nil {
		return waitErr
	}
	return copyErr
}

func ExpandKeyPath(path string) string {
	if path == "" {
		return path
	}
	return filepath.Clean(config.ExpandPath(path))
}
