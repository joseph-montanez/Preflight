package web

import (
	"context"
	"fmt"
	"sync"
	"time"
)

// Job statuses. Only one job may be queued/running server-wide.
const (
	JobQueued   = "queued"
	JobRunning  = "running"
	JobDone     = "done"
	JobError    = "error"
	JobCanceled = "canceled"
)

// terminal reports whether no further transitions are possible.
func terminal(status string) bool {
	return status == JobDone || status == JobError || status == JobCanceled
}

// JobEvent is one staged log line with a monotonic sequence number for
// SSE resume (Last-Event-ID / ?since=).
type JobEvent struct {
	Seq     int64  `json:"seq"`
	Time    string `json:"ts"`
	Stage   string `json:"stage"`
	Message string `json:"message"`
}

// Job is one unit of web-tier work.
type Job struct {
	ID       string     `json:"id"`
	Kind     string     `json:"kind"`
	Label    string     `json:"label"`
	Status   string     `json:"status"`
	Created  string     `json:"created"`
	Finished *string    `json:"finished,omitempty"`
	Events   []JobEvent `json:"events"`

	mu     sync.Mutex
	cancel context.CancelFunc
	done   chan struct{}
	next   int64 // next event seq
}

// appendEvent records an event; caller holds no lock (method locks).
func (j *Job) appendEvent(stage, message string) JobEvent {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.next++
	ev := JobEvent{Seq: j.next, Time: time.Now().UTC().Format(time.RFC3339Nano), Stage: stage, Message: message}
	j.Events = append(j.Events, ev)
	return ev
}

// eventsSince returns a copy of events with seq > since.
func (j *Job) eventsSince(since int64) []JobEvent {
	j.mu.Lock()
	defer j.mu.Unlock()
	out := make([]JobEvent, 0, len(j.Events))
	for _, ev := range j.Events {
		if ev.Seq > since {
			out = append(out, ev)
		}
	}
	return out
}

// snapshot builds the JSON view under lock without copying the mutex.
func (j *Job) snapshot() jobView {
	j.mu.Lock()
	defer j.mu.Unlock()
	events := append([]JobEvent(nil), j.Events...)
	if events == nil {
		events = []JobEvent{}
	}
	return jobView{
		ID: j.ID, Kind: j.Kind, Label: j.Label, Status: j.Status,
		Created: j.Created, Finished: j.Finished,
		Events: events,
	}
}

// finish marks the job terminal.
func (j *Job) finish(status string) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if terminal(j.Status) {
		return
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	j.Status = status
	j.Finished = &now
}

// setStatus moves a non-terminal job to another non-terminal status
// (running/needs_input progress during sync scan input round-trips).
func (j *Job) setStatus(status string) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if terminal(j.Status) {
		return
	}
	j.Status = status
}

// reopen returns a terminal job to running so the same plan can be
// executed in place; the finished stamp is cleared.
func (j *Job) reopen() {
	j.mu.Lock()
	defer j.mu.Unlock()
	if !terminal(j.Status) || j.Status == JobNeedsInput {
		return
	}
	j.Status = JobRunning
	j.Finished = nil
}

// Manager owns jobs and the single-active-job lock. History is
// in-memory only (this session); List returns newest first.
type Manager struct {
	mu     sync.Mutex
	jobs   map[string]*Job
	order  []string // creation order (oldest first)
	active string   // id of the queued/running job, "" when none
	seq    int64

	syncMu   sync.Mutex
	syncJobs map[string]*syncJobState // sidecars for sync-scan/sync-retry jobs

	taskMu   sync.Mutex
	taskJobs map[string]*taskJobState // sidecars for task-run/task-retry jobs
}

func newManager() *Manager {
	return &Manager{jobs: map[string]*Job{}, syncJobs: map[string]*syncJobState{}, taskJobs: map[string]*taskJobState{}}
}

// setTask attaches a task sidecar to a job.
func (m *Manager) setTask(id string, st *taskJobState) {
	m.taskMu.Lock()
	defer m.taskMu.Unlock()
	m.taskJobs[id] = st
}

// getTask returns the task sidecar for a job, if it is a task job.
func (m *Manager) getTask(id string) (*taskJobState, bool) {
	m.taskMu.Lock()
	defer m.taskMu.Unlock()
	st, ok := m.taskJobs[id]
	return st, ok
}

// setSync attaches a sync sidecar to a job.
func (m *Manager) setSync(id string, st *syncJobState) {
	m.syncMu.Lock()
	defer m.syncMu.Unlock()
	m.syncJobs[id] = st
}

// getSync returns the sync sidecar for a job, if it is a sync job.
func (m *Manager) getSync(id string) (*syncJobState, bool) {
	m.syncMu.Lock()
	defer m.syncMu.Unlock()
	st, ok := m.syncJobs[id]
	return st, ok
}

// activeLocked reports the active job id, clearing it when terminal.
func (m *Manager) activeLocked() string {
	if m.active == "" {
		return ""
	}
	if j, ok := m.jobs[m.active]; ok && !terminal(j.snapshot().Status) {
		return m.active
	}
	m.active = ""
	return ""
}

// Start creates a job of the given kind. When another job is active it
// returns currentID != "" and ok == false (caller answers 409).
func (m *Manager) Start(kind, label string, run func(ctx context.Context, j *Job)) (*Job, string, bool) {
	j, ctx, current, ok := m.StartRaw(kind, label)
	if !ok {
		return nil, current, false
	}
	go func() {
		defer m.release(j)
		run(ctx, j)
	}()
	return j, "", true
}

// StartRaw reserves the single-active slot and returns the job with its
// cancelable context without launching a runner. The caller must launch
// exactly one goroutine that calls release when finished; when another
// job is active it returns currentID != "" and ok == false.
func (m *Manager) StartRaw(kind, label string) (*Job, context.Context, string, bool) {
	m.mu.Lock()
	if cur := m.activeLocked(); cur != "" {
		m.mu.Unlock()
		return nil, nil, cur, false
	}
	m.seq++
	id := fmt.Sprintf("job-%d", m.seq)
	ctx, cancel := context.WithCancel(context.Background())
	j := &Job{
		ID:      id,
		Kind:    kind,
		Label:   label,
		Status:  JobRunning,
		Created: time.Now().UTC().Format(time.RFC3339Nano),
		Events:  []JobEvent{},
		cancel:  cancel,
		done:    make(chan struct{}),
	}
	m.jobs[id] = j
	m.order = append(m.order, id)
	m.active = id
	m.mu.Unlock()
	return j, ctx, "", true
}

// release closes the job's done channel and clears the active slot when
// the job went terminal (mirrors the Start wrapper's accounting).
func (m *Manager) release(j *Job) {
	defer close(j.done)
	m.mu.Lock()
	m.activeLocked()
	m.mu.Unlock()
}

// reacquire takes the single-active lock for an existing job (execute
// reuses the finished scan's slot). It reports false when another job is
// active; holding the caller's own id is success.
func (m *Manager) reacquire(id string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if cur := m.activeLocked(); cur != "" && cur != id {
		return false
	}
	if _, ok := m.jobs[id]; !ok {
		return false
	}
	m.active = id
	return true
}

// Get returns the job by id.
func (m *Manager) Get(id string) (*Job, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	j, ok := m.jobs[id]
	return j, ok
}

// List returns snapshots newest first.
func (m *Manager) List() []jobView {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]jobView, 0, len(m.order))
	for i := len(m.order) - 1; i >= 0; i-- {
		out = append(out, m.jobs[m.order[i]].snapshot())
	}
	return out
}

// Cancel requests cancellation. It returns false when the job does not
// exist; cancelling a terminal job is a no-op reported as done=false.
func (m *Manager) Cancel(id string) (done bool, status string, found bool) {
	m.mu.Lock()
	j, ok := m.jobs[id]
	m.mu.Unlock()
	if !ok {
		return false, "", false
	}
	snap := j.snapshot()
	if terminal(snap.Status) {
		return false, snap.Status, true
	}
	j.cancel()
	return true, snap.Status, true
}

// runEcho implements the trivial echo job kind: a few staged events
// with progress, then done. It honors ctx cancellation mid-stream.
func runEcho(message string, stages int, step time.Duration) func(ctx context.Context, j *Job) {
	if stages < 1 {
		stages = 1
	}
	if message == "" {
		message = "hello"
	}
	return func(ctx context.Context, j *Job) {
		j.appendEvent("start", "echo "+message)
		for i := 1; i <= stages; i++ {
			select {
			case <-ctx.Done():
				j.appendEvent("cancel", fmt.Sprintf("canceled at stage %d/%d", i, stages))
				j.finish(JobCanceled)
				return
			case <-time.After(step):
			}
			j.appendEvent("echo", fmt.Sprintf("stage %d/%d: %s", i, stages, message))
		}
		j.appendEvent("done", "completed")
		j.finish(JobDone)
	}
}

// runFailing is a test-only kind that ends in error.
func runFailing(reason string) func(ctx context.Context, j *Job) {
	return func(ctx context.Context, j *Job) {
		j.appendEvent("run", "starting")
		select {
		case <-ctx.Done():
			j.appendEvent("cancel", "canceled")
			j.finish(JobCanceled)
		default:
			j.appendEvent("error", reason)
			j.finish(JobError)
		}
	}
}
