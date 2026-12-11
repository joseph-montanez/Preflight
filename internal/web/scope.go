package web

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"preflight/internal/config"
	"preflight/internal/git"
	ignoreengine "preflight/internal/ignore"
	"preflight/internal/localbrowser"
	"preflight/internal/searchlib"
)

// SearchCap bounds pipeline search responses; the remainder sets truncated.
const SearchCap = 500

// treeEntry is one row of a one-level scope listing.
type treeEntry struct {
	Name     string `json:"name"`
	Rel      string `json:"rel"`
	IsDir    bool   `json:"is_dir"`
	Mapping  string `json:"mapping"`
	Excluded bool   `json:"excluded"`
}

// handleProjectsSub dispatches /api/projects/{id}/tree (GET),
// /{id}/git-changes (GET) and /{id}/search (POST +CSRF).
func (s *Server) handleProjectsSub(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.EscapedPath(), "/api/projects/")
	segs := strings.Split(strings.Trim(rest, "/"), "/")
	if len(segs) != 2 {
		securityHeaders(w)
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
		return
	}
	id := segs[0]
	switch {
	case segs[1] == "tree" && r.Method == http.MethodGet:
		s.withAuth(func(w http.ResponseWriter, r *http.Request) { s.handleTree(w, r, id) }, false)(w, r)
	case segs[1] == "remote-tree" && r.Method == http.MethodGet:
		s.withAuth(func(w http.ResponseWriter, r *http.Request) { s.serveRemoteTree(w, r, id, true, "") }, false)(w, r)
	case segs[1] == "remote-dest-tree" && r.Method == http.MethodGet:
		s.withAuth(func(w http.ResponseWriter, r *http.Request) { s.serveRemoteTree(w, r, id, false, "/") }, false)(w, r)
	case segs[1] == "local-tree" && r.Method == http.MethodGet:
		s.withAuth(func(w http.ResponseWriter, r *http.Request) { s.serveLocalTree(w, r, id) }, false)(w, r)
	case segs[1] == "remote-file" && (r.Method == http.MethodGet || r.Method == http.MethodPut):
		s.handleRemoteFile(w, r, id)
	case segs[1] == "git-changes" && r.Method == http.MethodGet:
		s.withAuth(func(w http.ResponseWriter, r *http.Request) { s.handleGitChanges(w, r, id) }, false)(w, r)
	case segs[1] == "search" && r.Method == http.MethodPost:
		s.withAuth(func(w http.ResponseWriter, r *http.Request) { s.handleSearch(w, r, id) }, true)(w, r)
	default:
		securityHeaders(w)
		if r.Method != http.MethodGet && r.Method != http.MethodPost {
			w.Header().Set("Allow", "GET, POST")
			writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
			return
		}
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
	}
}

// lookupProject resolves a project from the fresh config.
func (s *Server) lookupProject(w http.ResponseWriter, id string) *config.Project {
	cfg := s.configOr500(w)
	if cfg == nil {
		return nil
	}
	project, err := cfg.Project(id)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "project not found"})
		return nil
	}
	return project
}

// cleanScopeRel normalizes a project-relative path, rejecting escapes.
func cleanScopeRel(raw string) (string, bool) {
	rel := strings.Trim(strings.ReplaceAll(raw, "\\", "/"), "/")
	if rel == "" || rel == "." {
		return "", true
	}
	if rel == ".." || strings.HasPrefix(rel, "../") || strings.Contains(rel, "/../") || strings.HasSuffix(rel, "/..") {
		return "", false
	}
	return rel, true
}

// handleTree lists one local level below ?path= (project root by
// default): entries carry the mapping label, the excluded flag for
// dimming, and the response carries the git-changed set once (when the
// project enables git status) rather than per row.
func (s *Server) handleTree(w http.ResponseWriter, r *http.Request, id string) {
	project := s.lookupProject(w, id)
	if project == nil {
		return
	}
	rel, ok := cleanScopeRel(r.URL.Query().Get("path"))
	if !ok {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "path must be relative to the project"})
		return
	}
	abs := filepath.Join(project.LocalRoot, filepath.FromSlash(rel))
	entries, err := os.ReadDir(abs)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "cannot list " + rel})
		return
	}
	mappings := project.EffectivePathMappings()
	eng, err := ignoreengine.New(project.LocalRoot, project.Exclusions)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "cannot load ignore rules"})
		return
	}
	var changed []string
	if project.GitStatus {
		// One ChangedPaths call per listing; the set rides top-level.
		if paths, err := git.ChangedPaths(project.LocalRoot, project.Exclusions); err == nil {
			changed = paths
		}
	}
	if changed == nil {
		changed = []string{}
	}
	out := make([]treeEntry, 0, len(entries))
	for _, e := range entries {
		name := e.Name()
		entryRel := name
		if rel != "" {
			entryRel = rel + "/" + name
		}
		isDir := e.IsDir()
		mapping := ""
		if remote, ok := localbrowser.ResolveRemotePath(filepath.Join(abs, name), mappings, project.LocalRoot); ok {
			mapping = remote
		}
		out = append(out, treeEntry{
			Name:     name,
			Rel:      entryRel,
			IsDir:    isDir,
			Mapping:  mapping,
			Excluded: eng.Ignored(entryRel, entryRel, isDir),
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"project_id": project.ID,
		"path":       rel,
		"entries":    out,
		"changed":    changed,
	})
}

// handleGitChanges returns the git-changed mapped scope list (empty array
// when clean), mirroring the -git flag semantics.
func (s *Server) handleGitChanges(w http.ResponseWriter, r *http.Request, id string) {
	project := s.lookupProject(w, id)
	if project == nil {
		return
	}
	changed := []string{}
	if paths, err := git.ChangedPaths(project.LocalRoot, project.Exclusions); err == nil {
		mappings := project.EffectivePathMappings()
		for _, p := range paths {
			if config.IsMappingCovered(p, false, mappings) {
				changed = append(changed, p)
			}
		}
	}
	sort.Strings(changed)
	writeJSON(w, http.StatusOK, map[string]any{"project_id": project.ID, "changes": changed})
}

// handleSearch runs the pipeline search over the project's dirs+files
// index, cancelable through the request context.
func (s *Server) handleSearch(w http.ResponseWriter, r *http.Request, id string) {
	project := s.lookupProject(w, id)
	if project == nil {
		return
	}
	var body struct {
		Query string `json:"query"`
		Scope string `json:"scope"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad json"})
		return
	}
	if strings.TrimSpace(body.Query) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "query is required"})
		return
	}
	filters, err := searchlib.ParseSearchQuery(body.Query)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	scopeRel, ok := cleanScopeRel(body.Scope)
	if !ok {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "scope must be relative to the project"})
		return
	}
	root := project.LocalRoot
	if scopeRel != "" {
		root = filepath.Join(project.LocalRoot, filepath.FromSlash(scopeRel))
	}
	ctx := r.Context()
	var dirs, files []string
	collect := func() error {
		return filepath.WalkDir(root, func(full string, e os.DirEntry, err error) error {
			if err != nil {
				if e != nil && e.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			if full == root {
				return nil
			}
			rel, err := filepath.Rel(project.LocalRoot, full)
			if err != nil {
				return nil
			}
			slash := filepath.ToSlash(rel)
			if e.IsDir() {
				dirs = append(dirs, slash)
			} else if e.Type().IsRegular() {
				files = append(files, slash)
			}
			return nil
		})
	}
	if err := collect(); err != nil {
		if ctx.Err() != nil {
			writeJSON(w, http.StatusRequestTimeout, map[string]string{"error": "canceled"})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "cannot scan scope"})
		return
	}
	results, err := searchlib.ApplySearchFilters(ctx, project.LocalRoot, dirs, files, filters)
	if err != nil {
		if ctx.Err() != nil || err == context.Canceled || err == context.DeadlineExceeded {
			writeJSON(w, http.StatusRequestTimeout, map[string]string{"error": "canceled"})
			return
		}
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	truncated := false
	if len(results) > SearchCap {
		results = results[:SearchCap]
		truncated = true
	}
	if results == nil {
		results = []searchlib.Result{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"project_id": project.ID,
		"results":    results,
		"truncated":  truncated,
	})
}
