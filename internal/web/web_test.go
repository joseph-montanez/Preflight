package web

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"preflight/internal/config"
)

// testConfig writes a minimal config.yaml and returns its path.
func testConfig(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	body := `editor: hx
accounts:
  - id: a1
    name: Main Box
    protocol: sftp
    host: ssh.example.com
    port: 22
    auth: {type: key, username: deploy}
projects:
  - id: p1
    name: Backend API
    account_id: a1
    local_root: /tmp/api-backend
    remote_root: /var/www/api-backend
    default_diff_mode: text
    text_diff_options: {ignore_whitespace: true, ignore_blank_lines: false, strip_comments: false}
    exclusions: []
tasks:
  - id: t1
    name: Build and restart
    steps:
      - account_id: a1
        run: make build
      - account_id: a1
        run: systemctl restart apiv2
`
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

// testServer builds a plain-HTTP server bound to a fixed token.
func testServer(t *testing.T) *Server {
	t.Helper()
	cfgPath := testConfig(t)
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	secrets := &config.Secrets{Accounts: map[string]config.AccountSecret{}}
	srv, err := New(cfgPath, cfg, secrets, "test-token", false, "", "")
	if err != nil {
		t.Fatal(err)
	}
	return srv
}

// authed issues a request carrying a logged-in session + CSRF token.
func authed(t *testing.T, srv *Server, method, target, body string) *httptest.ResponseRecorder {
	t.Helper()
	loginBody := `{"token":"test-token"}`
	lr := httptest.NewRequest(http.MethodPost, "/api/login", strings.NewReader(loginBody))
	lw := httptest.NewRecorder()
	srv.mux.ServeHTTP(lw, lr)
	if lw.Code != http.StatusOK {
		t.Fatalf("login setup: status %d", lw.Code)
	}
	var login struct {
		CSRFToken string `json:"csrf_token"`
	}
	if err := json.Unmarshal(lw.Body.Bytes(), &login); err != nil {
		t.Fatal(err)
	}
	cookie := ""
	for _, c := range lw.Result().Cookies() {
		if c.Name == sessionCookieName {
			cookie = c.Name + "=" + c.Value
		}
	}
	if cookie == "" || login.CSRFToken == "" {
		t.Fatal("login setup: missing cookie or csrf")
	}
	var reader *strings.Reader
	if body == "" {
		reader = strings.NewReader("")
	} else {
		reader = strings.NewReader(body)
	}
	req := httptest.NewRequest(method, target, reader)
	req.Header.Set("Cookie", cookie)
	if method == http.MethodPost || method == http.MethodPut || method == http.MethodPatch || method == http.MethodDelete {
		req.Header.Set(csrfHeaderName, login.CSRFToken)
	}
	rec := httptest.NewRecorder()
	srv.mux.ServeHTTP(rec, req)
	return rec
}

func TestTokenResolutionOrder(t *testing.T) {
	tests := []struct {
		name               string
		flag, env, secrets string
		wantToken          string
		wantGenerated      bool
	}{
		{name: "flag wins", flag: "f", env: "e", secrets: "s", wantToken: "f"},
		{name: "env beats secrets", env: "e", secrets: "s", wantToken: "e"},
		{name: "secrets used", secrets: "s", wantToken: "s"},
		{name: "generated when empty", wantGenerated: true},
		{name: "flag trimmed", flag: "  f  ", env: "e", wantToken: "f"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, generated := ResolveToken(tt.flag, tt.env, tt.secrets)
			if generated != tt.wantGenerated {
				t.Fatalf("generated = %v, want %v", generated, tt.wantGenerated)
			}
			if !tt.wantGenerated && got != tt.wantToken {
				t.Fatalf("token = %q, want %q", got, tt.wantToken)
			}
			if tt.wantGenerated && len(got) != 64 {
				t.Fatalf("generated token len = %d, want 64", len(got))
			}
		})
	}
}

func TestLoginAcceptReject(t *testing.T) {
	srv := testServer(t)
	tests := []struct {
		name       string
		body       string
		wantStatus int
	}{
		{name: "good token", body: `{"token":"test-token"}`, wantStatus: http.StatusOK},
		{name: "bad token", body: `{"token":"nope"}`, wantStatus: http.StatusUnauthorized},
		{name: "empty token", body: `{"token":""}`, wantStatus: http.StatusUnauthorized},
		{name: "bad json", body: `not json`, wantStatus: http.StatusBadRequest},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/api/login", strings.NewReader(tt.body))
			rec := httptest.NewRecorder()
			srv.mux.ServeHTTP(rec, req)
			if rec.Code != tt.wantStatus {
				t.Fatalf("status = %d, want %d (%s)", rec.Code, tt.wantStatus, rec.Body.String())
			}
			if tt.wantStatus == http.StatusOK {
				var body struct {
					CSRFToken string `json:"csrf_token"`
				}
				if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || body.CSRFToken == "" {
					t.Fatalf("login must return csrf_token: %v %s", err, rec.Body.String())
				}
				found := false
				for _, c := range rec.Result().Cookies() {
					if c.Name == sessionCookieName && c.HttpOnly && c.SameSite == http.SameSiteLaxMode {
						found = true
					}
				}
				if !found {
					t.Fatal("login must set HttpOnly SameSite=Lax session cookie")
				}
			}
		})
	}
}

func TestAuthRequired(t *testing.T) {
	srv := testServer(t)
	// Every protected route without a session: 401. Login page + API
	// login stay open.
	open := map[string]bool{"/login": true, "/api/login": true}
	for _, target := range []string{"/", "/api/projects", "/api/accounts", "/api/tasks", "/api/jobs"} {
		req := httptest.NewRequest(http.MethodGet, target, nil)
		rec := httptest.NewRecorder()
		srv.mux.ServeHTTP(rec, req)
		if open[target] {
			continue
		}
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("GET %s without session = %d, want 401", target, rec.Code)
		}
	}
	req := httptest.NewRequest(http.MethodGet, "/login", nil)
	rec := httptest.NewRecorder()
	srv.mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Errorf("GET /login without session = %d, want 200", rec.Code)
	}
}

func TestCSRFEnforced(t *testing.T) {
	srv := testServer(t)
	// Log in to get cookie + csrf.
	lr := httptest.NewRequest(http.MethodPost, "/api/login", strings.NewReader(`{"token":"test-token"}`))
	lw := httptest.NewRecorder()
	srv.mux.ServeHTTP(lw, lr)
	var login struct {
		CSRFToken string `json:"csrf_token"`
	}
	_ = json.Unmarshal(lw.Body.Bytes(), &login)
	cookie := ""
	for _, c := range lw.Result().Cookies() {
		if c.Name == sessionCookieName {
			cookie = c.Name + "=" + c.Value
		}
	}
	tests := []struct {
		name       string
		csrf       string
		wantStatus int
	}{
		{name: "valid csrf accepted", csrf: login.CSRFToken, wantStatus: http.StatusCreated},
		{name: "missing csrf rejected", csrf: "", wantStatus: http.StatusForbidden},
		{name: "wrong csrf rejected", csrf: "wrong", wantStatus: http.StatusForbidden},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/api/jobs", strings.NewReader(`{"kind":"echo","message":"hi"}`))
			req.Header.Set("Cookie", cookie)
			if tt.csrf != "" {
				req.Header.Set(csrfHeaderName, tt.csrf)
			}
			rec := httptest.NewRecorder()
			srv.mux.ServeHTTP(rec, req)
			if rec.Code != tt.wantStatus {
				t.Fatalf("status = %d, want %d (%s)", rec.Code, tt.wantStatus, rec.Body.String())
			}
			// Drain: a 201 leaves a running echo job behind.
			if rec.Code == http.StatusCreated {
				waitJobTerminal(t, srv, jobIDOf(t, rec.Body.Bytes()), 5*time.Second)
			}
		})
	}
}

func jobIDOf(t *testing.T, body []byte) string {
	t.Helper()
	var j jobView
	if err := json.Unmarshal(body, &j); err != nil {
		t.Fatal(err)
	}
	return j.ID
}

// waitJobTerminal polls until the job is terminal.
func waitJobTerminal(t *testing.T, srv *Server, id string, timeout time.Duration) jobView {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		j, ok := srv.jobs.Get(id)
		if !ok {
			t.Fatalf("job %s vanished", id)
		}
		snap := j.snapshot()
		if terminal(snap.Status) {
			return snap
		}
		if time.Now().After(deadline) {
			t.Fatalf("job %s still %s after %v", id, snap.Status, timeout)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestEchoJobCompletes(t *testing.T) {
	srv := testServer(t)
	rec := authed(t, srv, http.MethodPost, "/api/jobs", `{"kind":"echo","message":"ping"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create = %d (%s), want 201", rec.Code, rec.Body.String())
	}
	view := waitJobTerminal(t, srv, jobIDOf(t, rec.Body.Bytes()), 5*time.Second)
	if view.Status != JobDone {
		t.Fatalf("status = %s, want done", view.Status)
	}
	if len(view.Events) == 0 {
		t.Fatal("echo job must record events")
	}
	if view.Events[0].Seq != 1 {
		t.Fatalf("first seq = %d, want 1", view.Events[0].Seq)
	}
	for i := 1; i < len(view.Events); i++ {
		if view.Events[i].Seq != view.Events[i-1].Seq+1 {
			t.Fatalf("seq not monotonic at %d", i)
		}
	}
}

func TestSingleActiveJob409(t *testing.T) {
	srv := testServer(t)
	// Occupy the single slot with a blocking job (started directly so
	// its lifetime is deterministic).
	block := make(chan struct{})
	first, _, ok := srv.jobs.Start("echo", "blocker", func(ctx context.Context, j *Job) {
		j.appendEvent("start", "blocking")
		<-ctx.Done()
		j.appendEvent("cancel", "released")
		j.finish(JobCanceled)
	})
	if !ok {
		t.Fatal("first start must succeed")
	}
	defer close(block)
	_ = block

	rec := authed(t, srv, http.MethodPost, "/api/jobs", `{"kind":"echo","message":"second"}`)
	if rec.Code != http.StatusConflict {
		t.Fatalf("second start = %d, want 409", rec.Code)
	}
	var body struct {
		JobID string `json:"job_id"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || body.JobID != first.ID {
		t.Fatalf("409 must name current job %s: %v %s", first.ID, err, rec.Body.String())
	}

	// Unknown kinds are 400, not 409.
	rec = authed(t, srv, http.MethodPost, "/api/jobs", `{"kind":"bogus"}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("bogus kind = %d, want 400", rec.Code)
	}

	done, _, found := srv.jobs.Cancel(first.ID)
	if !found || !done {
		t.Fatal("cleanup cancel failed")
	}
	waitJobTerminal(t, srv, first.ID, 5*time.Second)
}

func TestCancelTransitionsToCanceled(t *testing.T) {
	srv := testServer(t)
	release := make(chan struct{})
	j, _, ok := srv.jobs.Start("echo", "cancelable", func(ctx context.Context, job *Job) {
		job.appendEvent("start", "waiting")
		select {
		case <-ctx.Done():
			job.appendEvent("cancel", "canceled")
			job.finish(JobCanceled)
		case <-release:
			job.finish(JobDone)
		}
	})
	if !ok {
		t.Fatal("start must succeed")
	}
	defer close(release)

	rec := authed(t, srv, http.MethodPost, "/api/jobs/"+j.ID+"/cancel", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("cancel = %d (%s), want 200", rec.Code, rec.Body.String())
	}
	view := waitJobTerminal(t, srv, j.ID, 5*time.Second)
	if view.Status != JobCanceled {
		t.Fatalf("status = %s, want canceled", view.Status)
	}

	// Cancelling a terminal job is a 409.
	rec = authed(t, srv, http.MethodPost, "/api/jobs/"+j.ID+"/cancel", "")
	if rec.Code != http.StatusConflict {
		t.Fatalf("second cancel = %d, want 409", rec.Code)
	}
	// Cancelling a missing job is a 404.
	rec = authed(t, srv, http.MethodPost, "/api/jobs/nope/cancel", "")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("missing cancel = %d, want 404", rec.Code)
	}
}

func TestHistoryListsSessionJobsNewestFirst(t *testing.T) {
	srv := testServer(t)
	var ids []string
	for i := 0; i < 3; i++ {
		rec := authed(t, srv, http.MethodPost, "/api/jobs", fmt.Sprintf(`{"kind":"echo","message":"m%d"}`, i))
		if rec.Code != http.StatusCreated {
			t.Fatalf("create %d = %d", i, rec.Code)
		}
		id := jobIDOf(t, rec.Body.Bytes())
		ids = append(ids, id)
		waitJobTerminal(t, srv, id, 5*time.Second)
	}
	rec := authed(t, srv, http.MethodGet, "/api/jobs", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("list = %d", rec.Code)
	}
	var body struct {
		Jobs []jobView `json:"jobs"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if len(body.Jobs) != 3 {
		t.Fatalf("jobs = %d, want 3", len(body.Jobs))
	}
	for i, want := range []string{ids[2], ids[1], ids[0]} {
		if body.Jobs[i].ID != want {
			t.Fatalf("jobs[%d] = %s, want %s", i, body.Jobs[i].ID, want)
		}
	}
}

func TestDashboardLists(t *testing.T) {
	srv := testServer(t)
	cases := []struct {
		path string
		want string // substring expected in items
	}{
		{path: "/api/projects", want: "Backend API"},
		{path: "/api/accounts", want: "ssh.example.com"},
		{path: "/api/tasks", want: "Build and restart"},
	}
	for _, tc := range cases {
		t.Run(tc.path, func(t *testing.T) {
			rec := authed(t, srv, http.MethodGet, tc.path, "")
			if rec.Code != http.StatusOK {
				t.Fatalf("GET %s = %d", tc.path, rec.Code)
			}
			var envelope struct {
				MTime string            `json:"mtime"`
				Items []json.RawMessage `json:"items"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &envelope); err != nil {
				t.Fatal(err)
			}
			if envelope.MTime == "" {
				t.Error("envelope must carry config mtime")
			}
			if !strings.Contains(string(rec.Body.Bytes()), tc.want) {
				t.Errorf("response missing %q: %s", tc.want, rec.Body.String())
			}
			// The tier must never leak domain.SyncFileItem internals.
			for _, banned := range []string{"remote_stat", "diff_details", "local_path", "remote_path"} {
				if strings.Contains(string(rec.Body.Bytes()), `"`+banned+`"`) {
					t.Errorf("response leaks internal field %q", banned)
				}
			}
		})
	}
}

func TestSSEResumeFromSeq(t *testing.T) {
	srv := testServer(t)
	rec := authed(t, srv, http.MethodPost, "/api/jobs", `{"kind":"echo","message":"stream-me"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create = %d", rec.Code)
	}
	id := jobIDOf(t, rec.Body.Bytes())
	final := waitJobTerminal(t, srv, id, 5*time.Second)
	if len(final.Events) < 3 {
		t.Fatalf("need >=3 events for resume test, got %d", len(final.Events))
	}

	ts := httptest.NewServer(srv.mux)
	defer ts.Close()

	// Log in through the live server for a real cookie.
	loginResp, err := http.Post(ts.URL+"/api/login", "application/json", strings.NewReader(`{"token":"test-token"}`))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = loginResp.Body.Close() }()
	cookie := ""
	for _, c := range loginResp.Cookies() {
		if c.Name == sessionCookieName {
			cookie = c.Name + "=" + c.Value
		}
	}
	if cookie == "" {
		t.Fatal("no session cookie")
	}

	// Resume from seq 2: first replayed event must be seq 3.
	req, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/jobs/"+id+"/events?since=2", nil)
	req.Header.Set("Cookie", cookie)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("events = %d", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" {
		t.Fatalf("content-type = %q", ct)
	}
	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 64*1024), 64*1024)
	var firstID string
	var doneStatus string
	for scanner.Scan() {
		line := scanner.Text()
		if strings.HasPrefix(line, "id: ") && firstID == "" {
			firstID = strings.TrimPrefix(line, "id: ")
		}
		if strings.HasPrefix(line, "event: done") {
			if scanner.Scan() {
				doneStatus = scanner.Text()
			}
			break
		}
	}
	if firstID != "3" {
		t.Fatalf("first replayed id = %q, want \"3\"", firstID)
	}
	if !strings.Contains(doneStatus, `"done"`) {
		t.Fatalf("stream must end with done status, got %q", doneStatus)
	}

	// Last-Event-ID header variant.
	req2, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/jobs/"+id+"/events", nil)
	req2.Header.Set("Cookie", cookie)
	req2.Header.Set("Last-Event-ID", "2")
	resp2, err := http.DefaultClient.Do(req2)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp2.Body.Close() }()
	sc2 := bufio.NewScanner(resp2.Body)
	var firstID2 string
	for sc2.Scan() {
		if strings.HasPrefix(sc2.Text(), "id: ") {
			firstID2 = strings.TrimPrefix(sc2.Text(), "id: ")
			break
		}
	}
	if firstID2 != "3" {
		t.Fatalf("Last-Event-ID resume first id = %q, want \"3\"", firstID2)
	}
}

func TestSecurityHeaders(t *testing.T) {
	srv := testServer(t)
	rec := authed(t, srv, http.MethodGet, "/api/projects", "")
	for _, h := range []struct{ k, want string }{
		{"X-Content-Type-Options", "nosniff"},
		{"X-Frame-Options", "DENY"},
	} {
		if got := rec.Header().Get(h.k); got != h.want {
			t.Errorf("%s = %q, want %q", h.k, got, h.want)
		}
	}
	if csp := rec.Header().Get("Content-Security-Policy"); !strings.Contains(csp, "default-src 'self'") {
		t.Errorf("CSP missing minimal default-src: %q", csp)
	}
	// Even the 401 path carries the headers.
	req := httptest.NewRequest(http.MethodGet, "/api/projects", nil)
	rec = httptest.NewRecorder()
	srv.mux.ServeHTTP(rec, req)
	if got := rec.Header().Get("X-Content-Type-Options"); got != "nosniff" {
		t.Errorf("anon 401 missing security headers: %q", got)
	}
}

func TestLoginTokenURLForm(t *testing.T) {
	srv := testServer(t)
	req := httptest.NewRequest(http.MethodGet, "/login?token=test-token", nil)
	rec := httptest.NewRecorder()
	srv.mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusFound {
		t.Fatalf("token URL form = %d, want 302", rec.Code)
	}
	if loc := rec.Header().Get("Location"); loc != "/" {
		t.Fatalf("redirect = %q, want /", loc)
	}
	hasCookie := false
	for _, c := range rec.Result().Cookies() {
		if c.Name == sessionCookieName {
			hasCookie = true
		}
	}
	if !hasCookie {
		t.Fatal("token URL form must set the session cookie")
	}

	bad := httptest.NewRequest(http.MethodGet, "/login?token=wrong", nil)
	brec := httptest.NewRecorder()
	srv.mux.ServeHTTP(brec, bad)
	if brec.Code != http.StatusUnauthorized {
		t.Fatalf("bad token URL form = %d, want 401", brec.Code)
	}
}

func TestTLSCertPersistAndFingerprint(t *testing.T) {
	dir := t.TempDir()
	certPath := filepath.Join(dir, "preflight-web.crt")
	keyPath := filepath.Join(dir, "preflight-web.key")
	cert, fp, err := tlsConfig(dir, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if cert.Certificate == nil {
		t.Fatal("no cert returned")
	}
	if len(fp) != 3*32-1 || !strings.Contains(fp, ":") {
		t.Fatalf("fingerprint shape wrong: %q", fp)
	}
	if _, err := os.Stat(certPath); err != nil {
		t.Fatalf("cert not persisted: %v", err)
	}
	fi, err := os.Stat(keyPath)
	if err != nil {
		t.Fatalf("key not persisted: %v", err)
	}
	// Unix-only: the key file must be owner-readable. Windows ACLs do
	// not map Go permission bits, so the open(0600) call is still made
	// but cannot be asserted there.
	if runtime.GOOS != "windows" && fi.Mode().Perm() != 0o600 {
		t.Fatalf("key perm = %o, want 600", fi.Mode().Perm())
	}
	// Second call reuses the persisted files (same fingerprint).
	_, fp2, err := tlsConfig(dir, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if fp != fp2 {
		t.Fatal("persisted cert not reused across restarts")
	}
	// Configured cert/key pair is honored.
	cert2, _, err := tlsConfig(dir, certPath, keyPath)
	if err != nil {
		t.Fatalf("configured pair: %v", err)
	}
	if cert2.Certificate == nil {
		t.Fatal("no cert from configured pair")
	}
}
