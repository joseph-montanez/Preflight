package sftpclient

import (
	"context"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
	"sync/atomic"
	"time"
)

// Become (su) support.
//
// Running a task step as another user means driving su's interactive
// password prompt, which has two properties that shape everything here:
//
//  1. su reads the password from /dev/tty, and pam_unix flushes the tty
//     input queue (TCIFLUSH) immediately before that read. Anything written
//     before the prompt appears is therefore discarded, and su waits
//     forever. The password must be written only after the prompt has been
//     observed (see awaitPrompt).
//  2. A pty merges stdout and stderr and translates line endings, so output
//     needs normalisation (see normalizeCopy).
//
// The pieces are deliberately small and side-effect free so they can be
// tested without an SSH server: the flush timing is a real-server property
// (see the integration test in the plan), while gap handling, prompt
// matching, and normalisation are pure functions over io.Reader/io.Writer.

const (
	// promptReadChunkBytes is deliberately 1. Reads go through an
	// unbuffered pipe: buffering would pull bytes past the prompt out of
	// the stream, and the normalisation pass would then start mid-output
	// and silently drop them.
	promptReadChunkBytes = 1
	// promptMaxCaptureBytes bounds what awaitPrompt retains before giving
	// up, so a wrong prompt regex cannot buffer a whole command's output.
	promptMaxCaptureBytes = 4096
	// promptErrorClipBytes bounds captured text embedded in an error.
	promptErrorClipBytes = 512
)

// errPromptTimeout reports that the prompt never appeared in time.
var errPromptTimeout = errors.New("timed out waiting for the su password prompt")

// awaitPrompt reads from r until prompt matches the captured bytes.
//
// The timeout is enforced by a timer armed before the loop that calls kill,
// which unblocks the read. A deadline check inside the loop would be dead
// code: a blocking Read never returns to re-check it when su hangs silently
// without printing anything.
//
// The captured bytes are returned on every path, including failure. When su
// exits without prompting ("su: user foo does not exist", a pam_wheel
// rejection), those bytes are the only explanation of why; discarding them
// turns every actionable failure into "no password prompt".
//
// Error classification order is ctx first, then timeout, then EOF, so a user
// cancel reports context.Canceled instead of masquerading as a timeout.
func awaitPrompt(
	ctx context.Context,
	r io.Reader,
	prompt *regexp.Regexp,
	timeout time.Duration,
	kill func(),
) ([]byte, error) {
	if prompt == nil {
		return nil, errors.New("become: prompt regex is required")
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, ctxErr
	}
	var timedOut atomic.Bool
	var killed atomic.Bool
	killOnce := func() {
		if killed.CompareAndSwap(false, true) {
			kill()
		}
	}
	timer := time.AfterFunc(timeout, func() {
		timedOut.Store(true)
		killOnce()
	})
	defer timer.Stop()

	capture := make([]byte, 0, 64)
	chunk := make([]byte, promptReadChunkBytes)
	for {
		n, readErr := r.Read(chunk)
		if n > 0 {
			capture = append(capture, chunk[:n]...)
			if prompt.Match(capture) {
				return capture, nil
			}
			if len(capture) >= promptMaxCaptureBytes {
				killOnce()
				return capture, fmt.Errorf("become: prompt %q not found in the first %d bytes, got %q",
					prompt.String(), promptMaxCaptureBytes, clipForError(capture))
			}
		}
		if readErr == nil {
			continue
		}
		switch {
		case ctx.Err() != nil:
			// A cancel closes the session, so the read fails here too.
			// Report the cancel, not the transport error.
			return capture, ctx.Err()
		case timedOut.Load():
			if len(capture) == 0 {
				return capture, fmt.Errorf("%w after %s (no output at all)", errPromptTimeout, timeout)
			}
			return capture, fmt.Errorf("%w after %s, got %q",
				errPromptTimeout, timeout, clipForError(capture))
		case errors.Is(readErr, io.EOF):
			if len(capture) == 0 {
				return capture, errors.New("become: su exited before asking for a password (no output)")
			}
			return capture, fmt.Errorf("become: su exited before asking for a password, got %q",
				clipForError(capture))
		default:
			return capture, fmt.Errorf("become: read while waiting for the password prompt: %w", readErr)
		}
	}
}

// clipForError bounds captured text embedded in an error, keeping the tail
// (the end of su's message is the actionable part) and collapsing control
// bytes so a pty's CRLF does not produce ragged multi-line errors.
func clipForError(capture []byte) string {
	text := strings.ReplaceAll(string(capture), "\r\n", "\n")
	text = strings.ReplaceAll(text, "\r", "\n")
	text = strings.TrimSpace(text)
	if len(text) > promptErrorClipBytes {
		text = "..." + text[len(text)-promptErrorClipBytes:]
	}
	return text
}

// normalizeCopy streams the post-prompt pty output to dst, translating the
// pty's CRLF line endings to LF. A CR that is not followed by LF is kept
// verbatim so progress-style output survives.
//
// dropPromptTail removes what is left of su's prompt line before the command
// output starts. Three things end up there: the prompt's own trailing blanks
// (awaitPrompt stops reading as soon as the regex matches, so su's
// "Password: " leaves the space in the stream), and the line ending su
// prints after the un-echoed password, whose shape depends on whether the
// server honoured the requested ONLCR=0 ("\n" when it did, "\r\n" when it
// did not). So it skips leading spaces/tabs and then at most one line ending.
// Dropping a fixed number of bytes would eat the first character of the
// command's output, which the bare-LF case makes unavoidable.
func normalizeCopy(dst io.Writer, src io.Reader, dropPromptTail bool) error {
	buf := make([]byte, 4096)
	out := make([]byte, 0, len(buf))
	pendingCR := false
	atStart := true
	drop := dropPromptTail
	skipping := dropPromptTail // still skipping prompt-tail blanks

	flush := func() error {
		if len(out) == 0 {
			return nil
		}
		_, err := dst.Write(out)
		out = out[:0]
		return err
	}

	for {
		n, readErr := src.Read(buf)
		for _, b := range buf[:n] {
			if pendingCR {
				pendingCR = false
				if b == '\n' {
					// CRLF collapses to LF; a leading one is the prompt
					// tail being dropped.
					if drop && atStart {
						drop = false
						skipping = false
					} else {
						out = append(out, '\n')
					}
					atStart = false
					continue
				}
				// Lone CR: not a line ending, so keep it and fall through
				// to handle this byte normally.
				out = append(out, '\r')
				atStart = false
				skipping = false
			}
			if b == '\r' {
				pendingCR = true
				continue
			}
			if skipPromptTailBlanks(&skipping, b) {
				continue
			}
			if b == '\n' && drop && atStart {
				drop = false
				skipping = false
				atStart = false
				continue
			}
			atStart = false
			skipping = false
			out = append(out, b)
		}
		if err := flush(); err != nil {
			return err
		}
		if readErr != nil {
			if pendingCR {
				if _, err := dst.Write([]byte{'\r'}); err != nil {
					return err
				}
			}
			if errors.Is(readErr, io.EOF) {
				return nil
			}
			return readErr
		}
	}
}

// skipPromptTailBlanks consumes the blanks that follow su's prompt
// ("Password: " leaves the space behind because matching stops at the
// colon). It reports whether b was consumed.
func skipPromptTailBlanks(skipping *bool, b byte) bool {
	if !*skipping {
		return false
	}
	if b == ' ' || b == '\t' {
		return true
	}
	// The first non-blank ends the prompt tail. If it is not a line ending,
	// the command already produced output and it must be kept.
	*skipping = false
	return false
}

// becomeCommand builds the remote command line for a su invocation.
func becomeCommand(suPath, user, command string) string {
	return strings.Join([]string{
		suPath, "-l", shellQuote(user), "-c", shellQuote(becomePayload(command)),
	}, " ")
}

// becomePayload wraps the user's command for su -c.
//
// `exec </dev/null` is prepended so stdin is detached for the whole sh -c:
// appending </dev/null would bind to the last command only ("cmd1 && cmd2
// </dev/null" leaves cmd1 on the pty), and a command that reads stdin would
// otherwise hang until the context deadline. Closing the pty's stdin instead
// is not an option: it races su's own read.
func becomePayload(command string) string {
	return "exec </dev/null\n" + command
}
