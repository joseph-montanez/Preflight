// Local + remote file editors for the Phase 6 web tier.
//
// GET /api/files/local?path=<server-abs-or-project-rel>[&project_id=]
// returns {path, content, size, mtime, truncated:false} for text files
// only. PUT /api/files/local {path, project_id?, content, base_mtime?,
// base_size?, force?} writes the server-PC file (local files always mean
// the server filesystem; no browser-device transfer).
//
// GET /api/projects/:id/remote-file?path=<abs> fetches the remote file
// over the browse-session pool (stored credentials only, 503 fail-closed
// like the Phase 3 browse) returning {path, content, size, mtime, hash}.
// PUT /api/projects/:id/remote-file {path, content, base_hash?,
// base_mtime?, force?} uploads explicitly: 409 on drift unless forced.
//
// Shared guards: directories rejected, files over editorMaxBytes get 413
// with the size, NUL in the first 8 KiB probe gets 415. Local writes are
// atomic (temp + rename in the same dir) and preserve mode bits; remote
// uploads use staging + rename when the transport allows (mirroring the
// executor) with best-effort mtime handling. Secrets never touch these
// payloads beyond the stored-credential browse session.
package web

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"preflight/internal/config"
	"preflight/internal/domain"
)

// editorMaxBytes is the largest file the editors open. It reuses the
// text-diff bound so the SPA never pulls a file the review cannot diff.
const editorMaxBytes = domain.MaxTextDiffBytes

// editorProbeBytes bounds the binary sniff: a NUL byte in this prefix
// marks the file binary.
const editorProbeBytes = 8 << 10

// editorTime serializes file times for GET/PUT round-trips.
func editorTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339Nano)
}

// resolveLocalEdit maps one editor path to the server filesystem. With a
// project it is either project-relative (preferred, like the scope
// browser) or an absolute path inside that project's local_root; without
// a project it must be absolute and inside the allowlist (any project's
// local_root, or ~ for the picker flows that mirror the TUI destination
// picker). Anything else is a 400.
func resolveLocalEdit(projects []config.Project, project *config.Project, raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", errEditBadPath
	}
	if project != nil {
		if filepath.IsAbs(trimmed) {
			abs := filepath.Clean(trimmed)
			if !withinDir(abs, project.LocalRoot) {
				return "", errEditBadPath
			}
			return abs, nil
		}
		rel, ok := cleanScopeRel(trimmed)
		if !ok {
			return "", errEditBadPath
		}
		return filepath.Join(project.LocalRoot, filepath.FromSlash(rel)), nil
	}
	if !filepath.IsAbs(trimmed) {
		return "", errEditBadPath
	}
	abs := filepath.Clean(trimmed)
	for _, p := range projects {
		if p.LocalRoot != "" && withinDir(abs, p.LocalRoot) {
			return abs, nil
		}
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" && withinDir(abs, home) {
		return abs, nil
	}
	return "", errEditBadPath
}

// withinDir reports whether abs lies inside root (or equals it).
func withinDir(abs, root string) bool {
	rel, err := filepath.Rel(root, abs)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// errEditBadPath marks a path outside the editor reach (mapped to 400).
var errEditBadPath = errEditPath("path escapes the editable roots")

type errEditPath string

func (e errEditPath) Error() string { return string(e) }

// sniffBinary reports a NUL byte in the probe prefix.
func sniffBinary(prefix []byte) bool {
	if len(prefix) > editorProbeBytes {
		prefix = prefix[:editorProbeBytes]
	}
	return bytes.IndexByte(prefix, 0) >= 0
}

// editFilePayload is the shared GET shape.
type editFilePayload struct {
	Path      string `json:"path"`
	Content   string `json:"content"`
	Size      int64  `json:"size"`
	MTime     string `json:"mtime"`
	Hash      string `json:"hash,omitempty"`
	Truncated bool   `json:"truncated"`
}

// readLocalEdit stats and reads one server file behind the guards.
func readLocalEdit(abs string) (content []byte, size int64, mtime string, mode os.FileMode, status int, errBody map[string]any) {
	fi, err := os.Stat(abs)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, 0, "", 0, http.StatusNotFound, map[string]any{"error": "not found"}
		}
		return nil, 0, "", 0, http.StatusBadRequest, map[string]any{"error": "cannot stat " + abs}
	}
	if fi.IsDir() {
		return nil, 0, "", 0, http.StatusBadRequest, map[string]any{"error": "not a file: " + abs}
	}
	if fi.Size() > editorMaxBytes {
		return nil, fi.Size(), "", 0, http.StatusRequestEntityTooLarge, map[string]any{"error": "file too large", "size": fi.Size()}
	}
	f, err := os.Open(abs)
	if err != nil {
		return nil, 0, "", 0, http.StatusBadRequest, map[string]any{"error": "cannot open " + abs}
	}
	probe := make([]byte, editorProbeBytes)
	n, _ := io.ReadFull(f, probe)
	if sniffBinary(probe[:n]) {
		_ = f.Close()
		return nil, fi.Size(), "", 0, http.StatusUnsupportedMediaType, map[string]any{"error": "binary file", "size": fi.Size()}
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		_ = f.Close()
		return nil, 0, "", 0, http.StatusInternalServerError, map[string]any{"error": "cannot read " + abs}
	}
	data, err := io.ReadAll(io.LimitReader(f, editorMaxBytes+1))
	_ = f.Close()
	if err != nil {
		return nil, 0, "", 0, http.StatusInternalServerError, map[string]any{"error": "cannot read " + abs}
	}
	if int64(len(data)) > editorMaxBytes {
		return nil, fi.Size(), "", 0, http.StatusRequestEntityTooLarge, map[string]any{"error": "file too large", "size": fi.Size()}
	}
	return data, fi.Size(), editorTime(fi.ModTime()), fi.Mode(), 0, nil
}

// handleLocalFile dispatches GET (auth only) and PUT (+CSRF) for the
// server-PC file editor.
func (s *Server) handleLocalFile(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		s.withAuth(s.serveLocalFileGet, false)(w, r)
	case http.MethodPut:
		s.withAuth(s.serveLocalFilePut, true)(w, r)
	default:
		securityHeaders(w)
		w.Header().Set("Allow", "GET, PUT")
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
	}
}

// lookupEditProject resolves ?project_id= ("" means no project).
func (s *Server) lookupEditProject(w http.ResponseWriter, id string) (*config.Project, bool) {
	if strings.TrimSpace(id) == "" {
		return nil, true
	}
	project := s.lookupProject(w, id)
	if project == nil {
		return nil, false
	}
	return project, true
}

func (s *Server) serveLocalFileGet(w http.ResponseWriter, r *http.Request) {
	project, ok := s.lookupEditProject(w, r.URL.Query().Get("project_id"))
	if !ok {
		return
	}
	cfg := s.configOr500(w)
	if cfg == nil {
		return
	}
	projects := cfg.Projects
	abs, err := resolveLocalEdit(projects, project, r.URL.Query().Get("path"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	content, size, mtime, _, status, errBody := readLocalEdit(abs)
	if status != 0 {
		writeJSON(w, status, errBody)
		return
	}
	writeJSON(w, http.StatusOK, editFilePayload{Path: abs, Content: string(content), Size: size, MTime: mtime})
}

// localPutBody is the PUT /api/files/local shape.
type localPutBody struct {
	Path      string `json:"path"`
	ProjectID string `json:"project_id"`
	Content   string `json:"content"`
	BaseMTime string `json:"base_mtime"`
	BaseSize  *int64 `json:"base_size"`
	Force     bool   `json:"force"`
}

func (s *Server) serveLocalFilePut(w http.ResponseWriter, r *http.Request) {
	var body localPutBody
	if err := decodeJSON(r, &body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad json"})
		return
	}
	project, ok := s.lookupEditProject(w, body.ProjectID)
	if !ok {
		return
	}
	cfg := s.configOr500(w)
	if cfg == nil {
		return
	}
	projects := cfg.Projects
	abs, err := resolveLocalEdit(projects, project, body.Path)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if int64(len(body.Content)) > editorMaxBytes {
		writeJSON(w, http.StatusRequestEntityTooLarge, map[string]any{"error": "content too large", "size": int64(len(body.Content))})
		return
	}
	fi, err := os.Stat(abs)
	if err != nil {
		if os.IsNotExist(err) {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "cannot stat"})
		return
	}
	if fi.IsDir() {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "not a file"})
		return
	}
	if !body.Force {
		if body.BaseMTime != "" && editorTime(fi.ModTime()) != body.BaseMTime {
			writeJSON(w, http.StatusConflict, map[string]any{"error": "stale: file changed since read", "size": fi.Size(), "mtime": editorTime(fi.ModTime())})
			return
		}
		if body.BaseSize != nil && *body.BaseSize != fi.Size() {
			writeJSON(w, http.StatusConflict, map[string]any{"error": "stale: file changed since read", "size": fi.Size(), "mtime": editorTime(fi.ModTime())})
			return
		}
	}
	if err := atomicWriteFile(abs, []byte(body.Content), fi.Mode()); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "cannot write: " + err.Error()})
		return
	}
	after, err := os.Stat(abs)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "cannot stat after write"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"path": abs, "size": after.Size(), "mtime": editorTime(after.ModTime())})
}

// atomicWriteFile writes data via temp + rename in the same directory
// (cheap atomicity) and preserves the existing mode bits.
func atomicWriteFile(abs string, data []byte, mode os.FileMode) error {
	dir := filepath.Dir(abs)
	tmp, err := os.CreateTemp(dir, ".preflight-edit-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	_ = tmp.Chmod(mode.Perm())
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	if err := os.Rename(tmpName, abs); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	return nil
}

// handleRemoteFile dispatches GET (auth only) and PUT (+CSRF) for one
// absolute remote path behind the browse-session pool.
func (s *Server) handleRemoteFile(w http.ResponseWriter, r *http.Request, id string) {
	switch r.Method {
	case http.MethodGet:
		s.withAuth(func(w http.ResponseWriter, r *http.Request) { s.serveRemoteFileGet(w, r, id) }, false)(w, r)
	case http.MethodPut:
		s.withAuth(func(w http.ResponseWriter, r *http.Request) { s.serveRemoteFilePut(w, r, id) }, true)(w, r)
	default:
		securityHeaders(w)
		w.Header().Set("Allow", "GET, PUT")
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
	}
}

// remoteAccount resolves the project's account from the fresh config.
func (s *Server) remoteAccount(w http.ResponseWriter, project config.Project) (*config.Account, bool) {
	fresh := s.freshConfig()
	if fresh == nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "cannot read " + s.ConfigPath})
		return nil, false
	}
	account, err := fresh.Account(project.AccountID)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "account not found"})
		return nil, false
	}
	return account, true
}

// browseErr maps a browse-pool failure to its status/body (503 when the
// stored credentials cannot cover the session, like the Phase 3 tree).
func browseErr(err error) (int, map[string]string) {
	if strings.Contains(err.Error(), errBrowseNoSecret.Error()) {
		return http.StatusServiceUnavailable, map[string]string{"error": err.Error()}
	}
	return http.StatusBadRequest, map[string]string{"error": err.Error()}
}

// remoteEditError carries a guarded remote-read failure.
type remoteEditError struct {
	status int
	msg    string
	size   int64
}

func (e remoteEditError) Error() string { return e.msg }

func (s *Server) serveRemoteFileGet(w http.ResponseWriter, r *http.Request, id string) {
	project := s.lookupProject(w, id)
	if project == nil {
		return
	}
	account, ok := s.remoteAccount(w, *project)
	if !ok {
		return
	}
	abs := cleanRemoteAbs(r.URL.Query().Get("path"))
	if abs == "" || !strings.HasPrefix(abs, "/") || abs == "/" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "path must be an absolute file path"})
		return
	}
	var out []byte
	var size int64
	var mtime string
	if err := s.withBrowse(*account, func(c domain.RemoteClient) error {
		meta, err := c.Stat(abs)
		if err != nil {
			return err
		}
		if meta.Mode.IsDir() {
			return remoteEditError{status: http.StatusBadRequest, msg: "not a file: " + abs}
		}
		if meta.Size > editorMaxBytes {
			return remoteEditError{status: http.StatusRequestEntityTooLarge, msg: "file too large", size: meta.Size}
		}
		rc, err := c.OpenReader(abs)
		if err != nil {
			return err
		}
		defer func() { _ = rc.Close() }()
		data, err := io.ReadAll(io.LimitReader(rc, editorMaxBytes+1))
		if err != nil {
			return err
		}
		if int64(len(data)) > editorMaxBytes {
			return remoteEditError{status: http.StatusRequestEntityTooLarge, msg: "file too large", size: int64(len(data))}
		}
		if sniffBinary(data) {
			return remoteEditError{status: http.StatusUnsupportedMediaType, msg: "binary file", size: meta.Size}
		}
		out, size, mtime = data, meta.Size, editorTime(meta.ModTime)
		return nil
	}); err != nil {
		if rerr, ok := err.(remoteEditError); ok {
			body := map[string]any{"error": rerr.msg}
			if rerr.size != 0 {
				body["size"] = rerr.size
			}
			writeJSON(w, rerr.status, body)
			return
		}
		status, body := browseErr(err)
		writeJSON(w, status, body)
		return
	}
	sum := sha256.Sum256(out)
	writeJSON(w, http.StatusOK, editFilePayload{Path: abs, Content: string(out), Size: size, MTime: mtime, Hash: hex.EncodeToString(sum[:])})
}

// remotePutBody is the PUT /api/projects/:id/remote-file shape: one
// explicit save per Save click, never autosaved.
type remotePutBody struct {
	Path      string `json:"path"`
	Content   string `json:"content"`
	BaseHash  string `json:"base_hash"`
	BaseMTime string `json:"base_mtime"`
	Force     bool   `json:"force"`
}

func (s *Server) serveRemoteFilePut(w http.ResponseWriter, r *http.Request, id string) {
	project := s.lookupProject(w, id)
	if project == nil {
		return
	}
	account, ok := s.remoteAccount(w, *project)
	if !ok {
		return
	}
	var body remotePutBody
	if err := decodeJSON(r, &body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad json"})
		return
	}
	abs := cleanRemoteAbs(body.Path)
	if abs == "" || !strings.HasPrefix(abs, "/") {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "path must be an absolute file path"})
		return
	}
	if int64(len(body.Content)) > editorMaxBytes {
		writeJSON(w, http.StatusRequestEntityTooLarge, map[string]any{"error": "content too large", "size": int64(len(body.Content))})
		return
	}
	var curSize int64
	var curMTime, curHash string
	if err := s.withBrowse(*account, func(c domain.RemoteClient) error {
		meta, err := c.Stat(abs)
		if err != nil {
			return err
		}
		if meta.Mode.IsDir() {
			return remoteEditError{status: http.StatusBadRequest, msg: "not a file: " + abs}
		}
		rc, err := c.OpenReader(abs)
		if err != nil {
			return err
		}
		data, err := io.ReadAll(io.LimitReader(rc, editorMaxBytes+1))
		_ = rc.Close()
		if err != nil {
			return err
		}
		if int64(len(data)) > editorMaxBytes {
			return remoteEditError{status: http.StatusRequestEntityTooLarge, msg: "current file too large", size: int64(len(data))}
		}
		sum := sha256.Sum256(data)
		curSize, curMTime, curHash = meta.Size, editorTime(meta.ModTime), hex.EncodeToString(sum[:])
		return nil
	}); err != nil {
		if rerr, ok := err.(remoteEditError); ok {
			writeJSON(w, rerr.status, map[string]any{"error": rerr.msg})
			return
		}
		status, errBody := browseErr(err)
		writeJSON(w, status, errBody)
		return
	}
	if !body.Force {
		drifted := false
		if body.BaseHash != "" && body.BaseHash != curHash {
			drifted = true
		} else if body.BaseHash == "" && body.BaseMTime != "" && body.BaseMTime != curMTime {
			drifted = true
		}
		if drifted {
			writeJSON(w, http.StatusConflict, map[string]any{
				"error": "stale: remote file changed since read",
				"size":  curSize, "mtime": curMTime, "hash": curHash,
			})
			return
		}
	}
	if err := s.withBrowse(*account, func(c domain.RemoteClient) error {
		return writeRemoteEdit(c, abs, []byte(body.Content))
	}); err != nil {
		status, errBody := browseErr(err)
		writeJSON(w, status, errBody)
		return
	}
	var newSize int64
	var newMTime, newHash string
	sum := sha256.Sum256([]byte(body.Content))
	newHash = hex.EncodeToString(sum[:])
	if err := s.withBrowse(*account, func(c domain.RemoteClient) error {
		meta, err := c.Stat(abs)
		if err != nil {
			return err
		}
		newSize, newMTime = meta.Size, editorTime(meta.ModTime)
		return nil
	}); err != nil {
		status, errBody := browseErr(err)
		writeJSON(w, status, errBody)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"path": abs, "size": newSize, "mtime": newMTime, "hash": newHash})
}

// writeRemoteEdit uploads one buffer, staging through tmp + rename when
// the transport allows (mirroring the executor's atomicity) with a
// best-effort mtime stamp transports may otherwise skip.
func writeRemoteEdit(c domain.RemoteClient, abs string, data []byte) error {
	write := func(target string) error {
		wc, err := c.OpenWriter(target)
		if err != nil {
			return err
		}
		if _, err := wc.Write(data); err != nil {
			_ = wc.Close()
			return err
		}
		return wc.Close()
	}
	if renamer, ok := c.(domain.RenameCapable); ok {
		tmp := abs + ".preflight-tmp"
		if err := write(tmp); err != nil {
			return err
		}
		if err := renamer.Rename(tmp, abs); err != nil {
			_ = c.Remove(tmp)
			if err2 := write(abs); err2 != nil {
				return err
			}
		}
	} else if err := write(abs); err != nil {
		return err
	}
	if tc, ok := c.(domain.ChtimesCapable); ok {
		now := time.Now()
		_ = tc.Chtimes(abs, now, now)
	}
	return nil
}
