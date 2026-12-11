// Phase 3 browse + transfer tests: remote/local listings, destination
// pickers, download/upload scan validation and plan building, and auth
// gates. The remote side is the same in-memory fake RemoteClient as the
// Phase 2 suite so the real mapping, ignore, and item-building paths
// run unmodified.
package web

import (
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// setupBrowseFixture builds a local tree plus two projects: p1 on the
// legacy remote_root with a *.log exclusion, p2 on an explicit docs
// mapping with no exclusions. The fake remote mirrors both plus an
// unmapped /outside tree.
func setupBrowseFixture(t *testing.T) *syncFixture {
	t.Helper()
	root := t.TempDir()
	now := time.Now()
	writeFile(t, filepath.Join(root, "keep.txt"), "keep\n")
	writeFile(t, filepath.Join(root, "skip.log"), "skip me\n")
	writeFile(t, filepath.Join(root, "docs", "ok.txt"), "ok\n")
	writeFile(t, filepath.Join(root, "docs", "junk.log"), "junk\n")

	fx := &syncFixture{localRoot: root, remote: newFakeRemote()}
	fx.remote.addFile("/remote/keep.txt", []byte("keep\n"), now)
	fx.remote.addFile("/rdocs/ok.txt", []byte("ok\n"), now)
	fx.remote.addFile("/outside/loot.txt", []byte("loot\n"), now)

	cfgPath := filepath.Join(t.TempDir(), "config.yaml")
	body := "editor: hx\naccounts:\n" +
		"  - id: a1\n    name: Box\n    protocol: sftp\n    host: example.com\n" +
		"    port: 22\n    auth: {type: key, username: u}\nprojects:\n" +
		"  - id: p1\n    name: Leg\n    account_id: a1\n" +
		"    local_root: " + root + "\n    remote_root: /remote\n" +
		"    default_diff_mode: text\n" +
		"    text_diff_options: {ignore_whitespace: false, ignore_blank_lines: false, strip_comments: false}\n" +
		"    exclusions: [\"*.log\"]\n" +
		"  - id: p2\n    name: Map\n    account_id: a1\n" +
		"    local_root: " + root + "\n" +
		"    path_mappings:\n      - local_path: docs\n        remote_path: /rdocs\n" +
		"    default_diff_mode: text\n" +
		"    text_diff_options: {ignore_whitespace: false, ignore_blank_lines: false, strip_comments: false}\n" +
		"    exclusions: []\n"
	if err := os.WriteFile(cfgPath, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	fx.cfgPath = cfgPath
	return fx
}

func decodeEntries(t *testing.T, recBody []byte) (string, []map[string]any) {
	t.Helper()
	var body struct {
		Path    string           `json:"path"`
		Entries []map[string]any `json:"entries"`
	}
	if err := json.Unmarshal(recBody, &body); err != nil {
		t.Fatal(err)
	}
	if body.Entries == nil {
		body.Entries = []map[string]any{}
	}
	return body.Path, body.Entries
}

func entryByName(entries []map[string]any, name string) map[string]any {
	for _, e := range entries {
		if e["name"] == name {
			return e
		}
	}
	return nil
}

func TestRemoteTreeLabels(t *testing.T) {
	fx := setupBrowseFixture(t)
	srv := syncTestServer(t, fx)
	withFakeDial(t, fx.remote)

	// Mapped level: entries carry their project-relative local path.
	rec := authed(t, srv, http.MethodGet, "/api/projects/p1/remote-tree?path=/remote", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("remote-tree = %d (%s), want 200", rec.Code, rec.Body.String())
	}
	_, entries := decodeEntries(t, rec.Body.Bytes())
	row := entryByName(entries, "keep.txt")
	if row == nil {
		t.Fatalf("keep.txt missing from /remote listing: %v", entries)
	}
	if row["mapped_local"] != "keep.txt" {
		t.Errorf("keep.txt mapped_local = %v, want keep.txt", row["mapped_local"])
	}

	// Unmapped level: mapped_local is null.
	rec = authed(t, srv, http.MethodGet, "/api/projects/p1/remote-tree?path=/outside", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("remote-tree /outside = %d (%s)", rec.Code, rec.Body.String())
	}
	_, entries = decodeEntries(t, rec.Body.Bytes())
	row = entryByName(entries, "loot.txt")
	if row == nil {
		t.Fatalf("loot.txt missing from /outside listing: %v", entries)
	}
	if v, present := row["mapped_local"]; present && v != nil {
		t.Errorf("loot.txt mapped_local = %v, want null", v)
	}

	// Virtual root: mapping roots plus "/".
	rec = authed(t, srv, http.MethodGet, "/api/projects/p2/remote-tree", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("remote-tree root = %d (%s)", rec.Code, rec.Body.String())
	}
	gotPath, entries := decodeEntries(t, rec.Body.Bytes())
	if gotPath != "" {
		t.Errorf("root path = %q, want empty (virtual root)", gotPath)
	}
	if entryByName(entries, "/rdocs") == nil {
		t.Errorf("mapping root /rdocs missing: %v", entries)
	}
	if entryByName(entries, "/") == nil {
		t.Errorf("/ missing from virtual root: %v", entries)
	}
}

func TestRemoteDestTree(t *testing.T) {
	fx := setupBrowseFixture(t)
	srv := syncTestServer(t, fx)
	withFakeDial(t, fx.remote)

	// No path starts at "/" and entries carry no mapping labels.
	rec := authed(t, srv, http.MethodGet, "/api/projects/p1/remote-dest-tree", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("remote-dest-tree = %d (%s)", rec.Code, rec.Body.String())
	}
	gotPath, entries := decodeEntries(t, rec.Body.Bytes())
	if gotPath != "/" {
		t.Errorf("dest root path = %q, want /", gotPath)
	}
	if len(entries) == 0 {
		t.Fatal("dest root listing is empty")
	}
	if strings.Contains(rec.Body.String(), "mapped_local") {
		t.Errorf("dest tree must not carry mapping labels: %s", rec.Body.String())
	}
}

func TestLocalTreeExclusionAndPins(t *testing.T) {
	fx := setupBrowseFixture(t)
	srv := syncTestServer(t, fx)

	rec := authed(t, srv, http.MethodGet, "/api/projects/p1/local-tree", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("local-tree = %d (%s)", rec.Code, rec.Body.String())
	}
	_, entries := decodeEntries(t, rec.Body.Bytes())
	skipped := entryByName(entries, "skip.log")
	if skipped == nil {
		t.Fatalf("skip.log missing (nothing hides here): %v", entries)
	}
	if skipped["excluded"] != true {
		t.Errorf("skip.log excluded = %v, want true (dimmed, not hidden)", skipped["excluded"])
	}
	kept := entryByName(entries, "keep.txt")
	if kept == nil || kept["excluded"] == true {
		t.Errorf("keep.txt wrongly excluded: %v", kept)
	}
	if kept["mapped_remote"] != "/remote/keep.txt" {
		t.Errorf("keep.txt mapped_remote = %v, want /remote/keep.txt", kept["mapped_remote"])
	}

	// skip_excluded=1 omits excluded rows but keeps showing the rest.
	rec = authed(t, srv, http.MethodGet, "/api/projects/p1/local-tree?skip_excluded=1", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("local-tree skip = %d (%s)", rec.Code, rec.Body.String())
	}
	_, entries = decodeEntries(t, rec.Body.Bytes())
	if entryByName(entries, "skip.log") != nil {
		t.Errorf("skip.log must be omitted with skip_excluded=1: %v", entries)
	}
	if entryByName(entries, "keep.txt") == nil {
		t.Errorf("keep.txt missing with skip_excluded=1: %v", entries)
	}

	// Mapping roots are pinned at the top with remote-target labels.
	rec = authed(t, srv, http.MethodGet, "/api/projects/p2/local-tree", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("p2 local-tree = %d (%s)", rec.Code, rec.Body.String())
	}
	_, entries = decodeEntries(t, rec.Body.Bytes())
	if len(entries) == 0 {
		t.Fatal("p2 listing is empty")
	}
	pin := entries[0]
	if pin["rel"] != "docs" || pin["mapped_remote"] != "/rdocs" {
		t.Errorf("first row = %v, want pinned docs mapping with /rdocs label", pin)
	}
}

func TestLocalFSTreeRoots(t *testing.T) {
	fx := setupBrowseFixture(t)
	srv := syncTestServer(t, fx)

	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		t.Skip("no home dir on this machine")
	}
	rec := authed(t, srv, http.MethodGet, "/api/local-fs-tree", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("local-fs-tree = %d (%s)", rec.Code, rec.Body.String())
	}
	gotPath, entries := decodeEntries(t, rec.Body.Bytes())
	if gotPath != home && gotPath != filepath.Clean(home) {
		t.Errorf("picker root = %q, want home %q", gotPath, home)
	}
	if len(entries) == 0 {
		t.Error("home listing is empty")
	}
	for _, e := range entries {
		if _, ok := e["mapped_remote"]; ok {
			t.Errorf("fs picker must not carry mapping logic: %v", e)
		}
		if _, ok := e["excluded"]; ok {
			t.Errorf("fs picker must not carry exclusion logic: %v", e)
		}
	}

	rec = authed(t, srv, http.MethodGet, "/api/local-fs-tree?path=/nonexistent-dir-xyz", "")
	if rec.Code != http.StatusBadRequest {
		t.Errorf("bad fs path = %d, want 400", rec.Code)
	}
	rec = authed(t, srv, http.MethodGet, "/api/local-fs-tree?path=relative/path", "")
	if rec.Code != http.StatusBadRequest {
		t.Errorf("relative fs path = %d, want 400", rec.Code)
	}
}

func TestDownloadScanValidationAndPlan(t *testing.T) {
	fx := setupBrowseFixture(t)
	srv := syncTestServer(t, fx)
	withFakeDial(t, fx.remote)

	// Unmapped marks without dest_base are a 400 naming the paths.
	rec := authed(t, srv, http.MethodPost, "/api/jobs",
		`{"kind":"download-scan","project_id":"p1","remote_paths":["/outside/loot.txt"]}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("unmapped download = %d (%s), want 400", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "/outside/loot.txt") {
		t.Errorf("400 must list the unmapped paths: %s", rec.Body.String())
	}

	// Mapped-only marks need no dest_base.
	id := startSyncScan(t, srv, `{"kind":"download-scan","project_id":"p1","remote_paths":["/remote/keep.txt"]}`)
	waitJobStatus(t, srv, id, JobDone, 10*time.Second)
	got, total := planKeys(t, srv, id, "?pending_only=false")
	if total != 1 {
		t.Fatalf("download plan total = %d, want 1 (%v)", total, got)
	}
	for _, action := range got {
		if action != "download" {
			t.Errorf("download plan action = %q, want download", action)
		}
	}

	// The one-sided row reports not_applicable for diff.
	var key string
	for k := range got {
		key = k
	}
	rec = authed(t, srv, http.MethodGet, "/api/jobs/"+id+"/plan/"+url.PathEscape(key)+"/diff", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("download diff = %d (%s)", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"not_applicable":true`) {
		t.Errorf("download diff must be not_applicable: %s", rec.Body.String())
	}

	// Unmapped marks with a dest_base build and execute under the base.
	dest := t.TempDir()
	id = startSyncScan(t, srv, `{"kind":"download-scan","project_id":"p1","remote_paths":["/outside/loot.txt"],"dest_base":`+strconv.Quote(dest)+`}`)
	waitJobStatus(t, srv, id, JobDone, 10*time.Second)
	if _, total := planKeys(t, srv, id, "?pending_only=false"); total != 1 {
		t.Fatalf("unmapped download plan total = %d, want 1", total)
	}
	rec = authed(t, srv, http.MethodPost, "/api/jobs/"+id+"/execute", "")
	if rec.Code != http.StatusAccepted {
		t.Fatalf("download execute = %d (%s), want 202", rec.Code, rec.Body.String())
	}
	waitJobStatus(t, srv, id, JobDone, 10*time.Second)
	data, err := os.ReadFile(filepath.Join(dest, "outside", "loot.txt"))
	if err != nil {
		t.Fatalf("downloaded file missing: %v", err)
	}
	if string(data) != "loot\n" {
		t.Errorf("downloaded content = %q, want loot", data)
	}
}

func TestUploadScanValidationAndToggle(t *testing.T) {
	fx := setupBrowseFixture(t)
	srv := syncTestServer(t, fx)
	withFakeDial(t, fx.remote)

	// Unmapped marks without remote_base are a 400 naming the paths.
	rec := authed(t, srv, http.MethodPost, "/api/jobs",
		`{"kind":"upload-scan","project_id":"p2","local_paths":["keep.txt"]}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("unmapped upload = %d (%s), want 400", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "keep.txt") {
		t.Errorf("400 must list the unmapped paths: %s", rec.Body.String())
	}

	// skip_excluded=false walks everything; true drops the excluded file.
	id := startSyncScan(t, srv, `{"kind":"upload-scan","project_id":"p1","local_paths":["docs"],"remote_base":"/up"}`)
	waitJobStatus(t, srv, id, JobDone, 10*time.Second)
	if _, total := planKeys(t, srv, id, "?pending_only=false"); total != 2 {
		t.Fatalf("upload plan total = %d, want 2 (toggle off)", total)
	}
	id = startSyncScan(t, srv, `{"kind":"upload-scan","project_id":"p1","local_paths":["docs"],"remote_base":"/up","skip_excluded":true}`)
	waitJobStatus(t, srv, id, JobDone, 10*time.Second)
	got, total := planKeys(t, srv, id, "?pending_only=false")
	if total != 1 {
		t.Fatalf("upload plan total = %d, want 1 (toggle on): %v", total, got)
	}
	for _, action := range got {
		if action != "upload" {
			t.Errorf("upload plan action = %q, want upload", action)
		}
	}

	// A marked path matching an exclusion is excluded outright.
	id = startSyncScan(t, srv, `{"kind":"upload-scan","project_id":"p1","local_paths":["skip.log"],"remote_base":"/up"}`)
	waitJobStatus(t, srv, id, JobDone, 10*time.Second)
	if _, total := planKeys(t, srv, id, "?pending_only=false"); total != 0 {
		t.Fatalf("root-excluded upload plan total = %d, want 0", total)
	}

	// Unmapped marks with a remote_base build under the base.
	id = startSyncScan(t, srv, `{"kind":"upload-scan","project_id":"p2","local_paths":["keep.txt"],"remote_base":"/up"}`)
	waitJobStatus(t, srv, id, JobDone, 10*time.Second)
	got, total = planKeys(t, srv, id, "?pending_only=false")
	if total != 1 {
		t.Fatalf("unmapped upload plan total = %d, want 1", total)
	}
	rec = authed(t, srv, http.MethodGet, "/api/jobs/"+id+"/plan?pending_only=false", "")
	var plan PlanListDTO
	if err := json.Unmarshal(rec.Body.Bytes(), &plan); err != nil {
		t.Fatal(err)
	}
	if len(plan.Items) != 1 || plan.Items[0].RemotePath != "/up/keep.txt" {
		t.Errorf("unmapped upload remote = %+v, want /up/keep.txt", plan.Items)
	}
	_ = got
}

func TestBrowseAuthGates(t *testing.T) {
	fx := setupBrowseFixture(t)
	srv := syncTestServer(t, fx)

	gets := []string{
		"/api/projects/p1/remote-tree?path=/remote",
		"/api/projects/p1/remote-dest-tree?path=/",
		"/api/projects/p1/local-tree",
		"/api/local-fs-tree",
	}
	for _, target := range gets {
		if rec := unauthed(t, srv, http.MethodGet, target, ""); rec.Code != http.StatusUnauthorized {
			t.Errorf("GET %s unauthed = %d, want 401", target, rec.Code)
		}
	}
	posts := []string{
		`{"kind":"download-scan","project_id":"p1","remote_paths":["/remote/keep.txt"]}`,
		`{"kind":"upload-scan","project_id":"p1","local_paths":["keep.txt"],"remote_base":"/up"}`,
	}
	for _, body := range posts {
		if rec := unauthed(t, srv, http.MethodPost, "/api/jobs", body); rec.Code != http.StatusUnauthorized {
			t.Errorf("POST jobs unauthed = %d, want 401 (%s)", rec.Code, body)
		}
		if rec := noCSRF(t, srv, http.MethodPost, "/api/jobs", body); rec.Code != http.StatusForbidden {
			t.Errorf("POST jobs no-CSRF = %d, want 403 (%s)", rec.Code, body)
		}
	}
}
