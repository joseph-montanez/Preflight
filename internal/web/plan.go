package web

import (
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"preflight/internal/appservice"
	"preflight/internal/difflib"
	"preflight/internal/domain"
	ignoreengine "preflight/internal/ignore"
	"preflight/internal/syncer"
)

// Assumed plan paging defaults (recorded: spec names per_page default 200
// and max 1000 without a page default; page defaults to 1).
const (
	defaultPlanPerPage = 200
	maxPlanPerPage     = 1000
)

// syncStateOf loads the job and its sync sidecar for plan routes.
func (s *Server) syncStateOf(w http.ResponseWriter, id string) (*Job, *syncJobState, bool) {
	j, ok := s.jobs.Get(id)
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "job not found"})
		return nil, nil, false
	}
	st, ok := s.jobs.getSync(id)
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "not a sync job"})
		return nil, nil, false
	}
	return j, st, true
}

// planRow projects one plan item to its DTO (never SyncFileItem).
func planRow(item *domain.SyncFileItem, key string) PlanItemDTO {
	row := PlanItemDTO{
		Key:        key,
		Scope:      item.Scope,
		Path:       item.RelativePath,
		LocalPath:  item.LocalPath,
		RemotePath: item.RemotePath,
		Action:     actionSlug(item.Action),
	}
	if item.LocalStat != nil && item.LocalStat.Exists {
		row.LocalSize = item.LocalStat.Size
		if !item.LocalStat.ModTime.IsZero() {
			row.LocalMTime = item.LocalStat.ModTime.UTC().Format(time.RFC3339)
		}
	}
	if item.RemoteStat != nil && item.RemoteStat.Exists {
		row.RemoteSize = item.RemoteStat.Size
		if !item.RemoteStat.ModTime.IsZero() {
			row.RemoteMTime = item.RemoteStat.ModTime.UTC().Format(time.RFC3339)
		}
	}
	if item.DiffDetails != nil {
		row.DiffSummary = item.DiffDetails.Summary
		row.DiffTooLarge = item.DiffDetails.TooLarge
	}
	return row
}

// handlePlan serves GET (paged/filtered plan) and PATCH (set one action).
func (s *Server) handlePlan(w http.ResponseWriter, r *http.Request, id string) {
	_, st, ok := s.syncStateOf(w, id)
	if !ok {
		return
	}
	if r.Method == http.MethodPatch {
		s.handlePlanSet(w, r, st)
		return
	}
	q := r.URL.Query()
	pendingOnly := true
	if v := strings.TrimSpace(q.Get("pending_only")); v == "false" || v == "0" {
		pendingOnly = false
	}
	filter := strings.ToLower(strings.TrimSpace(q.Get("q")))
	page := 1
	if v, err := strconv.Atoi(strings.TrimSpace(q.Get("page"))); err == nil && v > 0 {
		page = v
	}
	perPage := defaultPlanPerPage
	if v, err := strconv.Atoi(strings.TrimSpace(q.Get("per_page"))); err == nil && v > 0 {
		perPage = v
	}
	if perPage > maxPlanPerPage {
		perPage = maxPlanPerPage
	}
	st.mu.Lock()
	rows := make([]PlanItemDTO, 0, len(st.items))
	for _, item := range st.items {
		if pendingOnly && item.Action == domain.ActionSkip {
			continue
		}
		key := syncer.EventKey(item.Scope, item.RelativePath)
		if filter != "" && !strings.Contains(strings.ToLower(key), filter) {
			continue
		}
		rows = append(rows, planRow(item, key))
	}
	st.mu.Unlock()
	total := len(rows)
	start := (page - 1) * perPage
	if start > total {
		start = total
	}
	end := start + perPage
	if end > total {
		end = total
	}
	writeJSON(w, http.StatusOK, PlanListDTO{Total: total, Page: page, PerPage: perPage, Items: rows[start:end]})
}

// handlePlanSet applies PATCH /api/jobs/:id/plan {key, action}.
func (s *Server) handlePlanSet(w http.ResponseWriter, r *http.Request, st *syncJobState) {
	var body struct {
		Key    string `json:"key"`
		Action string `json:"action"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad json"})
		return
	}
	action, ok := parsePlanAction(body.Action)
	if !ok {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "unknown action (want upload/download/skip/delete-local/delete-remote)"})
		return
	}
	st.mu.Lock()
	item, ok := st.byKey[body.Key]
	if !ok {
		st.mu.Unlock()
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "plan item not found"})
		return
	}
	item.Action = action
	row := planRow(item, body.Key)
	st.mu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{"item": row})
}

// handlePlanSkipAll marks every pending row skip (identical rows stay skip).
func (s *Server) handlePlanSkipAll(w http.ResponseWriter, r *http.Request, id string) {
	_, st, ok := s.syncStateOf(w, id)
	if !ok {
		return
	}
	st.mu.Lock()
	skipped := 0
	for _, item := range st.items {
		if item.Action != domain.ActionSkip {
			item.Action = domain.ActionSkip
			skipped++
		}
	}
	st.mu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{"skipped": skipped})
}

// handlePlanIgnore persists the row's project-relative path to exclusions
// (same as the TUI i key) and drops the row without a rescan.
func (s *Server) handlePlanIgnore(w http.ResponseWriter, r *http.Request, id string) {
	_, st, ok := s.syncStateOf(w, id)
	if !ok {
		return
	}
	var body struct {
		Key string `json:"key"`
	}
	if err := decodeJSON(r, &body); err != nil || strings.TrimSpace(body.Key) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "key is required"})
		return
	}
	st.mu.Lock()
	item, ok := st.byKey[body.Key]
	st.mu.Unlock()
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "plan item not found"})
		return
	}
	projectRel := syncer.EventKey(item.Scope, item.RelativePath)
	cfg := s.configOr500(w)
	if cfg == nil {
		return
	}
	project, err := cfg.Project(st.projectID)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "project not found"})
		return
	}
	if err := appservice.ApplyIgnore(cfg, s.ConfigPath, project, ignoreengine.NewExclusionsOnly(project.Exclusions), projectRel); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	st.mu.Lock()
	delete(st.byKey, body.Key)
	delete(st.snap, body.Key)
	kept := st.items[:0]
	for _, it := range st.items {
		if it != item {
			kept = append(kept, it)
		}
	}
	st.items = kept
	st.mu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{"ignored": projectRel, "dropped": body.Key})
}

// oversizedDiff mirrors the TUI review guard: a stored diff is shown as-is
// only when it fits; anything larger needs an explicit force load.
func oversizedDiff(item *domain.SyncFileItem) bool {
	if item == nil || item.DiffDetails == nil {
		return false
	}
	if item.DiffDetails.TooLarge {
		return true
	}
	return unifiedLineCount(item.DiffDetails.Unified) > domain.MaxDiffLines
}

func unifiedLineCount(unified string) int {
	if unified == "" {
		return 0
	}
	count := strings.Count(unified, "\n")
	if !strings.HasSuffix(unified, "\n") {
		count++
	}
	return count
}

// handlePlanDiff serves one row's diff. Oversized diffs (the >1000-line,
// >1MiB, and log guards from the planner, same as the TUI v key) return
// only the summary until ?force=1 reloads the unbounded text diff.
func (s *Server) handlePlanDiff(w http.ResponseWriter, r *http.Request, id, key string) {
	if key == "" {
		if q := strings.TrimSpace(r.URL.Query().Get("key")); q != "" {
			key = q
		}
	}
	_, st, ok := s.syncStateOf(w, id)
	if !ok {
		return
	}
	force := r.URL.Query().Get("force")
	forced := force == "1" || strings.EqualFold(force, "true")
	st.mu.Lock()
	item, ok := st.byKey[key]
	planner := st.planner
	st.mu.Unlock()
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "plan item not found"})
		return
	}
	// Transfer rows are one-sided by construction (pure-download rows
	// have no local side, pure-upload rows have no remote side): there
	// is nothing to diff. Sync rows keep their against-empty diffs.
	if (st.mode == "download" || st.mode == "upload") &&
		((item.LocalStat == nil || !item.LocalStat.Exists) || (item.RemoteStat == nil || !item.RemoteStat.Exists)) {
		summary := ""
		if item.DiffDetails != nil {
			summary = item.DiffDetails.Summary
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"key": key, "not_applicable": true, "summary": summary,
		})
		return
	}
	if item.DiffDetails != nil && !oversizedDiff(item) && !forced {
		writeJSON(w, http.StatusOK, map[string]any{
			"key": key, "unified": item.DiffDetails.Unified,
			"sections": nonNullSections(difflib.ParseSections(item.DiffDetails.Unified)),
			"summary":  item.DiffDetails.Summary, "too_large": item.DiffDetails.TooLarge,
		})
		return
	}
	if oversizedDiff(item) && !forced {
		summary := ""
		if item.DiffDetails != nil {
			summary = item.DiffDetails.Summary
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"key": key, "unified": "",
			"sections": []difflib.ChangeSection{},
			"summary":  summary, "too_large": true,
		})
		return
	}
	if planner == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "diff unavailable: scan connections closed"})
		return
	}
	details, err := planner.LoadTextDiff(item)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	st.mu.Lock()
	item.DiffDetails = details
	st.mu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{
		"key": key, "unified": details.Unified,
		"sections": nonNullSections(difflib.ParseSections(details.Unified)),
		"summary":  details.Summary, "too_large": details.TooLarge,
	})
}

// nonNullSections keeps the sections array JSON-shaped (never null).
func nonNullSections(sections []difflib.ChangeSection) []difflib.ChangeSection {
	if sections == nil {
		return []difflib.ChangeSection{}
	}
	return sections
}

// handlePlanPull applies one remote section into the local file (same
// semantics as the TUI pull) and reloads the diff.
func (s *Server) handlePlanPull(w http.ResponseWriter, r *http.Request, id, key string) {
	_, st, ok := s.syncStateOf(w, id)
	if !ok {
		return
	}
	var body struct {
		Section int    `json:"section"`
		Key     string `json:"key"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad json"})
		return
	}
	if key == "" {
		key = strings.TrimSpace(body.Key)
	}
	st.mu.Lock()
	item, ok := st.byKey[key]
	planner := st.planner
	st.mu.Unlock()
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "plan item not found"})
		return
	}
	if item.LocalPath == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "no local file for this row"})
		return
	}
	var unified string
	st.mu.Lock()
	if item.DiffDetails != nil {
		unified = item.DiffDetails.Unified
	}
	st.mu.Unlock()
	if unified == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "load the full diff before pulling a section"})
		return
	}
	sections := difflib.ParseSections(unified)
	if body.Section < 0 || body.Section >= len(sections) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "section out of range"})
		return
	}
	if err := applySectionToLocal(item.LocalPath, sections[body.Section]); err != nil {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
		return
	}
	if fi, err := os.Stat(item.LocalPath); err == nil {
		st.mu.Lock()
		if item.LocalStat == nil {
			item.LocalStat = &domain.FileMeta{Exists: true}
		}
		item.LocalStat.Size = fi.Size()
		item.LocalStat.ModTime = fi.ModTime()
		// The pull rewrote the file, so the scan snapshot follows it;
		// otherwise execute would immediately flag it stale.
		snap := st.snap[key]
		snap.LocalExists = true
		snap.LocalSize = fi.Size()
		snap.LocalMTime = fi.ModTime()
		st.snap[key] = snap
		st.mu.Unlock()
	}
	if planner == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "diff reload unavailable: scan connections closed"})
		return
	}
	details, err := planner.LoadTextDiff(item)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	st.mu.Lock()
	item.DiffDetails = details
	if details.Identical {
		item.Action = domain.ActionSkip
	}
	action := actionSlug(item.Action)
	summary := details.Summary
	identical := details.Identical
	st.mu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{
		"key": key, "summary": summary, "identical": identical, "action": action,
		"sections": difflib.ParseSections(details.Unified),
	})
}

// applySectionToLocal patches the local file through difflib, preserving
// the trailing newline and file permissions.
func applySectionToLocal(localPath string, section difflib.ChangeSection) error {
	data, err := os.ReadFile(localPath)
	if err != nil {
		return err
	}
	trailing := len(data) > 0 && (data[len(data)-1] == '\n' || data[len(data)-1] == '\r')
	norm := strings.ReplaceAll(strings.ReplaceAll(string(data), "\r\n", "\n"), "\r", "\n")
	lines := strings.Split(norm, "\n")
	if trailing && len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	patched, err := difflib.ApplySectionLines(lines, section)
	if err != nil {
		return err
	}
	out := strings.Join(patched, "\n")
	if trailing && !strings.HasSuffix(out, "\n") {
		out += "\n"
	}
	perm := os.FileMode(0o644)
	if fi, err := os.Stat(localPath); err == nil {
		perm = fi.Mode().Perm()
	}
	return os.WriteFile(localPath, []byte(out), perm)
}

// handleJobInput resumes a paused sync job with a modal answer.
func (s *Server) handleJobInput(w http.ResponseWriter, r *http.Request, id string) {
	// Task jobs share the same input shapes and codes via their own
	// sidecar so the SPA reuses one modal.
	if j, st, ok := s.taskStateOfQuiet(id); ok {
		s.handleTaskJobInput(w, r, id, j, st)
		return
	}
	_, st, ok := s.syncStateOf(w, id)
	if !ok {
		return
	}
	var body struct {
		InputID string `json:"input_id"`
		Value   string `json:"value"`
		Save    bool   `json:"save"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad json"})
		return
	}
	pending := st.pendingInput()
	if pending == nil {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "no input pending"})
		return
	}
	if strings.TrimSpace(body.InputID) == "" || body.InputID != pending.ID {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "unknown input id"})
		return
	}
	if pending.Kind == InputSecret && strings.TrimSpace(body.Value) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "value is required"})
		return
	}
	if pending.Kind == InputHostKey {
		// Reject still resumes the runner: the prompt maps it to a
		// decline, which fails the connection and the job.
		if !validHostKeyDecision(body.Value) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "value must be once, persist, or reject"})
			return
		}
		if normalizeHostKeyDecision(body.Value) == "reject" {
			body.Value = "reject"
		}
	}
	if !st.submitInput(pending.ID, body.Value, body.Save) {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "input already answered"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "kind": pending.Kind})
}

// handleJobSummary reports counts per action, transfer bytes, and the
// explicit delete list for the always-on summary dialog.
func (s *Server) handleJobSummary(w http.ResponseWriter, r *http.Request, id string) {
	// For task jobs the summary is the step list itself (no separate
	// dialog); the launch confirmation is the execute guardrail.
	if _, st, ok := s.taskStateOfQuiet(id); ok {
		writeJSON(w, http.StatusOK, s.taskSummary(st))
		return
	}
	_, st, ok := s.syncStateOf(w, id)
	if !ok {
		return
	}
	st.mu.Lock()
	counts := map[string]int{}
	var bytes int64
	var deletes []string
	for _, item := range st.items {
		slug := actionSlug(item.Action)
		counts[slug]++
		switch item.Action {
		case domain.ActionUpload:
			if item.LocalStat != nil {
				bytes += item.LocalStat.Size
			}
		case domain.ActionDownload:
			if item.RemoteStat != nil {
				bytes += item.RemoteStat.Size
			}
		case domain.ActionDeleteLocal, domain.ActionDeleteRemote:
			deletes = append(deletes, syncer.EventKey(item.Scope, item.RelativePath))
		}
	}
	var failed []map[string]string
	for key, msg := range st.fileErrors {
		failed = append(failed, map[string]string{"key": key, "error": msg})
	}
	st.mu.Unlock()
	if deletes == nil {
		deletes = []string{}
	}
	if failed == nil {
		failed = []map[string]string{}
	}
	sort.Strings(deletes)
	writeJSON(w, http.StatusOK, map[string]any{
		"counts": counts, "bytes": bytes, "deletes": deletes, "failed": failed,
	})
}

// handleJobExecute starts the transfer: a synchronous stale re-stat
// (409 unless ?force confirms) followed by the async executor run.
func (s *Server) handleJobExecute(w http.ResponseWriter, r *http.Request, id string) {
	j, st, ok := s.syncStateOf(w, id)
	if !ok {
		return
	}
	snap := j.snapshot()
	if snap.Status == JobRunning || snap.Status == JobNeedsInput {
		writeJSON(w, http.StatusConflict, map[string]any{"error": "job is still running", "job_id": id})
		return
	}
	st.mu.Lock()
	planned := len(st.items)
	st.mu.Unlock()
	if planned == 0 {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "no plan to execute"})
		return
	}
	force := r.URL.Query().Get("force")
	forced := force == "1" || strings.EqualFold(force, "true")
	if !forced {
		if stale := s.staleCheck(st); len(stale) > 0 {
			writeJSON(w, http.StatusConflict, map[string]any{"error": "plan is stale", "stale": stale})
			return
		}
	}
	if !s.jobs.reacquire(id) {
		cur := s.jobs.activeLocked()
		writeJSON(w, http.StatusConflict, map[string]string{"error": "another job is active", "job_id": cur})
		return
	}
	j.reopen()
	if j.snapshot().Status != JobRunning {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "job cannot execute from status " + snap.Status})
		return
	}
	go func() {
		defer func() {
			s.jobs.mu.Lock()
			s.jobs.activeLocked()
			s.jobs.mu.Unlock()
		}()
		s.runExecute(st.ctx, j, st)
	}()
	writeJSON(w, http.StatusAccepted, j.snapshot())
}
