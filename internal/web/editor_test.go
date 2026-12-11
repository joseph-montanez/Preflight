// Phase 6 editor tests: local read/save with guards, stale 409 + force,
// path-escape 400s, remote read/save/conflict/force over a fake
// transport, staging-rename use, and 401/CSRF gates on every new route.
package web

import (
	"encoding/json"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"preflight/internal/config"
	"preflight/internal/domain"
	"preflight/internal/remote"
	"preflight/internal/remote/sftpclient"
)

// editRemote is the fakeRemote plus staging-rename and mtime-stamp
// recording, so the tests prove which write path the editor took.
type editRemote struct {
	*fakeRemote
	renames      [][2]string
	chtimesCalls int
}

// withEditDial routes every browse connection at one shared editRemote.
func withEditDial(t *testing.T, fr *editRemote) {
	t.Helper()
	old := syncDial
	syncDial = func(account config.Account, secret remote.SecretPrompt, hk sftpclient.HostKeyPrompt) (domain.RemoteClient, error) {
		fr.mu.Lock()
		fr.secret = secret
		fr.hostKey = hk
		fr.mu.Unlock()
		return fr, nil
	}
	t.Cleanup(func() { syncDial = old })
}

func (e *editRemote) Rename(oldPath, newPath string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.renames = append(e.renames, [2]string{oldPath, newPath})
	data, ok := e.files[oldPath]
	if !ok {
		return fs.ErrNotExist
	}
	e.files[newPath] = data
	if m, ok := e.mtimes[oldPath]; ok {
		e.mtimes[newPath] = m
		delete(e.mtimes, oldPath)
	}
	delete(e.files, oldPath)
	if d := path.Dir(newPath); d != "" {
		e.dirs[d] = true
	}
	return nil
}

func (e *editRemote) Chtimes(_ string, _, _ time.Time) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.chtimesCalls++
	return nil
}

// editFile decodes one editor GET body.
func editFile(t *testing.T, body []byte) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

// editAuthedPUT issues an authed PUT with a JSON body.
func editAuthedPUT(t *testing.T, srv *Server, target string, payload string) *httptest.ResponseRecorder {
	t.Helper()
	return authed(t, srv, http.MethodPut, target, payload)
}

func TestLocalFileReadSave(t *testing.T) {
	fx := setupSyncFixture(t)
	srv := syncTestServer(t, fx)

	rec := authed(t, srv, http.MethodGet, "/api/files/local?project_id=p1&path=same.txt", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET local = %d (%s), want 200", rec.Code, rec.Body.String())
	}
	got := editFile(t, rec.Body.Bytes())
	if got["content"] != "hello\n" {
		t.Errorf("content = %q, want %q", got["content"], "hello\n")
	}
	if got["truncated"] != false {
		t.Errorf("truncated = %v, want false", got["truncated"])
	}
	size, _ := got["size"].(float64)
	mtime, _ := got["mtime"].(string)
	if size == 0 || mtime == "" {
		t.Fatalf("size/mtime missing: %v", got)
	}

	// Narrow the mode, then save: the write must preserve the bits and
	// leave no staging temp behind.
	abs := filepath.Join(fx.localRoot, "same.txt")
	if err := os.Chmod(abs, 0o600); err != nil {
		t.Fatal(err)
	}
	putBody := `{"path":"same.txt","project_id":"p1","content":"edited\n","base_mtime":"` + mtime + `"}`
	rec = editAuthedPUT(t, srv, "/api/files/local", putBody)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT local = %d (%s), want 200", rec.Code, rec.Body.String())
	}
	if runtime.GOOS != "windows" {
		if fi, err := os.Stat(abs); err != nil || fi.Mode().Perm() != 0o600 {
			t.Fatalf("mode = %v, %v; want 0600 preserved", fi.Mode(), err)
		}
	}
	data, err := os.ReadFile(abs)
	if err != nil || string(data) != "edited\n" {
		t.Fatalf("disk content = %q, %v; want edited", data, err)
	}
	leftovers, _ := filepath.Glob(filepath.Join(fx.localRoot, ".preflight-edit-*"))
	if len(leftovers) != 0 {
		t.Errorf("staging leftovers: %v", leftovers)
	}

	// Absolute server path inside the project root works too.
	rec = authed(t, srv, http.MethodGet, "/api/files/local?project_id=p1&path="+url.QueryEscape(abs), "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET local abs = %d (%s), want 200", rec.Code, rec.Body.String())
	}
	// Absolute path without a project is allowed when it sits inside a
	// project root (Manage-adjacent flow).
	rec = authed(t, srv, http.MethodGet, "/api/files/local?path="+url.QueryEscape(abs), "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET local abs no-project = %d (%s), want 200", rec.Code, rec.Body.String())
	}
}

func TestLocalFileGuards(t *testing.T) {
	fx := setupSyncFixture(t)
	srv := syncTestServer(t, fx)

	// Oversize: 413 with the size.
	big := make([]byte, editorMaxBytes+1)
	for i := range big {
		big[i] = 'a'
	}
	writeFile(t, filepath.Join(fx.localRoot, "huge.txt"), string(big))
	rec := authed(t, srv, http.MethodGet, "/api/files/local?project_id=p1&path=huge.txt", "")
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("GET huge = %d (%s), want 413", rec.Code, rec.Body.String())
	}
	if editFile(t, rec.Body.Bytes())["size"] == nil {
		t.Error("413 body must carry size")
	}

	// Binary: 415.
	writeFile(t, filepath.Join(fx.localRoot, "bin.dat"), "hi\x00there")
	rec = authed(t, srv, http.MethodGet, "/api/files/local?project_id=p1&path=bin.dat", "")
	if rec.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("GET binary = %d (%s), want 415", rec.Code, rec.Body.String())
	}

	// Directory: 400.
	rec = authed(t, srv, http.MethodGet, "/api/files/local?project_id=p1&path=sub", "")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("GET dir = %d (%s), want 400", rec.Code, rec.Body.String())
	}

	// Missing: 404.
	rec = authed(t, srv, http.MethodGet, "/api/files/local?project_id=p1&path=nope.txt", "")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("GET missing = %d (%s), want 404", rec.Code, rec.Body.String())
	}
}

func TestLocalFileStaleThenForce(t *testing.T) {
	fx := setupSyncFixture(t)
	srv := syncTestServer(t, fx)

	rec := authed(t, srv, http.MethodGet, "/api/files/local?project_id=p1&path=diff.txt", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET = %d", rec.Code)
	}
	base := editFile(t, rec.Body.Bytes())["mtime"].(string)

	// Drift the file on disk with a visibly newer mtime.
	abs := filepath.Join(fx.localRoot, "diff.txt")
	if err := os.WriteFile(abs, []byte("someone else\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(abs, time.Now(), time.Now().Add(2*time.Second)); err != nil {
		t.Fatal(err)
	}

	rec = editAuthedPUT(t, srv, "/api/files/local",
		`{"path":"diff.txt","project_id":"p1","content":"mine\n","base_mtime":"`+base+`"}`)
	if rec.Code != http.StatusConflict {
		t.Fatalf("stale PUT = %d (%s), want 409", rec.Code, rec.Body.String())
	}
	conflict := editFile(t, rec.Body.Bytes())
	if conflict["size"] == nil || conflict["mtime"] == nil {
		t.Errorf("409 body must carry size+mtime: %v", conflict)
	}

	rec = editAuthedPUT(t, srv, "/api/files/local",
		`{"path":"diff.txt","project_id":"p1","content":"mine\n","base_mtime":"`+base+`","force":true}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("force PUT = %d (%s), want 200", rec.Code, rec.Body.String())
	}
	data, _ := os.ReadFile(abs)
	if string(data) != "mine\n" {
		t.Errorf("disk = %q, want mine", data)
	}
}

func TestLocalFilePathEscape(t *testing.T) {
	fx := setupSyncFixture(t)
	srv := syncTestServer(t, fx)
	outside := t.TempDir()
	outsideFile := filepath.Join(outside, "evil.txt")
	writeFile(t, outsideFile, "evil\n")

	// Relative escape with a project.
	rec := authed(t, srv, http.MethodGet, "/api/files/local?project_id=p1&path=../evil.txt", "")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("relative escape = %d, want 400", rec.Code)
	}
	// Absolute path outside the project root with a project.
	rec = authed(t, srv, http.MethodGet, "/api/files/local?project_id=p1&path="+url.QueryEscape(outsideFile), "")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("abs outside project = %d, want 400", rec.Code)
	}
	// Relative path without a project.
	rec = authed(t, srv, http.MethodGet, "/api/files/local?path=diff.txt", "")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("relative no-project = %d, want 400", rec.Code)
	}
	// Unknown project.
	rec = authed(t, srv, http.MethodGet, "/api/files/local?project_id=nope&path=x.txt", "")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("unknown project = %d, want 404", rec.Code)
	}
}

func TestRemoteFileReadSaveConflictForce(t *testing.T) {
	fx := setupSyncFixture(t)
	srv := syncTestServer(t, fx)
	fr := &editRemote{fakeRemote: fx.remote}
	withEditDial(t, fr)

	rec := authed(t, srv, http.MethodGet, "/api/projects/p1/remote-file?path=/remote/diff.txt", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET remote = %d (%s), want 200", rec.Code, rec.Body.String())
	}
	got := editFile(t, rec.Body.Bytes())
	if got["content"] != "remote v1\nline\n" {
		t.Errorf("content = %q", got["content"])
	}
	baseHash, _ := got["hash"].(string)
	if baseHash == "" {
		t.Fatal("GET must carry hash")
	}

	// Drift the remote file, then save on the stale base: 409 carries
	// the current size/mtime for the client warning.
	fx.remote.addFile("/remote/diff.txt", []byte("drifted\n"), time.Now())
	rec = authed(t, srv, http.MethodPut, "/api/projects/p1/remote-file",
		`{"path":"/remote/diff.txt","content":"mine\n","base_hash":"`+baseHash+`"}`)
	if rec.Code != http.StatusConflict {
		t.Fatalf("stale PUT = %d (%s), want 409", rec.Code, rec.Body.String())
	}
	conflict := editFile(t, rec.Body.Bytes())
	if conflict["size"] == nil || conflict["mtime"] == nil {
		t.Errorf("409 body must carry size+mtime: %v", conflict)
	}

	// Forced save stages through tmp + rename and lands on disk.
	rec = authed(t, srv, http.MethodPut, "/api/projects/p1/remote-file",
		`{"path":"/remote/diff.txt","content":"mine\n","base_hash":"`+baseHash+`","force":true}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("force PUT = %d (%s), want 200", rec.Code, rec.Body.String())
	}
	if len(fr.renames) == 0 {
		t.Fatal("no staging rename recorded")
	}
	last := fr.renames[len(fr.renames)-1]
	if last[0] != "/remote/diff.txt.preflight-tmp" || last[1] != "/remote/diff.txt" {
		t.Errorf("rename = %v, want tmp -> dest", last)
	}
	for _, w := range fr.writes {
		if w == "/remote/diff.txt" {
			t.Errorf("direct write to dest bypassed staging: %v", fr.writes)
		}
	}
	if fr.chtimesCalls == 0 {
		t.Error("expected a best-effort mtime stamp after upload")
	}
	rec = authed(t, srv, http.MethodGet, "/api/projects/p1/remote-file?path=/remote/diff.txt", "")
	if rec.Code != http.StatusOK || editFile(t, rec.Body.Bytes())["content"] != "mine\n" {
		t.Fatalf("round-trip = %d (%s)", rec.Code, rec.Body.String())
	}
}

func TestRemoteFileGuards(t *testing.T) {
	fx := setupSyncFixture(t)
	srv := syncTestServer(t, fx)
	fr := &editRemote{fakeRemote: fx.remote}
	withEditDial(t, fr)

	// Directory.
	rec := authed(t, srv, http.MethodGet, "/api/projects/p1/remote-file?path=/remote", "")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("GET dir = %d (%s), want 400", rec.Code, rec.Body.String())
	}
	// Non-absolute.
	rec = authed(t, srv, http.MethodGet, "/api/projects/p1/remote-file?path=rel.txt", "")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("GET rel = %d, want 400", rec.Code)
	}
	// Oversize.
	big := make([]byte, editorMaxBytes+1)
	for i := range big {
		big[i] = 'b'
	}
	fx.remote.addFile("/remote/big.bin", big, time.Now())
	rec = authed(t, srv, http.MethodGet, "/api/projects/p1/remote-file?path=/remote/big.bin", "")
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("GET huge = %d (%s), want 413", rec.Code, rec.Body.String())
	}
	// Binary.
	fx.remote.addFile("/remote/bin.dat", []byte("ab\x00cd"), time.Now())
	rec = authed(t, srv, http.MethodGet, "/api/projects/p1/remote-file?path=/remote/bin.dat", "")
	if rec.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("GET binary = %d (%s), want 415", rec.Code, rec.Body.String())
	}

	// Fail-closed 503 when the stored credentials cannot cover a session.
	// A fresh server (empty browse pool) proves the dial — not a cached
	// connection — fails closed.
	srv503 := syncTestServer(t, fx)
	old := syncDial
	syncDial = func(_ config.Account, _ remote.SecretPrompt, _ sftpclient.HostKeyPrompt) (domain.RemoteClient, error) {
		return nil, errBrowseNoSecret
	}
	t.Cleanup(func() { syncDial = old })
	rec = authed(t, srv503, http.MethodGet, "/api/projects/p1/remote-file?path=/remote/same.txt", "")
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("GET no-secret = %d, want 503", rec.Code)
	}
	rec = authed(t, srv503, http.MethodPut, "/api/projects/p1/remote-file",
		`{"path":"/remote/same.txt","content":"x\n"}`)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("PUT no-secret = %d, want 503", rec.Code)
	}
}

func TestRemoteFileDirectWriteWithoutRename(t *testing.T) {
	fx := setupSyncFixture(t)
	srv := syncTestServer(t, fx)
	withFakeDial(t, fx.remote) // plain fake: no RenameCapable

	rec := authed(t, srv, http.MethodGet, "/api/projects/p1/remote-file?path=/remote/same.txt", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET = %d", rec.Code)
	}
	base := editFile(t, rec.Body.Bytes())["hash"].(string)
	rec = authed(t, srv, http.MethodPut, "/api/projects/p1/remote-file",
		`{"path":"/remote/same.txt","content":"direct\n","base_hash":"`+base+`"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT = %d (%s), want 200", rec.Code, rec.Body.String())
	}
	fx.remote.mu.Lock()
	defer fx.remote.mu.Unlock()
	if string(fx.remote.files["/remote/same.txt"]) != "direct\n" {
		t.Errorf("disk = %q, want direct", fx.remote.files["/remote/same.txt"])
	}
}

func TestEditorAuthCSRF(t *testing.T) {
	fx := setupSyncFixture(t)
	srv := syncTestServer(t, fx)

	// No session anywhere: 401.
	for _, target := range []struct{ method, path string }{
		{http.MethodGet, "/api/files/local?path=x.txt"},
		{http.MethodPut, "/api/files/local"},
		{http.MethodGet, "/api/projects/p1/remote-file?path=/x.txt"},
		{http.MethodPut, "/api/projects/p1/remote-file"},
	} {
		req := httptest.NewRequest(target.method, target.path,
			strings.NewReader(func() string {
				if target.method == http.MethodPut {
					return `{}`
				}
				return ""
			}()))
		rec := httptest.NewRecorder()
		srv.mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("%s %s without session = %d, want 401", target.method, target.path, rec.Code)
		}
	}

	// Session without CSRF on PUT: 403. GET stays open.
	lr := httptest.NewRequest(http.MethodPost, "/api/login", strings.NewReader(`{"token":"test-token"}`))
	lw := httptest.NewRecorder()
	srv.mux.ServeHTTP(lw, lr)
	cookie := ""
	for _, c := range lw.Result().Cookies() {
		if c.Name == sessionCookieName {
			cookie = c.Name + "=" + c.Value
		}
	}
	if cookie == "" {
		t.Fatal("login setup failed")
	}
	nocsrf := func(method, target, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, target, strings.NewReader(body))
		req.Header.Set("Cookie", cookie)
		rec := httptest.NewRecorder()
		srv.mux.ServeHTTP(rec, req)
		return rec
	}
	if rec := nocsrf(http.MethodPut, "/api/files/local", `{"path":"x"}`); rec.Code != http.StatusForbidden {
		t.Errorf("PUT local without csrf = %d, want 403", rec.Code)
	}
	if rec := nocsrf(http.MethodPut, "/api/projects/p1/remote-file", `{"path":"/x"}`); rec.Code != http.StatusForbidden {
		t.Errorf("PUT remote without csrf = %d, want 403", rec.Code)
	}
	if rec := nocsrf(http.MethodGet, "/api/files/local?path="+url.QueryEscape(filepath.Join(fx.localRoot, "same.txt")), ""); rec.Code != http.StatusOK {
		t.Errorf("GET local without csrf = %d, want 200", rec.Code)
	}
}
