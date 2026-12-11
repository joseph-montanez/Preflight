package web

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"preflight/internal/config"
	"preflight/internal/domain"
	"preflight/internal/syncer"
)

// writeJSON renders a JSON response with the security headers.
func writeJSON(w http.ResponseWriter, status int, v any) {
	securityHeaders(w)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// decodeJSON caps request bodies at 1 MiB.
func decodeJSON(r *http.Request, v any) error {
	defer func() { _, _ = io.Copy(io.Discard, r.Body) }()
	return json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(v)
}

// handleShell serves the SPA shell. Requires a valid session.
func (s *Server) handleShell(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		securityHeaders(w)
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
		return
	}
	s.withAuth(func(w http.ResponseWriter, r *http.Request) {
		data, err := staticFiles.ReadFile("static/index.html")
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "shell unavailable"})
			return
		}
		securityHeaders(w)
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write(data)
	}, false)(w, r)
}

// handleLoginPage serves the login page (no session required) and the
// token URL form: GET /login?token=<startup-token> exchanges the token
// for a session cookie and redirects to /.
func (s *Server) handleLoginPage(w http.ResponseWriter, r *http.Request) {
	securityHeaders(w)
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	if tok := r.URL.Query().Get("token"); tok != "" {
		if !verifyToken(tok, s.token) {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "bad token"})
			return
		}
		sess := s.sessions.create()
		setSessionCookie(w, sess.id, s.useTLS)
		http.Redirect(w, r, "/", http.StatusFound)
		return
	}
	data, err := staticFiles.ReadFile("static/login.html")
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "login unavailable"})
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write(data)
}

// handleAPILogin exchanges the startup token for a session cookie once:
// POST /api/login {"token": "..."} -> {"csrf_token": "..."}.
func (s *Server) handleAPILogin(w http.ResponseWriter, r *http.Request) {
	securityHeaders(w)
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	var body struct {
		Token string `json:"token"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad json"})
		return
	}
	if !verifyToken(body.Token, s.token) {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "bad token"})
		return
	}
	sess := s.sessions.create()
	setSessionCookie(w, sess.id, s.useTLS)
	writeJSON(w, http.StatusOK, map[string]string{"csrf_token": sess.csrf})
}

// handleAPILogout drops the session (CSRF enforced by routing).
func (s *Server) handleAPILogout(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	if c, err := r.Cookie(sessionCookieName); err == nil {
		s.sessions.drop(c.Value)
	}
	clearSessionCookie(w, s.useTLS)
	writeJSON(w, http.StatusOK, map[string]string{"ok": "true"})
}

// configOr500 loads the config fresh, answering 500 when unreadable.
func (s *Server) configOr500(w http.ResponseWriter) *config.Config {
	cfg := s.freshConfig()
	if cfg == nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "cannot read " + s.ConfigPath})
		return nil
	}
	return cfg
}

func (s *Server) handleProjects(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	cfg := s.configOr500(w)
	if cfg == nil {
		return
	}
	items := ProjectsDTOs(cfg)
	if items == nil {
		items = []ProjectDTO{}
	}
	writeJSON(w, http.StatusOK, ConfigEnvelope[ProjectDTO]{MTime: mtimeOf(s.ConfigPath), Items: items})
}

func (s *Server) handleAccounts(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	cfg := s.configOr500(w)
	if cfg == nil {
		return
	}
	items := AccountsDTOs(cfg)
	if items == nil {
		items = []AccountDTO{}
	}
	writeJSON(w, http.StatusOK, ConfigEnvelope[AccountDTO]{MTime: mtimeOf(s.ConfigPath), Items: items})
}

func (s *Server) handleTasks(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	cfg := s.configOr500(w)
	if cfg == nil {
		return
	}
	items := TasksDTOs(cfg)
	if items == nil {
		items = []TaskDTO{}
	}
	writeJSON(w, http.StatusOK, ConfigEnvelope[TaskDTO]{MTime: mtimeOf(s.ConfigPath), Items: items})
}

// jobView is the JSON shape for a job (full event log for reattach).
type jobView struct {
	ID       string     `json:"id"`
	Kind     string     `json:"kind"`
	Label    string     `json:"label"`
	Status   string     `json:"status"`
	Created  string     `json:"created"`
	Finished *string    `json:"finished,omitempty"`
	Events   []JobEvent `json:"events"`
}

func (s *Server) handleJobList(w http.ResponseWriter, r *http.Request) {
	views := s.jobs.List()
	if views == nil {
		views = []jobView{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"jobs": views})
}

// echoStages balances a visible multi-stage stream against test speed.
const (
	echoStages = 5
	echoStep   = 100 * time.Millisecond
)

func (s *Server) handleJobCreate(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Kind         string   `json:"kind"`
		Message      string   `json:"message"`
		Label        string   `json:"label"`
		ProjectID    string   `json:"project_id"`
		TaskID       string   `json:"task_id"`
		Scopes       []string `json:"scopes"`
		Workers      int      `json:"workers"`
		Compare      int      `json:"compare"`
		FromJob      string   `json:"from_job"`
		RemotePaths  []string `json:"remote_paths"`
		DestBase     string   `json:"dest_base"`
		LocalPaths   []string `json:"local_paths"`
		RemoteBase   string   `json:"remote_base"`
		SkipExcluded bool     `json:"skip_excluded"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad json"})
		return
	}
	switch strings.TrimSpace(body.Kind) {
	case "echo":
		label := body.Label
		if label == "" {
			label = "echo"
		}
		j, current, ok := s.jobs.Start("echo", label, runEcho(body.Message, echoStages, echoStep))
		if !ok {
			writeJSON(w, http.StatusConflict, map[string]string{"error": "another job is active", "job_id": current})
			return
		}
		writeJSON(w, http.StatusCreated, j.snapshot())
	case JobKindSyncScan:
		s.handleSyncScanCreate(w, body.ProjectID, body.Scopes, body.Workers, body.Compare)
	case JobKindSyncRetry:
		s.handleSyncRetryCreate(w, body.FromJob)
	case JobKindDownloadScan:
		s.handleDownloadScanCreate(w, body.ProjectID, body.RemotePaths, body.DestBase, body.Workers, body.Compare)
	case JobKindUploadScan:
		s.handleUploadScanCreate(w, body.ProjectID, body.LocalPaths, body.RemoteBase, body.SkipExcluded, body.Workers, body.Compare)
	case JobKindTaskRun:
		s.handleTaskRunCreate(w, body.TaskID)
	case JobKindTaskRetry:
		s.handleTaskRetryCreate(w, body.FromJob)
	default:
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": fmt.Sprintf("unknown job kind %q", body.Kind)})
	}
}

// syncPoolDefaults resolves workers/compare: explicit 1-64 wins, otherwise
// the WebConfig defaults (flags seed them in memory at startup).
func (s *Server) syncPoolDefaults(workers, compare int) (int, int, error) {
	w := s.Config.Web.WithDefaults()
	if workers == 0 {
		workers = w.Workers
	}
	if compare == 0 {
		compare = w.Compare
	}
	if workers < 1 || workers > 64 {
		return 0, 0, fmt.Errorf("workers must be 1-64, got %d", workers)
	}
	if compare < 1 || compare > 64 {
		return 0, 0, fmt.Errorf("compare must be 1-64, got %d", compare)
	}
	return workers, compare, nil
}

// handleSyncScanCreate validates a sync-scan launch and starts the runner.
func (s *Server) handleSyncScanCreate(w http.ResponseWriter, projectID string, scopes []string, workers, compare int) {
	if strings.TrimSpace(projectID) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "project_id is required"})
		return
	}
	cfg := s.configOr500(w)
	if cfg == nil {
		return
	}
	if _, err := cfg.Project(projectID); err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "project not found"})
		return
	}
	for _, scope := range scopes {
		if _, ok := cleanScopeRel(scope); !ok {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": fmt.Sprintf("scope %q must be relative to the project", scope)})
			return
		}
	}
	workers, compare, err := s.syncPoolDefaults(workers, compare)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	j, ctx, current, ok := s.jobs.StartRaw(JobKindSyncScan, "sync "+projectID)
	if !ok {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "another job is active", "job_id": current})
		return
	}
	st := newSyncJobState(s, j, ctx, projectID, "", scopes, workers, compare)
	s.jobs.setSync(j.ID, st)
	go func() {
		defer s.jobs.release(j)
		s.runScan(ctx, j, st)
	}()
	writeJSON(w, http.StatusCreated, j.snapshot())
}

// handleSyncRetryCreate retries just the failed subset of a finished sync
// job as a new job.
func (s *Server) handleSyncRetryCreate(w http.ResponseWriter, fromJob string) {
	if strings.TrimSpace(fromJob) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "from_job is required"})
		return
	}
	_, src, ok := s.syncStateOf(w, fromJob)
	if !ok {
		return
	}
	src.mu.Lock()
	failed := make([]*domain.SyncFileItem, 0, len(src.fileErrors))
	for key := range src.fileErrors {
		if item, ok := src.byKey[key]; ok {
			cp := *item
			if item.LocalStat != nil {
				ls := *item.LocalStat
				cp.LocalStat = &ls
			}
			if item.RemoteStat != nil {
				rs := *item.RemoteStat
				cp.RemoteStat = &rs
			}
			failed = append(failed, &cp)
		}
	}
	scopes := append([]string(nil), src.scopes...)
	workers, compare := src.workers, src.compare
	projectID, accountID := src.projectID, src.accountID
	creds := make(map[string]string, len(src.creds))
	for k, v := range src.creds {
		creds[k] = v
	}
	src.mu.Unlock()
	if len(failed) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "nothing failed to retry"})
		return
	}
	j, ctx, current, ok := s.jobs.StartRaw(JobKindSyncRetry, "retry "+fromJob)
	if !ok {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "another job is active", "job_id": current})
		return
	}
	st := newSyncJobState(s, j, ctx, projectID, accountID, scopes, workers, compare)
	st.fromJob = fromJob
	st.items = failed
	st.byKey = make(map[string]*domain.SyncFileItem, len(failed))
	st.snap = make(map[string]fileSnap, len(failed))
	for _, item := range failed {
		key := syncer.EventKey(item.Scope, item.RelativePath)
		st.byKey[key] = item
		st.snap[key] = snapOf(item)
	}
	st.creds = creds
	s.jobs.setSync(j.ID, st)
	go func() {
		defer s.jobs.release(j)
		s.runRetry(ctx, j, st)
	}()
	writeJSON(w, http.StatusCreated, j.snapshot())
}

func (s *Server) handleJobGet(w http.ResponseWriter, r *http.Request, id string) {
	j, ok := s.jobs.Get(id)
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "job not found"})
		return
	}
	// Task-kind jobs carry steps detail and the task id (history keeps
	// metadata + step outcomes, never secret values).
	if st, ok := s.jobs.getTask(id); ok {
		writeJSON(w, http.StatusOK, st.taskView(j))
		return
	}
	writeJSON(w, http.StatusOK, j.snapshot())
}

func (s *Server) handleJobCancel(w http.ResponseWriter, r *http.Request, id string) {
	done, status, found := s.jobs.Cancel(id)
	if !found {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "job not found"})
		return
	}
	if !done {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "job already " + status, "status": status})
		return
	}
	// Wait briefly for the runner to observe cancellation so the
	// response usually reflects the terminal state.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if j, ok := s.jobs.Get(id); ok {
			if terminal(j.snapshot().Status) {
				writeJSON(w, http.StatusOK, j.snapshot())
				return
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	if j, ok := s.jobs.Get(id); ok {
		writeJSON(w, http.StatusOK, j.snapshot())
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": JobCanceled})
}

// handleJobEvents streams the job log as SSE, replaying from
// Last-Event-ID or ?since=, then following live with heartbeats.
func (s *Server) handleJobEvents(w http.ResponseWriter, r *http.Request, id string) {
	j, ok := s.jobs.Get(id)
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "job not found"})
		return
	}
	var since int64
	if h := r.Header.Get("Last-Event-ID"); h != "" {
		since, _ = strconv.ParseInt(strings.TrimSpace(h), 10, 64)
	} else if q := r.URL.Query().Get("since"); q != "" {
		since, _ = strconv.ParseInt(strings.TrimSpace(q), 10, 64)
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "streaming unsupported"})
		return
	}
	securityHeaders(w)
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.WriteHeader(http.StatusOK)

	writeEvent := func(ev JobEvent) error {
		data, err := json.Marshal(ev)
		if err != nil {
			return err
		}
		if _, err := fmt.Fprintf(w, "id: %d\nevent: job\ndata: %s\n\n", ev.Seq, data); err != nil {
			return err
		}
		flusher.Flush()
		return nil
	}

	last := since
	for _, ev := range j.eventsSince(since) {
		if err := writeEvent(ev); err != nil {
			return
		}
		last = ev.Seq
	}
	heartbeat := time.NewTicker(15 * time.Second)
	defer heartbeat.Stop()
	for {
		snap := j.snapshot()
		// Poll for new events; the echo cadence is 100ms so 50ms
		// polling keeps the stream near-live without busy spinning.
		select {
		case <-r.Context().Done():
			return
		case <-heartbeat.C:
			if _, err := fmt.Fprintf(w, ": ping\n\n"); err != nil {
				return
			}
			flusher.Flush()
		case <-time.After(50 * time.Millisecond):
			for _, ev := range j.eventsSince(last) {
				if err := writeEvent(ev); err != nil {
					return
				}
				last = ev.Seq
			}
			if terminal(snap.Status) {
				if _, err := fmt.Fprintf(w, "event: done\ndata: {\"status\": %q}\n\n", snap.Status); err != nil {
					return
				}
				flusher.Flush()
				return
			}
		}
	}
}
