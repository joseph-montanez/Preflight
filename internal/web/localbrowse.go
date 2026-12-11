// Local file browsers for the Phase 3 web tier.
//
// GET /api/projects/:id/local-tree lists one local level under
// local_root via os.ReadDir. .gitignore never hides here; exclusions
// only dim (the excluded flag), and ?skip_excluded=1 omits excluded
// rows from the listing (default 0 shows and includes everything, like
// the TUI with the e toggle off). Mapping base dirs are pinned at the
// top of the project-root listing with their remote-target labels,
// like the TUI mapping roots. GET /api/local-fs-tree backs the
// unmapped-download local destination picker: it lists the server-PC
// filesystem starting at ~ (same reach as the TUI destination picker),
// with no mapping or exclusion logic.
package web

import (
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"preflight/internal/config"
	ignoreengine "preflight/internal/ignore"
	"preflight/internal/localbrowser"
)

// localEntryDTO is one row of a local listing. MappedRemote is the
// remote path the entry maps to, or null when it lies outside every
// mapping.
type localEntryDTO struct {
	Name         string  `json:"name"`
	Rel          string  `json:"rel"`
	IsDir        bool    `json:"is_dir"`
	Excluded     bool    `json:"excluded"`
	MappedRemote *string `json:"mapped_remote,omitempty"`
}

// localFSDTO is one row of the server-PC filesystem picker.
type localFSDTO struct {
	Name  string `json:"name"`
	Abs   string `json:"abs"`
	IsDir bool   `json:"is_dir"`
}

// localMappingBase is the absolute local dir a non-root mapping points
// at ("" for a root mapping, which needs no pin: the listing itself is
// the project root).
func localMappingBase(localRoot string, mapping config.PathMapping) string {
	local := strings.Trim(strings.ReplaceAll(mapping.LocalPath, "\\", "/"), "/")
	if local == "" || local == "." {
		return ""
	}
	return filepath.Join(localRoot, filepath.FromSlash(local))
}

// mappingBaseRel renders a mapping base as a project-relative path.
func mappingBaseRel(localRoot, abs string) string {
	rel, err := filepath.Rel(localRoot, abs)
	if err != nil {
		return ""
	}
	return filepath.ToSlash(rel)
}

// serveLocalTree answers one project-local level.
func (s *Server) serveLocalTree(w http.ResponseWriter, r *http.Request, id string) {
	project := s.lookupProject(w, id)
	if project == nil {
		return
	}
	rel, ok := cleanScopeRel(r.URL.Query().Get("path"))
	if !ok {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "path must be relative to the project"})
		return
	}
	skipExcluded := false
	if v := strings.TrimSpace(r.URL.Query().Get("skip_excluded")); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			skipExcluded = n != 0
		} else {
			skipExcluded = v == "true" || strings.EqualFold(v, "yes")
		}
	}
	abs := filepath.Join(project.LocalRoot, filepath.FromSlash(rel))
	infos, err := os.ReadDir(abs)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "cannot list " + rel})
		return
	}
	eng, err := ignoreengine.New(project.LocalRoot, project.Exclusions)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "cannot load ignore rules"})
		return
	}
	mappings := project.EffectivePathMappings()
	out := make([]localEntryDTO, 0, len(infos)+len(mappings))
	// Pin non-root mapping bases at the top with their remote-target
	// labels (navigation shortcuts, like the TUI mapping roots). Pins
	// always show so navigation never strands the picker, even when a
	// base itself matches an exclusion.
	pins := 0
	if rel == "" {
		for _, mapping := range mappings {
			base := localMappingBase(project.LocalRoot, mapping)
			if base == "" {
				continue
			}
			baseRel := mappingBaseRel(project.LocalRoot, base)
			remote := strings.TrimSpace(mapping.RemotePath)
			out = append(out, localEntryDTO{
				Name: baseRel, Rel: baseRel, IsDir: true,
				Excluded:     eng.Ignored(baseRel, baseRel, true),
				MappedRemote: &remote,
			})
			pins++
		}
	}
	for _, info := range infos {
		name := info.Name()
		entryRel := name
		if rel != "" {
			entryRel = rel + "/" + name
		}
		isDir := info.IsDir()
		excluded := eng.Ignored(entryRel, entryRel, isDir)
		if skipExcluded && excluded {
			continue
		}
		var mapped *string
		if remote, ok := localbrowser.ResolveRemotePath(filepath.Join(abs, name), mappings, project.LocalRoot); ok {
			mapped = &remote
		}
		out = append(out, localEntryDTO{
			Name: name, Rel: entryRel, IsDir: isDir,
			Excluded: excluded, MappedRemote: mapped,
		})
	}
	// Pins first, then dirs-first case-insensitive like the TUI.
	sort.Slice(out[pins:], func(i, j int) bool {
		a, b := out[pins+i], out[pins+j]
		if a.IsDir != b.IsDir {
			return a.IsDir
		}
		return strings.ToLower(a.Name) < strings.ToLower(b.Name)
	})
	if out == nil {
		out = []localEntryDTO{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"project_id": project.ID,
		"path":       rel,
		"entries":    out,
	})
}

// handleLocalFSTree serves GET /api/local-fs-tree (auth applied at
// routing).
func (s *Server) handleLocalFSTree(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	s.serveLocalFSTree(w, r)
}

// serveLocalFSTree answers one server-PC level for the destination
// picker. Empty path starts at the user's home directory.
func (s *Server) serveLocalFSTree(w http.ResponseWriter, r *http.Request) {
	raw := strings.TrimSpace(r.URL.Query().Get("path"))
	dir := raw
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil || home == "" {
			home = "."
		}
		dir = home
	}
	if !filepath.IsAbs(dir) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "path must be absolute"})
		return
	}
	dir = filepath.Clean(dir)
	infos, err := os.ReadDir(dir)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "cannot list " + dir})
		return
	}
	out := make([]localFSDTO, 0, len(infos))
	for _, info := range infos {
		out = append(out, localFSDTO{
			Name: info.Name(), Abs: filepath.Join(dir, info.Name()), IsDir: info.IsDir(),
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].IsDir != out[j].IsDir {
			return out[i].IsDir
		}
		return strings.ToLower(out[i].Name) < strings.ToLower(out[j].Name)
	})
	if out == nil {
		out = []localFSDTO{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"path": dir, "entries": out})
}
