package web

// Phase 2 sync tests: scope browser, scan jobs, prompt round-trips,
// plan review, diff/pull, summary, stale-checked execute, retry, cancel,
// and auth gates. The remote side is an in-memory fake RemoteClient so
// the real Planner/Executor/difflib/searchlib paths run unmodified.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"preflight/internal/config"
	"preflight/internal/domain"
	"preflight/internal/remote"
	"preflight/internal/remote/sftpclient"
)

// fakeInfo is an fs.FileInfo for the in-memory remote tree.
type fakeInfo struct {
	name string
	size int64
	mode fs.FileMode
	mod  time.Time
	dir  bool
}

func (f fakeInfo) Name() string       { return f.name }
func (f fakeInfo) Size() int64        { return f.size }
func (f fakeInfo) Mode() fs.FileMode  { return f.mode }
func (f fakeInfo) ModTime() time.Time { return f.mod }
func (f fakeInfo) IsDir() bool        { return f.dir }
func (f fakeInfo) Sys() any           { return nil }

// fakeRemote is an in-memory domain.RemoteClient. It is safe for the
// planner's parallel compare workers.
type fakeRemote struct {
	mu        sync.Mutex
	files     map[string][]byte
	mtimes    map[string]time.Time
	dirs      map[string]bool
	failWrite map[string]bool
	slowRead  map[string]bool // OpenReader streams slowly (execute-cancel)
	blockIO   bool            // ReadDir/OpenReader wait for Close (scan-cancel)
	closed    chan struct{}
	closeOnce sync.Once

	secret   remote.SecretPrompt
	hostKey  sftpclient.HostKeyPrompt
	needAuth bool   // Connect calls secret("test password") and checks it
	wantPass string // accepted secret
	keyErr   *sftpclient.UnknownOrChangedKeyError

	connects  int
	secretHit int
	keyResult [2]bool
	writes    []string
}

func newFakeRemote() *fakeRemote {
	return &fakeRemote{
		files:     map[string][]byte{},
		mtimes:    map[string]time.Time{},
		dirs:      map[string]bool{"/": true},
		failWrite: map[string]bool{},
		slowRead:  map[string]bool{},
		closed:    make(chan struct{}),
	}
}

func (r *fakeRemote) addFile(p string, data []byte, mod time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.files[p] = append([]byte(nil), data...)
	r.mtimes[p] = mod
	dir := path.Dir(p)
	for dir != "." && dir != "/" {
		r.dirs[dir] = true
		dir = path.Dir(dir)
	}
	r.dirs[path.Dir(p)] = true
}

func (r *fakeRemote) closedCh() <-chan struct{} { return r.closed }

func (r *fakeRemote) Connect() error {
	r.mu.Lock()
	r.connects++
	needAuth, want := r.needAuth, r.wantPass
	secret := r.secret
	keyErr, hk := r.keyErr, r.hostKey
	r.mu.Unlock()
	if keyErr != nil && hk != nil {
		to, persist := hk(*keyErr)
		r.mu.Lock()
		r.keyResult = [2]bool{to, persist}
		r.mu.Unlock()
		if !to && !persist {
			return fmt.Errorf("host key rejected for %s", keyErr.Host)
		}
	}
	if needAuth {
		if secret == nil {
			return fmt.Errorf("no secret prompt")
		}
		v, err := secret("test password")
		if err != nil {
			return err
		}
		r.mu.Lock()
		r.secretHit++
		r.mu.Unlock()
		if v != want {
			return fmt.Errorf("bad auth")
		}
	}
	return nil
}

func (r *fakeRemote) Close() error {
	r.closeOnce.Do(func() { close(r.closed) })
	return nil
}

func (r *fakeRemote) Stat(p string) (*domain.FileMeta, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if data, ok := r.files[p]; ok {
		return &domain.FileMeta{Size: int64(len(data)), ModTime: r.mtimes[p], Mode: 0o644, Exists: true}, nil
	}
	if r.dirs[p] {
		return &domain.FileMeta{ModTime: time.Now(), Mode: fs.ModeDir | 0o755, Exists: true}, nil
	}
	return nil, fs.ErrNotExist
}

func (r *fakeRemote) ReadDir(p string) ([]fs.FileInfo, error) {
	if r.blockIO {
		<-r.closed
		return nil, fmt.Errorf("closed")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.dirs[p] {
		if _, ok := r.files[p]; ok {
			return nil, fmt.Errorf("not a directory: %s", p)
		}
		return nil, fs.ErrNotExist
	}
	seen := map[string]bool{}
	var out []fs.FileInfo
	for fp, data := range r.files {
		if path.Dir(fp) != p || seen[path.Base(fp)] {
			continue
		}
		seen[path.Base(fp)] = true
		out = append(out, fakeInfo{name: path.Base(fp), size: int64(len(data)), mode: 0o644, mod: r.mtimes[fp]})
	}
	for d := range r.dirs {
		if d == p || path.Dir(d) != p || seen[path.Base(d)] {
			continue
		}
		seen[path.Base(d)] = true
		out = append(out, fakeInfo{name: path.Base(d), mode: fs.ModeDir | 0o755, dir: true})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name() < out[j].Name() })
	return out, nil
}

type slowReader struct {
	data   []byte
	off    int
	closed <-chan struct{}
}

func (s *slowReader) Read(p []byte) (int, error) {
	if s.off >= len(s.data) {
		return 0, io.EOF
	}
	select {
	case <-s.closed:
		return 0, fmt.Errorf("closed")
	case <-time.After(20 * time.Millisecond):
	}
	n := copy(p, s.data[s.off:])
	s.off += n
	return n, nil
}

func (r *fakeRemote) OpenReader(p string) (io.ReadCloser, error) {
	r.mu.Lock()
	data, ok := r.files[p]
	slow := r.slowRead[p]
	block := r.blockIO
	r.mu.Unlock()
	if !ok {
		return nil, fs.ErrNotExist
	}
	if block {
		<-r.closed
		return nil, fmt.Errorf("closed")
	}
	if slow {
		return io.NopCloser(&slowReader{data: append([]byte(nil), data...), closed: r.closed}), nil
	}
	return io.NopCloser(bytes.NewReader(append([]byte(nil), data...))), nil
}

type fakeWriter struct {
	remote *fakeRemote
	path   string
	buf    bytes.Buffer
}

func (w *fakeWriter) Write(p []byte) (int, error) { return w.buf.Write(p) }
func (w *fakeWriter) Close() error {
	w.remote.mu.Lock()
	defer w.remote.mu.Unlock()
	w.remote.files[w.path] = append([]byte(nil), w.buf.Bytes()...)
	w.remote.mtimes[w.path] = time.Now()
	w.remote.dirs[path.Dir(w.path)] = true
	w.remote.writes = append(w.remote.writes, w.path)
	return nil
}

func (r *fakeRemote) OpenWriter(p string) (io.WriteCloser, error) {
	r.mu.Lock()
	fail := r.failWrite[p]
	r.mu.Unlock()
	if fail {
		return nil, fmt.Errorf("injected write failure for %s", p)
	}
	return &fakeWriter{remote: r, path: p}, nil
}

func (r *fakeRemote) Remove(p string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.files[p]; !ok {
		return fs.ErrNotExist
	}
	delete(r.files, p)
	delete(r.mtimes, p)
	return nil
}

func (r *fakeRemote) MkdirAll(p string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.dirs[p] = true
	return nil
}

func (r *fakeRemote) keySeen() [2]bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.keyResult
}

func (r *fakeRemote) FastHash(p string) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	data, ok := r.files[p]
	if !ok {
		return "", fs.ErrNotExist
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:]), nil
}

// syncFixture is one local project tree plus its remote mirror.
type syncFixture struct {
	localRoot string
	cfgPath   string
	remote    *fakeRemote
}

func writeFile(t *testing.T, p, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// setupSyncFixture builds a project with local-only, remote-only,
// identical, differing, and oversized rows.
func setupSyncFixture(t *testing.T) *syncFixture {
	t.Helper()
	root := t.TempDir()
	now := time.Now()
	writeFile(t, filepath.Join(root, "same.txt"), "hello\n")
	writeFile(t, filepath.Join(root, "diff.txt"), "local v2\nline\n")
	writeFile(t, filepath.Join(root, "localonly.txt"), "mine\n")
	writeFile(t, filepath.Join(root, "sub", "nested.txt"), "nested\n")
	var bigLocal strings.Builder
	var bigRemote strings.Builder
	for i := 0; i < 1200; i++ {
		fmt.Fprintf(&bigLocal, "local line %d\n", i)
		fmt.Fprintf(&bigRemote, "remote line %d\n", i)
	}
	writeFile(t, filepath.Join(root, "big.txt"), bigLocal.String())

	fx := &syncFixture{localRoot: root, remote: newFakeRemote()}
	fx.remote.addFile("/remote/same.txt", []byte("hello\n"), now)
	fx.remote.addFile("/remote/diff.txt", []byte("remote v1\nline\n"), now.Add(-time.Hour))
	fx.remote.addFile("/remote/remoteonly.txt", []byte("from server\n"), now)
	fx.remote.addFile("/remote/sub/nested.txt", []byte("nested\n"), now)
	fx.remote.addFile("/remote/big.txt", []byte(bigRemote.String()), now.Add(-time.Hour))

	cfgPath := filepath.Join(t.TempDir(), "config.yaml")
	body := "editor: hx\naccounts:\n" +
		"  - id: a1\n    name: Box\n    protocol: sftp\n    host: example.com\n" +
		"    port: 22\n    auth: {type: key, username: u}\nprojects:\n" +
		"  - id: p1\n    name: Proj\n    account_id: a1\n" +
		"    local_root: " + root + "\n    remote_root: /remote\n" +
		"    default_diff_mode: text\n" +
		"    text_diff_options: {ignore_whitespace: false, ignore_blank_lines: false, strip_comments: false}\n" +
		"    exclusions: []\n"
	if err := os.WriteFile(cfgPath, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	fx.cfgPath = cfgPath
	return fx
}

func syncTestServer(t *testing.T, fx *syncFixture) *Server {
	t.Helper()
	cfg, err := config.Load(fx.cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	srv, err := New(fx.cfgPath, cfg, &config.Secrets{Accounts: map[string]config.AccountSecret{}}, "test-token", false, "", "")
	if err != nil {
		t.Fatal(err)
	}
	return srv
}

// withFakeDial routes every sync connection at one shared fake.
func withFakeDial(t *testing.T, fr *fakeRemote) {
	t.Helper()
	old := syncDial
	syncDial = func(_ config.Account, secret remote.SecretPrompt, hk sftpclient.HostKeyPrompt) (domain.RemoteClient, error) {
		fr.mu.Lock()
		fr.secret = secret
		fr.hostKey = hk
		fr.mu.Unlock()
		return fr, nil
	}
	t.Cleanup(func() { syncDial = old })
}

func startSyncScan(t *testing.T, srv *Server, body string) string {
	t.Helper()
	rec := authed(t, srv, http.MethodPost, "/api/jobs", body)
	if rec.Code != http.StatusCreated {
		t.Fatalf("scan create = %d (%s), want 201", rec.Code, rec.Body.String())
	}
	return jobIDOf(t, rec.Body.Bytes())
}

func waitJobStatus(t *testing.T, srv *Server, id, want string, timeout time.Duration) jobView {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		j, ok := srv.jobs.Get(id)
		if !ok {
			t.Fatalf("job %s vanished", id)
		}
		snap := j.snapshot()
		if snap.Status == want {
			return snap
		}
		if terminal(snap.Status) && want != snap.Status {
			t.Fatalf("job %s terminal=%s, want %s (events: %+v)", id, snap.Status, want, snap.Events)
		}
		if time.Now().After(deadline) {
			t.Fatalf("job %s still %s after %v, want %s", id, snap.Status, timeout, want)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func jobEvents(t *testing.T, srv *Server, id, stage string) []JobEvent {
	t.Helper()
	rec := authed(t, srv, http.MethodGet, "/api/jobs/"+id, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("job get = %d", rec.Code)
	}
	var view jobView
	if err := json.Unmarshal(rec.Body.Bytes(), &view); err != nil {
		t.Fatal(err)
	}
	var out []JobEvent
	for _, ev := range view.Events {
		if ev.Stage == stage {
			out = append(out, ev)
		}
	}
	return out
}

func inputRequestOf(t *testing.T, ev JobEvent) inputRequest {
	t.Helper()
	var req inputRequest
	if err := json.Unmarshal([]byte(ev.Message), &req); err != nil {
		t.Fatalf("input-request message is not JSON: %v", err)
	}
	return req
}

// planKeys fetches one plan page and returns key->action.
func planKeys(t *testing.T, srv *Server, id, query string) (map[string]string, int) {
	t.Helper()
	rec := authed(t, srv, http.MethodGet, "/api/jobs/"+id+"/plan"+query, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("plan = %d (%s)", rec.Code, rec.Body.String())
	}
	var body PlanListDTO
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	m := map[string]string{}
	for _, it := range body.Items {
		m[it.Key] = it.Action
	}
	return m, body.Total
}

// noCSRF issues an authed request without the CSRF header.
func noCSRF(t *testing.T, srv *Server, method, target, body string) *httptest.ResponseRecorder {
	t.Helper()
	lr := httptest.NewRequest(http.MethodPost, "/api/login", strings.NewReader(`{"token":"test-token"}`))
	lw := httptest.NewRecorder()
	srv.mux.ServeHTTP(lw, lr)
	cookie := ""
	for _, c := range lw.Result().Cookies() {
		if c.Name == sessionCookieName {
			cookie = c.Name + "=" + c.Value
		}
	}
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	req.Header.Set("Cookie", cookie)
	rec := httptest.NewRecorder()
	srv.mux.ServeHTTP(rec, req)
	return rec
}

func unauthed(t *testing.T, srv *Server, method, target, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	rec := httptest.NewRecorder()
	srv.mux.ServeHTTP(rec, req)
	return rec
}

func TestSyncScanProducesPlan(t *testing.T) {
	fx := setupSyncFixture(t)
	srv := syncTestServer(t, fx)
	withFakeDial(t, fx.remote)

	id := startSyncScan(t, srv, `{"kind":"sync-scan","project_id":"p1"}`)
	waitJobStatus(t, srv, id, JobDone, 10*time.Second)

	ready := jobEvents(t, srv, id, "plan-ready")
	if len(ready) != 1 {
		t.Fatalf("plan-ready events = %d, want 1", len(ready))
	}

	// Default is pending-only: diff/localonly/remoteonly/big.
	got, total := planKeys(t, srv, id, "")
	if total != 4 {
		t.Fatalf("pending total = %d, want 4 (%v)", total, got)
	}
	want := map[string]string{
		"diff.txt": "upload", "localonly.txt": "upload",
		"remoteonly.txt": "download", "big.txt": "upload",
	}
	for k, a := range want {
		if got[k] != a {
			t.Errorf("action %s = %q, want %q (plan %v)", k, got[k], a, got)
		}
	}

	if _, total := planKeys(t, srv, id, "?pending_only=false"); total != 6 {
		t.Errorf("all total = %d, want 6", total)
	}
	if _, total := planKeys(t, srv, id, "?pending_only=0"); total != 6 {
		t.Errorf("pending_only=0 total = %d, want 6", total)
	}
	got, total = planKeys(t, srv, id, "?pending_only=false&per_page=2&page=2")
	if total != 6 || len(got) != 2 {
		t.Errorf("page 2 = %d items of %d, want 2 of 6", len(got), total)
	}
	got, total = planKeys(t, srv, id, "?q=REMOTEONLY")
	if total != 1 || got["remoteonly.txt"] != "download" {
		t.Errorf("filter q=REMOTEONLY = %v total %d, want 1 download row", got, total)
	}

	// DTO shape: narrow projection, never SyncFileItem internals.
	rec := authed(t, srv, http.MethodGet, "/api/jobs/"+id+"/plan?pending_only=false", "")
	body := rec.Body.String()
	for _, field := range []string{`"key"`, `"scope"`, `"path"`, `"action"`, `"diff_summary"`} {
		if !strings.Contains(body, field) {
			t.Errorf("plan missing field %s: %s", field, body)
		}
	}
	for _, banned := range []string{"remote_stat", "local_stat", "diff_details", "RelativePath", "LocalStat"} {
		if strings.Contains(body, banned) {
			t.Errorf("plan leaks internal field %q", banned)
		}
	}
}

func TestScopeBrowser(t *testing.T) {
	fx := setupSyncFixture(t)
	srv := syncTestServer(t, fx)

	rec := authed(t, srv, http.MethodGet, "/api/projects/p1/tree", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("tree = %d (%s)", rec.Code, rec.Body.String())
	}
	var tree struct {
		Entries []treeEntry `json:"entries"`
		Changed []string    `json:"changed"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &tree); err != nil {
		t.Fatal(err)
	}
	byName := map[string]treeEntry{}
	for _, e := range tree.Entries {
		byName[e.Name] = e
	}
	for _, name := range []string{"same.txt", "diff.txt", "localonly.txt", "big.txt", "sub"} {
		if _, ok := byName[name]; !ok {
			t.Errorf("tree missing %s (%+v)", name, tree.Entries)
		}
	}
	if e := byName["same.txt"]; e.Mapping != "/remote/same.txt" {
		t.Errorf("mapping = %q, want /remote/same.txt", e.Mapping)
	}
	if e := byName["sub"]; !e.IsDir || e.Mapping != "/remote/sub" {
		t.Errorf("sub dir mapping = %+v", e)
	}
	if e := byName["same.txt"]; e.Excluded {
		t.Errorf("same.txt unexpectedly excluded")
	}
	if tree.Changed == nil {
		t.Error("changed must be an array, not null")
	}

	rec = authed(t, srv, http.MethodGet, "/api/projects/p1/tree?path=sub", "")
	if !strings.Contains(rec.Body.String(), "nested.txt") {
		t.Errorf("sub tree missing nested.txt: %s", rec.Body.String())
	}
	rec = authed(t, srv, http.MethodGet, "/api/projects/p1/tree?path=../..", "")
	if rec.Code != http.StatusBadRequest {
		t.Errorf("escape path = %d, want 400", rec.Code)
	}
	rec = authed(t, srv, http.MethodGet, "/api/projects/nope/tree", "")
	if rec.Code != http.StatusNotFound {
		t.Errorf("unknown project = %d, want 404", rec.Code)
	}

	rec = authed(t, srv, http.MethodGet, "/api/projects/p1/git-changes", "")
	var gc struct {
		Changes []string `json:"changes"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &gc); err != nil {
		t.Fatal(err)
	}
	if gc.Changes == nil {
		t.Error("git-changes must be an array, not null")
	}

	search := func(query string) (int, string) {
		rec := authed(t, srv, http.MethodPost, "/api/projects/p1/search",
			`{"query":`+strconv.Quote(query)+`}`)
		return rec.Code, rec.Body.String()
	}
	if code, body := search("same"); code != http.StatusOK || !strings.Contains(body, "same.txt") {
		t.Errorf("search same = %d %s", code, body)
	}
	if code, body := search("nested | %ext:txt"); code != http.StatusOK || !strings.Contains(body, "nested.txt") {
		t.Errorf("search abbrev+ext = %d %s", code, body)
	}
	if code, body := search("%type:folder"); code != http.StatusOK || !strings.Contains(body, `"path":"sub"`) {
		t.Errorf("search type folder = %d %s", code, body)
	}
	if code, body := search("%contents:hello"); code != http.StatusOK || !strings.Contains(body, "same.txt") {
		t.Errorf("search contents = %d %s", code, body)
	}
	if code, body := search("%bogus:x"); code != http.StatusBadRequest {
		t.Errorf("bad filter = %d, want 400 (%s)", code, body)
	}
	if code, _ := search(""); code != http.StatusBadRequest {
		t.Errorf("empty query = %d, want 400", code)
	}

	// Canceled request context aborts the search.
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
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	req := httptest.NewRequest(http.MethodPost, "/api/projects/p1/search", strings.NewReader(`{"query":"%contents:hello"}`)).WithContext(ctx)
	req.Header.Set("Cookie", cookie)
	req.Header.Set(csrfHeaderName, login.CSRFToken)
	rec = httptest.NewRecorder()
	srv.mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusRequestTimeout {
		t.Errorf("canceled search = %d, want 408", rec.Code)
	}
}

func waitNeedsInput(t *testing.T, srv *Server, id string) inputRequest {
	t.Helper()
	waitJobStatus(t, srv, id, JobNeedsInput, 10*time.Second)
	evs := jobEvents(t, srv, id, "input-request")
	if len(evs) == 0 {
		t.Fatal("no input-request event")
	}
	return inputRequestOf(t, evs[len(evs)-1])
}

func postInput(t *testing.T, srv *Server, id, body string) *httptest.ResponseRecorder {
	t.Helper()
	return authed(t, srv, http.MethodPost, "/api/jobs/"+id+"/input", body)
}

func TestSyncSecretRoundTrip(t *testing.T) {
	fx := setupSyncFixture(t)
	srv := syncTestServer(t, fx)
	withFakeDial(t, fx.remote)
	fx.remote.needAuth = true
	fx.remote.wantPass = "s3cr3t"

	id := startSyncScan(t, srv, `{"kind":"sync-scan","project_id":"p1"}`)
	req := waitNeedsInput(t, srv, id)
	if req.Kind != InputSecret || req.Label != "test password" {
		t.Fatalf("input request = %+v, want secret/test password", req)
	}
	if req.Account != "a1" {
		t.Errorf("input account = %q, want a1", req.Account)
	}

	// Unknown ids and empty values are rejected before touching the runner.
	rec := postInput(t, srv, id, `{"input_id":"nope","value":"x"}`)
	if rec.Code != http.StatusNotFound {
		t.Errorf("unknown input = %d, want 404", rec.Code)
	}
	rec = postInput(t, srv, id, `{"input_id":"`+req.ID+`","value":""}`)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("empty secret = %d, want 400", rec.Code)
	}

	rec = postInput(t, srv, id, `{"input_id":"`+req.ID+`","value":"s3cr3t"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("input = %d (%s)", rec.Code, rec.Body.String())
	}
	waitJobStatus(t, srv, id, JobDone, 10*time.Second)

	// Answering again with nothing pending is a conflict.
	rec = postInput(t, srv, id, `{"input_id":"`+req.ID+`","value":"s3cr3t"}`)
	if rec.Code != http.StatusConflict {
		t.Errorf("second input = %d, want 409", rec.Code)
	}

	// Memory-only: the value resumed the job but never touched disk or logs.
	rec = authed(t, srv, http.MethodGet, "/api/jobs/"+id, "")
	if strings.Contains(rec.Body.String(), "s3cr3t") {
		t.Error("job history leaks the secret value")
	}
	rec = authed(t, srv, http.MethodGet, "/api/jobs/"+id+"/plan?pending_only=false", "")
	if strings.Contains(rec.Body.String(), "s3cr3t") {
		t.Error("plan leaks the secret value")
	}
	secrets, err := config.LoadSecrets(config.SecretsPath(fx.cfgPath))
	if err != nil {
		t.Fatal(err)
	}
	if secrets.Accounts["a1"].Password != "" {
		t.Error("memory-only answer was persisted")
	}

	// save:true persists under lock, matching Manage semantics.
	id2 := startSyncScan(t, srv, `{"kind":"sync-scan","project_id":"p1"}`)
	req2 := waitNeedsInput(t, srv, id2)
	rec = postInput(t, srv, id2, `{"input_id":"`+req2.ID+`","value":"s3cr3t","save":true}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("save input = %d (%s)", rec.Code, rec.Body.String())
	}
	waitJobStatus(t, srv, id2, JobDone, 10*time.Second)
	secrets, err = config.LoadSecrets(config.SecretsPath(fx.cfgPath))
	if err != nil {
		t.Fatal(err)
	}
	if secrets.Accounts["a1"].Password != "s3cr3t" {
		t.Errorf("saved password = %q, want s3cr3t", secrets.Accounts["a1"].Password)
	}
}

func TestSyncHostKeyPaths(t *testing.T) {
	setup := func(t *testing.T, result string) (*Server, *syncFixture, string) {
		fx := setupSyncFixture(t)
		srv := syncTestServer(t, fx)
		withFakeDial(t, fx.remote)
		fx.remote.keyErr = &sftpclient.UnknownOrChangedKeyError{
			Host: "example.com", Fingerprint: "SHA256:abc", Result: result,
			Err: fmt.Errorf("unknown"),
		}
		return srv, fx, startSyncScan(t, srv, `{"kind":"sync-scan","project_id":"p1"}`)
	}
	// answerAll serves every prompt the connection pool raises (one per
	// connection, like the terminal flow) until the job is terminal.
	answerAll := func(t *testing.T, srv *Server, id, value string) jobView {
		t.Helper()
		deadline := time.Now().Add(15 * time.Second)
		answered := map[string]bool{}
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
				t.Fatalf("job %s still %s after 15s", id, snap.Status)
			}
			if snap.Status == JobNeedsInput {
				var latest *JobEvent
				for i := range snap.Events {
					if snap.Events[i].Stage == "input-request" {
						latest = &snap.Events[i]
					}
				}
				if latest != nil {
					req := inputRequestOf(t, *latest)
					if req.Kind != InputHostKey || req.Fingerprint != "SHA256:abc" {
						t.Fatalf("input request = %+v, want hostkey with fingerprint", req)
					}
					if !answered[req.ID] {
						answered[req.ID] = true
						rec := postInput(t, srv, id, `{"input_id":"`+req.ID+`","value":"`+value+`"}`)
						if rec.Code != http.StatusOK {
							t.Fatalf("hostkey input = %d (%s)", rec.Code, rec.Body.String())
						}
					}
				}
			}
			time.Sleep(20 * time.Millisecond)
		}
	}

	t.Run("trust-once", func(t *testing.T) {
		srv, fx, id := setup(t, "unknown")
		if snap := answerAll(t, srv, id, "once"); snap.Status != JobDone {
			t.Fatalf("status = %s, want done", snap.Status)
		}
		if got := fx.remote.keySeen(); got != [2]bool{true, false} {
			t.Errorf("trust-once prompt result = %v, want [true false]", got)
		}
	})
	t.Run("trust-persist", func(t *testing.T) {
		srv, fx, id := setup(t, "changed")
		if snap := answerAll(t, srv, id, "persist"); snap.Status != JobDone {
			t.Fatalf("status = %s, want done", snap.Status)
		}
		if got := fx.remote.keySeen(); got != [2]bool{false, true} {
			t.Errorf("trust-persist prompt result = %v, want [false true]", got)
		}
	})
	t.Run("reject", func(t *testing.T) {
		srv, _, id := setup(t, "changed")
		snap := answerAll(t, srv, id, "reject")
		if snap.Status != JobError {
			t.Fatalf("status = %s, want error", snap.Status)
		}
		found := false
		for _, ev := range snap.Events {
			if ev.Stage == "error" && strings.Contains(ev.Message, "host key") {
				found = true
			}
		}
		if !found {
			t.Errorf("no host-key error event in %+v", snap.Events)
		}
	})
	t.Run("bad-value", func(t *testing.T) {
		srv, _, id := setup(t, "unknown")
		req := waitNeedsInput(t, srv, id)
		rec := postInput(t, srv, id, `{"input_id":"`+req.ID+`","value":"maybe"}`)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("bad hostkey value = %d, want 400", rec.Code)
		}
		// The prompt stays open; valid answers still resume the pool.
		if snap := answerAll(t, srv, id, "once"); snap.Status != JobDone {
			t.Fatalf("status = %s, want done", snap.Status)
		}
	})
}

func TestSyncPlanOps(t *testing.T) {
	fx := setupSyncFixture(t)
	srv := syncTestServer(t, fx)
	withFakeDial(t, fx.remote)

	id := startSyncScan(t, srv, `{"kind":"sync-scan","project_id":"p1"}`)
	waitJobStatus(t, srv, id, JobDone, 10*time.Second)

	patch := func(key, action string) *httptest.ResponseRecorder {
		return authed(t, srv, http.MethodPatch, "/api/jobs/"+id+"/plan",
			`{"key":"`+key+`","action":"`+action+`"}`)
	}
	rec := patch("big.txt", "skip")
	if rec.Code != http.StatusOK {
		t.Fatalf("set action = %d (%s)", rec.Code, rec.Body.String())
	}
	if _, total := planKeys(t, srv, id, ""); total != 3 {
		t.Errorf("pending after skip = %d, want 3", total)
	}
	// TUI labels and case variants are accepted.
	rec = patch("big.txt", "Delete Remote")
	if rec.Code != http.StatusOK {
		t.Fatalf("spaced label = %d (%s)", rec.Code, rec.Body.String())
	}
	got, _ := planKeys(t, srv, id, "")
	if got["big.txt"] != "delete-remote" {
		t.Errorf("big.txt = %q, want delete-remote", got["big.txt"])
	}
	rec = patch("big.txt", "explode")
	if rec.Code != http.StatusBadRequest {
		t.Errorf("bad action = %d, want 400", rec.Code)
	}
	rec = patch("missing.txt", "skip")
	if rec.Code != http.StatusNotFound {
		t.Errorf("unknown key = %d, want 404", rec.Code)
	}

	rec = authed(t, srv, http.MethodPost, "/api/jobs/"+id+"/plan/skip-all", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("skip-all = %d", rec.Code)
	}
	if _, total := planKeys(t, srv, id, ""); total != 0 {
		t.Errorf("pending after skip-all = %d, want 0", total)
	}

	// Ignore drops the row and persists the exclusion like the TUI i key.
	rec = authed(t, srv, http.MethodPost, "/api/jobs/"+id+"/plan/ignore", `{"key":"diff.txt"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("ignore = %d (%s)", rec.Code, rec.Body.String())
	}
	got, total := planKeys(t, srv, id, "?pending_only=false")
	if total != 5 {
		t.Errorf("total after ignore = %d, want 5", total)
	}
	if _, ok := got["diff.txt"]; ok {
		t.Errorf("ignored row still listed: %v", got)
	}
	cfg, err := config.Load(fx.cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, ex := range cfg.Projects[0].Exclusions {
		if ex == "diff.txt" {
			found = true
		}
	}
	if !found {
		t.Errorf("exclusions = %v, want diff.txt persisted", cfg.Projects[0].Exclusions)
	}
}

func getDiff(t *testing.T, srv *Server, id, key, query string) (int, map[string]any) {
	t.Helper()
	rec := authed(t, srv, http.MethodGet, "/api/jobs/"+id+"/plan/"+key+"/diff"+query, "")
	var body map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	return rec.Code, body
}

func TestSyncDiffForcePull(t *testing.T) {
	fx := setupSyncFixture(t)
	srv := syncTestServer(t, fx)
	withFakeDial(t, fx.remote)

	id := startSyncScan(t, srv, `{"kind":"sync-scan","project_id":"p1"}`)
	waitJobStatus(t, srv, id, JobDone, 10*time.Second)

	// Small diff: stored unified with sections.
	code, body := getDiff(t, srv, id, "diff.txt", "")
	if code != http.StatusOK {
		t.Fatalf("diff = %d (%v)", code, body)
	}
	if body["too_large"] == true {
		t.Errorf("diff.txt unexpectedly too large: %v", body)
	}
	secs, _ := body["sections"].([]any)
	if len(secs) == 0 {
		t.Errorf("diff.txt has no sections: %v", body)
	}

	// Pulling before any loadable diff is a 400.
	rec := authed(t, srv, http.MethodPost, "/api/jobs/"+id+"/plan/big.txt/pull", `{"section":0}`)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("pull without loaded diff = %d, want 400", rec.Code)
	}

	// Oversized diff: summary only until forced.
	code, body = getDiff(t, srv, id, "big.txt", "")
	if code != http.StatusOK || body["too_large"] != true {
		t.Fatalf("big diff = %d (%v), want too_large", code, body)
	}
	if u, _ := body["unified"].(string); u != "" {
		t.Error("non-forced oversized diff must not include the unified text")
	}
	code, body = getDiff(t, srv, id, "big.txt", "?force=1")
	if code != http.StatusOK || body["too_large"] == true {
		t.Fatalf("forced big diff = %d (%v)", code, body)
	}
	secs, _ = body["sections"].([]any)
	if len(secs) == 0 {
		t.Fatal("forced diff has no sections")
	}
	if u, _ := body["unified"].(string); u == "" {
		t.Error("forced diff missing unified text")
	}

	// Pull the single differing section: local becomes remote.
	rec = authed(t, srv, http.MethodPost, "/api/jobs/"+id+"/plan/diff.txt/pull", `{"section":0}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("pull = %d (%s)", rec.Code, rec.Body.String())
	}
	var pulled struct {
		Identical bool   `json:"identical"`
		Action    string `json:"action"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &pulled); err != nil {
		t.Fatal(err)
	}
	if !pulled.Identical || pulled.Action != "skip" {
		t.Errorf("pull result = %+v, want identical+skip", pulled)
	}
	data, err := os.ReadFile(filepath.Join(fx.localRoot, "diff.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "remote v1\nline\n" {
		t.Errorf("local after pull = %q, want remote content", data)
	}

	// Out-of-range section.
	rec = authed(t, srv, http.MethodPost, "/api/jobs/"+id+"/plan/big.txt/pull", `{"section":99999}`)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("bad section = %d, want 400", rec.Code)
	}

	// Keys containing slashes travel escaped in the path.
	rec = authed(t, srv, http.MethodGet, "/api/jobs/"+id+"/plan/sub%2Fnested.txt/diff", "")
	if rec.Code != http.StatusOK {
		t.Errorf("escaped key diff = %d (%s), want 200", rec.Code, rec.Body.String())
	}
}

func getSummary(t *testing.T, srv *Server, id string) map[string]any {
	t.Helper()
	rec := authed(t, srv, http.MethodGet, "/api/jobs/"+id+"/summary", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("summary = %d (%s)", rec.Code, rec.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	return body
}

func TestSyncSummaryExecuteStale(t *testing.T) {
	fx := setupSyncFixture(t)
	srv := syncTestServer(t, fx)
	withFakeDial(t, fx.remote)

	id := startSyncScan(t, srv, `{"kind":"sync-scan","project_id":"p1"}`)
	waitJobStatus(t, srv, id, JobDone, 10*time.Second)

	summary := getSummary(t, srv, id)
	counts, _ := summary["counts"].(map[string]any)
	if counts["upload"] != float64(3) || counts["download"] != float64(1) {
		t.Errorf("counts = %v, want upload=3 download=1", counts)
	}
	if dels, _ := summary["deletes"].([]any); len(dels) != 0 {
		t.Errorf("deletes = %v, want none", dels)
	}
	if _, ok := summary["bytes"]; !ok {
		t.Error("summary missing bytes")
	}

	// Drift the local file after the scan: execute must refuse with 409.
	writeFile(t, filepath.Join(fx.localRoot, "localonly.txt"), "mine changed\n")
	rec := authed(t, srv, http.MethodPost, "/api/jobs/"+id+"/execute", "")
	if rec.Code != http.StatusConflict {
		t.Fatalf("stale execute = %d (%s), want 409", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "localonly.txt") {
		t.Errorf("stale body names no file: %s", rec.Body.String())
	}

	rec = authed(t, srv, http.MethodPost, "/api/jobs/"+id+"/execute?force=1", "")
	if rec.Code != http.StatusAccepted {
		t.Fatalf("force execute = %d (%s), want 202", rec.Code, rec.Body.String())
	}
	waitJobStatus(t, srv, id, JobDone, 15*time.Second)

	// Uploads landed remotely, the download landed locally.
	fx.remote.mu.Lock()
	gotRemote := string(fx.remote.files["/remote/localonly.txt"])
	fx.remote.mu.Unlock()
	if gotRemote != "mine changed\n" {
		t.Errorf("remote localonly = %q", gotRemote)
	}
	data, err := os.ReadFile(filepath.Join(fx.localRoot, "remoteonly.txt"))
	if err != nil || string(data) != "from server\n" {
		t.Errorf("local remoteonly = %q, err %v", data, err)
	}
	dones := jobEvents(t, srv, id, "file-done")
	if len(dones) < 4 {
		t.Errorf("file-done events = %d, want >= 4", len(dones))
	}
	for _, ev := range dones {
		if strings.Contains(ev.Message, `"error":"`) && !strings.Contains(ev.Message, `"error":""`) {
			t.Errorf("unexpected file error: %s", ev.Message)
		}
	}
}

func TestSyncRetrySubset(t *testing.T) {
	fx := setupSyncFixture(t)
	srv := syncTestServer(t, fx)
	withFakeDial(t, fx.remote)
	fx.remote.failWrite["/remote/localonly.txt"] = true

	id := startSyncScan(t, srv, `{"kind":"sync-scan","project_id":"p1"}`)
	waitJobStatus(t, srv, id, JobDone, 10*time.Second)
	rec := authed(t, srv, http.MethodPost, "/api/jobs/"+id+"/execute", "")
	if rec.Code != http.StatusAccepted {
		t.Fatalf("execute = %d (%s)", rec.Code, rec.Body.String())
	}
	waitJobStatus(t, srv, id, JobError, 15*time.Second)

	summary := getSummary(t, srv, id)
	failed, _ := summary["failed"].([]any)
	if len(failed) != 1 {
		t.Fatalf("failed = %v, want exactly localonly.txt", summary["failed"])
	}

	// Fix the transport, then retry just the failed subset as a new job.
	fx.remote.mu.Lock()
	delete(fx.remote.failWrite, "/remote/localonly.txt")
	fx.remote.mu.Unlock()
	rec = authed(t, srv, http.MethodPost, "/api/jobs",
		`{"kind":"sync-retry","from_job":"`+id+`"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("retry create = %d (%s)", rec.Code, rec.Body.String())
	}
	retryID := jobIDOf(t, rec.Body.Bytes())
	if retryID == id {
		t.Fatal("retry must be a new job")
	}
	waitJobStatus(t, srv, retryID, JobDone, 15*time.Second)
	fx.remote.mu.Lock()
	gotRemote := string(fx.remote.files["/remote/localonly.txt"])
	fx.remote.mu.Unlock()
	if gotRemote != "mine\n" {
		t.Errorf("remote localonly after retry = %q", gotRemote)
	}
	deploys := jobEvents(t, srv, retryID, "deploy-done")
	if len(deploys) != 1 || !strings.Contains(deploys[0].Message, `"total":1`) {
		t.Errorf("retry deploy-done = %+v, want total 1", deploys)
	}

	// Nothing left to retry.
	rec = authed(t, srv, http.MethodPost, "/api/jobs",
		`{"kind":"sync-retry","from_job":"`+retryID+`"}`)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("empty retry = %d, want 400", rec.Code)
	}
	rec = authed(t, srv, http.MethodPost, "/api/jobs", `{"kind":"sync-retry","from_job":"nope"}`)
	if rec.Code != http.StatusNotFound {
		t.Errorf("unknown retry source = %d, want 404", rec.Code)
	}
}

func TestSyncCancelScan(t *testing.T) {
	fx := setupSyncFixture(t)
	srv := syncTestServer(t, fx)
	withFakeDial(t, fx.remote)
	fx.remote.blockIO = true

	id := startSyncScan(t, srv, `{"kind":"sync-scan","project_id":"p1"}`)
	waitJobStatus(t, srv, id, JobRunning, 5*time.Second)
	rec := authed(t, srv, http.MethodPost, "/api/jobs/"+id+"/cancel", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("cancel = %d (%s)", rec.Code, rec.Body.String())
	}
	snap := waitJobStatus(t, srv, id, JobCanceled, 10*time.Second)
	if snap.Status != JobCanceled {
		t.Fatalf("status = %s, want canceled", snap.Status)
	}
}

func TestSyncCancelExecute(t *testing.T) {
	fx := setupSyncFixture(t)
	srv := syncTestServer(t, fx)
	withFakeDial(t, fx.remote)
	big := make([]byte, 3<<20)
	for i := range big {
		big[i] = byte('a' + i%26)
	}
	fx.remote.addFile("/remote/bigremote.bin", big, time.Now())
	fx.remote.slowRead["/remote/bigremote.bin"] = true

	id := startSyncScan(t, srv, `{"kind":"sync-scan","project_id":"p1"}`)
	waitJobStatus(t, srv, id, JobDone, 10*time.Second)
	rec := authed(t, srv, http.MethodPost, "/api/jobs/"+id+"/execute", "")
	if rec.Code != http.StatusAccepted {
		t.Fatalf("execute = %d (%s)", rec.Code, rec.Body.String())
	}
	time.Sleep(300 * time.Millisecond)
	rec = authed(t, srv, http.MethodPost, "/api/jobs/"+id+"/cancel", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("cancel = %d (%s)", rec.Code, rec.Body.String())
	}
	waitJobStatus(t, srv, id, JobCanceled, 15*time.Second)
}

func TestSyncAuthGates(t *testing.T) {
	fx := setupSyncFixture(t)
	srv := syncTestServer(t, fx)
	withFakeDial(t, fx.remote)

	id := startSyncScan(t, srv, `{"kind":"sync-scan","project_id":"p1"}`)
	waitJobStatus(t, srv, id, JobDone, 10*time.Second)

	gets := []string{
		"/api/projects/p1/tree",
		"/api/projects/p1/git-changes",
		"/api/jobs/" + id + "/plan",
		"/api/jobs/" + id + "/plan/diff.txt/diff",
		"/api/jobs/" + id + "/summary",
	}
	for _, target := range gets {
		if rec := unauthed(t, srv, http.MethodGet, target, ""); rec.Code != http.StatusUnauthorized {
			t.Errorf("GET %s unauthed = %d, want 401", target, rec.Code)
		}
		if rec := authed(t, srv, http.MethodGet, target, ""); rec.Code == http.StatusUnauthorized || rec.Code == http.StatusForbidden {
			t.Errorf("GET %s authed = %d, want allowed", target, rec.Code)
		}
	}
	muts := []struct{ method, target, body string }{
		{http.MethodPost, "/api/projects/p1/search", `{"query":"same"}`},
		{http.MethodPost, "/api/jobs", `{"kind":"sync-scan","project_id":"p1"}`},
		{http.MethodPatch, "/api/jobs/" + id + "/plan", `{"key":"diff.txt","action":"skip"}`},
		{http.MethodPost, "/api/jobs/" + id + "/plan/skip-all", ""},
		{http.MethodPost, "/api/jobs/" + id + "/plan/ignore", `{"key":"diff.txt"}`},
		{http.MethodPost, "/api/jobs/" + id + "/plan/diff.txt/pull", `{"section":0}`},
		{http.MethodPost, "/api/jobs/" + id + "/execute", ""},
	}
	for _, m := range muts {
		if rec := unauthed(t, srv, m.method, m.target, m.body); rec.Code != http.StatusUnauthorized {
			t.Errorf("%s %s unauthed = %d, want 401", m.method, m.target, rec.Code)
		}
		if rec := noCSRF(t, srv, m.method, m.target, m.body); rec.Code != http.StatusForbidden {
			t.Errorf("%s %s no-csrf = %d, want 403", m.method, m.target, rec.Code)
		}
	}

	// The input round-trip is gated too (needs its own paused job).
	fx2 := setupSyncFixture(t)
	srv2 := syncTestServer(t, fx2)
	withFakeDial(t, fx2.remote)
	fx2.remote.needAuth = true
	fx2.remote.wantPass = "s3cr3t"
	id2 := startSyncScan(t, srv2, `{"kind":"sync-scan","project_id":"p1"}`)
	req := waitNeedsInput(t, srv2, id2)
	target := "/api/jobs/" + id2 + "/input"
	if rec := unauthed(t, srv2, http.MethodPost, target,
		`{"input_id":"`+req.ID+`","value":"s3cr3t"}`); rec.Code != http.StatusUnauthorized {
		t.Errorf("POST input unauthed = %d, want 401", rec.Code)
	}
	if rec := noCSRF(t, srv2, http.MethodPost, target,
		`{"input_id":"`+req.ID+`","value":"s3cr3t"}`); rec.Code != http.StatusForbidden {
		t.Errorf("POST input no-csrf = %d, want 403", rec.Code)
	}
	// Non-sync jobs answer 404 on sync routes.
	echoRec := authed(t, srv, http.MethodPost, "/api/jobs", `{"kind":"echo","message":"hi"}`)
	echoID := jobIDOf(t, echoRec.Body.Bytes())
	waitJobTerminal(t, srv, echoID, 5*time.Second)
	for _, target := range []string{
		"/api/jobs/" + echoID + "/plan", "/api/jobs/" + echoID + "/summary",
	} {
		if rec := authed(t, srv, http.MethodGet, target, ""); rec.Code != http.StatusNotFound {
			t.Errorf("GET %s on echo job = %d, want 404", target, rec.Code)
		}
	}
}
