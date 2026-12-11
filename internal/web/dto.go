// Package web implements the Phase 1 preflight web foundation: a
// stdlib-only net/http server with token→session-cookie auth, per-session
// CSRF, security headers, config-backed dashboard DTOs, and a
// single-active-job manager with SSE event streaming. No sync/execute,
// no browsers, no Manage, no tasks, no shell/SSH surface.
//
// Local files always mean the server PC: nothing here stages a transfer
// to or from a browser device.
package web

import (
	"strings"
	"time"

	"preflight/internal/config"
	"preflight/internal/domain"
)

// ProjectDTO is the JSON shape for a project on the dashboard. It is a
// deliberately narrow projection: domain.SyncFileItem is never
// serialized by this tier.
type ProjectDTO struct {
	ID            string `json:"id"`
	Name          string `json:"name"`
	RemoteSummary string `json:"remote_summary"`
	AccountID     string `json:"account_id"`
	AccountName   string `json:"account_name"`
}

// AccountDTO is the JSON shape for an account on the dashboard.
type AccountDTO struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Protocol string `json:"protocol"`
	Host     string `json:"host"`
	Port     int    `json:"port"`
}

// TaskDTO is the JSON shape for a task on the dashboard.
type TaskDTO struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	StepCount int    `json:"step_count"`
}

// ConfigEnvelope wraps a dashboard list with the config file mtime so
// later phases can detect stale views.
type ConfigEnvelope[T any] struct {
	MTime string `json:"mtime"`
	Items []T    `json:"items"`
}

// ProjectsDTOs projects cfg into dashboard DTOs.
func ProjectsDTOs(cfg *config.Config) []ProjectDTO {
	out := make([]ProjectDTO, 0, len(cfg.Projects))
	for _, p := range cfg.Projects {
		name := ""
		for i := range cfg.Accounts {
			if cfg.Accounts[i].ID == p.AccountID {
				name = cfg.Accounts[i].Name
				break
			}
		}
		out = append(out, ProjectDTO{
			ID:            p.ID,
			Name:          p.Name,
			RemoteSummary: p.RemoteSummary(),
			AccountID:     p.AccountID,
			AccountName:   name,
		})
	}
	return out
}

// AccountsDTOs projects cfg into dashboard DTOs.
func AccountsDTOs(cfg *config.Config) []AccountDTO {
	out := make([]AccountDTO, 0, len(cfg.Accounts))
	for _, a := range cfg.Accounts {
		out = append(out, AccountDTO{
			ID:       a.ID,
			Name:     a.Name,
			Protocol: a.Protocol,
			Host:     a.Host,
			Port:     a.Port,
		})
	}
	return out
}

// TasksDTOs projects cfg into dashboard DTOs.
func TasksDTOs(cfg *config.Config) []TaskDTO {
	out := make([]TaskDTO, 0, len(cfg.Tasks))
	for _, t := range cfg.Tasks {
		out = append(out, TaskDTO{ID: t.ID, Name: t.Name, StepCount: len(t.Steps)})
	}
	return out
}

// PlanItemDTO is the JSON shape for one review row. It is a narrow
// projection: domain.SyncFileItem is never serialized by this tier.
type PlanItemDTO struct {
	Key          string `json:"key"`
	Scope        string `json:"scope"`
	Path         string `json:"path"`
	LocalPath    string `json:"local_path,omitempty"`
	RemotePath   string `json:"remote_path,omitempty"`
	Action       string `json:"action"`
	LocalSize    int64  `json:"local_size"`
	LocalMTime   string `json:"local_mtime"`
	RemoteSize   int64  `json:"remote_size"`
	RemoteMTime  string `json:"remote_mtime"`
	DiffSummary  string `json:"diff_summary"`
	DiffTooLarge bool   `json:"diff_too_large"`
}

// PlanListDTO is the paged plan response.
type PlanListDTO struct {
	Total   int           `json:"total"`
	Page    int           `json:"page"`
	PerPage int           `json:"per_page"`
	Items   []PlanItemDTO `json:"items"`
}

// actionSlug renders an action with the same labels the TUI review uses
// (upload/download/skip/delete-local/delete-remote).
func actionSlug(a domain.ActionType) string {
	switch a {
	case domain.ActionUpload:
		return "upload"
	case domain.ActionDownload:
		return "download"
	case domain.ActionDeleteRemote:
		return "delete-remote"
	case domain.ActionDeleteLocal:
		return "delete-local"
	default:
		return "skip"
	}
}

// parsePlanAction accepts the TUI labels in slug, spaced, underscored,
// and bracketed forms (case-insensitive).
func parsePlanAction(s string) (domain.ActionType, bool) {
	switch strings.ToLower(strings.TrimSpace(strings.ReplaceAll(strings.ReplaceAll(s, "_", "-"), " ", "-"))) {
	case "upload", "[→-upload]", "[upload]":
		return domain.ActionUpload, true
	case "download", "[←-download]", "[download]":
		return domain.ActionDownload, true
	case "delete-remote", "[✕-del-rem]", "del-rem", "delete":
		return domain.ActionDeleteRemote, true
	case "delete-local", "[✕-del-loc]", "del-loc":
		return domain.ActionDeleteLocal, true
	case "skip", "[⊘-skip]":
		return domain.ActionSkip, true
	}
	return domain.ActionSkip, false
}

// mtimeOf returns the config file mtime in RFC3339Nano, or "" when the
// file cannot be statted (e.g. tests with no config on disk). The
// nanosecond precision keeps manage write tokens distinct across rapid
// successive saves so stale-view (409) detection works; clients echo
// the token back opaquely.
func mtimeOf(configPath string) string {
	fi, err := statFile(configPath)
	if err != nil {
		return ""
	}
	return fi.ModTime().UTC().Format(time.RFC3339Nano)
}
