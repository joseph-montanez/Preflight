package web

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"preflight/internal/config"
	"preflight/internal/domain"
	"preflight/internal/remote"
	"preflight/internal/remote/sftpclient"
)

// manageTestServer builds a server over a temp config dir with one
// sftp key account (a1), one project (p1 on a1) and one task (t1 on a1).
func manageTestServer(t *testing.T) *Server {
	t.Helper()
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	body := `accounts:
  - id: a1
    name: Main Box
    protocol: sftp
    host: ssh.example.com
    port: 22
    auth: {type: key, username: deploy, key_path: ~/.ssh/id_test}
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
`
	if err := os.WriteFile(cfgPath, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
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

// manageCall issues an authed request with an optional JSON payload and
// decodes the JSON response body.
func manageCall(t *testing.T, srv *Server, method, target string, payload any) (int, map[string]any) {
	t.Helper()
	var bodyStr string
	if payload != nil {
		raw, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		bodyStr = string(raw)
	}
	rec := authed(t, srv, method, target, bodyStr)
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("%s %s: bad json %q: %v", method, target, rec.Body.String(), err)
	}
	return rec.Code, out
}

// manageRawCall issues an authed request and returns the raw recorder
// for no-leak assertions on the exact bytes.
func manageRawCall(t *testing.T, srv *Server, method, target string, payload any) *httptest.ResponseRecorder {
	t.Helper()
	var bodyStr string
	if payload != nil {
		raw, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		bodyStr = string(raw)
	}
	return authed(t, srv, method, target, bodyStr)
}

func manageMTime(t *testing.T, srv *Server, target string) string {
	t.Helper()
	code, out := manageCall(t, srv, http.MethodGet, target, nil)
	if code != http.StatusOK {
		t.Fatalf("GET %s: status %d", target, code)
	}
	mt, _ := out["mtime"].(string)
	if mt == "" {
		t.Fatalf("GET %s: empty mtime", target)
	}
	return mt
}

func TestManageAccountCRUD(t *testing.T) {
	srv := manageTestServer(t)

	// List: ordered, full shape, has_* false, references.
	code, out := manageCall(t, srv, http.MethodGet, "/api/manage/accounts", nil)
	if code != http.StatusOK {
		t.Fatalf("list: status %d", code)
	}
	items, _ := out["items"].([]any)
	if len(items) != 1 {
		t.Fatalf("list: got %d items", len(items))
	}
	first, _ := items[0].(map[string]any)
	if first["host"] != "ssh.example.com" {
		t.Fatalf("list: host %v", first["host"])
	}
	auth, _ := first["auth"].(map[string]any)
	if auth["key_path"] != "~/.ssh/id_test" && !strings.Contains(auth["key_path"].(string), "id_test") {
		t.Fatalf("list: key_path %v", auth["key_path"])
	}
	if first["has_password"] != false || first["has_passphrase"] != false {
		t.Fatalf("list: has_secret flags %v", first)
	}
	refs, _ := first["referenced_by"].([]any)
	found := false
	for _, r := range refs {
		if r == "p1" {
			found = true
		}
	}
	if !found {
		t.Fatalf("list: referenced_by missing p1: %v", refs)
	}
	mtime := out["mtime"].(string)

	// Create with port defaulting (0 -> 22 for sftp).
	code, out = manageCall(t, srv, http.MethodPost, "/api/manage/accounts", map[string]any{
		"account": map[string]any{
			"id": "a2", "name": "FTP Box", "protocol": "ftp",
			"host": "ftp.example.com", "port": 0,
			"auth": map[string]any{"type": "password", "username": "ftpuser"},
		},
		"base_mtime": mtime,
	})
	if code != http.StatusOK && code != http.StatusCreated {
		t.Fatalf("create: status %d (%v)", code, out)
	}
	item, _ := out["item"].(map[string]any)
	if item["port"] != float64(21) {
		t.Fatalf("create: default port %v", item["port"])
	}
	mtime2, _ := out["mtime"].(string)
	if mtime2 == "" {
		t.Fatal("create: empty mtime")
	}

	// Duplicate id.
	code, _ = manageCall(t, srv, http.MethodPost, "/api/manage/accounts", map[string]any{
		"account":    map[string]any{"id": "a2", "protocol": "sftp", "host": "h", "auth": map[string]any{"type": "agent", "username": "u"}},
		"base_mtime": mtime2,
	})
	if code != http.StatusBadRequest {
		t.Fatalf("duplicate: status %d", code)
	}

	// Validation failures.
	for name, acct := range map[string]any{
		"bad-protocol": map[string]any{"id": "x1", "protocol": "telnet", "host": "h", "port": 23, "auth": map[string]any{"type": "agent", "username": "u"}},
		"key-no-path":  map[string]any{"id": "x2", "protocol": "sftp", "host": "h", "port": 22, "auth": map[string]any{"type": "key", "username": "u"}},
		"no-username":  map[string]any{"id": "x3", "protocol": "sftp", "host": "h", "port": 22, "auth": map[string]any{"type": "password", "username": ""}},
	} {
		code, out := manageCall(t, srv, http.MethodPost, "/api/manage/accounts", map[string]any{"account": acct, "base_mtime": mtime2})
		if code != http.StatusBadRequest {
			t.Fatalf("%s: status %d (%v)", name, code, out)
		}
	}
	// keepalive out of range + TLS-on-sftp rejected.
	code, _ = manageCall(t, srv, http.MethodPost, "/api/manage/accounts", map[string]any{
		"account": map[string]any{"id": "x4", "protocol": "sftp", "host": "h", "port": 22,
			"keepalive_interval": 5, "auth": map[string]any{"type": "agent", "username": "u"}},
		"base_mtime": mtime2,
	})
	if code != http.StatusBadRequest {
		t.Fatalf("keepalive: status %d", code)
	}
	code, _ = manageCall(t, srv, http.MethodPost, "/api/manage/accounts", map[string]any{
		"account": map[string]any{"id": "x5", "protocol": "sftp", "host": "h", "port": 22,
			"tls_mode": "implicit", "auth": map[string]any{"type": "agent", "username": "u"}},
		"base_mtime": mtime2,
	})
	if code != http.StatusBadRequest {
		t.Fatalf("tls: status %d", code)
	}

	// Update + rename rejection.
	code, out = manageCall(t, srv, http.MethodPut, "/api/manage/accounts/a2", map[string]any{
		"account": map[string]any{"id": "a2", "protocol": "ftp", "host": "ftp2.example.com", "port": 21,
			"auth": map[string]any{"type": "password", "username": "ftpuser"}},
		"base_mtime": mtime2,
	})
	if code != http.StatusOK {
		t.Fatalf("update: status %d (%v)", code, out)
	}
	mtime3, _ := out["mtime"].(string)
	code, _ = manageCall(t, srv, http.MethodPut, "/api/manage/accounts/a2", map[string]any{
		"account": map[string]any{"id": "zz", "protocol": "ftp", "host": "h", "port": 21,
			"auth": map[string]any{"type": "password", "username": "u"}},
		"base_mtime": mtime3,
	})
	if code != http.StatusBadRequest {
		t.Fatalf("rename: status %d", code)
	}

	// Stale base_mtime after an intervening write.
	code, _ = manageCall(t, srv, http.MethodPut, "/api/manage/accounts/a2", map[string]any{
		"account": map[string]any{"id": "a2", "protocol": "ftp", "host": "stale.example.com", "port": 21,
			"auth": map[string]any{"type": "password", "username": "ftpuser"}},
		"base_mtime": mtime2,
	})
	if code != http.StatusConflict {
		t.Fatalf("stale: status %d", code)
	}
}

func TestManageProjectTaskCRUD(t *testing.T) {
	srv := manageTestServer(t)
	mtime := manageMTime(t, srv, "/api/manage/projects")

	// Project list carries full fields.
	code, out := manageCall(t, srv, http.MethodGet, "/api/manage/projects", nil)
	if code != http.StatusOK {
		t.Fatalf("list: status %d", code)
	}
	items, _ := out["items"].([]any)
	if len(items) != 1 {
		t.Fatalf("list: %d items", len(items))
	}
	first, _ := items[0].(map[string]any)
	if first["local_root"] != "/tmp/api-backend" || first["default_diff_mode"] != "text" {
		t.Fatalf("list: fields %v", first)
	}

	// Create with exclusions normalization ("a, b\nc" -> 3 entries).
	code, out = manageCall(t, srv, http.MethodPost, "/api/manage/projects", map[string]any{
		"project": map[string]any{
			"id": "p2", "account_id": "a1", "local_root": "/tmp/p2",
			"remote_root": "/srv/p2", "default_diff_mode": "size",
			"exclusions": []string{"a, b", "c"},
		},
		"base_mtime": mtime,
	})
	if code != http.StatusOK && code != http.StatusCreated {
		t.Fatalf("create: status %d (%v)", code, out)
	}
	item, _ := out["item"].(map[string]any)
	excl, _ := item["exclusions"].([]any)
	if len(excl) != 3 {
		t.Fatalf("exclusions normalized: %v", item["exclusions"])
	}
	mtime2, _ := out["mtime"].(string)

	// Overlapping mappings rejected (non-root pair; ValidatePathMappings
	// permits a root mapping alongside sub mappings, mirroring the TUI).
	code, _ = manageCall(t, srv, http.MethodPost, "/api/manage/projects", map[string]any{
		"project": map[string]any{
			"id": "p3", "account_id": "a1", "local_root": "/tmp/p3",
			"path_mappings": []any{
				map[string]any{"local_path": "sub", "remote_path": "/a"},
				map[string]any{"local_path": "sub/nested", "remote_path": "/b"},
			},
		},
		"base_mtime": mtime2,
	})
	if code != http.StatusBadRequest {
		t.Fatalf("overlap: status %d", code)
	}
	// Unknown account + bad diff mode rejected.
	code, _ = manageCall(t, srv, http.MethodPost, "/api/manage/projects", map[string]any{
		"project":    map[string]any{"id": "p4", "account_id": "nope", "local_root": "/tmp/p4", "remote_root": "/r"},
		"base_mtime": mtime2,
	})
	if code != http.StatusBadRequest {
		t.Fatalf("unknown account: status %d", code)
	}
	code, _ = manageCall(t, srv, http.MethodPost, "/api/manage/projects", map[string]any{
		"project":    map[string]any{"id": "p5", "account_id": "a1", "local_root": "/tmp/p5", "remote_root": "/r", "default_diff_mode": "fuzzy"},
		"base_mtime": mtime2,
	})
	if code != http.StatusBadRequest {
		t.Fatalf("diff mode: status %d", code)
	}

	// Tasks: list full steps, then create failures and success.
	code, out = manageCall(t, srv, http.MethodGet, "/api/manage/tasks", nil)
	if code != http.StatusOK || len(out["items"].([]any)) != 1 {
		t.Fatalf("tasks list: %d (%v)", code, out)
	}
	tmtime := out["mtime"].(string)
	// Upload step without remote rejected.
	code, _ = manageCall(t, srv, http.MethodPost, "/api/manage/tasks", map[string]any{
		"task": map[string]any{"id": "t2", "steps": []any{
			map[string]any{"account_id": "a1", "upload": "/tmp/f"},
		}},
		"base_mtime": tmtime,
	})
	if code != http.StatusBadRequest {
		t.Fatalf("upload w/o remote: status %d", code)
	}
	// Unknown step account rejected.
	code, _ = manageCall(t, srv, http.MethodPost, "/api/manage/tasks", map[string]any{
		"task": map[string]any{"id": "t2", "steps": []any{
			map[string]any{"account_id": "nope", "run": "make"},
		}},
		"base_mtime": tmtime,
	})
	if code != http.StatusBadRequest {
		t.Fatalf("unknown step account: status %d", code)
	}
	// Bad on_error rejected.
	code, _ = manageCall(t, srv, http.MethodPost, "/api/manage/tasks", map[string]any{
		"task": map[string]any{"id": "t2", "on_error": "explode", "steps": []any{
			map[string]any{"account_id": "a1", "run": "make"},
		}},
		"base_mtime": tmtime,
	})
	if code != http.StatusBadRequest {
		t.Fatalf("on_error: status %d", code)
	}
	// Valid run+upload mix (upload on sftp account is allowed).
	code, out = manageCall(t, srv, http.MethodPost, "/api/manage/tasks", map[string]any{
		"task": map[string]any{"id": "t2", "on_error": "continue", "steps": []any{
			map[string]any{"account_id": "a1", "run": "make"},
			map[string]any{"account_id": "a1", "upload": "/tmp/f", "remote": "/srv/f"},
		}},
		"base_mtime": tmtime,
	})
	if code != http.StatusOK && code != http.StatusCreated {
		t.Fatalf("task create: status %d (%v)", code, out)
	}
	tmtime2, _ := out["mtime"].(string)
	// Delete task, then project.
	code, _ = manageCall(t, srv, http.MethodDelete, "/api/manage/tasks/t2?base_mtime="+tmtime2, nil)
	if code != http.StatusOK {
		t.Fatalf("task delete: status %d", code)
	}
	pmtime := manageMTime(t, srv, "/api/manage/projects")
	code, _ = manageCall(t, srv, http.MethodDelete, "/api/manage/projects/p2?base_mtime="+pmtime, nil)
	if code != http.StatusOK {
		t.Fatalf("project delete: status %d", code)
	}
}

func TestManageDeleteReferenced(t *testing.T) {
	srv := manageTestServer(t)
	mtime := manageMTime(t, srv, "/api/manage/accounts")

	// a1 is referenced by p1 and task:t1: warn without force.
	code, out := manageCall(t, srv, http.MethodDelete, "/api/manage/accounts/a1?base_mtime="+mtime, nil)
	if code != http.StatusConflict {
		t.Fatalf("referenced delete: status %d (%v)", code, out)
	}
	refs, _ := out["referenced_by"].([]any)
	hasP1 := false
	for _, r := range refs {
		if r == "p1" {
			hasP1 = true
		}
	}
	if !hasP1 {
		t.Fatalf("referenced_by missing p1: %v", refs)
	}
	// Force deletes.
	code, out = manageCall(t, srv, http.MethodDelete, "/api/manage/accounts/a1?base_mtime="+mtime+"&force=true", nil)
	if code != http.StatusOK {
		t.Fatalf("force delete: status %d (%v)", code, out)
	}
	code, out = manageCall(t, srv, http.MethodGet, "/api/manage/accounts", nil)
	if code != http.StatusOK || len(out["items"].([]any)) != 0 {
		t.Fatalf("after delete: %d (%v)", code, out)
	}
}

func TestManageSecrets(t *testing.T) {
	srv := manageTestServer(t)

	// Set password only.
	code, out := manageCall(t, srv, http.MethodPost, "/api/manage/accounts/a1/secrets", map[string]any{"password": "s3cr3t"})
	if code != http.StatusOK {
		t.Fatalf("set: status %d (%v)", code, out)
	}
	if out["has_password"] != true || out["has_passphrase"] != false {
		t.Fatalf("set flags: %v", out)
	}
	// Absent field leaves the other unchanged: add passphrase only.
	code, out = manageCall(t, srv, http.MethodPost, "/api/manage/accounts/a1/secrets", map[string]any{"passphrase": "phr4se"})
	if code != http.StatusOK || out["has_password"] != true || out["has_passphrase"] != true {
		t.Fatalf("set passphrase: %d (%v)", code, out)
	}
	// List shows flags but never values (raw-bytes check).
	rec := manageRawCall(t, srv, http.MethodGet, "/api/manage/accounts", nil)
	if strings.Contains(rec.Body.String(), "s3cr3t") || strings.Contains(rec.Body.String(), "phr4se") {
		t.Fatal("list leaks secret values")
	}
	// Reveal only requested fields.
	code, out = manageCall(t, srv, http.MethodPost, "/api/manage/accounts/a1/reveal", map[string]any{"password": true})
	if code != http.StatusOK {
		t.Fatalf("reveal: status %d (%v)", code, out)
	}
	if out["password"] != "s3cr3t" {
		t.Fatalf("reveal value: %v", out)
	}
	if _, ok := out["passphrase"]; ok {
		t.Fatalf("reveal leaked unrequested field: %v", out)
	}
	// Reveal requires at least one field.
	code, _ = manageCall(t, srv, http.MethodPost, "/api/manage/accounts/a1/reveal", map[string]any{})
	if code != http.StatusBadRequest {
		t.Fatalf("reveal empty: status %d", code)
	}
	// Empty string clears; unknown account 404s.
	code, out = manageCall(t, srv, http.MethodPost, "/api/manage/accounts/a1/secrets", map[string]any{"password": ""})
	if code != http.StatusOK || out["has_password"] != false || out["has_passphrase"] != true {
		t.Fatalf("clear: %d (%v)", code, out)
	}
	code, _ = manageCall(t, srv, http.MethodPost, "/api/manage/accounts/nope/secrets", map[string]any{"password": "x"})
	if code != http.StatusNotFound {
		t.Fatalf("unknown secrets: status %d", code)
	}
	// secrets.yaml exists with owner-only perms (POSIX only).
	secPath := config.SecretsPath(srv.ConfigPath)
	fi, err := os.Stat(secPath)
	if err != nil {
		t.Fatalf("secrets file: %v", err)
	}
	if runtime.GOOS != "windows" && fi.Mode().Perm() != 0o600 {
		t.Fatalf("secrets perms: %o", fi.Mode().Perm())
	}
}

func TestManageCompletion(t *testing.T) {
	srv := manageTestServer(t)

	// local-dirs over a temp tree.
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "alpha", "beta"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "afile"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	code, out := manageCall(t, srv, http.MethodGet, "/api/manage/complete/local-dirs?prefix="+root+"/", nil)
	if code != http.StatusOK {
		t.Fatalf("local-dirs: status %d (%v)", code, out)
	}
	joined, _ := json.Marshal(out["items"])
	if !strings.Contains(string(joined), "alpha") || strings.Contains(string(joined), "afile") {
		t.Fatalf("local-dirs dirs-only: %s", joined)
	}
	// env completion.
	t.Setenv("PREFLIGHT_MANAGE_TEST_ZZ", "1")
	code, out = manageCall(t, srv, http.MethodGet, "/api/manage/complete/env?prefix=PREFLIGHT_MANAGE_TEST_", nil)
	if code != http.StatusOK {
		t.Fatalf("env: status %d", code)
	}
	joined, _ = json.Marshal(out["items"])
	if !strings.Contains(string(joined), "PREFLIGHT_MANAGE_TEST_ZZ") {
		t.Fatalf("env: %s", joined)
	}
	// ssh-keys shape.
	code, out = manageCall(t, srv, http.MethodGet, "/api/manage/complete/ssh-keys?prefix=", nil)
	if code != http.StatusOK || out["items"] == nil {
		t.Fatalf("ssh-keys: %d (%v)", code, out)
	}
	// remote-dirs validation + fail-closed 503.
	code, _ = manageCall(t, srv, http.MethodGet, "/api/manage/complete/remote-dirs?prefix=/", nil)
	if code != http.StatusBadRequest {
		t.Fatalf("remote no account: status %d", code)
	}
	code, _ = manageCall(t, srv, http.MethodGet, "/api/manage/complete/remote-dirs?account_id=nope&prefix=/", nil)
	if code != http.StatusNotFound {
		t.Fatalf("remote unknown: status %d", code)
	}
	old := syncDial
	syncDial = func(_ config.Account, _ remote.SecretPrompt, _ sftpclient.HostKeyPrompt) (domain.RemoteClient, error) {
		return nil, errBrowseNoSecret
	}
	t.Cleanup(func() { syncDial = old })
	code, _ = manageCall(t, srv, http.MethodGet, "/api/manage/complete/remote-dirs?account_id=a1&prefix=/", nil)
	if code != http.StatusServiceUnavailable {
		t.Fatalf("remote no secret: status %d", code)
	}
}

func TestManageConnectionTest(t *testing.T) {
	srv := manageTestServer(t)
	old := syncDial
	syncDial = func(_ config.Account, secret remote.SecretPrompt, hk sftpclient.HostKeyPrompt) (domain.RemoteClient, error) {
		fr := newFakeRemote()
		fr.needAuth = true
		fr.wantPass = "pw"
		fr.secret = secret
		fr.hostKey = hk
		return fr, nil
	}
	t.Cleanup(func() { syncDial = old })

	acct := map[string]any{"id": "a1", "protocol": "sftp", "host": "h", "port": 22,
		"auth": map[string]any{"type": "password", "username": "u"}}
	// Provided secret: direct success.
	code, out := manageCall(t, srv, http.MethodPost, "/api/manage/accounts/test", map[string]any{"account": acct, "password": "pw"})
	if code != http.StatusOK || out["ok"] != true {
		t.Fatalf("test ok: %d (%v)", code, out)
	}
	// Missing secret: needs_input round-trip, value used once, never stored.
	code, out = manageCall(t, srv, http.MethodPost, "/api/manage/accounts/test", map[string]any{"account": acct})
	if code != http.StatusConflict {
		t.Fatalf("test parked: %d (%v)", code, out)
	}
	need, _ := out["needs_input"].(map[string]any)
	inputID, _ := need["input_id"].(string)
	if inputID == "" || need["label"] == "" {
		t.Fatalf("needs_input shape: %v", out)
	}
	code, out = manageCall(t, srv, http.MethodPost, "/api/manage/accounts/test", map[string]any{"input_id": inputID, "input_value": "pw"})
	if code != http.StatusOK || out["ok"] != true {
		t.Fatalf("test retry: %d (%v)", code, out)
	}
	// Wrong password: dial outcome, not stored.
	code, out = manageCall(t, srv, http.MethodPost, "/api/manage/accounts/test", map[string]any{"account": acct, "password": "wrong"})
	if code != http.StatusOK || out["ok"] != false {
		t.Fatalf("test bad auth: %d (%v)", code, out)
	}
	if _, err := os.Stat(config.SecretsPath(srv.ConfigPath)); !os.IsNotExist(err) {
		t.Fatal("connection test wrote secrets file")
	}
	// Unknown protocol rejected.
	code, _ = manageCall(t, srv, http.MethodPost, "/api/manage/accounts/test", map[string]any{
		"account": map[string]any{"id": "a1", "protocol": "telnet", "host": "h", "auth": map[string]any{"type": "agent", "username": "u"}}})
	if code != http.StatusBadRequest {
		t.Fatalf("test protocol: status %d", code)
	}
}

func TestManageWebConfig(t *testing.T) {
	srv := manageTestServer(t)

	code, out := manageCall(t, srv, http.MethodGet, "/api/manage/web-config", nil)
	if code != http.StatusOK {
		t.Fatalf("get: status %d", code)
	}
	eff, _ := out["effective"].(map[string]any)
	if eff["addr"] != ":8443" || eff["browse_timeout_secs"] != float64(30) {
		t.Fatalf("effective defaults: %v", eff)
	}
	mtime, _ := out["mtime"].(string)

	// Invalid ranges rejected.
	code, _ = manageCall(t, srv, http.MethodPut, "/api/manage/web-config", map[string]any{
		"web": map[string]any{"addr": "not-an-addr"}, "base_mtime": mtime,
	})
	if code != http.StatusBadRequest {
		t.Fatalf("bad addr: status %d", code)
	}
	// Valid save notes restart and never hot-reloads.
	code, out = manageCall(t, srv, http.MethodPut, "/api/manage/web-config", map[string]any{
		"web":        map[string]any{"addr": ":9443", "browse_timeout_secs": 10, "workers": 2, "compare": 2},
		"base_mtime": mtime,
	})
	if code != http.StatusOK {
		t.Fatalf("put: status %d (%v)", code, out)
	}
	item, _ := out["item"].(map[string]any)
	if item["requires_restart"] != true {
		t.Fatalf("restart note: %v", out)
	}
	mtime2, _ := out["mtime"].(string)
	if mtime2 == "" {
		t.Fatal("put: empty mtime")
	}
	if srv.Config.Web.Addr != "" {
		t.Fatalf("server hot-reloaded listeners: %q", srv.Config.Web.Addr)
	}
	// Stale base rejected.
	code, _ = manageCall(t, srv, http.MethodPut, "/api/manage/web-config", map[string]any{
		"web": map[string]any{"addr": ":9444"}, "base_mtime": mtime,
	})
	if code != http.StatusConflict {
		t.Fatalf("stale web-config: status %d", code)
	}
}

func TestManageAuthGates(t *testing.T) {
	srv := manageTestServer(t)
	// Log in once for the CSRF-less mutation probes.
	lr := httptest.NewRequest(http.MethodPost, "/api/login", strings.NewReader(`{"token":"test-token"}`))
	lw := httptest.NewRecorder()
	srv.mux.ServeHTTP(lw, lr)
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
	gets := []string{
		"/api/manage/accounts", "/api/manage/projects", "/api/manage/tasks",
		"/api/manage/complete/local-dirs?prefix=", "/api/manage/complete/ssh-keys?prefix=",
		"/api/manage/complete/env?prefix=", "/api/manage/complete/remote-dirs?account_id=a1&prefix=/",
		"/api/manage/web-config",
	}
	muts := [][2]string{
		{"POST", "/api/manage/accounts"}, {"PUT", "/api/manage/accounts/a1"}, {"DELETE", "/api/manage/accounts/a1"},
		{"POST", "/api/manage/projects"}, {"PUT", "/api/manage/projects/p1"}, {"DELETE", "/api/manage/projects/p1"},
		{"POST", "/api/manage/tasks"}, {"PUT", "/api/manage/tasks/t1"}, {"DELETE", "/api/manage/tasks/t1"},
		{"POST", "/api/manage/accounts/test"}, {"POST", "/api/manage/accounts/a1/secrets"},
		{"POST", "/api/manage/accounts/a1/reveal"}, {"PUT", "/api/manage/web-config"},
	}
	for _, target := range gets {
		req := httptest.NewRequest(http.MethodGet, target, nil)
		rec := httptest.NewRecorder()
		srv.mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("GET %s anonymous: status %d", target, rec.Code)
		}
	}
	for _, m := range muts {
		// Anonymous.
		req := httptest.NewRequest(m[0], m[1], strings.NewReader("{}"))
		rec := httptest.NewRecorder()
		srv.mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("%s %s anonymous: status %d", m[0], m[1], rec.Code)
		}
		// Session without CSRF.
		req = httptest.NewRequest(m[0], m[1], strings.NewReader("{}"))
		req.Header.Set("Cookie", cookie)
		rec = httptest.NewRecorder()
		srv.mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("%s %s no csrf: status %d", m[0], m[1], rec.Code)
		}
	}
}

func TestManageSequentialWrites(t *testing.T) {
	srv := manageTestServer(t)
	mk := func(id string) map[string]any {
		return map[string]any{
			"account": map[string]any{"id": id, "protocol": "sftp", "host": "h", "port": 22,
				"auth": map[string]any{"type": "agent", "username": "u"}},
		}
	}
	mtime := manageMTime(t, srv, "/api/manage/accounts")
	p1 := mk("b1")
	p1["base_mtime"] = mtime
	code, out := manageCall(t, srv, http.MethodPost, "/api/manage/accounts", p1)
	if code != http.StatusOK && code != http.StatusCreated {
		t.Fatalf("write b1: %d (%v)", code, out)
	}
	mtime2, _ := out["mtime"].(string)
	p2 := mk("b2")
	p2["base_mtime"] = mtime2
	code, out = manageCall(t, srv, http.MethodPost, "/api/manage/accounts", p2)
	if code != http.StatusOK && code != http.StatusCreated {
		t.Fatalf("write b2: %d (%v)", code, out)
	}
	code, out = manageCall(t, srv, http.MethodGet, "/api/manage/accounts", nil)
	if code != http.StatusOK {
		t.Fatalf("list: %d", code)
	}
	ids := map[string]bool{}
	for _, it := range out["items"].([]any) {
		ids[it.(map[string]any)["id"].(string)] = true
	}
	if !ids["b1"] || !ids["b2"] || !ids["a1"] {
		t.Fatalf("sequential writes lost entities: %v", ids)
	}
}

func TestManageNoLeakInDetail(t *testing.T) {
	srv := manageTestServer(t)
	code, _ := manageCall(t, srv, http.MethodPost, "/api/manage/accounts/a1/secrets", map[string]any{"password": "topsecret-no-leak"})
	if code != http.StatusOK {
		t.Fatalf("set: status %d", code)
	}
	for _, target := range []string{"/api/manage/accounts", "/api/manage/projects", "/api/manage/tasks"} {
		rec := manageRawCall(t, srv, http.MethodGet, target, nil)
		if strings.Contains(rec.Body.String(), "topsecret-no-leak") {
			t.Fatalf("%s leaks secret", target)
		}
	}
	code, out := manageCall(t, srv, http.MethodPost, "/api/manage/accounts/a1/reveal", map[string]any{"passphrase": true})
	if code != http.StatusOK {
		t.Fatalf("reveal: %d", code)
	}
	if strings.Contains(fmt.Sprint(out), "topsecret-no-leak") {
		t.Fatalf("passphrase reveal leaked password: %v", out)
	}
}

func TestTaskDTOPreservesBecome(t *testing.T) {
	// The web editor rebuilds steps from the DTO; a become block must survive
	// the round-trip or saving a task would silently downgrade a step.
	task := config.Task{ID: "t", Name: "n", Steps: []config.TaskStep{{
		AccountID: "a", Run: "id -u", Become: &config.BecomeConfig{User: "root"},
	}}}
	dto := manageTaskDTO(task)
	if len(dto.Steps) != 1 || dto.Steps[0].Become == nil {
		t.Fatalf("DTO dropped become: %+v", dto.Steps)
	}
	back := taskFromDTO(dto)
	if len(back.Steps) != 1 || back.Steps[0].Become == nil || back.Steps[0].Become.User != "root" {
		t.Fatalf("become lost in the DTO round-trip: %+v", back.Steps)
	}
}
func TestManageAccountUpdatePreservesBecome(t *testing.T) {
	// The account endpoint cannot edit become (it has no DTO field for it),
	// so an update must carry the stored block over. Dropping it would
	// silently remove the account's privilege escalation on an unrelated
	// edit, e.g. changing the key path.
	srv := manageTestServer(t)

	code, out := manageCall(t, srv, http.MethodGet, "/api/manage/accounts", nil)
	if code != http.StatusOK {
		t.Fatalf("list: status %d", code)
	}
	mtime := out["mtime"].(string)

	// Seed a become block the way an operator would: in the YAML.
	cfg, err := config.Load(srv.ConfigPath)
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	idx := -1
	for i := range cfg.Accounts {
		if cfg.Accounts[i].ID == "a1" {
			idx = i
		}
	}
	if idx < 0 {
		t.Fatalf("fixture account a1 missing: %+v", cfg.Accounts)
	}
	cfg.Accounts[idx].Become = config.BecomeConfig{
		User: "root", Mode: "su", PromptTimeout: "10s", PasswordEnv: "ROOT_PW",
	}
	if err := cfg.Save(srv.ConfigPath); err != nil {
		t.Fatalf("save config: %v", err)
	}

	code, out = manageCall(t, srv, http.MethodGet, "/api/manage/accounts", nil)
	if code != http.StatusOK {
		t.Fatalf("list after seed: status %d", code)
	}
	mtime = out["mtime"].(string)

	// Update the account without any become field, as the web form does.
	code, out = manageCall(t, srv, http.MethodPut, "/api/manage/accounts/a1", map[string]any{
		"account": map[string]any{
			"id": "a1", "name": "Renamed", "protocol": "sftp",
			"host": "ssh.example.com", "port": 22,
			"auth": map[string]any{"type": "key", "username": "deploy", "key_path": "~/.ssh/id_other"},
		},
		"base_mtime": mtime,
	})
	if code != http.StatusOK {
		t.Fatalf("update: status %d (%v)", code, out)
	}

	reloaded, err := config.Load(srv.ConfigPath)
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	acc, err := reloaded.Account("a1")
	if err != nil {
		t.Fatalf("account missing after update: %v", err)
	}
	if acc.Name != "Renamed" {
		t.Fatalf("update did not apply: %+v", acc)
	}
	if acc.Become.User != "root" || acc.Become.PasswordEnv != "ROOT_PW" {
		t.Fatalf("become was dropped by an unrelated account edit: %+v", acc.Become)
	}
}
