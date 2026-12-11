// Sync scan/execute jobs for the Phase 2 web tier.
//
// A sync-scan job mirrors cmd/preflight main: it resolves the project and
// account, builds the secret prompt with appservice.CachedPrompt wrapping
// PromptFor, opens one connection per compare worker through the same
// remote factory (plus the terminal host-key trust prompt, here served
// over SSE input round-trips), and runs Planner.Build with streaming
// progress. The resulting plan is held server-side keyed by
// syncer.EventKey(scope, path) with per-file action choices.
//
// Secrets never enter the event log, the plan DTOs, or job history: input
// round-trips carry only prompt metadata, values live in the job's memory
// (and, when save is checked, the secrets file via Save under lock).
package web

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"preflight/internal/appservice"
	"preflight/internal/config"
	diffengine "preflight/internal/diff"
	"preflight/internal/domain"
	ignoreengine "preflight/internal/ignore"
	"preflight/internal/localbrowser"
	"preflight/internal/remote"
	"preflight/internal/remote/sftpclient"
	"preflight/internal/remotebrowser"
	"preflight/internal/syncer"
)

// Sync job kinds served by POST /api/jobs.
const (
	JobKindSyncScan     = "sync-scan"
	JobKindSyncRetry    = "sync-retry"
	JobKindDownloadScan = "download-scan"
	JobKindUploadScan   = "upload-scan"
)

// JobNeedsInput is the non-terminal status of a sync job paused for a
// secret or host-key answer. The single-active-job lock stays held while
// a job waits, so a second job still answers 409.
const JobNeedsInput = "needs_input"

// Input round-trip kinds.
const (
	InputSecret  = "secret"
	InputHostKey = "hostkey"
)

// errInputRejected reports a host-key rejection (or a withdrawn prompt).
var errInputRejected = errors.New("input rejected")

// inputRequest is the SSE input-request payload (metadata only, never a
// secret value) and the shape answered by POST /api/jobs/:id/input.
type inputRequest struct {
	ID          string `json:"input_id"`
	Kind        string `json:"kind"`
	Account     string `json:"account"`
	Label       string `json:"label"`
	Fingerprint string `json:"fingerprint,omitempty"`
	Result      string `json:"result,omitempty"`
}

// inputAnswer carries one modal answer back to the paused runner.
type inputAnswer struct {
	Value string
	Save  bool
}

// fileSnap is the scan-time stat snapshot used for staleness checks.
type fileSnap struct {
	LocalExists  bool
	LocalSize    int64
	LocalMTime   time.Time
	RemoteExists bool
	RemoteSize   int64
	RemoteMTime  time.Time
}

// syncJobState is the server-held plan plus the machinery to pause for
// input and to run the transfer. It is never serialized.
type syncJobState struct {
	srv *Server
	job *Job
	ctx context.Context

	projectID string
	accountID string
	scopes    []string
	workers   int
	compare   int
	fromJob   string // retry source job id, "" for scans

	// Phase 3 transfer-scan selections. mode is "sync", "download" or
	// "upload"; the scan-kind runners share the plan store, execute,
	// and input round-trip machinery below.
	mode         string
	dlRoots      []remotebrowser.DownloadRoot
	destBase     string
	ulRoots      []localbrowser.UploadRoot
	remoteBase   string
	skipExcluded bool

	mu         sync.Mutex
	items      []*domain.SyncFileItem
	byKey      map[string]*domain.SyncFileItem
	snap       map[string]fileSnap
	clients    []domain.RemoteClient
	planner    *syncer.Planner
	fileErrors map[string]string
	pending    *inputRequest
	inputCh    chan inputAnswer
	inputSeq   int64
	creds      map[string]string // job-memory secret cache (label -> value)
	execBytes  int64
}

// syncDial opens one remote connection, wiring the host-key prompt into
// SFTP clients exactly like the terminal flow. Tests override it with a
// fake transport.
var syncDial = func(account config.Account, secret remote.SecretPrompt, hostKey sftpclient.HostKeyPrompt) (domain.RemoteClient, error) {
	c, err := remote.NewClient(account, secret)
	if err != nil {
		return nil, err
	}
	if sc, ok := c.(*sftpclient.Client); ok {
		sc.HostKeyPrompt = hostKey
	}
	return c, nil
}

func newSyncJobState(srv *Server, job *Job, ctx context.Context, projectID, accountID string, scopes []string, workers, compare int) *syncJobState {
	return &syncJobState{
		srv:        srv,
		job:        job,
		ctx:        ctx,
		projectID:  projectID,
		accountID:  accountID,
		scopes:     append([]string(nil), scopes...),
		workers:    workers,
		compare:    compare,
		byKey:      map[string]*domain.SyncFileItem{},
		snap:       map[string]fileSnap{},
		fileErrors: map[string]string{},
		inputCh:    make(chan inputAnswer, 1),
		creds:      map[string]string{},
	}
}

// nextInputID mints a per-job input id.
func (st *syncJobState) nextInputID() string {
	n := atomic.AddInt64(&st.inputSeq, 1)
	return fmt.Sprintf("%s-in-%d", st.job.ID, n)
}

// requestInput parks the runner in needs_input, emits the SSE
// input-request event (metadata only), and waits for the modal answer or
// ctx cancellation.
func (st *syncJobState) requestInput(req inputRequest) (string, bool, error) {
	st.mu.Lock()
	st.pending = &req
	st.mu.Unlock()
	st.job.setStatus(JobNeedsInput)
	payload, _ := json.Marshal(req)
	st.job.appendEvent("input-request", string(payload))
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
func (st *syncJobState) submitInput(id, value string, save bool) bool {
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
func (st *syncJobState) pendingInput() *inputRequest {
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.pending == nil {
		return nil
	}
	cp := *st.pending
	return &cp
}

// getCred returns a job-memory cached secret.
func (st *syncJobState) getCred(label string) (string, bool) {
	st.mu.Lock()
	defer st.mu.Unlock()
	v, ok := st.creds[label]
	return v, ok
}

// setCred remembers a secret for this job only.
func (st *syncJobState) setCred(label, value string) {
	if value == "" {
		return
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	st.creds[label] = value
}

// blockingSecret is the innermost secret prompt: it runs only when the
// secrets file and env missed (via PromptFor), pauses the job for the
// modal answer, remembers it for the job, and persists it when asked.
func (st *syncJobState) blockingSecret(account config.Account, label string) (string, error) {
	value, save, err := st.requestInput(inputRequest{
		ID: st.nextInputID(), Kind: InputSecret,
		Account: st.accountID, Label: label,
	})
	if err != nil {
		return "", err
	}
	if value == "" {
		return "", errors.New("empty secret for " + label)
	}
	st.setCred(label, value)
	if save {
		st.srv.saveSecretCredential(st.accountID, label, value, st.job)
	}
	return value, nil
}

// promptHostKey serves the terminal trust prompt over SSE: trust-once
// proceeds without a write, persist appends known_hosts (the sftpclient
// callback performs the append when we return persist=true), and reject
// fails the connection.
func (st *syncJobState) promptHostKey(keyErr sftpclient.UnknownOrChangedKeyError) (bool, bool) {
	value, _, err := st.requestInput(inputRequest{
		ID: st.nextInputID(), Kind: InputHostKey,
		Account: st.accountID, Label: keyErr.Host,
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

// normalizeHostKeyDecision maps the modal values ("once", "persist",
// "reject") plus the terminal answer aliases onto a decision.
// Unknown values map to "reject": the prompt never proceeds on input it
// does not understand.
func normalizeHostKeyDecision(value string) string {
	switch v := strings.ToLower(strings.TrimSpace(value)); v {
	case "persist", "trust-persist", "p", "persist-always", "always":
		return "persist"
	case "once", "trust-once", "trust", "t", "yes", "y":
		return "once"
	default:
		return "reject"
	}
}

// validHostKeyDecision reports whether value names a known decision.
// The input endpoint rejects anything else so typos cannot fail a job.
func validHostKeyDecision(value string) bool {
	switch v := strings.ToLower(strings.TrimSpace(value)); v {
	case "persist", "trust-persist", "p", "persist-always", "always",
		"once", "trust-once", "trust", "t", "yes", "y",
		"reject", "deny", "r", "no", "n":
		return true
	default:
		return false
	}
}

// secretPromptFor builds the scan secret prompt: secrets file, then env,
// then the modal (cached per label so parallel connections ask once).
func (st *syncJobState) secretPromptFor(account config.Account) remote.SecretPrompt {
	inner := func(label string) (string, error) {
		if v, ok := st.getCred(label); ok {
			return v, nil
		}
		return appservice.PromptFor(account, st.srv.currentSecrets(), func(label string) (string, error) {
			return st.blockingSecret(account, label)
		})(label)
	}
	return appservice.CachedPrompt(inner)
}

// resolveScanConfig loads the fresh config plus the job's project and
// account. It is shared by the sync, download, and upload scan runners.
func (s *Server) resolveScanConfig(st *syncJobState) (*config.Project, *config.Account, error) {
	cfg := s.freshConfig()
	if cfg == nil {
		return nil, nil, errors.New("cannot read " + s.ConfigPath)
	}
	project, err := cfg.Project(st.projectID)
	if err != nil {
		return nil, nil, err
	}
	account, err := cfg.Account(project.AccountID)
	if err != nil {
		return nil, nil, err
	}
	return project, account, nil
}

// openScanConns dials the compare pool with the job's prompt wiring
// (secrets via CachedPrompt, host keys over the SSE round-trip).
// Cancellation closes the transports so a blocked compare cannot hang
// the cancel; the caller defers stop. On failure every opened client is
// closed and the job is finished terminal.
func (s *Server) openScanConns(ctx context.Context, j *Job, st *syncJobState, account config.Account, prompt remote.SecretPrompt) (clients []domain.RemoteClient, stop func() bool, ok bool) {
	conns := st.compare
	if conns < 1 {
		conns = 1
	}
	clients = make([]domain.RemoteClient, 0, conns)
	for i := 0; i < conns; i++ {
		c, err := syncDial(account, prompt, st.promptHostKey)
		if err != nil {
			for _, open := range clients {
				_ = open.Close()
			}
			j.appendEvent("error", err.Error())
			j.finish(JobError)
			return nil, nil, false
		}
		if err := c.Connect(); err != nil {
			for _, open := range clients {
				_ = open.Close()
			}
			_ = c.Close()
			if ctx.Err() != nil {
				j.appendEvent("cancel", "canceled")
				j.finish(JobCanceled)
			} else {
				j.appendEvent("error", err.Error())
				j.finish(JobError)
			}
			return nil, nil, false
		}
		clients = append(clients, c)
	}
	stop = context.AfterFunc(ctx, func() {
		for _, c := range clients {
			if c != nil {
				_ = c.Close()
			}
		}
	})
	return clients, stop, true
}

// finishScanError ends a scan runner terminal after a walk or ignore
// failure, honoring cancellation. Opened clients are closed.
func finishScanError(ctx context.Context, j *Job, clients []domain.RemoteClient, err error) {
	for _, c := range clients {
		_ = c.Close()
	}
	if ctx.Err() != nil {
		j.appendEvent("cancel", "canceled")
		j.finish(JobCanceled)
		return
	}
	j.appendEvent("error", err.Error())
	j.finish(JobError)
}

// storeScanPlan records a finished scan's items server-side keyed by
// syncer.EventKey with per-file actions, snapshots the scan-time stats
// for staleness checks, and emits plan-ready. It is shared by the sync,
// download, and upload scan runners, so review, execute, stale-check,
// cancel, and retry all behave identically afterwards.
func (st *syncJobState) storeScanPlan(j *Job, items []*domain.SyncFileItem, clients []domain.RemoteClient, planner *syncer.Planner) {
	st.mu.Lock()
	st.items = items
	st.byKey = make(map[string]*domain.SyncFileItem, len(items))
	st.snap = make(map[string]fileSnap, len(items))
	st.clients = clients
	st.planner = planner
	for _, item := range items {
		key := syncer.EventKey(item.Scope, item.RelativePath)
		st.byKey[key] = item
		st.snap[key] = snapOf(item)
	}
	st.mu.Unlock()
	counts := map[string]int{}
	for _, item := range items {
		counts[actionSlug(item.Action)]++
	}
	payload, _ := json.Marshal(map[string]any{"items": len(items), "counts": counts})
	j.appendEvent("plan-ready", string(payload))
	j.finish(JobDone)
}

// scanProgress returns the walk-stage progress callback shared by every
// scan runner.
func scanProgress(j *Job) func(stage string, done, total int) {
	return func(stage string, done, total int) {
		payload, _ := json.Marshal(map[string]any{"stage": stage, "done": done, "total": total})
		j.appendEvent("scan-progress", string(payload))
	}
}

// runScan executes the sync-scan job: resolve config, open the compare
// pool, build the plan, and hold it server-side. Cancellation closes the
// transports so a blocked compare cannot hang the cancel.
func (s *Server) runScan(ctx context.Context, j *Job, st *syncJobState) {
	project, account, err := s.resolveScanConfig(st)
	if err != nil {
		j.appendEvent("error", err.Error())
		j.finish(JobError)
		return
	}
	st.accountID = account.ID
	prompt := st.secretPromptFor(*account)

	clients, stop, ok := s.openScanConns(ctx, j, st, *account, prompt)
	if !ok {
		return
	}
	defer stop()

	ignores, err := ignoreengine.New(project.LocalRoot, project.Exclusions)
	if err != nil {
		for _, c := range clients {
			_ = c.Close()
		}
		j.appendEvent("error", err.Error())
		j.finish(JobError)
		return
	}
	planner := &syncer.Planner{
		Project:        *project,
		Client:         clients[0],
		Diff:           diffengine.NewEngine(),
		Ignore:         ignores,
		Scopes:         append([]string(nil), st.scopes...),
		CompareClients: clients,
		OnProgress: func(stage string, done, total int) {
			payload, _ := json.Marshal(map[string]any{"stage": stage, "done": done, "total": total})
			j.appendEvent("scan-progress", string(payload))
		},
	}
	j.appendEvent("start", "scanning "+project.Name)
	items, err := planner.Build(ctx)
	if err != nil {
		finishScanError(ctx, j, clients, err)
		return
	}
	st.storeScanPlan(j, items, clients, planner)
}

// snapOf captures the scan-time stat baseline for staleness checks.
func snapOf(item *domain.SyncFileItem) fileSnap {
	var s fileSnap
	if item.LocalStat != nil {
		s.LocalExists = item.LocalStat.Exists
		s.LocalSize = item.LocalStat.Size
		s.LocalMTime = item.LocalStat.ModTime
	}
	if item.RemoteStat != nil {
		s.RemoteExists = item.RemoteStat.Exists
		s.RemoteSize = item.RemoteStat.Size
		s.RemoteMTime = item.RemoteStat.ModTime
	}
	return s
}

// staleItem names one plan row whose file changed since the scan.
type staleItem struct {
	Key    string `json:"key"`
	Reason string `json:"reason"`
}

// staleCheck re-stats every non-skip plan item and reports files whose
// size or mtime drifted from the scan snapshot.
func (s *Server) staleCheck(st *syncJobState) []staleItem {
	st.mu.Lock()
	items := append([]*domain.SyncFileItem(nil), st.items...)
	snap := make(map[string]fileSnap, len(st.snap))
	for k, v := range st.snap {
		snap[k] = v
	}
	var client domain.RemoteClient
	if len(st.clients) > 0 {
		client = st.clients[0]
	} else if st.planner != nil {
		client = st.planner.Client
	}
	st.mu.Unlock()
	if client == nil {
		return nil
	}
	var stale []staleItem
	for _, item := range items {
		if item.Action == domain.ActionSkip {
			continue
		}
		key := syncer.EventKey(item.Scope, item.RelativePath)
		base, ok := snap[key]
		if !ok {
			continue
		}
		if reason := staleReasonLocal(item, base); reason != "" {
			stale = append(stale, staleItem{Key: key, Reason: reason})
			continue
		}
		if reason := staleReasonRemote(client, item, base); reason != "" {
			stale = append(stale, staleItem{Key: key, Reason: reason})
		}
	}
	return stale
}

func staleReasonLocal(item *domain.SyncFileItem, base fileSnap) string {
	fi, err := os.Stat(item.LocalPath)
	if err != nil {
		if base.LocalExists {
			return "local missing or unreadable since scan"
		}
		return ""
	}
	if !base.LocalExists {
		return "local file appeared since scan"
	}
	if fi.Size() != base.LocalSize || !fi.ModTime().Equal(base.LocalMTime) {
		return "local file changed since scan"
	}
	return ""
}

func staleReasonRemote(client domain.RemoteClient, item *domain.SyncFileItem, base fileSnap) string {
	meta, err := client.Stat(item.RemotePath)
	if err != nil || meta == nil {
		if base.RemoteExists {
			return "remote file missing since scan"
		}
		return ""
	}
	if !base.RemoteExists {
		return "remote file appeared since scan"
	}
	if meta.Size != base.RemoteSize || !meta.ModTime.Equal(base.RemoteMTime) {
		return "remote file changed since scan"
	}
	return ""
}

// runExecute transfers the non-skip plan items, streaming snapshot/state
// SSE events. Failed items stay listed with errors for sync-retry.
func (s *Server) runExecute(ctx context.Context, j *Job, st *syncJobState) {
	st.mu.Lock()
	var items []*domain.SyncFileItem
	for _, item := range st.items {
		if item.Action != domain.ActionSkip {
			items = append(items, item)
		}
	}
	clients := append([]domain.RemoteClient(nil), st.clients...)
	var planner *syncer.Planner = st.planner
	st.fileErrors = map[string]string{}
	st.mu.Unlock()
	if len(clients) == 0 {
		j.appendEvent("error", "no remote connections for execute")
		j.finish(JobError)
		return
	}
	stop := context.AfterFunc(ctx, func() {
		for _, c := range clients {
			if c != nil {
				_ = c.Close()
			}
		}
	})
	defer stop()

	sink := syncer.NewTransferSink()
	sink.Start(items)
	var projectRoot, remoteRoot string
	if planner != nil {
		projectRoot = planner.Project.LocalRoot
		remoteRoot = planner.Project.RemoteRoot
	}
	const progressStride = 64 * 1024
	lastBytes := map[string]int64{}
	var evMu sync.Mutex
	executor := &syncer.Executor{
		LocalRoot:  projectRoot,
		RemoteRoot: remoteRoot,
		Client:     clients[0],
		Clients:    clients,
		Workers:    st.workers,
		OnEvent: func(ev syncer.Event) {
			sink.Record(ev)
			key := syncer.EventKey(ev.Scope, ev.Path)
			msg := ""
			if ev.Err != nil {
				msg = ev.Err.Error()
				st.mu.Lock()
				st.fileErrors[key] = msg
				st.mu.Unlock()
			}
			payload, _ := json.Marshal(map[string]any{
				"key": key, "path": ev.Path, "scope": ev.Scope,
				"action": actionSlug(ev.Action), "error": msg,
			})
			j.appendEvent("file-done", string(payload))
		},
		OnProgress: func(p syncer.Progress) {
			sink.RecordProgress(p)
			snap := sink.Snapshot()
			key := syncer.EventKey(p.Scope, p.Path)
			evMu.Lock()
			emit := p.Bytes-lastBytes[key] >= progressStride || p.Bytes <= 0
			if emit {
				lastBytes[key] = p.Bytes
			}
			evMu.Unlock()
			if !emit {
				return
			}
			payload, _ := json.Marshal(map[string]any{
				"key": key, "path": p.Path, "scope": p.Scope,
				"action": actionSlug(p.Action), "bytes": p.Bytes,
				"done": snap.Done, "total": snap.Total,
				"bytes_done": snap.BytesDone, "bytes_total": snap.BytesTotal,
			})
			j.appendEvent("transfer-progress", string(payload))
		},
	}
	j.appendEvent("start", fmt.Sprintf("executing %d files", len(items)))
	if err := executor.Execute(ctx, items); err != nil {
		if ctx.Err() != nil {
			j.appendEvent("cancel", "canceled")
			j.finish(JobCanceled)
		} else {
			j.appendEvent("error", err.Error())
			j.finish(JobError)
		}
		return
	}
	snap := sink.Snapshot()
	st.mu.Lock()
	failed := len(st.fileErrors)
	st.mu.Unlock()
	payload, _ := json.Marshal(map[string]any{
		"done": snap.Done, "total": snap.Total,
		"bytes_done": snap.BytesDone, "bytes_total": snap.BytesTotal,
		"failed": failed,
	})
	j.appendEvent("deploy-done", string(payload))
	if failed > 0 {
		j.finish(JobError)
		return
	}
	j.finish(JobDone)
}

// runRetry dials a fresh pool for the failed subset (reusing the source
// job's remembered credentials) and executes it. The modal prompts stay
// available: a retry that still needs a secret or host-key decision pauses
// into needs_input exactly like a scan.
func (s *Server) runRetry(ctx context.Context, j *Job, st *syncJobState) {
	cfg := s.freshConfig()
	if cfg == nil {
		j.appendEvent("error", "cannot read "+s.ConfigPath)
		j.finish(JobError)
		return
	}
	project, err := cfg.Project(st.projectID)
	if err != nil {
		j.appendEvent("error", err.Error())
		j.finish(JobError)
		return
	}
	account, err := cfg.Account(project.AccountID)
	if err != nil {
		j.appendEvent("error", err.Error())
		j.finish(JobError)
		return
	}
	st.accountID = account.ID
	prompt := st.secretPromptFor(*account)

	conns := st.compare
	if conns < 1 {
		conns = 1
	}
	clients := make([]domain.RemoteClient, 0, conns)
	for i := 0; i < conns; i++ {
		c, err := syncDial(*account, prompt, st.promptHostKey)
		if err != nil {
			for _, open := range clients {
				_ = open.Close()
			}
			j.appendEvent("error", err.Error())
			j.finish(JobError)
			return
		}
		if err := c.Connect(); err != nil {
			for _, open := range clients {
				_ = open.Close()
			}
			_ = c.Close()
			if ctx.Err() != nil {
				j.appendEvent("cancel", "canceled")
				j.finish(JobCanceled)
			} else {
				j.appendEvent("error", err.Error())
				j.finish(JobError)
			}
			return
		}
		clients = append(clients, c)
	}
	ignores, err := ignoreengine.New(project.LocalRoot, project.Exclusions)
	if err != nil {
		for _, c := range clients {
			_ = c.Close()
		}
		j.appendEvent("error", err.Error())
		j.finish(JobError)
		return
	}
	st.mu.Lock()
	st.clients = clients
	st.planner = &syncer.Planner{
		Project:        *project,
		Client:         clients[0],
		Diff:           diffengine.NewEngine(),
		Ignore:         ignores,
		Scopes:         append([]string(nil), st.scopes...),
		CompareClients: clients,
	}
	st.mu.Unlock()
	s.runExecute(ctx, j, st)
}

// currentSecrets returns the server's loaded secrets snapshot.
func (s *Server) currentSecrets() *config.Secrets {
	s.secretsMu.Lock()
	defer s.secretsMu.Unlock()
	if s.Secrets == nil {
		return &config.Secrets{Accounts: map[string]config.AccountSecret{}}
	}
	return s.Secrets
}

// saveSecretCredential persists one modal answer to secrets.yaml under
// lock (matching Manage semantics) and updates the in-memory snapshot so
// later prompts in this session hit it. A save failure is reported on
// the job log but never fails the scan: the job-memory copy still works.
func (s *Server) saveSecretCredential(accountID, label, value string, j *Job) {
	s.secretsMu.Lock()
	defer s.secretsMu.Unlock()
	if s.Secrets == nil {
		s.Secrets = &config.Secrets{Accounts: map[string]config.AccountSecret{}}
	}
	if s.Secrets.Accounts == nil {
		s.Secrets.Accounts = map[string]config.AccountSecret{}
	}
	cred := s.Secrets.Accounts[accountID]
	s.Secrets.Accounts[accountID] = cred.Set(label, value)
	if err := s.Secrets.Save(config.SecretsPath(s.ConfigPath)); err != nil && j != nil {
		j.appendEvent("secret-save-failed", err.Error())
	}
}
