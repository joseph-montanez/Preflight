// Task-run jobs for the Phase 5 web tier.
//
// POST /api/jobs {kind:"task-run", task_id} validates the task exists
// (cfg.Task plus cfg.ValidateTasks shape), then runs its steps in order
// with the job ctx: per-step headers plus live stdout/stderr chunks as
// SSE output events with seq + step index, on_error stop vs continue
// preserved, FTP command steps failing with the no-shell error, cancel
// marking remaining steps Skipped. Secret/passphrase and host-key
// prompts pause into the same needs_input SSE flow as sync scans:
// values stay in job memory unless save:true persists via Save under
// lock. POST /api/jobs {kind:"task-retry", from_job} reruns the failed
// step onward. Secrets never touch GET/SSE/history (metadata only).
package web

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"sync"
	"sync/atomic"

	"golang.org/x/crypto/ssh"

	"preflight/internal/appservice"
	"preflight/internal/config"
	"preflight/internal/domain"
	"preflight/internal/remote"
	"preflight/internal/remote/sftpclient"
	"preflight/internal/taskrun"
)

// Task job kinds served by POST /api/jobs.
const (
	JobKindTaskRun   = "task-run"
	JobKindTaskRetry = "task-retry"
)

// taskStepOutcome is one step's recorded result (metadata only, never a
// secret value). ExitStatus is set only for remote exec failures that
// carried a process status.
type taskStepOutcome struct {
	Index       int    `json:"index"`
	Account     string `json:"account"`
	Command     string `json:"command"`
	Display     string `json:"display"`
	Error       string `json:"error,omitempty"`
	Skipped     bool   `json:"skipped,omitempty"`
	AlreadyDone bool   `json:"already_done,omitempty"`
	ExitStatus  *int   `json:"exit_status,omitempty"`
}

// taskJobState is the server-held task plan: the validated task, its
// account snapshots, per-step outcomes, and the input round-trip
// machinery (mirroring syncJobState's needs_input flow). It is never
// serialized; GET :id projects the metadata-only taskView.
type taskJobState struct {
	srv *Server
	job *Job
	ctx context.Context

	taskID    string
	task      config.Task
	accounts  map[string]config.Account
	fromJob   string
	startFrom int // retry offset: steps before this ran in the source job

	mu       sync.Mutex
	outcomes []taskStepOutcome
	pending  *inputRequest
	inputCh  chan inputAnswer
	inputSeq int64
	creds    map[string]string // job-memory secret cache (accountID + label)
	stepIdx  atomic.Int64      // current step for output tagging (-1 idle)
}

func newTaskJobState(srv *Server, job *Job, ctx context.Context, task config.Task, accounts map[string]config.Account, startFrom int, fromJob string) *taskJobState {
	st := &taskJobState{
		srv: srv, job: job, ctx: ctx,
		taskID: task.ID, task: task, accounts: accounts,
		fromJob: fromJob, startFrom: startFrom,
		inputCh: make(chan inputAnswer, 1),
		creds:   map[string]string{},
	}
	st.stepIdx.Store(-1)
	st.outcomes = make([]taskStepOutcome, len(task.Steps))
	for i, step := range task.Steps {
		_, command, display := taskStepMeta(step)
		st.outcomes[i] = taskStepOutcome{Index: i, Account: step.AccountID, Command: command, Display: display}
		if i < startFrom {
			st.outcomes[i].Skipped = true
			st.outcomes[i].AlreadyDone = true
		}
	}
	return st
}

// taskStepMeta renders the per-step header fields. Run steps reuse
// taskrun.ComposeCommand; upload steps render "upload <local> ->
// <remote>". Display prefixes the account like the spec's header shape;
// the raw runner log keeps the exact TUI glyphs.
func taskStepMeta(step config.TaskStep) (account, command, display string) {
	account = step.AccountID
	if step.IsUpload() {
		command = fmt.Sprintf("upload %s -> %s", strings.TrimSpace(step.Upload), strings.TrimSpace(step.Remote))
	} else {
		command = taskrun.ComposeCommand(step.Workdir, step.Run, step.Shell)
		command = "$ " + command
	}
	display = fmt.Sprintf("[%s] %s", step.AccountID, command)
	return account, command, display
}

// taskDial opens one account connection, wiring the host-key prompt into
// SFTP clients exactly like the terminal flow. Tests override it with a
// fake transport. Connect happens in the runner's Connector.
var taskDial = func(account config.Account, secret remote.SecretPrompt, hostKey sftpclient.HostKeyPrompt) (domain.RemoteClient, error) {
	c, err := remote.NewClient(account, secret)
	if err != nil {
		return nil, err
	}
	if sc, ok := c.(*sftpclient.Client); ok {
		sc.HostKeyPrompt = hostKey
	}
	return c, nil
}

// snapshotOutcomes returns a copy of the per-step outcomes.
func (st *taskJobState) snapshotOutcomes() []taskStepOutcome {
	st.mu.Lock()
	defer st.mu.Unlock()
	out := make([]taskStepOutcome, len(st.outcomes))
	copy(out, st.outcomes)
	if out == nil {
		out = []taskStepOutcome{}
	}
	return out
}

// firstFailed returns the first outcome that ran and failed, if any.
func (st *taskJobState) firstFailed() *taskStepOutcome {
	st.mu.Lock()
	defer st.mu.Unlock()
	for i := range st.outcomes {
		if st.outcomes[i].Error != "" && !st.outcomes[i].Skipped {
			cp := st.outcomes[i]
			return &cp
		}
	}
	return nil
}

// onStep is the Runner step-start hook: it tags subsequent output with
// the global step index and emits the structured step header event.
func (st *taskJobState) onStep(i int, step config.TaskStep) {
	idx := st.startFrom + i
	st.stepIdx.Store(int64(idx))
	_, command, display := taskStepMeta(step)
	payload, _ := json.Marshal(map[string]any{
		"index": idx, "account": step.AccountID,
		"kind": step.Kind(), "command": command, "display": display,
	})
	st.job.appendEvent("step", string(payload))
}

// recordStepResults folds the runner's per-step results into the
// outcomes at the retry offset. Skipped results (stop-on-error,
// cancel) carry no error text.
func (st *taskJobState) recordStepResults(results []taskrun.StepResult) {
	st.mu.Lock()
	defer st.mu.Unlock()
	for k, r := range results {
		i := st.startFrom + k
		if i < 0 || i >= len(st.outcomes) {
			continue
		}
		st.outcomes[i].Error = taskErrText(r.Err)
		st.outcomes[i].Skipped = r.Skipped
		st.outcomes[i].ExitStatus = taskExitStatus(r.Err)
	}
}

// taskErrText renders a step error like the TUI: exit status when the
// command ran to a process exit, else the raw error text.
func taskErrText(err error) string {
	if err == nil {
		return ""
	}
	if code := taskExitStatus(err); code != nil {
		return fmt.Sprintf("exit status %d", *code)
	}
	return err.Error()
}

// taskExitStatus extracts the remote process exit status, or nil when
// the command never ran to an exit (dial failure, no shell, i/o error,
// cancel).
func taskExitStatus(err error) *int {
	var exitErr *ssh.ExitError
	if errors.As(err, &exitErr) {
		code := exitErr.ExitStatus()
		return &code
	}
	return nil
}

// taskOutputWriter streams runner output (headers, command chunks,
// result lines) as SSE output events tagged with the current step
// index. Writes are chunked so one chatty command cannot blow up a
// single event payload.
type taskOutputWriter struct {
	job *Job
	st  *taskJobState
}

func (w *taskOutputWriter) Write(p []byte) (int, error) {
	idx := int(w.st.stepIdx.Load())
	if idx < 0 {
		idx = 0
	}
	const maxChunk = 16 * 1024
	total := len(p)
	for len(p) > 0 {
		n := len(p)
		if n > maxChunk {
			n = maxChunk
		}
		payload, _ := json.Marshal(map[string]any{"step": idx, "text": string(p[:n])})
		w.job.appendEvent("output", string(payload))
		p = p[n:]
	}
	return total, nil
}

// nextInputID mints a per-job input id.
func (st *taskJobState) nextInputID() string {
	n := atomic.AddInt64(&st.inputSeq, 1)
	return fmt.Sprintf("%s-in-%d", st.job.ID, n)
}

// requestInput parks the runner in needs_input, emits the SSE
// input-request event (metadata only), and waits for the modal answer
// or ctx cancellation.
func (st *taskJobState) requestInput(req inputRequest) (string, bool, error) {
	st.mu.Lock()
	st.pending = &req
	st.mu.Unlock()
	// Event first: once needs_input is observable, the request is too.
	payload, _ := json.Marshal(req)
	st.job.appendEvent("input-request", string(payload))
	st.job.setStatus(JobNeedsInput)
	select {
	case <-st.ctx.Done():
		return "", false, st.ctx.Err()
	case ans := <-st.inputCh:
		st.mu.Lock()
		st.pending = nil
		st.mu.Unlock()
		st.job.setStatus(JobRunning)
		return ans.Value, ans.Save, nil
	}
}

// submitInput delivers a modal answer to the paused runner. It reports
// whether an input with that id was actually pending.
func (st *taskJobState) submitInput(id, value string, save bool) bool {
	st.mu.Lock()
	p := st.pending
	st.mu.Unlock()
	if p == nil || p.ID != id {
		return false
	}
	select {
	case st.inputCh <- inputAnswer{Value: value, Save: save}:
		return true
	default:
		return false
	}
}

// pendingInput returns a copy of the currently awaited request, if any.
func (st *taskJobState) pendingInput() *inputRequest {
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.pending == nil {
		return nil
	}
	cp := *st.pending
	return &cp
}

// credKey scopes the job-memory secret cache per account so two
// accounts sharing a label (e.g. "password") never share a value.
func credKey(accountID, label string) string { return accountID + "\x00" + label }

// getCred returns a job-memory cached secret.
func (st *taskJobState) getCred(accountID, label string) (string, bool) {
	st.mu.Lock()
	defer st.mu.Unlock()
	v, ok := st.creds[credKey(accountID, label)]
	return v, ok
}

// setCred remembers a secret for this job only.
func (st *taskJobState) setCred(accountID, label, value string) {
	if value == "" {
		return
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	st.creds[credKey(accountID, label)] = value
}

// blockingSecret is the innermost secret prompt: it runs only when the
// secrets file and env missed (via PromptFor), pauses the job for the
// modal answer, remembers it for the job, and persists it when asked.
func (st *taskJobState) blockingSecret(account config.Account, label string) (string, error) {
	value, save, err := st.requestInput(inputRequest{
		ID: st.nextInputID(), Kind: InputSecret,
		Account: account.ID, Label: label,
	})
	if err != nil {
		return "", err
	}
	if value == "" {
		return "", errors.New("empty secret for " + label)
	}
	st.setCred(account.ID, label, value)
	if save {
		st.srv.saveSecretCredential(account.ID, label, value, st.job)
	}
	return value, nil
}

// promptHostKey serves the terminal trust prompt over SSE: trust-once
// proceeds without a write, persist appends known_hosts (the sftpclient
// callback performs the append when we return persist=true), and reject
// fails the connection.
func (st *taskJobState) promptHostKey(keyErr sftpclient.UnknownOrChangedKeyError) (bool, bool) {
	value, _, err := st.requestInput(inputRequest{
		ID: st.nextInputID(), Kind: InputHostKey,
		Account: keyErr.Host, Label: keyErr.Host,
		Fingerprint: keyErr.Fingerprint, Result: keyErr.Result,
	})
	if err != nil {
		return false, false
	}
	switch normalizeHostKeyDecision(value) {
	case "persist":
		return false, true
	case "once":
		return true, false
	default:
		return false, false
	}
}

// secretPrompt builds the task secret prompt: job-memory cache, then
// the secrets file and env, then the modal. Cached per label so
// parallel dials ask once; re-prompts per account like the TUI.
func (st *taskJobState) secretPrompt(account config.Account) remote.SecretPrompt {
	inner := func(label string) (string, error) {
		if v, ok := st.getCred(account.ID, label); ok {
			return v, nil
		}
		return appservice.PromptFor(account, st.srv.currentSecrets(), func(label string) (string, error) {
			return st.blockingSecret(account, label)
		})(label)
	}
	return appservice.CachedPrompt(inner)
}

// runTaskFlow executes the task's steps in order with the job ctx,
// streaming headers and output through the SSE output events. It reuses
// the taskrun Runner semantics (stop vs continue, no-shell FTP error,
// lazy one-connection-per-account, cancel closes transports); this
// wrapper only records outcomes and finishes the job terminal.
func (s *Server) runTaskFlow(ctx context.Context, j *Job, st *taskJobState) {
	lookup := func(id string) (config.Account, error) {
		if a, ok := st.accounts[id]; ok {
			return a, nil
		}
		return config.Account{}, fmt.Errorf("account %q not found", id)
	}
	connect := func(account config.Account) (domain.RemoteClient, error) {
		c, err := taskDial(account, st.secretPrompt(account), st.promptHostKey)
		if err != nil {
			return nil, err
		}
		if err := c.Connect(); err != nil {
			return nil, err
		}
		return c, nil
	}
	execSteps := st.task.Steps
	if st.startFrom > 0 {
		if st.startFrom >= len(execSteps) {
			execSteps = nil
		} else {
			execSteps = execSteps[st.startFrom:]
		}
	}
	seen := map[string]bool{}
	var accounts []string
	for _, step := range st.task.Steps {
		if !seen[step.AccountID] {
			seen[step.AccountID] = true
			accounts = append(accounts, step.AccountID)
		}
	}
	if accounts == nil {
		accounts = []string{}
	}
	sort.Strings(accounts)
	startPayload, _ := json.Marshal(map[string]any{
		"task_id": st.taskID, "steps": len(st.task.Steps),
		"accounts": accounts, "from_step": st.startFrom,
	})
	j.appendEvent("start", string(startPayload))
	runner := &taskrun.Runner{
		Lookup: lookup, Connect: connect,
		OnStep: func(i int, step config.TaskStep) { st.onStep(i, step) },
	}
	results, runErr := runner.Run(ctx,
		config.Task{ID: st.task.ID, Name: st.task.Name, OnError: st.task.OnError, Steps: execSteps},
		&taskOutputWriter{job: j, st: st})
	_ = runErr
	st.recordStepResults(results)
	stepsPayload, _ := json.Marshal(map[string]any{"task_id": st.taskID, "steps": st.snapshotOutcomes()})
	j.appendEvent("steps", string(stepsPayload))
	failed := st.firstFailed()
	switch {
	case failed == nil:
		j.appendEvent("done", fmt.Sprintf("task %q ok (%d/%d steps)", st.taskID, len(st.task.Steps), len(st.task.Steps)))
		j.finish(JobDone)
	case ctx.Err() != nil:
		j.appendEvent("cancel", "canceled")
		j.finish(JobCanceled)
	default:
		j.appendEvent("error", fmt.Sprintf("step %d [%s] failed: %s", failed.Index+1, failed.Account, failed.Error))
		j.finish(JobError)
	}
}

// taskView projects a task job for GET /api/jobs/:id: the standard
// snapshot plus task_id, from_job (retries), and the per-step outcomes.
// Secret values never appear (prompts carry metadata only).
func (st *taskJobState) taskView(j *Job) map[string]any {
	snap := j.snapshot()
	out := map[string]any{
		"id": snap.ID, "kind": snap.Kind, "label": snap.Label,
		"status": snap.Status, "created": snap.Created,
		"events": snap.Events,
	}
	if snap.Finished != nil {
		out["finished"] = snap.Finished
	}
	out["task_id"] = st.taskID
	if st.fromJob != "" {
		out["from_job"] = st.fromJob
	}
	out["steps"] = st.snapshotOutcomes()
	return out
}

// taskStateOfQuiet loads the job and its task sidecar without writing a
// response (for the input/summary branches).
func (s *Server) taskStateOfQuiet(id string) (*Job, *taskJobState, bool) {
	j, ok := s.jobs.Get(id)
	if !ok {
		return nil, nil, false
	}
	st, ok := s.jobs.getTask(id)
	if !ok {
		return nil, nil, false
	}
	return j, st, true
}

// taskSummary is the step list itself: per-step outcomes plus ok/failed
// counts and the explicit failed list for the retry affordance. There
// is no separate summary dialog for tasks; the launch confirmation
// (steps + accounts) is the execute guardrail.
func (s *Server) taskSummary(st *taskJobState) map[string]any {
	outcomes := st.snapshotOutcomes()
	counts := map[string]int{}
	var failed []map[string]any
	for _, o := range outcomes {
		switch {
		case o.Error != "" && !o.Skipped:
			counts["failed"]++
			failed = append(failed, map[string]any{"step": o.Index + 1, "account": o.Account, "error": o.Error})
		case o.Skipped:
			counts["skipped"]++
		default:
			counts["ok"]++
		}
	}
	if failed == nil {
		failed = []map[string]any{}
	}
	return map[string]any{
		"task_id": st.taskID, "steps": outcomes,
		"counts": counts, "failed": failed,
	}
}

// handleTaskRunCreate validates a task-run launch and starts the job.
func (s *Server) handleTaskRunCreate(w http.ResponseWriter, taskID string) {
	if strings.TrimSpace(taskID) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "task_id is required"})
		return
	}
	cfg := s.configOr500(w)
	if cfg == nil {
		return
	}
	task, err := cfg.Task(taskID)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "task not found"})
		return
	}
	if err := cfg.ValidateTasks(); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	accounts := make(map[string]config.Account, len(cfg.Accounts))
	for _, a := range cfg.Accounts {
		accounts[a.ID] = a
	}
	j, ctx, current, ok := s.jobs.StartRaw(JobKindTaskRun, "run "+taskID)
	if !ok {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "another job is active", "job_id": current})
		return
	}
	st := newTaskJobState(s, j, ctx, *task, accounts, 0, "")
	s.jobs.setTask(j.ID, st)
	go func() {
		defer s.jobs.release(j)
		s.runTaskFlow(ctx, j, st)
	}()
	writeJSON(w, http.StatusCreated, j.snapshot())
}

// handleTaskRetryCreate starts a new job running only the failed step
// onward: steps before the first failure are marked skipped-as-already-
// done, not re-executed. It answers 400 when the source is not a
// finished task job or has no failed step.
func (s *Server) handleTaskRetryCreate(w http.ResponseWriter, fromJob string) {
	if strings.TrimSpace(fromJob) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "from_job is required"})
		return
	}
	srcJob, srcSt, ok := s.taskStateOfQuiet(fromJob)
	if !ok {
		if _, found := s.jobs.Get(fromJob); !found {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "job not found"})
		} else {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "not a finished task-run"})
		}
		return
	}
	if !terminal(srcJob.snapshot().Status) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "source job is not finished"})
		return
	}
	srcSt.mu.Lock()
	task := srcSt.task
	accounts := make(map[string]config.Account, len(srcSt.accounts))
	for k, v := range srcSt.accounts {
		accounts[k] = v
	}
	creds := make(map[string]string, len(srcSt.creds))
	for k, v := range srcSt.creds {
		creds[k] = v
	}
	firstFail := -1
	for i := range srcSt.outcomes {
		if srcSt.outcomes[i].Error != "" && !srcSt.outcomes[i].Skipped {
			firstFail = i
			break
		}
	}
	srcSt.mu.Unlock()
	if firstFail < 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "nothing failed to retry"})
		return
	}
	j, ctx, current, ok := s.jobs.StartRaw(JobKindTaskRetry, "retry "+fromJob)
	if !ok {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "another job is active", "job_id": current})
		return
	}
	st := newTaskJobState(s, j, ctx, task, accounts, firstFail, fromJob)
	st.mu.Lock()
	for k, v := range creds {
		st.creds[k] = v
	}
	st.mu.Unlock()
	s.jobs.setTask(j.ID, st)
	go func() {
		defer s.jobs.release(j)
		s.runTaskFlow(ctx, j, st)
	}()
	writeJSON(w, http.StatusCreated, j.snapshot())
}

// handleTaskJobInput resumes a paused task job with a modal answer. It
// mirrors the sync input endpoint (same shapes and codes) so the SPA
// reuses one modal.
func (s *Server) handleTaskJobInput(w http.ResponseWriter, r *http.Request, id string, j *Job, st *taskJobState) {
	if terminal(j.snapshot().Status) {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "job already " + j.snapshot().Status})
		return
	}
	var body struct {
		InputID string `json:"input_id"`
		Value   string `json:"value"`
		Save    bool   `json:"save"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad json"})
		return
	}
	pending := st.pendingInput()
	if pending == nil {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "no input pending"})
		return
	}
	if strings.TrimSpace(body.InputID) == "" || body.InputID != pending.ID {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "unknown input id"})
		return
	}
	if pending.Kind == InputSecret && strings.TrimSpace(body.Value) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "value is required"})
		return
	}
	if pending.Kind == InputHostKey {
		if !validHostKeyDecision(body.Value) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "value must be once, persist, or reject"})
			return
		}
		if normalizeHostKeyDecision(body.Value) == "reject" {
			body.Value = "reject"
		}
	}
	if !st.submitInput(pending.ID, body.Value, body.Save) {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "input already answered"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "kind": pending.Kind})
}
