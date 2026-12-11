// Download/upload scan jobs for the Phase 3 web tier.
//
// POST /api/jobs {kind:"download-scan", project_id, remote_paths[],
// dest_base?} walks the marked remote paths (ignore-free) into download
// plan items; {kind:"upload-scan", project_id, local_paths[],
// remote_base?, skip_excluded?} walks the marked project-relative local
// paths into upload items. Afterwards both behave exactly like a
// sync-scan: the same server-held plan shape, paging, review actions,
// diff (not_applicable for one-sided rows), summary, stale-checked
// execute, cancel, and retry machinery — all shared via the syncJobState
// helpers in syncjobs.go.
package web

import (
	"context"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"preflight/internal/appservice"
	diffengine "preflight/internal/diff"
	ignoreengine "preflight/internal/ignore"
	"preflight/internal/localbrowser"
	"preflight/internal/remotebrowser"
	"preflight/internal/syncer"
)

// handleDownloadScanCreate validates a download-scan launch and starts
// the runner. destBase is required iff any marked path lies outside
// every mapping; it must name an existing local directory.
func (s *Server) handleDownloadScanCreate(w http.ResponseWriter, projectID string, remotePaths []string, destBase string, workers, compare int) {
	if strings.TrimSpace(projectID) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "project_id is required"})
		return
	}
	cfg := s.configOr500(w)
	if cfg == nil {
		return
	}
	project, err := cfg.Project(projectID)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "project not found"})
		return
	}
	if len(remotePaths) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "remote_paths is required"})
		return
	}
	mappings := project.EffectivePathMappings()
	roots := make([]remotebrowser.DownloadRoot, 0, len(remotePaths))
	var unmapped []string
	for _, raw := range remotePaths {
		p := cleanRemoteAbs(raw)
		if p == "" {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "remote paths must be absolute"})
			return
		}
		local, ok := remotebrowser.ResolveLocalPath(p, mappings, project.LocalRoot)
		if !ok {
			local = ""
			unmapped = append(unmapped, p)
		}
		roots = append(roots, remotebrowser.DownloadRoot{RemotePath: p, LocalPath: local})
	}
	db := strings.TrimSpace(destBase)
	if db != "" {
		if !filepath.IsAbs(db) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "dest_base must be an absolute local path"})
			return
		}
		db = filepath.Clean(db)
		if fi, err := os.Stat(db); err != nil || !fi.IsDir() {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "dest_base is not a directory: " + db})
			return
		}
	}
	if len(unmapped) > 0 && db == "" {
		if unmapped == nil {
			unmapped = []string{}
		}
		sort.Strings(unmapped)
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "dest_base is required for paths outside every mapping", "unmapped": unmapped})
		return
	}
	workers, compare, err = s.syncPoolDefaults(workers, compare)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	sort.Slice(roots, func(i, j int) bool { return roots[i].RemotePath < roots[j].RemotePath })
	j, ctx, current, ok := s.jobs.StartRaw(JobKindDownloadScan, "download "+projectID)
	if !ok {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "another job is active", "job_id": current})
		return
	}
	st := newSyncJobState(s, j, ctx, projectID, "", nil, workers, compare)
	st.mode = "download"
	st.dlRoots = roots
	st.destBase = db
	s.jobs.setSync(j.ID, st)
	go func() {
		defer s.jobs.release(j)
		s.runDownloadScan(ctx, j, st)
	}()
	writeJSON(w, http.StatusCreated, j.snapshot())
}

// handleUploadScanCreate validates an upload-scan launch and starts the
// runner. remoteBase (from "/") is required iff any marked path lies
// outside every mapping.
func (s *Server) handleUploadScanCreate(w http.ResponseWriter, projectID string, localPaths []string, remoteBase string, skipExcluded bool, workers, compare int) {
	if strings.TrimSpace(projectID) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "project_id is required"})
		return
	}
	cfg := s.configOr500(w)
	if cfg == nil {
		return
	}
	project, err := cfg.Project(projectID)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "project not found"})
		return
	}
	if len(localPaths) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "local_paths is required"})
		return
	}
	mappings := project.EffectivePathMappings()
	roots := make([]localbrowser.UploadRoot, 0, len(localPaths))
	var unmapped []string
	for _, raw := range localPaths {
		if strings.TrimSpace(raw) == "" {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "local paths must be project-relative"})
			return
		}
		rel, ok := cleanScopeRel(raw)
		if !ok || rel == "" {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "local paths must be relative to the project"})
			return
		}
		abs := filepath.Join(project.LocalRoot, filepath.FromSlash(rel))
		remote, ok := localbrowser.ResolveRemotePath(abs, mappings, project.LocalRoot)
		if !ok {
			remote = ""
			unmapped = append(unmapped, rel)
		}
		roots = append(roots, localbrowser.UploadRoot{LocalPath: abs, RemotePath: remote})
	}
	rb := strings.TrimSpace(remoteBase)
	if rb != "" {
		if !strings.HasPrefix(strings.ReplaceAll(rb, "\\", "/"), "/") {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "remote_base must be an absolute remote path"})
			return
		}
		rb = path.Clean(strings.ReplaceAll(rb, "\\", "/"))
	}
	if len(unmapped) > 0 && rb == "" {
		if unmapped == nil {
			unmapped = []string{}
		}
		sort.Strings(unmapped)
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "remote_base is required for paths outside every mapping", "unmapped": unmapped})
		return
	}
	workers, compare, err = s.syncPoolDefaults(workers, compare)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	sort.Slice(roots, func(i, j int) bool { return roots[i].LocalPath < roots[j].LocalPath })
	j, ctx, current, ok := s.jobs.StartRaw(JobKindUploadScan, "upload "+projectID)
	if !ok {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "another job is active", "job_id": current})
		return
	}
	st := newSyncJobState(s, j, ctx, projectID, "", nil, workers, compare)
	st.mode = "upload"
	st.ulRoots = roots
	st.remoteBase = rb
	st.skipExcluded = skipExcluded
	s.jobs.setSync(j.ID, st)
	go func() {
		defer s.jobs.release(j)
		s.runUploadScan(ctx, j, st)
	}()
	writeJSON(w, http.StatusCreated, j.snapshot())
}

// runDownloadScan walks the marked remote paths (ignore-free) into
// download items, then holds the plan exactly like a sync-scan.
func (s *Server) runDownloadScan(ctx context.Context, j *Job, st *syncJobState) {
	project, account, err := s.resolveScanConfig(st)
	if err != nil {
		j.appendEvent("error", err.Error())
		j.finish(JobError)
		return
	}
	st.accountID = account.ID
	prompt := st.secretPromptFor(*account)

	clients, stop, ok := s.openScanConns(ctx, j, st, *account, prompt)
	if !ok {
		return
	}
	defer stop()

	ignores, err := ignoreengine.New(project.LocalRoot, project.Exclusions)
	if err != nil {
		finishScanError(ctx, j, clients, err)
		return
	}
	j.appendEvent("start", "scanning downloads "+project.Name)
	items, err := appservice.BuildDownloadItems(ctx, clients[0], st.dlRoots, st.destBase, scanProgress(j))
	if err != nil {
		finishScanError(ctx, j, clients, err)
		return
	}
	st.storeScanPlan(j, items, clients, &syncer.Planner{
		Project:        *project,
		Client:         clients[0],
		Diff:           diffengine.NewEngine(),
		Ignore:         ignores,
		CompareClients: clients,
	})
}

// runUploadScan walks the marked local paths into upload items (a marked
// path matching an exclusion is excluded outright regardless of the
// toggle — see appservice.BuildUploadItems), then holds the plan
// exactly like a sync-scan.
func (s *Server) runUploadScan(ctx context.Context, j *Job, st *syncJobState) {
	project, account, err := s.resolveScanConfig(st)
	if err != nil {
		j.appendEvent("error", err.Error())
		j.finish(JobError)
		return
	}
	st.accountID = account.ID
	prompt := st.secretPromptFor(*account)

	clients, stop, ok := s.openScanConns(ctx, j, st, *account, prompt)
	if !ok {
		return
	}
	defer stop()

	ignores, err := ignoreengine.New(project.LocalRoot, project.Exclusions)
	if err != nil {
		finishScanError(ctx, j, clients, err)
		return
	}
	j.appendEvent("start", "scanning uploads "+project.Name)
	items, err := appservice.BuildUploadItems(ctx, project.LocalRoot, project.EffectivePathMappings(), st.ulRoots, st.remoteBase, st.skipExcluded, ignores, scanProgress(j))
	if err != nil {
		finishScanError(ctx, j, clients, err)
		return
	}
	st.storeScanPlan(j, items, clients, &syncer.Planner{
		Project:        *project,
		Client:         clients[0],
		Diff:           diffengine.NewEngine(),
		Ignore:         ignores,
		CompareClients: clients,
	})
}
