package sftpclient

import (
	"bytes"
	"context"
	"errors"
	"io"
	"regexp"
	"strings"
	"testing"
	"time"
)

// scriptedReader yields a fixed byte stream, optionally failing with a
// custom error after it is exhausted. Reads are limited to one byte at a
// time to mirror a pty pipe.
type scriptedReader struct {
	data []byte
	err  error
}

func (r *scriptedReader) Read(p []byte) (int, error) {
	if len(r.data) == 0 {
		if r.err != nil {
			return 0, r.err
		}
		return 0, io.EOF
	}
	p[0] = r.data[0]
	r.data = r.data[1:]
	return 1, nil
}

func mustRegexp(t *testing.T, pattern string) *regexp.Regexp {
	t.Helper()
	re, err := regexp.Compile(pattern)
	if err != nil {
		t.Fatalf("compile %q: %v", pattern, err)
	}
	return re
}

func TestAwaitPromptReturnsOnlyAfterPromptAppears(t *testing.T) {
	// This is the contract the password write depends on: su's prompt must
	// already be in the stream before the caller may write the secret,
	// because pam_unix flushes the tty queue (TCIFLUSH) immediately before
	// reading it. awaitPrompt must therefore not return until the prompt has
	// been observed, and the captured bytes must end at the prompt.
	r := &scriptedReader{data: []byte("Welcome\r\nPassword: ")}
	prompt := mustRegexp(t, "(?i)password:")

	capture, err := awaitPrompt(context.Background(), r, prompt, time.Second, func() {})
	if err != nil {
		t.Fatalf("awaitPrompt: %v", err)
	}
	// Matching stops at the last byte of the prompt pattern, so the prompt
	// text must be the tail of the capture. su's trailing space stays in the
	// stream and is removed by normalizeCopy's prompt-tail skip.
	if !strings.HasSuffix(string(capture), "Password:") {
		t.Fatalf("capture must end at the prompt, got %q", capture)
	}
	if strings.Contains(string(capture), "secret") {
		t.Fatalf("capture must not contain a secret: %q", capture)
	}
}

func TestAwaitPromptMatchesAcrossReadBoundaries(t *testing.T) {
	// Reads are one byte at a time, so the prompt is necessarily split; this
	// guards against matching only complete lines.
	r := &scriptedReader{data: []byte("Pass\x00word:")}
	_, err := awaitPrompt(context.Background(), r, mustRegexp(t, "Pass.word:"), time.Second, func() {})
	if err != nil {
		t.Fatalf("awaitPrompt must match a prompt split across reads: %v", err)
	}
}

func TestAwaitPromptKeepsPrePromptTextOnEOF(t *testing.T) {
	// su failed before prompting (missing user, pam_wheel rejection). The
	// preamble is the only explanation of why, so it must reach the error.
	r := &scriptedReader{data: []byte("su: user nosuchuser does not exist\r\n")}
	_, err := awaitPrompt(context.Background(), r, mustRegexp(t, "(?i)password:"), time.Second, func() {})
	if err == nil {
		t.Fatal("expected an error when su exits without prompting")
	}
	if !strings.Contains(err.Error(), "does not exist") {
		t.Fatalf("error must carry su's message, got %v", err)
	}
}

func TestAwaitPromptReportsSilentEOF(t *testing.T) {
	r := &scriptedReader{}
	_, err := awaitPrompt(context.Background(), r, mustRegexp(t, "(?i)password:"), time.Second, func() {})
	if err == nil {
		t.Fatal("expected an error on immediate EOF")
	}
	if !strings.Contains(err.Error(), "no output") {
		t.Fatalf("error should say there was no output, got %v", err)
	}
}

func TestAwaitPromptTimesOutAndUnblocksTheRead(t *testing.T) {
	// A blocking read with no bytes must not outlive the timeout: the timer
	// calls kill, which is what unblocks the reader here.
	pr, pw := io.Pipe()
	defer pw.Close()
	killed := make(chan struct{}, 1)
	kill := func() {
		_ = pw.CloseWithError(errors.New("session closed"))
		select {
		case killed <- struct{}{}:
		default:
		}
	}
	start := time.Now()
	_, err := awaitPrompt(context.Background(), pr, mustRegexp(t, "(?i)password:"), 50*time.Millisecond, kill)
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("expected a timeout error")
	}
	if !errors.Is(err, errPromptTimeout) {
		t.Fatalf("expected errPromptTimeout, got %v", err)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("timeout took %s; the timer did not unblock the read", elapsed)
	}
	select {
	case <-killed:
	default:
		t.Fatal("kill must be called on timeout so the session is closed")
	}
}

func TestAwaitPromptReportsCancellationBeforeTimeout(t *testing.T) {
	// Ctrl-C closes the session, which surfaces as a read error. The cancel
	// must be reported as such, not as a prompt timeout.
	pr, pw := io.Pipe()
	ctx, cancel := context.WithCancel(context.Background())
	kill := func() { _ = pw.CloseWithError(errors.New("session closed")) }
	go func() {
		time.Sleep(20 * time.Millisecond)
		cancel()
		kill()
	}()
	_, err := awaitPrompt(ctx, pr, mustRegexp(t, "(?i)password:"), time.Minute, kill)
	if err == nil {
		t.Fatal("expected an error")
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	if errors.Is(err, errPromptTimeout) {
		t.Fatal("a cancel must not be reported as a prompt timeout")
	}
}

func TestAwaitPromptBoundsCaptureSize(t *testing.T) {
	// A prompt regex that never matches must not buffer unbounded output.
	data := bytes.Repeat([]byte("x"), promptMaxCaptureBytes+16)
	r := &scriptedReader{data: data}
	_, err := awaitPrompt(context.Background(), r, mustRegexp(t, "(?i)password:"), 5*time.Second, func() {})
	if err == nil {
		t.Fatal("expected the capture cap to trip")
	}
	if !strings.Contains(err.Error(), "not found in the first") {
		t.Fatalf("error should name the cap, got %v", err)
	}
}

func TestAwaitPromptRequiresPromptRegex(t *testing.T) {
	if _, err := awaitPrompt(context.Background(), &scriptedReader{}, nil, time.Second, func() {}); err == nil {
		t.Fatal("expected an error for a nil prompt regex")
	}
}

func TestNormalizeCopyLineEndings(t *testing.T) {
	tests := []struct {
		name string
		in   string
		drop bool
		want string
	}{
		{name: "crlf to lf", in: "a\r\nb\r\n", want: "a\nb\n"},
		{name: "lone cr kept", in: "a\rb", want: "a\rb"},
		{name: "progress bar cr kept", in: "10%\r20%\r\n", want: "10%\r20%\n"},
		{name: "trailing lone cr flushed", in: "a\r", want: "a\r"},
		{name: "binary passthrough", in: "\x00\x01\x02", want: "\x00\x01\x02"},
		{
			name: "drop leading crlf",
			in:   "\r\nid=0\r\n",
			drop: true,
			want: "id=0\n",
		},
		{
			// The ONLCR=0 case: a bare LF, so a blind two-byte skip would
			// eat the command's first character.
			name: "drop leading lf keeps first char",
			in:   "\nX\n",
			drop: true,
			want: "X\n",
		},
		{
			name: "only one leading ending dropped",
			in:   "\r\n\r\nX",
			drop: true,
			want: "\nX",
		},
		{
			// A leading lone CR is not a line ending, so nothing is dropped.
			name: "leading lone cr is not a line ending",
			in:   "\rX",
			drop: true,
			want: "\rX",
		},
		{
			// su prints "Password: " and matching stops at the colon, so the
			// trailing space is still in the stream when output begins.
			name: "drop prompt tail blank before newline",
			in:   " \r\nid=0\r\n",
			drop: true,
			want: "id=0\n",
		},
		{
			name: "drop prompt tail blank before bare lf",
			in:   " \nid=0\n",
			drop: true,
			want: "id=0\n",
		},
		{
			name: "prompt tail blanks only, output on same line",
			in:   "   X",
			drop: true,
			want: "X",
		},
		{
			name: "no leading ending to drop",
			in:   "X\n",
			drop: true,
			want: "X\n",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			if err := normalizeCopy(&buf, strings.NewReader(tc.in), tc.drop); err != nil {
				t.Fatalf("normalizeCopy: %v", err)
			}
			if got := buf.String(); got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestNormalizeCopyReturnsReadError(t *testing.T) {
	boom := errors.New("boom")
	r := &scriptedReader{data: []byte("partial"), err: boom}
	var buf bytes.Buffer
	if err := normalizeCopy(&buf, r, false); !errors.Is(err, boom) {
		t.Fatalf("expected the read error to surface, got %v", err)
	}
	if got := buf.String(); got != "partial" {
		t.Fatalf("bytes read before the error must still be written, got %q", got)
	}
}

func TestBecomeCommandPrependsStdinRedirect(t *testing.T) {
	// The redirect must cover the whole sh -c payload. Appending it would
	// bind to the last command only, leaving earlier commands on the pty.
	command := becomeCommand("su", "root", "cat && echo done")
	payload := becomePayload("cat && echo done")
	if !strings.HasPrefix(payload, "exec </dev/null\n") {
		t.Fatalf("payload must start with the stdin redirect, got %q", payload)
	}
	if strings.HasSuffix(payload, "</dev/null") {
		t.Fatalf("payload must not append a trailing redirect, got %q", payload)
	}
	if !strings.Contains(command, "su") || !strings.Contains(command, "-l") {
		t.Fatalf("command should invoke a login su, got %q", command)
	}
	// The payload is shell-quoted as one argument, so its newline must not
	// escape into the surrounding command line.
	if strings.Count(command, "\n") != 1 {
		t.Fatalf("expected exactly the payload newline inside quotes, got %q", command)
	}
}

func TestBecomeCommandQuotesDangerousInput(t *testing.T) {
	command := becomeCommand("su", "root", "echo 'hi' && rm -rf /tmp/x; echo \"$HOME\"")
	// A single quote in the payload must be escaped the POSIX way, keeping
	// the whole payload as one argument.
	if strings.Contains(command, "echo 'hi' &&") {
		t.Fatalf("payload was not quoted: %q", command)
	}
	if !strings.Contains(command, `'\''`) {
		t.Fatalf("expected POSIX quote escaping, got %q", command)
	}
}
