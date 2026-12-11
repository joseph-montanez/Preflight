package web

// Phase 5 task-run tests: stop-on-first-failure vs continue, upload
// steps, cancel, retry-from-failed, secret/hostkey needs_input
// round-trips, FTP no-shell errors, and auth gates. The remote side is
// an in-memory RemoteClient+Execer; taskDial is overridden per test.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"preflight/internal/config"
	"preflight/internal/domain"
	"preflight/internal/remote"
	"preflight/internal/remote/sftpclient"
)

// taskFake is an in-memory RemoteClient with a scripted Exec.
type taskFake struct {
	mu       sync.Mutex
	commands []string
	output   string
	failSub  map[string]error // command substring -> exec error
	blockSub map[string]bool  // command substring -> wait for ctx.Done
	uploads  map[string][]byte

	secret     remote.SecretPrompt
	hostKey    sftpclient.HostKeyPrompt
	needSecret bool
	wantPass   string
	secretHit  int
	keyErr     *sftpclient.UnknownOrChangedKeyError
	connects   int
	closed     int
}

func newTaskFake() *taskFake {
	return &taskFake{failSub: map[string]error{}, blockSub: map[string]bool{}, uploads: map[string][]byte{}}
}

func (f *taskFake) Connect() error {
	f.mu.Lock()
	need, want, secret := f.needSecret, f.wantPass, f.secret
	keyErr, hk := f.keyErr, f.hostKey
	f.connects++
	f.mu.Unlock()
	if keyErr != nil && hk != nil {
		to, persist := hk(*keyErr)
		if !to && !persist {
			return fmt.Errorf("host key rejected for %s", keyErr.Host)
		}
	}
	if need {
		if secret == nil {
			return fmt.Errorf("no secret prompt")
		}
		v, err := secret("password")
		if err != nil {
			return err
		}
		f.mu.Lock()
		f.secretHit++
		f.mu.Unlock()
		if v != want {
			return fmt.Errorf("bad auth")
		}
	}
	return nil
}

func (f *taskFake) Close() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closed++
	return nil
}

func (f *taskFake) Stat(string) (*domain.FileMeta, error) {
	return &domain.FileMeta{Exists: true}, nil
}

func (f *taskFake) ReadDir(string) ([]fs.FileInfo, error) { return nil, nil }

func (f *taskFake) OpenReader(string) (io.ReadCloser, error) {
	return io.NopCloser(strings.NewReader("")), nil
}

func (f *taskFake) OpenWriter(p string) (io.WriteCloser, error) {
	return &taskFakeWriter{fake: f, path: p}, nil
}

func (f *taskFake) Remove(string) error   { return nil }
func (f *taskFake) MkdirAll(string) error { return nil }

func (f *taskFake) FastHash(string) (string, error) {
	return "", domain.ErrFastHashUnsupported
}

func (f *taskFake) Exec(ctx context.Context, command string, stdout, stderr io.Writer) error {
	f.mu.Lock()
	f.commands = append(f.commands, command)
	var ferr error
	for sub, err := range f.failSub {
		if strings.Contains(command, sub) {
			ferr = err
		}
	}
	blocked := false
	for sub, b := range f.blockSub {
		if b && strings.Contains(command, sub) {
			blocked = true
		}
	}
	out := f.output
	f.mu.Unlock()
	if blocked {
		<-ctx.Done()
		return ctx.Err()
	}
	if out != "" {
		_, _ = io.WriteString(stdout, out)
	}
	return ferr
}

type taskFakeWriter struct {
	fake *taskFake
	path string
	buf  bytes.Buffer
}

func (w *taskFakeWriter) Write(p []byte) (int, error) { return w.buf.Write(p) }

func (w *taskFakeWriter) Close() error {
	w.fake.mu.Lock()
	defer w.fake.mu.Unlock()
	w.fake.uploads[w.path] = append([]byte(nil), w.buf.Bytes()...)
	return nil
}

// shellLessTask is a RemoteClient without Execer (FTP shape): command
// steps must fail with the no-shell error, never hang.
type shellLessTask struct{}

func (s *shellLessTask) Connect() error { return nil }
func (s *shellLessTask) Close() error   { return nil }
func (s *shellLessTask) Stat(string) (*domain.FileMeta, error) {
	return &domain.FileMeta{Exists: true}, nil
}
func (s *shellLessTask) ReadDir(string) ([]fs.FileInfo, error) { return nil, nil }
func (s *shellLessTask) OpenReader(string) (io.ReadCloser, error) {
	return io.NopCloser(strings.NewReader("")), nil
}
func (s *shellLessTask) OpenWriter(string) (io.WriteCloser, error) {
	return &taskFakeWriter{fake: newTaskFake()}, nil
}
func (s *shellLessTask) Remove(string) error   { return nil }
func (s *shellLessTask) MkdirAll(string) error { return nil }
func (s *shellLessTask) FastHash(string) (string, error) {
	return "", domain.ErrFastHashUnsupported
}

// Compile-time: taskFake must satisfy Execer.
var (
	_ domain.Execer       = (*taskFake)(nil)
	_ domain.RemoteClient = (*taskFake)(nil)
	_ domain.RemoteClient = (*shellLessTask)(nil)
)

// taskTestServer writes a config with sftp a1/a2, ftp af, and the
// phase-5 task fixtures, then builds a plain-HTTP server on it.
func taskTestServer(t *testing.T) (*Server, string) {
	t.Helper()
	dir := t.TempDir()
	payload := filepath.Join(dir, "payload.txt")
	if err := os.WriteFile(payload, []byte("payload-data\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(dir, "config.yaml")
	body := `editor: hx
accounts:
  - id: a1
    name: Box One
    protocol: sftp
    host: h1.example.com
    port: 22
    auth: {type: key, username: u}
  - id: a2
    name: Box Two
    protocol: sftp
    host: h2.example.com
    port: 22
    auth: {type: key, username: u}
  - id: af
    name: FTP Box
    protocol: ftp
    host: f.example.com
    port: 21
    auth: {type: password, username: u}
projects:
  - id: p1
    name: Proj
    account_id: a1
    local_root: /tmp/proj
    remote_root: /remote
    default_diff_mode: text
    text_diff_options: {ignore_whitespace: false, ignore_blank_lines: false, strip_comments: false}
    exclusions: []
tasks:
  - id: one
    name: Single
    steps:
      - account_id: a1
        run: echo hi
  - id: two
    name: Pair
    steps:
      - account_id: a1
        run: echo one
      - account_id: a2
        run: echo two
  - id: flaky
    name: Flaky stop
    on_error: stop
    steps:
      - account_id: a1
        run: echo first
      - account_id: a1
        run: run-failme
      - account_id: a1
        run: echo third
  - id: cont
    name: Flaky continue
    on_error: continue
    steps:
      - account_id: a1
        run: echo first
      - account_id: a1
        run: run-failme
      - account_id: a1
        run: echo third
  - id: up
    name: Uploader
    steps:
      - account_id: a1
        upload: ` + payload + `
        remote: /remote/payload.txt
  - id: slow
    name: Slow
    steps:
      - account_id: a1
        run: echo quick
      - account_id: a1
        run: hang-forever
      - account_id: a1
        run: echo after
`
	if err := os.WriteFile(cfgPath, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	srv, err := New(cfgPath, cfg, &config.Secrets{Accounts: map[string]config.AccountSecret{}}, "test-token", false, "", "")
	if err != nil {
		t.Fatal(err)
	}
	return srv, cfgPath
}

// withTaskDial routes every task connection at the per-account fakes.
func withTaskDial(t *testing.T, m map[string]*taskFake) {
	t.Helper()
	old := taskDial
	taskDial = func(account config.Account, secret remote.SecretPrompt, hk sftpclient.HostKeyPrompt) (domain.RemoteClient, error) {
		f, ok := m[account.ID]
		if !ok {
			return nil, fmt.Errorf("no fake for account %s", account.ID)
		}
		f.mu.Lock()
		f.secret = secret
		f.hostKey = hk
		f.mu.Unlock()
		return f, nil
	}
	t.Cleanup(func() { taskDial = old })
}

// waitNeedsInputAfter waits for a fresh input-request beyond prevID.
// A plain status poll cannot separate the answered round (status still
// needs_input until the runner consumes the answer) from the next one,
// so this keys on the request id.
func waitNeedsInputAfter(t *testing.T, srv *Server, id, prevID string) inputRequest {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		j, ok := srv.jobs.Get(id)
		if !ok {
			t.Fatalf("job %s vanished", id)
		}
		snap := j.snapshot()
		if snap.Status == JobNeedsInput {
			var last *JobEvent
			for i := range snap.Events {
				if snap.Events[i].Stage == "input-request" {
					ev := snap.Events[i]
					last = &ev
				}
			}
			if last != nil {
				req := inputRequestOf(t, *last)
				if req.ID != prevID {
					return req
				}
			}
		}
		if terminal(snap.Status) {
			t.Fatalf("job %s terminal=%s waiting for next input", id, snap.Status)
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for next input-request")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func startTaskRun(t *testing.T, srv *Server, body string) string {
	t.Helper()
	rec := authed(t, srv, http.MethodPost, "/api/jobs", body)
	if rec.Code != http.StatusCreated {
		t.Fatalf("task create = %d (%s), want 201", rec.Code, rec.Body.String())
	}
	return jobIDOf(t, rec.Body.Bytes())
}

// taskSteps fetches the enriched GET :id view for a task job.
func taskSteps(t *testing.T, srv *Server, id string) (map[string]any, []any) {
	t.Helper()
	rec := authed(t, srv, http.MethodGet, "/api/jobs/"+id, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("job get = %d (%s)", rec.Code, rec.Body.String())
	}
	var view map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &view); err != nil {
		t.Fatal(err)
	}
	steps, _ := view["steps"].([]any)
	return view, steps
}

func stepAt(steps []any, i int) map[string]any {
	return steps[i].(map[string]any)
}

func TestTaskRunStopOnFirstFailure(t *testing.T) {
	srv, _ := taskTestServer(t)
	fakes := map[string]*taskFake{"a1": newTaskFake(), "a2": newTaskFake()}
	withTaskDial(t, fakes)
	fakes["a1"].failSub["failme"] = errors.New("boom")

	id := startTaskRun(t, srv, `{"kind":"task-run","task_id":"flaky"}`)
	snap := waitJobTerminal(t, srv, id, 10*time.Second)
	if snap.Status != JobError {
		t.Fatalf("status = %s, want error", snap.Status)
	}

	// The third step never ran: only two commands reached the transport.
	fakes["a1"].mu.Lock()
	n := len(fakes["a1"].commands)
	fakes["a1"].mu.Unlock()
	if n != 2 {
		t.Fatalf("executed commands = %d, want 2", n)
	}

	view, steps := taskSteps(t, srv, id)
	if view["task_id"] != "flaky" {
		t.Errorf("task_id = %v, want flaky", view["task_id"])
	}
	if len(steps) != 3 {
		t.Fatalf("steps = %d, want 3", len(steps))
	}
	if stepAt(steps, 0)["error"] != nil && stepAt(steps, 0)["error"] != "" {
		t.Errorf("step 0 error = %v, want none", stepAt(steps, 0)["error"])
	}
	if stepAt(steps, 1)["error"] != "boom" {
		t.Errorf("step 1 error = %v, want boom", stepAt(steps, 1)["error"])
	}
	s2 := stepAt(steps, 2)
	if s2["skipped"] != true {
		t.Errorf("step 2 skipped = %v, want true", s2["skipped"])
	}
	if s2["error"] != nil && s2["error"] != "" {
		t.Errorf("step 2 error = %v, want none", s2["error"])
	}

	// The error names the failing step like the TUI exit status.
	found := false
	for _, ev := range snap.Events {
		if ev.Stage == "error" && strings.Contains(ev.Message, "step 2") && strings.Contains(ev.Message, "boom") {
			found = true
		}
	}
	if !found {
		t.Error("no error event naming step 2 with boom")
	}
	// Per-step headers stream as output events with seq + step index.
	outs := jobEvents(t, srv, id, "output")
	if len(outs) == 0 {
		t.Fatal("no output events")
	}
	seen := false
	for _, ev := range outs {
		var msg map[string]any
		if err := json.Unmarshal([]byte(ev.Message), &msg); err != nil {
			t.Fatalf("output message is not JSON: %v", err)
		}
		if _, ok := msg["step"]; !ok {
			t.Fatalf("output event missing step index: %s", ev.Message)
		}
		if _, ok := msg["text"]; !ok {
			t.Fatalf("output event missing text: %s", ev.Message)
		}
		if s, _ := msg["text"].(string); strings.Contains(s, "echo first") {
			seen = true
		}
	}
	if !seen {
		t.Error("output events never carried the first command")
	}
}

func TestTaskRunContinueOnError(t *testing.T) {
	srv, _ := taskTestServer(t)
	fakes := map[string]*taskFake{"a1": newTaskFake(), "a2": newTaskFake()}
	withTaskDial(t, fakes)
	fakes["a1"].failSub["failme"] = errors.New("boom")

	id := startTaskRun(t, srv, `{"kind":"task-run","task_id":"cont"}`)
	snap := waitJobTerminal(t, srv, id, 10*time.Second)
	if snap.Status != JobError {
		t.Fatalf("status = %s, want error", snap.Status)
	}
	fakes["a1"].mu.Lock()
	n := len(fakes["a1"].commands)
	fakes["a1"].mu.Unlock()
	if n != 3 {
		t.Fatalf("executed commands = %d, want 3 (continue runs on)", n)
	}
	_, steps := taskSteps(t, srv, id)
	if len(steps) != 3 {
		t.Fatalf("steps = %d, want 3", len(steps))
	}
	if stepAt(steps, 1)["error"] != "boom" {
		t.Errorf("step 1 error = %v, want boom", stepAt(steps, 1)["error"])
	}
	if stepAt(steps, 2)["error"] != nil && stepAt(steps, 2)["error"] != "" {
		t.Errorf("step 2 error = %v, want none", stepAt(steps, 2)["error"])
	}
	if stepAt(steps, 2)["skipped"] == true {
		t.Error("step 2 must not be skipped under continue")
	}
}

func TestTaskRunUploadStep(t *testing.T) {
	srv, _ := taskTestServer(t)
	fakes := map[string]*taskFake{"a1": newTaskFake(), "a2": newTaskFake()}
	withTaskDial(t, fakes)

	id := startTaskRun(t, srv, `{"kind":"task-run","task_id":"up"}`)
	snap := waitJobTerminal(t, srv, id, 10*time.Second)
	if snap.Status != JobDone {
		t.Fatalf("status = %s, want done (%+v)", snap.Status, snap.Events)
	}
	got := string(fakes["a1"].uploads["/remote/payload.txt"])
	if got != "payload-data\n" {
		t.Errorf("uploaded = %q, want payload-data", got)
	}
	// The upload header (local -> remote paths) streams through the
	// output events.
	found := false
	for _, ev := range jobEvents(t, srv, id, "output") {
		if strings.Contains(ev.Message, "/remote/payload.txt") {
			found = true
		}
	}
	if !found {
		t.Error("no output event mentions the upload destination")
	}
	_, steps := taskSteps(t, srv, id)
	if len(steps) != 1 {
		t.Fatalf("steps = %d, want 1", len(steps))
	}
	if !strings.Contains(stepAt(steps, 0)["command"].(string), "upload") {
		t.Errorf("upload command = %v", stepAt(steps, 0)["command"])
	}
}

func TestTaskRunCancelMarksRemainingSkipped(t *testing.T) {
	srv, _ := taskTestServer(t)
	fakes := map[string]*taskFake{"a1": newTaskFake(), "a2": newTaskFake()}
	withTaskDial(t, fakes)
	fakes["a1"].blockSub["hang-forever"] = true

	id := startTaskRun(t, srv, `{"kind":"task-run","task_id":"slow"}`)
	// Wait until the hanging step started (two step headers streamed).
	deadline := time.Now().Add(10 * time.Second)
	for {
		if len(jobEvents(t, srv, id, "step")) >= 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("hanging step never started")
		}
		time.Sleep(20 * time.Millisecond)
	}
	rec := authed(t, srv, http.MethodPost, "/api/jobs/"+id+"/cancel", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("cancel = %d (%s)", rec.Code, rec.Body.String())
	}
	snap := waitJobTerminal(t, srv, id, 10*time.Second)
	if snap.Status != JobCanceled {
		t.Fatalf("status = %s, want canceled", snap.Status)
	}
	_, steps := taskSteps(t, srv, id)
	if len(steps) != 3 {
		t.Fatalf("steps = %d, want 3", len(steps))
	}
	if stepAt(steps, 0)["error"] != nil && stepAt(steps, 0)["error"] != "" {
		t.Errorf("step 0 error = %v, want none", stepAt(steps, 0)["error"])
	}
	s2 := stepAt(steps, 2)
	if s2["skipped"] != true {
		t.Errorf("step 2 skipped = %v, want true after cancel", s2["skipped"])
	}
}

func TestTaskRetryRunsFailedStepOnward(t *testing.T) {
	srv, _ := taskTestServer(t)
	fakes := map[string]*taskFake{"a1": newTaskFake(), "a2": newTaskFake()}
	withTaskDial(t, fakes)
	fakes["a1"].failSub["failme"] = errors.New("boom")

	id := startTaskRun(t, srv, `{"kind":"task-run","task_id":"flaky"}`)
	waitJobTerminal(t, srv, id, 10*time.Second)

	// Fix the transport, then retry: steps 2..3 run, step 1 is not
	// re-executed (marked skipped-as-already-done).
	delete(fakes["a1"].failSub, "failme")
	fakes["a1"].mu.Lock()
	fakes["a1"].commands = nil
	fakes["a1"].mu.Unlock()
	rec := authed(t, srv, http.MethodPost, "/api/jobs", `{"kind":"task-retry","from_job":"`+id+`"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("retry create = %d (%s), want 201", rec.Code, rec.Body.String())
	}
	retryID := jobIDOf(t, rec.Body.Bytes())
	if retryID == id {
		t.Fatal("retry must be a new job")
	}
	snap := waitJobTerminal(t, srv, retryID, 10*time.Second)
	if snap.Status != JobDone {
		t.Fatalf("retry status = %s, want done (%+v)", snap.Status, snap.Events)
	}
	fakes["a1"].mu.Lock()
	var got []string
	got = append(got, fakes["a1"].commands...)
	fakes["a1"].mu.Unlock()
	if len(got) != 2 {
		t.Fatalf("retry executed %d commands %v, want 2 (failed step onward)", len(got), got)
	}
	for _, c := range got {
		if strings.Contains(c, "echo first") {
			t.Errorf("retry re-executed the already-done first step: %v", got)
		}
	}
	view, steps := taskSteps(t, srv, retryID)
	if view["from_job"] != id {
		t.Errorf("from_job = %v, want %s", view["from_job"], id)
	}
	if len(steps) != 3 {
		t.Fatalf("retry steps = %d, want 3", len(steps))
	}
	s0 := stepAt(steps, 0)
	if s0["skipped"] != true || s0["already_done"] != true {
		t.Errorf("step 0 = %v, want skipped-as-already-done", s0)
	}

	// Nothing left to retry on the successful retry.
	rec = authed(t, srv, http.MethodPost, "/api/jobs", `{"kind":"task-retry","from_job":"`+retryID+`"}`)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("empty retry = %d, want 400", rec.Code)
	}
	// Unknown source is a 404.
	rec = authed(t, srv, http.MethodPost, "/api/jobs", `{"kind":"task-retry","from_job":"nope"}`)
	if rec.Code != http.StatusNotFound {
		t.Errorf("unknown retry source = %d, want 404", rec.Code)
	}
}

func TestTaskRetryNeedsFinishedFailedSource(t *testing.T) {
	srv, _ := taskTestServer(t)
	fakes := map[string]*taskFake{"a1": newTaskFake(), "a2": newTaskFake()}
	withTaskDial(t, fakes)
	fakes["a1"].blockSub["hang-forever"] = true

	// A running job is not a retry source, even though the slot is busy.
	running := startTaskRun(t, srv, `{"kind":"task-run","task_id":"slow"}`)
	rec := authed(t, srv, http.MethodPost, "/api/jobs", `{"kind":"task-retry","from_job":"`+running+`"}`)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("retry of running job = %d, want 400", rec.Code)
	}
	rec = authed(t, srv, http.MethodPost, "/api/jobs/"+running+"/cancel", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("cancel = %d", rec.Code)
	}
	waitJobTerminal(t, srv, running, 10*time.Second)

	// A non-task job is not a retry source either.
	er, _, _, ok := srv.jobs.StartRaw("echo", "blocker")
	if !ok {
		t.Fatal("echo start must succeed")
	}
	go func() {
		defer srv.jobs.release(er)
		time.Sleep(100 * time.Millisecond)
		er.finish(JobDone)
	}()
	waitJobTerminal(t, srv, er.ID, 5*time.Second)
	rec = authed(t, srv, http.MethodPost, "/api/jobs", `{"kind":"task-retry","from_job":"`+er.ID+`"}`)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("retry of echo job = %d, want 400", rec.Code)
	}
}

func TestTaskSecretRoundTrip(t *testing.T) {
	srv, cfgPath := taskTestServer(t)
	fakes := map[string]*taskFake{"a1": newTaskFake(), "a2": newTaskFake()}
	withTaskDial(t, fakes)
	fakes["a1"].needSecret = true
	fakes["a1"].wantPass = "s3cr3t"
	fakes["a2"].needSecret = true
	fakes["a2"].wantPass = "s3cr3t"

	// Two accounts prompt sequentially, one needs_input round per
	// connection like the TUI pool.
	id := startTaskRun(t, srv, `{"kind":"task-run","task_id":"two"}`)
	prev := ""
	for i := 0; i < 2; i++ {
		req := waitNeedsInputAfter(t, srv, id, prev)
		if req.Kind != InputSecret {
			t.Fatalf("input %d kind = %s, want secret", i, req.Kind)
		}
		rec := postInput(t, srv, id, `{"input_id":"`+req.ID+`","value":"s3cr3t"}`)
		if rec.Code != http.StatusOK {
			t.Fatalf("input %d = %d (%s)", i, rec.Code, rec.Body.String())
		}
		prev = req.ID
	}
	waitJobTerminal(t, srv, id, 10*time.Second)
	if fakes["a1"].secretHit != 1 || fakes["a2"].secretHit != 1 {
		t.Errorf("secret prompts a1=%d a2=%d, want 1 each", fakes["a1"].secretHit, fakes["a2"].secretHit)
	}

	// Memory-only: the value resumed the job but never touched logs or disk.
	rec := authed(t, srv, http.MethodGet, "/api/jobs/"+id, "")
	if strings.Contains(rec.Body.String(), "s3cr3t") {
		t.Error("job history leaks the secret value")
	}
	rec = authed(t, srv, http.MethodGet, "/api/jobs/"+id+"/summary", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("task summary = %d", rec.Code)
	}
	if strings.Contains(rec.Body.String(), "s3cr3t") {
		t.Error("task summary leaks the secret value")
	}
	secrets, err := config.LoadSecrets(config.SecretsPath(cfgPath))
	if err != nil {
		t.Fatal(err)
	}
	if secrets.Accounts["a1"].Password != "" {
		t.Error("memory-only answer was persisted")
	}

	// save:true persists under lock, matching Manage semantics.
	id2 := startTaskRun(t, srv, `{"kind":"task-run","task_id":"one"}`)
	req2 := waitNeedsInput(t, srv, id2)
	rec = postInput(t, srv, id2, `{"input_id":"`+req2.ID+`","value":"s3cr3t","save":true}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("save input = %d (%s)", rec.Code, rec.Body.String())
	}
	waitJobTerminal(t, srv, id2, 10*time.Second)
	secrets, err = config.LoadSecrets(config.SecretsPath(cfgPath))
	if err != nil {
		t.Fatal(err)
	}
	if secrets.Accounts["a1"].Password != "s3cr3t" {
		t.Errorf("saved password = %q, want s3cr3t", secrets.Accounts["a1"].Password)
	}
}

func TestTaskHostKeyPaths(t *testing.T) {
	setup := func(t *testing.T, value string) (*Server, string) {
		srv, _ := taskTestServer(t)
		fakes := map[string]*taskFake{"a1": newTaskFake(), "a2": newTaskFake()}
		withTaskDial(t, fakes)
		fakes["a1"].keyErr = &sftpclient.UnknownOrChangedKeyError{
			Host: "h1.example.com", Fingerprint: "SHA256:abc", Result: "unknown",
			Err: fmt.Errorf("unknown"),
		}
		id := startTaskRun(t, srv, `{"kind":"task-run","task_id":"one"}`)
		req := waitNeedsInput(t, srv, id)
		if req.Kind != InputHostKey {
			t.Fatalf("input kind = %s, want hostkey", req.Kind)
		}
		rec := postInput(t, srv, id, `{"input_id":"`+req.ID+`","value":"`+value+`"}`)
		if rec.Code != http.StatusOK {
			t.Fatalf("hostkey answer = %d (%s)", rec.Code, rec.Body.String())
		}
		return srv, id
	}
	srv, id := setup(t, "once")
	if snap := waitJobTerminal(t, srv, id, 10*time.Second); snap.Status != JobDone {
		t.Errorf("trust-once status = %s, want done", snap.Status)
	}

	srv2, id2 := setup(t, "reject")
	if snap := waitJobTerminal(t, srv2, id2, 10*time.Second); snap.Status != JobError {
		t.Errorf("reject status = %s, want error", snap.Status)
	}
}

func TestTaskFTPShellError(t *testing.T) {
	srv, _ := taskTestServer(t)
	old := taskDial
	taskDial = func(account config.Account, secret remote.SecretPrompt, hk sftpclient.HostKeyPrompt) (domain.RemoteClient, error) {
		return &shellLessTask{}, nil
	}
	t.Cleanup(func() { taskDial = old })

	cfg := srv.freshConfig()
	ftp, err := cfg.Account("af")
	if err != nil {
		t.Fatal(err)
	}
	task := config.Task{ID: "ftpcmd", Name: "ftp cmd",
		Steps: []config.TaskStep{{AccountID: "af", Run: "echo hi"}}}
	j, ctx, _, ok := srv.jobs.StartRaw(JobKindTaskRun, "run ftpcmd")
	if !ok {
		t.Fatal("start must succeed")
	}
	st := newTaskJobState(srv, j, ctx, task, map[string]config.Account{"af": *ftp}, 0, "")
	srv.jobs.setTask(j.ID, st)
	go func() {
		defer srv.jobs.release(j)
		srv.runTaskFlow(ctx, j, st)
	}()
	snap := waitJobTerminal(t, srv, j.ID, 10*time.Second)
	if snap.Status != JobError {
		t.Fatalf("status = %s, want error", snap.Status)
	}
	found := false
	for _, ev := range snap.Events {
		if ev.Stage == "error" && strings.Contains(ev.Message, "no shell") {
			found = true
		}
	}
	if !found {
		t.Errorf("no no-shell error event: %+v", snap.Events)
	}
	_, steps := taskSteps(t, srv, j.ID)
	if len(steps) != 1 || !strings.Contains(stepAt(steps, 0)["error"].(string), "no shell") {
		t.Errorf("ftp step outcome = %v, want no-shell error", steps)
	}
}

func TestTaskAuthGates(t *testing.T) {
	srv, _ := taskTestServer(t)
	fakes := map[string]*taskFake{"a1": newTaskFake(), "a2": newTaskFake()}
	withTaskDial(t, fakes)

	// Creation validation.
	rec := authed(t, srv, http.MethodPost, "/api/jobs", `{"kind":"task-run"}`)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("missing task_id = %d, want 400", rec.Code)
	}
	rec = authed(t, srv, http.MethodPost, "/api/jobs", `{"kind":"task-run","task_id":"nope"}`)
	if rec.Code != http.StatusNotFound {
		t.Errorf("unknown task = %d, want 404", rec.Code)
	}
	rec = authed(t, srv, http.MethodPost, "/api/jobs", `{"kind":"task-retry"}`)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("missing from_job = %d, want 400", rec.Code)
	}
	// A 409 slot conflict still names the current job.
	fakes["a1"].blockSub["hang-forever"] = true
	busy := startTaskRun(t, srv, `{"kind":"task-run","task_id":"slow"}`)
	rec = authed(t, srv, http.MethodPost, "/api/jobs", `{"kind":"task-run","task_id":"one"}`)
	if rec.Code != http.StatusConflict {
		t.Errorf("busy task-run = %d, want 409", rec.Code)
	} else {
		var body struct {
			JobID string `json:"job_id"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || body.JobID != busy {
			t.Errorf("409 must name current job %s: %v %s", busy, err, rec.Body.String())
		}
	}
	rec = authed(t, srv, http.MethodPost, "/api/jobs/"+busy+"/cancel", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("cancel = %d", rec.Code)
	}
	waitJobTerminal(t, srv, busy, 10*time.Second)

	// Anonymous callers get 401 on the new routes; missing CSRF is 403.
	id := startTaskRun(t, srv, `{"kind":"task-run","task_id":"one"}`)
	waitJobTerminal(t, srv, id, 10*time.Second)
	for _, target := range []string{"/api/jobs/" + id, "/api/jobs/" + id + "/summary", "/api/jobs/" + id + "/events?since=0"} {
		if rec := unauthed(t, srv, http.MethodGet, target, ""); rec.Code != http.StatusUnauthorized {
			t.Errorf("GET %s unauthed = %d, want 401", target, rec.Code)
		}
	}
	if rec := unauthed(t, srv, http.MethodPost, "/api/jobs", `{"kind":"task-run","task_id":"one"}`); rec.Code != http.StatusUnauthorized {
		t.Errorf("POST /api/jobs unauthed = %d, want 401", rec.Code)
	}
	if rec := unauthed(t, srv, http.MethodPost, "/api/jobs/"+id+"/input", `{}`); rec.Code != http.StatusUnauthorized {
		t.Errorf("POST input unauthed = %d, want 401", rec.Code)
	}
	if rec := noCSRF(t, srv, http.MethodPost, "/api/jobs", `{"kind":"task-run","task_id":"one"}`); rec.Code != http.StatusForbidden {
		t.Errorf("POST /api/jobs no csrf = %d, want 403", rec.Code)
	}
	if rec := noCSRF(t, srv, http.MethodPost, "/api/jobs/"+id+"/input", `{}`); rec.Code != http.StatusForbidden {
		t.Errorf("POST input no csrf = %d, want 403", rec.Code)
	}
}
