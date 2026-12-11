// Package taskrun executes named multi-step remote command/file tasks
// (run configurations): ordered steps across accounts with live output,
// one connection per account, and stop-on-first-failure by default.
//
// Design (SOLID): the Run loop owns ordering, connection caching, and
// on_error handling only. Each step kind has its own StepExecutor
// (commandExecutor, uploadExecutor) behind a narrow interface, so new
// kinds extend the runner without modifying the loop (OCP) and either
// executor substitutes for the other in the loop (LSP). Run steps depend
// only on domain.Execer, upload steps only on domain.RemoteClient plus
// optional rename/chtimes capabilities (ISP). The runner depends on
// Lookup/Connector/OpenLocal abstractions, not concrete transports or
// the OS filesystem (DIP).
package taskrun

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"regexp"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"

	"preflight/internal/config"
	"preflight/internal/domain"
)

// Connector dials an account and returns a connected client. Callers wire
// it to remote.NewClient plus their secret prompt; the runner calls it at
// most once per account per run.
type Connector func(account config.Account) (domain.RemoteClient, error)

// Lookup resolves an account id to its account.
type Lookup func(id string) (config.Account, error)

// LocalFile is the narrow file abstraction upload steps need (DIP): read,
// close, and stat for mtime preservation. *os.File satisfies it; tests
// substitute fakes.
type LocalFile interface {
	io.ReadCloser
	Stat() (os.FileInfo, error)
}

// OpenFunc opens a local file for an upload step. Defaults to os.Open.
type OpenFunc func(path string) (LocalFile, error)

// StepResult records one step's outcome. Skipped marks steps never started
// because an earlier step failed under stop-on-error.
type StepResult struct {
	Step    config.TaskStep
	Command string
	Err     error
	Skipped bool
}

// Failed reports whether the step ran and failed.
func (r StepResult) Failed() bool { return r.Err != nil && !r.Skipped }

// ComposeCommand builds the remote shell line for a step. A workdir is
// entered with cd first, so `cd apiv2` never has to be a step of its own;
// a failing cd keeps the command from running. A shell wraps the whole
// line as its single quoted argument, e.g. `bash -lc` runs a login shell
// that sources the profile (plain ssh exec skips it).
func ComposeCommand(workdir, run, shell string) string {
	base := run
	if strings.TrimSpace(workdir) != "" {
		base = "cd " + shellQuote(workdir) + " && " + run
	}
	if strings.TrimSpace(shell) == "" {
		return base
	}
	return strings.TrimSpace(shell) + " " + shellQuote(base)
}

func shellQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", `'\''`) + "'"
}

// exitCode extracts the remote exit status from an Exec error, or -1 when
// the command never ran to an exit (dial failure, no shell, i/o error).
func exitCode(err error) int {
	var exitErr *ssh.ExitError
	if errors.As(err, &exitErr) {
		return exitErr.ExitStatus()
	}
	return -1
}

// describeFailure renders a step failure for output and errors.
func describeFailure(err error) string {
	if code := exitCode(err); code >= 0 {
		return fmt.Sprintf("exit status %d", code)
	}
	return err.Error()
}

// StepExecutor runs one step kind against an already-dialed client.
// Display is the single-line header suffix shown as
// `▸ [account] <display>`; Command is the greppable command recorded in
// StepResult; Execute performs the step, streaming output to out, aborting
// promptly when ctx is canceled. The account is passed to every method so
// executors can resolve account-level settings (become) without a second
// lookup and so the recorded command matches what actually ran.
type StepExecutor interface {
	Display(account config.Account, step config.TaskStep) string
	Command(account config.Account, step config.TaskStep) string
	Execute(ctx context.Context, account config.Account, step config.TaskStep, client domain.RemoteClient, out io.Writer) error
}

// commandExecutor runs run steps over domain.Execer (SFTP shell), using
// domain.BecomeExecer when the step opts in to running as another user.
type commandExecutor struct{}

func (commandExecutor) Display(account config.Account, step config.TaskStep) string {
	return "$ " + commandExecutor{}.Command(account, step)
}

// Command renders the command line for the run log. When the step becomes
// another user it records the su invocation, so a privileged step is
// visible in the log; the password is never part of it.
func (commandExecutor) Command(account config.Account, step config.TaskStep) string {
	command := ComposeCommand(step.Workdir, step.Run, step.Shell)
	spec, enabled, err := account.EffectiveBecome(step.Become)
	if err != nil || !enabled {
		return command
	}
	// Deliberately not quoting: this is a log line, not a shell command.
	return fmt.Sprintf("su -l %s -c '%s'", spec.User, command)
}

func (commandExecutor) Execute(ctx context.Context, account config.Account, step config.TaskStep, client domain.RemoteClient, out io.Writer) error {
	command := ComposeCommand(step.Workdir, step.Run, step.Shell)
	spec, enabled, err := account.EffectiveBecome(step.Become)
	if err != nil {
		return err
	}
	if !enabled {
		execer, ok := client.(domain.Execer)
		if !ok {
			return fmt.Errorf("account %q cannot run commands (no shell)", step.AccountID)
		}
		return execer.Exec(ctx, command, out, out)
	}
	becomeExecer, ok := client.(domain.BecomeExecer)
	if !ok {
		return fmt.Errorf("account %q cannot run commands as %q (transport has no become support)",
			step.AccountID, spec.User)
	}
	// An empty secret lets the transport resolve it through its own prompt
	// chain (stored become_password, password_env, or an interactive ask).
	return becomeExecer.ExecBecome(ctx, toDomainBecomeSpec(spec), "", command, out, out)
}

// toDomainBecomeSpec converts the resolved config type into the
// transport-facing domain type, so config types never reach the transport.
func toDomainBecomeSpec(spec config.BecomeSpecConfig) domain.BecomeSpec {
	prompt, err := regexp.Compile(spec.PromptRegex)
	if err != nil {
		// EffectiveBecome already validated it; a nil pattern makes the
		// transport report a clear error rather than panicking.
		prompt = nil
	}
	return domain.BecomeSpec{
		User:    spec.User,
		Mode:    spec.Mode,
		Prompt:  prompt,
		Timeout: spec.Timeout,
	}
}

// uploadExecutor streams one local file to an absolute remote path.
type uploadExecutor struct {
	openLocal OpenFunc
}

func (u uploadExecutor) Display(account config.Account, step config.TaskStep) string {
	return u.Command(account, step)
}

func (uploadExecutor) Command(_ config.Account, step config.TaskStep) string {
	return fmt.Sprintf("↑ %s → %s", strings.TrimSpace(step.Upload), strings.TrimSpace(step.Remote))
}

func (u uploadExecutor) Execute(ctx context.Context, _ config.Account, step config.TaskStep, client domain.RemoteClient, out io.Writer) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	localPath := config.ExpandPath(strings.TrimSpace(step.Upload))
	remotePath := strings.TrimSpace(step.Remote)
	open := u.openLocal
	if open == nil {
		open = func(p string) (LocalFile, error) { return os.Open(p) }
	}
	written, err := uploadFile(ctx, client, open, localPath, remotePath)
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "%d bytes\n", written)
	return nil
}

// uploadFile streams localPath to remotePath: ensure the parent dir,
// write (atomically via tmp+rename when supported), restore mtime.
// Canceling ctx aborts between transport calls with ctx.Err().
func uploadFile(ctx context.Context, client domain.RemoteClient, open OpenFunc, localPath, remotePath string) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if dir := path.Dir(remotePath); dir != "" && dir != "." {
		if err := client.MkdirAll(dir); err != nil {
			return 0, fmt.Errorf("create remote dir %s: %w", dir, err)
		}
	}
	if renamer, ok := client.(domain.RenameCapable); ok {
		tmp := remotePath + ".preflight-tmp"
		mtime, n, err := writeTarget(ctx, client, open, localPath, tmp)
		if err != nil {
			return n, err
		}
		if err := ctx.Err(); err != nil {
			_ = client.Remove(tmp)
			return n, err
		}
		if err := renamer.Rename(tmp, remotePath); err != nil {
			_ = client.Remove(tmp)
			// Some servers refuse rename-over-existing: retry as a direct
			// write by reopening the source, keeping the rename error if
			// the fallback fails too.
			if _, n2, err2 := writeTarget(ctx, client, open, localPath, remotePath); err2 == nil {
				_ = restoreRemoteTime(client, remotePath, mtime)
				return n2, nil
			}
			return n, fmt.Errorf("rename %s -> %s: %w", tmp, remotePath, err)
		}
		_ = restoreRemoteTime(client, remotePath, mtime)
		return n, nil
	}
	mtime, n, err := writeTarget(ctx, client, open, localPath, remotePath)
	if err != nil {
		return n, err
	}
	_ = restoreRemoteTime(client, remotePath, mtime)
	return n, nil
}

func writeTarget(ctx context.Context, client domain.RemoteClient, open OpenFunc, localPath, target string) (time.Time, int64, error) {
	if err := ctx.Err(); err != nil {
		return time.Time{}, 0, err
	}
	src, err := open(localPath)
	if err != nil {
		return time.Time{}, 0, fmt.Errorf("open local %s: %w", localPath, err)
	}
	defer src.Close()
	var mtime time.Time
	if info, err := src.Stat(); err == nil && info != nil {
		mtime = info.ModTime()
	}
	dst, err := client.OpenWriter(target)
	if err != nil {
		return mtime, 0, fmt.Errorf("open remote %s: %w", target, err)
	}
	n, copyErr := io.Copy(dst, src)
	if closeErr := dst.Close(); copyErr == nil {
		copyErr = closeErr
	}
	if copyErr != nil {
		return mtime, n, fmt.Errorf("write %s: %w", target, copyErr)
	}
	return mtime, n, nil
}

func restoreRemoteTime(client domain.RemoteClient, remotePath string, mtime time.Time) error {
	times, ok := client.(domain.ChtimesCapable)
	if !ok || mtime.IsZero() {
		return nil
	}
	if err := times.Chtimes(remotePath, mtime, mtime); err != nil {
		return fmt.Errorf("set times %s: %w", remotePath, err)
	}
	return nil
}

// executorFor resolves the executor for a step's kind. New kinds add a
// case here without touching the Run loop (OCP).
func executorFor(step config.TaskStep, open OpenFunc) StepExecutor {
	if step.IsUpload() {
		return uploadExecutor{openLocal: open}
	}
	return commandExecutor{}
}

// Runner executes tasks with injectable dependencies (DIP). The zero
// OpenLocal defaults to os.Open.
type Runner struct {
	Lookup  Lookup
	Connect Connector
	Open    OpenFunc
	// OnStep, when non-nil, observes each step start with its index in
	// task.Steps. It runs synchronously before the step header prints so
	// callers can tag streamed output with the step index. Skipped steps
	// never start.
	OnStep func(index int, step config.TaskStep)
}

// Run executes the task's steps in order, streaming headers and command
// output to out. Connections open lazily, at most one per account, and
// close when the run ends. It returns one result per step (later steps are
// marked skipped after a stop-on-error failure) and the first step error,
// or nil when every step succeeded. A canceled ctx stops the run after the
// current step: later steps are marked skipped and the run returns
// ctx.Err() (unless a step already failed, which takes precedence).
// Cancellation closes every open connection so the FTP single connection
// and pooled SFTP sessions cannot hang; the dial itself is not
// context-abortable, so a cancel during Connect resolves once dial returns.
func (r *Runner) Run(ctx context.Context, task config.Task, out io.Writer) ([]StepResult, error) {
	results := make([]StepResult, 0, len(task.Steps))
	conns := map[string]domain.RemoteClient{}
	var mu sync.Mutex
	snapshot := func() []domain.RemoteClient {
		mu.Lock()
		defer mu.Unlock()
		out := make([]domain.RemoteClient, 0, len(conns))
		for _, client := range conns {
			out = append(out, client)
		}
		return out
	}
	// Unblock in-flight transport operations on cancel. Run steps also
	// abort through Exec's own session close; this covers upload steps and
	// scans that only check ctx at call boundaries.
	stop := context.AfterFunc(ctx, func() {
		for _, client := range snapshot() {
			_ = client.Close()
		}
	})
	defer stop()
	defer func() {
		for _, client := range snapshot() {
			_ = client.Close()
		}
	}()
	var firstErr error
	stopped := false
	for i := range task.Steps {
		step := task.Steps[i]
		if stopped {
			results = append(results, StepResult{Step: step, Skipped: true})
			continue
		}
		if err := ctx.Err(); err != nil {
			if firstErr == nil {
				firstErr = err
			}
			for j := i; j < len(task.Steps); j++ {
				results = append(results, StepResult{Step: task.Steps[j], Skipped: true})
			}
			break
		}
		executor := executorFor(step, r.Open)
		if r.OnStep != nil {
			r.OnStep(i, step)
		}
		// Look the account up once: the header, the recorded command, and
		// the executor all need it (become settings live on the account).
		// A failed lookup is itself a step error.
		account, lookupErr := r.Lookup(step.AccountID)
		err := func() error {
			if lookupErr != nil {
				return lookupErr
			}
			mu.Lock()
			client, ok := conns[account.ID]
			mu.Unlock()
			if !ok {
				var err error
				client, err = r.Connect(account)
				if err != nil {
					return err
				}
				mu.Lock()
				conns[account.ID] = client
				mu.Unlock()
			}
			fmt.Fprintf(out, "▸ [%s] %s\n", step.AccountID, executor.Display(account, step))
			return executor.Execute(ctx, account, step, client, out)
		}()
		results = append(results, StepResult{Step: step, Command: executor.Command(account, step), Err: err})
		if err == nil {
			fmt.Fprintf(out, "✓ step %d ok\n", i+1)
			continue
		}
		fmt.Fprintf(out, "✗ step %d failed: %s\n", i+1, describeFailure(err))
		if firstErr == nil {
			firstErr = err
		}
		if !task.ContinueOnError() {
			stopped = true
		}
	}
	if firstErr != nil {
		fmt.Fprintf(out, "task %q failed\n", task.ID)
		return results, firstErr
	}
	fmt.Fprintf(out, "task %q ok (%d/%d steps)\n", task.ID, len(results), len(task.Steps))
	return results, nil
}

// Run executes the task's steps in order with the default OS filesystem.
// It is a thin wrapper over Runner so existing callers stay unchanged.
func Run(ctx context.Context, task config.Task, lookup Lookup, connect Connector, out io.Writer) ([]StepResult, error) {
	return (&Runner{Lookup: lookup, Connect: connect}).Run(ctx, task, out)
}
