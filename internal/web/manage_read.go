// Manage read endpoints for the Phase 4 web tier.
//
// GET /api/manage/accounts, /api/manage/projects and /api/manage/tasks
// return full ordered lists as DTOs inside the shared config-mtime
// envelope (fresh read per request, reload-per-op). Account DTOs carry
// every field EXCEPT secrets: has_password/has_passphrase booleans only,
// never values. Project DTOs carry all fields incl path mappings,
// exclusions, text diff options and git status. Task DTOs carry full
// steps. Each account also lists which project ids reference it (plus
// task references as "task:<id>", mirroring the TUI delete warning) so
// the client can show delete-reference dialogs.
package web

import (
	"net/http"

	"preflight/internal/config"
)

// ManageAuthDTO is the JSON shape for an account's auth block. It
// carries no secret values; presence is reported by the has_* flags on
// the parent account DTO.
type ManageAuthDTO struct {
	Type             string `json:"type"`
	Username         string `json:"username"`
	KeyPath          string `json:"key_path,omitempty"`
	PassphrasePrompt bool   `json:"passphrase_prompt,omitempty"`
	PasswordEnv      string `json:"password_env,omitempty"`
}

// ManageAccountDTO is the full JSON shape for one account: every field
// except secrets, plus reference info for delete warnings.
type ManageAccountDTO struct {
	ID                string        `json:"id"`
	Name              string        `json:"name"`
	Protocol          string        `json:"protocol"`
	Host              string        `json:"host"`
	Port              int           `json:"port"`
	TLSMode           string        `json:"tls_mode,omitempty"`
	Auth              ManageAuthDTO `json:"auth"`
	KeepAliveInterval *int          `json:"keepalive_interval,omitempty"`
	HasPassword       bool          `json:"has_password"`
	HasPassphrase     bool          `json:"has_passphrase"`
	ReferencedBy      []string      `json:"referenced_by"`
}

// PathMappingDTO is the JSON shape for one local->remote mapping.
type PathMappingDTO struct {
	LocalPath  string `json:"local_path"`
	RemotePath string `json:"remote_path"`
}

// TextDiffDTO is the JSON shape for text diff options.
type TextDiffDTO struct {
	IgnoreWhitespace bool `json:"ignore_whitespace"`
	IgnoreBlankLines bool `json:"ignore_blank_lines"`
	StripComments    bool `json:"strip_comments"`
}

// ManageProjectDTO is the full JSON shape for one project.
type ManageProjectDTO struct {
	ID              string           `json:"id"`
	Name            string           `json:"name"`
	AccountID       string           `json:"account_id"`
	LocalRoot       string           `json:"local_root"`
	RemoteRoot      string           `json:"remote_root,omitempty"`
	PathMappings    []PathMappingDTO `json:"path_mappings,omitempty"`
	DefaultDiffMode string           `json:"default_diff_mode"`
	TextDiffOptions TextDiffDTO      `json:"text_diff_options"`
	Exclusions      []string         `json:"exclusions,omitempty"`
	GitStatus       bool             `json:"git_status,omitempty"`
}

// ManageTaskStepDTO is the JSON shape for one task step. Run steps set
// run (plus optional workdir/shell); upload steps set upload + remote;
// exactly one of run/upload is set, enforced on save.
type ManageTaskStepDTO struct {
	AccountID string `json:"account_id"`
	Workdir   string `json:"workdir,omitempty"`
	Run       string `json:"run,omitempty"`
	Shell     string `json:"shell,omitempty"`
	Upload    string `json:"upload,omitempty"`
	Remote    string `json:"remote,omitempty"`
	// Become carries the run step's escalation block. It round-trips so a
	// web save of the other fields cannot silently downgrade a privileged
	// step to the account's login user. Passwords are never part of it.
	Become *config.BecomeConfig `json:"become,omitempty"`
}

// ManageTaskDTO is the full JSON shape for one task.
type ManageTaskDTO struct {
	ID      string              `json:"id"`
	Name    string              `json:"name"`
	OnError string              `json:"on_error,omitempty"`
	Steps   []ManageTaskStepDTO `json:"steps"`
}

// manageSecrets loads the secrets file fresh per request (reload-per-op
// like the config). A missing file yields an empty set; an unreadable
// file also yields an empty set here so list DTOs fail closed (no
// values are ever read for display anyway).
func (s *Server) manageSecrets() *config.Secrets {
	sec, err := config.LoadSecrets(config.SecretsPath(s.ConfigPath))
	if err != nil || sec == nil {
		return &config.Secrets{Accounts: map[string]config.AccountSecret{}}
	}
	if sec.Accounts == nil {
		sec.Accounts = map[string]config.AccountSecret{}
	}
	return sec
}

// accountRefs lists the ids referencing an account: project ids first,
// then task references as "task:<id>", mirroring the TUI delete
// confirmation (which warns on both).
func accountRefs(cfg *config.Config, accountID string) []string {
	var out []string
	for i := range cfg.Projects {
		if cfg.Projects[i].AccountID == accountID {
			out = append(out, cfg.Projects[i].ID)
		}
	}
	for i := range cfg.Tasks {
		for _, st := range cfg.Tasks[i].Steps {
			if st.AccountID == accountID {
				out = append(out, "task:"+cfg.Tasks[i].ID)
				break
			}
		}
	}
	if out == nil {
		out = []string{}
	}
	return out
}

// manageAccountDTO projects one account, attaching secret-presence
// flags and reference info. Secret values are never copied.
func manageAccountDTO(cfg *config.Config, sec *config.Secrets, a config.Account) ManageAccountDTO {
	stored := sec.Accounts[a.ID]
	refs := accountRefs(cfg, a.ID)
	return ManageAccountDTO{
		ID:       a.ID,
		Name:     a.Name,
		Protocol: a.Protocol,
		Host:     a.Host,
		Port:     a.Port,
		TLSMode:  a.TLSMode,
		Auth: ManageAuthDTO{
			Type:             a.Auth.Type,
			Username:         a.Auth.Username,
			KeyPath:          a.Auth.KeyPath,
			PassphrasePrompt: a.Auth.PassphrasePrompt,
			PasswordEnv:      a.Auth.PasswordEnv,
		},
		KeepAliveInterval: a.KeepAliveInterval,
		HasPassword:       stored.Password != "",
		HasPassphrase:     stored.Passphrase != "",
		ReferencedBy:      refs,
	}
}

// dtoPathMappings converts stored mappings to DTOs.
func dtoPathMappings(in []config.PathMapping) []PathMappingDTO {
	if len(in) == 0 {
		return nil
	}
	out := make([]PathMappingDTO, 0, len(in))
	for _, m := range in {
		out = append(out, PathMappingDTO{LocalPath: m.LocalPath, RemotePath: m.RemotePath})
	}
	return out
}

// manageProjectDTO projects one project with all fields.
func manageProjectDTO(p config.Project) ManageProjectDTO {
	return ManageProjectDTO{
		ID:              p.ID,
		Name:            p.Name,
		AccountID:       p.AccountID,
		LocalRoot:       p.LocalRoot,
		RemoteRoot:      p.RemoteRoot,
		PathMappings:    dtoPathMappings(p.PathMappings),
		DefaultDiffMode: p.DefaultDiffMode,
		TextDiffOptions: TextDiffDTO{
			IgnoreWhitespace: p.TextDiffOptions.IgnoreWhitespace,
			IgnoreBlankLines: p.TextDiffOptions.IgnoreBlankLines,
			StripComments:    p.TextDiffOptions.StripComments,
		},
		Exclusions: append([]string(nil), p.Exclusions...),
		GitStatus:  p.GitStatus,
	}
}

// manageTaskDTO projects one task with full steps.
func manageTaskDTO(t config.Task) ManageTaskDTO {
	steps := make([]ManageTaskStepDTO, 0, len(t.Steps))
	for _, st := range t.Steps {
		steps = append(steps, ManageTaskStepDTO{
			AccountID: st.AccountID,
			Workdir:   st.Workdir,
			Run:       st.Run,
			Shell:     st.Shell,
			Upload:    st.Upload,
			Remote:    st.Remote,
			Become:    st.Become,
		})
	}
	return ManageTaskDTO{ID: t.ID, Name: t.Name, OnError: t.OnError, Steps: steps}
}

// handleManageAccounts serves GET /api/manage/accounts.
func (s *Server) handleManageAccountsRead(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	cfg := s.configOr500(w)
	if cfg == nil {
		return
	}
	sec := s.manageSecrets()
	items := make([]ManageAccountDTO, 0, len(cfg.Accounts))
	for _, a := range cfg.Accounts {
		items = append(items, manageAccountDTO(cfg, sec, a))
	}
	writeJSON(w, http.StatusOK, ConfigEnvelope[ManageAccountDTO]{MTime: mtimeOf(s.ConfigPath), Items: items})
}

// handleManageProjects serves GET /api/manage/projects.
func (s *Server) handleManageProjectsRead(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	cfg := s.configOr500(w)
	if cfg == nil {
		return
	}
	items := make([]ManageProjectDTO, 0, len(cfg.Projects))
	for _, p := range cfg.Projects {
		items = append(items, manageProjectDTO(p))
	}
	writeJSON(w, http.StatusOK, ConfigEnvelope[ManageProjectDTO]{MTime: mtimeOf(s.ConfigPath), Items: items})
}

// handleManageTasks serves GET /api/manage/tasks.
func (s *Server) handleManageTasksRead(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	cfg := s.configOr500(w)
	if cfg == nil {
		return
	}
	items := make([]ManageTaskDTO, 0, len(cfg.Tasks))
	for _, t := range cfg.Tasks {
		items = append(items, manageTaskDTO(t))
	}
	writeJSON(w, http.StatusOK, ConfigEnvelope[ManageTaskDTO]{MTime: mtimeOf(s.ConfigPath), Items: items})
}
