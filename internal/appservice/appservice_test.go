package appservice

import (
	"bytes"
	"context"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"preflight/internal/config"
	"preflight/internal/domain"
	ignoreengine "preflight/internal/ignore"
	"preflight/internal/localbrowser"
	"preflight/internal/remote"
	"preflight/internal/remotebrowser"
)

// fakeDownloadClient serves a static tree for BuildDownloadItems tests.
type fakeDownloadClient struct {
	dirs  map[string][]string
	files map[string][]byte
}

func newFakeDownloadClient() *fakeDownloadClient {
	return &fakeDownloadClient{
		dirs: map[string][]string{
			"/var/www/api-backend":        {"assets/", "index.php", ".env"},
			"/var/www/api-backend/assets": {"logo.png"},
			"/etc/nginx/conf.d":           {"default.conf"},
		},
		files: map[string][]byte{
			"/var/www/api-backend/index.php":       []byte("hi"),
			"/var/www/api-backend/.env":            []byte("SECRET"),
			"/var/www/api-backend/assets/logo.png": []byte("png"),
			"/etc/nginx/conf.d/default.conf":       []byte("conf"),
		},
	}
}

type dwInfo struct {
	name string
	dir  bool
}

func (f dwInfo) Name() string       { return f.name }
func (f dwInfo) Size() int64        { return 0 }
func (f dwInfo) Mode() fs.FileMode  { return 0o644 }
func (f dwInfo) ModTime() time.Time { return time.Time{} }
func (f dwInfo) IsDir() bool        { return f.dir }
func (f dwInfo) Sys() any           { return nil }

func (c *fakeDownloadClient) Connect() error { return nil }
func (c *fakeDownloadClient) Close() error   { return nil }
func (c *fakeDownloadClient) Stat(p string) (*domain.FileMeta, error) {
	if _, ok := c.files[p]; ok {
		return &domain.FileMeta{Size: 1, Exists: true}, nil
	}
	if _, ok := c.dirs[p]; ok {
		return &domain.FileMeta{Mode: fs.ModeDir, Exists: true}, nil
	}
	return nil, os.ErrNotExist
}
func (c *fakeDownloadClient) ReadDir(p string) ([]fs.FileInfo, error) {
	names, ok := c.dirs[p]
	if !ok {
		return nil, os.ErrNotExist
	}
	out := make([]fs.FileInfo, 0, len(names))
	for _, n := range names {
		out = append(out, dwInfo{name: strings.TrimSuffix(n, "/"), dir: strings.HasSuffix(n, "/")})
	}
	return out, nil
}
func (c *fakeDownloadClient) OpenReader(string) (io.ReadCloser, error) { return nil, nil }
func (c *fakeDownloadClient) OpenWriter(string) (io.WriteCloser, error) {
	return nil, nil
}
func (c *fakeDownloadClient) Remove(string) error   { return nil }
func (c *fakeDownloadClient) MkdirAll(string) error { return nil }
func (c *fakeDownloadClient) FastHash(string) (string, error) {
	return "", domain.ErrFastHashUnsupported
}

var _ domain.RemoteClient = (*fakeDownloadClient)(nil)

func TestBuildDownloadItemsMappedDir(t *testing.T) {
	client := newFakeDownloadClient()
	roots := []remotebrowser.DownloadRoot{
		{RemotePath: "/var/www/api-backend/assets", LocalPath: filepath.FromSlash("/home/dev/code/public/assets")},
	}
	items, err := BuildDownloadItems(context.Background(), client, roots, "", nil)
	if err != nil {
		t.Fatalf("BuildDownloadItems: %v", err)
	}
	if len(items) != 1 {
		t.Fatalf("items = %d, want 1 file under the marked dir", len(items))
	}
	it := items[0]
	if it.RemotePath != "/var/www/api-backend/assets/logo.png" {
		t.Fatalf("RemotePath = %q", it.RemotePath)
	}
	if it.LocalPath != filepath.FromSlash("/home/dev/code/public/assets/logo.png") {
		t.Fatalf("LocalPath = %q", it.LocalPath)
	}
	if it.Action != domain.ActionDownload {
		t.Fatalf("Action = %v, want download", it.Action)
	}
}

func TestBuildDownloadItemsUnmappedFileWithDestBase(t *testing.T) {
	client := newFakeDownloadClient()
	roots := []remotebrowser.DownloadRoot{
		{RemotePath: "/etc/nginx/conf.d/default.conf"}, // LocalPath empty → unmapped
	}
	items, err := BuildDownloadItems(context.Background(), client, roots, filepath.FromSlash("/tmp/dl"), nil)
	if err != nil {
		t.Fatalf("BuildDownloadItems: %v", err)
	}
	if len(items) != 1 {
		t.Fatalf("items = %d, want 1", len(items))
	}
	want := filepath.FromSlash("/tmp/dl/etc/nginx/conf.d/default.conf")
	if items[0].LocalPath != want {
		t.Fatalf("LocalPath = %q, want %q", items[0].LocalPath, want)
	}
}

func TestBuildDownloadItemsIgnoresNothing(t *testing.T) {
	client := newFakeDownloadClient()
	roots := []remotebrowser.DownloadRoot{
		{RemotePath: "/var/www/api-backend", LocalPath: filepath.FromSlash("/home/dev/code/public")},
	}
	items, err := BuildDownloadItems(context.Background(), client, roots, "", nil)
	if err != nil {
		t.Fatalf("BuildDownloadItems: %v", err)
	}
	paths := map[string]bool{}
	for _, it := range items {
		paths[it.RelativePath] = true
	}
	// .env is exactly the kind of file a sync would ignore — it must be here.
	if !paths["/var/www/api-backend/.env"] {
		t.Fatalf("ignored file .env missing from download items: %v", paths)
	}
	if len(items) != 3 {
		t.Fatalf("items = %d, want 3 files (index.php, .env, assets/logo.png)", len(items))
	}
}

func TestBuildDownloadItemsProgress(t *testing.T) {
	client := newFakeDownloadClient()
	roots := []remotebrowser.DownloadRoot{
		{RemotePath: "/var/www/api-backend/index.php", LocalPath: filepath.FromSlash("/home/dev/code/public/index.php")},
		{RemotePath: "/var/www/api-backend/assets", LocalPath: filepath.FromSlash("/home/dev/code/public/assets")},
	}
	var stages []string
	_, err := BuildDownloadItems(context.Background(), client, roots, "", func(stage string, done, total int) {
		stages = append(stages, stage)
	})
	if err != nil {
		t.Fatalf("BuildDownloadItems: %v", err)
	}
	if len(stages) != 2 || stages[0] != "walking remote files" {
		t.Fatalf("progress = %v, want 2 walking-remote-files stages", stages)
	}
}

// uploadFixture builds a temp project for BuildUploadItems tests: a
// mapped folder public (→ /var/www/public) with a gitignored file, an
// excluded file, and an excluded folder; plus an unmapped root-level
// file. Returns the project root and the exclusions-only engine.
func uploadFixture(t *testing.T) (string, *ignoreengine.Engine, []config.PathMapping) {
	t.Helper()
	root := t.TempDir()
	for _, dir := range []string{"public/dist", "public/sub"} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, file := range []string{"public/index.php", "public/secret.env", "public/dist/bundle.js", "public/sub/other.txt", "README.md"} {
		if err := os.WriteFile(filepath.Join(root, file), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	mappings := []config.PathMapping{{LocalPath: "public", RemotePath: "/var/www/public"}}
	return root, ignoreengine.NewExclusionsOnly([]string{"secret.env", "dist/"}), mappings
}

func TestBuildUploadItemsMappedDirFilterOff(t *testing.T) {
	root, ignores, mappings := uploadFixture(t)
	roots := []localbrowser.UploadRoot{{LocalPath: filepath.Join(root, "public"), RemotePath: "/var/www/public"}}
	items, err := BuildUploadItems(context.Background(), root, mappings, roots, "", false, ignores, nil)
	if err != nil {
		t.Fatalf("BuildUploadItems: %v", err)
	}
	// Filter OFF: everything uploads, including the excluded file and folder.
	if len(items) != 4 {
		t.Fatalf("items = %d, want 4 (everything uploads): %+v", len(items), items)
	}
	byRel := map[string]string{}
	for _, it := range items {
		rel, _ := filepath.Rel(root, it.LocalPath)
		byRel[filepath.ToSlash(rel)] = it.RemotePath
	}
	want := map[string]string{
		"public/index.php":      "/var/www/public/index.php",
		"public/secret.env":     "/var/www/public/secret.env",
		"public/dist/bundle.js": "/var/www/public/dist/bundle.js",
		"public/sub/other.txt":  "/var/www/public/sub/other.txt",
	}
	for rel, remote := range want {
		if byRel[rel] != remote {
			t.Fatalf("item %s → %q, want %q (all: %v)", rel, byRel[rel], remote, byRel)
		}
	}
	for _, it := range items {
		if it.Action != domain.ActionUpload {
			t.Fatalf("action = %v, want upload", it.Action)
		}
		if it.DiffDetails == nil || !strings.HasPrefix(it.DiffDetails.Summary, "→ ") {
			t.Fatalf("diff summary = %v, want → remote path", it.DiffDetails)
		}
	}
}

func TestBuildUploadItemsMappedDirFilterOn(t *testing.T) {
	root, ignores, mappings := uploadFixture(t)
	roots := []localbrowser.UploadRoot{{LocalPath: filepath.Join(root, "public"), RemotePath: "/var/www/public"}}
	items, err := BuildUploadItems(context.Background(), root, mappings, roots, "", true, ignores, nil)
	if err != nil {
		t.Fatalf("BuildUploadItems: %v", err)
	}
	if len(items) != 2 {
		t.Fatalf("items = %d, want 2 (excluded file + folder skipped): %+v", len(items), items)
	}
	for _, it := range items {
		rel, _ := filepath.Rel(root, it.LocalPath)
		rel = filepath.ToSlash(rel)
		if rel == "public/secret.env" || strings.HasPrefix(rel, "public/dist") {
			t.Fatalf("excluded path leaked into items: %s", rel)
		}
	}
}

func TestBuildUploadItemsRootMatchExcludesOutright(t *testing.T) {
	root, ignores, mappings := uploadFixture(t)
	// Picking public/dist itself: the root matches the exclusion dist/,
	// so the whole folder is excluded even with the filter OFF.
	roots := []localbrowser.UploadRoot{{LocalPath: filepath.Join(root, "public/dist"), RemotePath: "/var/www/public/dist"}}
	items, err := BuildUploadItems(context.Background(), root, mappings, roots, "", false, ignores, nil)
	if err != nil {
		t.Fatalf("BuildUploadItems: %v", err)
	}
	if len(items) != 0 {
		t.Fatalf("root-match must exclude everything, got %d items", len(items))
	}
	// The same selection with filter ON behaves identically.
	items, err = BuildUploadItems(context.Background(), root, mappings, roots, "", true, ignores, nil)
	if err != nil {
		t.Fatalf("BuildUploadItems: %v", err)
	}
	if len(items) != 0 {
		t.Fatalf("root-match must exclude everything regardless of toggle, got %d items", len(items))
	}
}

func TestBuildUploadItemsUnmappedFileWithDestBase(t *testing.T) {
	root, ignores, mappings := uploadFixture(t)
	roots := []localbrowser.UploadRoot{{LocalPath: filepath.Join(root, "README.md")}}
	items, err := BuildUploadItems(context.Background(), root, mappings, roots, "/var/www/misc", false, ignores, nil)
	if err != nil {
		t.Fatalf("BuildUploadItems: %v", err)
	}
	if len(items) != 1 {
		t.Fatalf("items = %d, want 1", len(items))
	}
	if items[0].RemotePath != "/var/www/misc/README.md" {
		t.Fatalf("remote = %q, want /var/www/misc/README.md", items[0].RemotePath)
	}
}

func TestBuildUploadItemsUnmappedDirPreservesProjectRel(t *testing.T) {
	root, ignores, mappings := uploadFixture(t)
	// An unmapped folder inside the project: its project-relative path is
	// preserved under the picked base.
	sub := filepath.Join(root, "public/sub")
	roots := []localbrowser.UploadRoot{{LocalPath: sub}}
	items, err := BuildUploadItems(context.Background(), root, mappings, roots, "/var/www/misc", false, ignores, nil)
	if err != nil {
		t.Fatalf("BuildUploadItems: %v", err)
	}
	if len(items) != 1 {
		t.Fatalf("items = %d, want 1: %+v", len(items), items)
	}
	if items[0].RemotePath != "/var/www/misc/public/sub/other.txt" {
		t.Fatalf("remote = %q, want /var/www/misc/public/sub/other.txt", items[0].RemotePath)
	}
}

func TestBuildUploadItemsProgress(t *testing.T) {
	root, ignores, mappings := uploadFixture(t)
	roots := []localbrowser.UploadRoot{
		{LocalPath: filepath.Join(root, "public"), RemotePath: "/var/www/public"},
		{LocalPath: filepath.Join(root, "README.md")},
	}
	var stages []string
	done := 0
	items, err := BuildUploadItems(context.Background(), root, mappings, roots, "/var/www/misc", false, ignores, func(stage string, d, total int) {
		stages = append(stages, stage)
		done = d
	})
	if err != nil {
		t.Fatalf("BuildUploadItems: %v", err)
	}
	if len(items) != 5 {
		t.Fatalf("items = %d, want 5", len(items))
	}
	if done != 2 {
		t.Fatalf("progress done = %d, want 2 roots", done)
	}
	if len(stages) == 0 || stages[0] != "walking local files" {
		t.Fatalf("stages = %v", stages)
	}
}

func TestPromptForSecretsFirst(t *testing.T) {
	secrets := &config.Secrets{Accounts: map[string]config.AccountSecret{
		"k": {Password: "from-secrets", Passphrase: "phrase-from-secrets"},
	}}
	calls := 0
	prompt := PromptFor(config.Account{ID: "k"}, secrets, func(label string) (string, error) {
		calls++
		return "interactive", nil
	})
	if got, _ := prompt("SSH password"); got != "from-secrets" {
		t.Fatalf("password = %q, want from-secrets", got)
	}
	if got, _ := prompt("SSH key passphrase"); got != "phrase-from-secrets" {
		t.Fatalf("passphrase = %q, want phrase-from-secrets", got)
	}
	if calls != 0 {
		t.Fatalf("interactive prompt called %d times, want 0", calls)
	}
}

func TestPromptForPasswordEnvThenCaller(t *testing.T) {
	t.Setenv("PREFLIGHT_TEST_PROMPT_ENV", "from-env")
	account := config.Account{ID: "k"}
	account.Auth.PasswordEnv = "PREFLIGHT_TEST_PROMPT_ENV"
	prompt := PromptFor(account, &config.Secrets{Accounts: map[string]config.AccountSecret{}}, func(label string) (string, error) {
		return "interactive", nil
	})
	if got, _ := prompt("FTP password"); got != "from-env" {
		t.Fatalf("password = %q, want from-env", got)
	}
	bare := PromptFor(config.Account{ID: "k"}, &config.Secrets{Accounts: map[string]config.AccountSecret{}}, func(label string) (string, error) {
		return "interactive", nil
	})
	if got, _ := bare("SSH password"); got != "interactive" {
		t.Fatalf("password = %q, want interactive", got)
	}
}

func TestCachedPromptResolvesOnce(t *testing.T) {
	var calls atomic.Int32
	next := CachedPrompt(func(label string) (string, error) {
		calls.Add(1)
		return "secret", nil
	})
	for i := 0; i < 5; i++ {
		if got, err := next("SSH password"); err != nil || got != "secret" {
			t.Fatalf("call %d = %q, %v", i, got, err)
		}
	}
	if calls.Load() != 1 {
		t.Fatalf("underlying prompt called %d times, want 1", calls.Load())
	}
	if _, ok := any(next).(remote.SecretPrompt); !ok {
		t.Fatalf("CachedPrompt must return a remote.SecretPrompt")
	}
}

func TestApplyIgnorePersistsAndTeachesEngine(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	cfg := &config.Config{Projects: []config.Project{{ID: "p", Exclusions: []string{"vendor/"}}}}
	if err := cfg.Save(cfgPath); err != nil {
		t.Fatal(err)
	}
	ignores := ignoreengine.NewExclusionsOnly([]string{"vendor/"})
	project := &cfg.Projects[0]
	if err := ApplyIgnore(cfg, cfgPath, project, ignores, `sub/dir/file.txt`); err != nil {
		t.Fatalf("ApplyIgnore: %v", err)
	}
	if len(project.Exclusions) != 2 || project.Exclusions[1] != "sub/dir/file.txt" {
		t.Fatalf("exclusions = %v", project.Exclusions)
	}
	reloaded, err := config.Load(cfgPath)
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	if len(reloaded.Projects[0].Exclusions) != 2 {
		t.Fatalf("saved exclusions = %v", reloaded.Projects[0].Exclusions)
	}
	// Duplicate application is a no-op.
	if err := ApplyIgnore(cfg, cfgPath, project, ignores, `sub/dir/file.txt`); err != nil {
		t.Fatalf("ApplyIgnore duplicate: %v", err)
	}
	if len(project.Exclusions) != 2 {
		t.Fatalf("exclusions = %v, want no duplicate", project.Exclusions)
	}
}

func TestRunTaskFlowLookupError(t *testing.T) {
	cfg := &config.Config{}
	task := config.Task{ID: "deploy", Steps: []config.TaskStep{{AccountID: "missing", Run: "x"}}}
	var out bytes.Buffer
	err := RunTaskFlow(context.Background(), cfg, &config.Secrets{Accounts: map[string]config.AccountSecret{}}, task, &out, func(label string) (string, error) {
		return "", nil
	}, nil)
	if err == nil {
		t.Fatal("RunTaskFlow with unknown account should fail")
	}
}
