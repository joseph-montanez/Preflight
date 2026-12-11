// Manage write endpoints for the Phase 4 web tier.
//
// POST/PUT/DELETE on /api/manage/accounts, /api/manage/projects and
// /api/manage/tasks mutate config.yaml with reload-per-op, stale
// detection (base_mtime, last-writer-wins only after the client
// refetches) and the advisory config lockfile. Every mutation reloads
// from disk under the lock, applies, validates the whole resulting
// entity set, then Saves (comments in the file are lost, inherited
// Config.Save behavior); validation failures are 400 with field-level
// messages and nothing is persisted.
//
// Secrets live in secrets.yaml (0600, same lockfile) and are managed
// through dedicated endpoints below; secret values never appear in
// list/detail DTOs. The reveal endpoint returns plaintext only for
// explicitly requested fields and audit-logs the event server-side
// without values.
package web

import (
	"fmt"
	"log"
	"net/http"
	"os"
	"strings"

	"preflight/internal/config"
)

// manageErr is a validation/lookup failure with its HTTP status. All
// apply errors are client errors (400/404/409); unexpected I/O maps to
// 500 at the transact layer.
type manageErr struct {
	status int
	msg    string
	extra  map[string]any
}

func (e *manageErr) Error() string { return e.msg }

func badRequest(msg string) *manageErr {
	return &manageErr{status: http.StatusBadRequest, msg: msg}
}

// manageTransact runs a mutation under the advisory lock: reload from
// disk, stale-check base_mtime against the live mtime, apply, validate
// (inside apply), Save, and answer with the new mtime. It writes the
// error response itself and returns nil on any failure.
func (s *Server) manageTransact(w http.ResponseWriter, baseMTime string, apply func(cfg *config.Config) (any, *manageErr)) {
	lock, err := config.Lock(s.ConfigPath)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "cannot lock config: " + err.Error()})
		return
	}
	defer func() { _ = lock.Unlock() }()
	current := mtimeOf(s.ConfigPath)
	if baseMTime != current {
		writeJSON(w, http.StatusConflict, map[string]any{"error": "config changed since read; refetch and retry", "mtime": current})
		return
	}
	cfg, err := config.Load(s.ConfigPath)
	if err != nil {
		if os.IsNotExist(err) {
			cfg = &config.Config{}
		} else {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "cannot read " + s.ConfigPath})
			return
		}
	}
	out, merr := apply(cfg)
	if merr != nil {
		body := map[string]any{"error": merr.msg}
		for k, v := range merr.extra {
			body[k] = v
		}
		writeJSON(w, merr.status, body)
		return
	}
	if err := cfg.Save(s.ConfigPath); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "cannot save " + s.ConfigPath})
		return
	}
	// Save holds the lockfile internally (reentrant); the deferred
	// Unlock above releases the outer hold.
	writeJSON(w, http.StatusOK, map[string]any{"mtime": mtimeOf(s.ConfigPath), "item": out})
}

// defaultAccountPort mirrors config.Load: 22 for sftp, 21 for ftp/ftps.
func defaultAccountPort(protocol string) int {
	switch strings.ToLower(protocol) {
	case "ftp", "ftps":
		return 21
	default:
		return 22
	}
}

// normalizeAccount trims, lowercases the protocol/auth type, and fills
// the default port, mirroring config.Load plus the account form.
func normalizeAccount(a config.Account) config.Account {
	a.ID = strings.TrimSpace(a.ID)
	a.Name = strings.TrimSpace(a.Name)
	a.Protocol = strings.ToLower(strings.TrimSpace(a.Protocol))
	a.Host = strings.TrimSpace(a.Host)
	a.TLSMode = strings.ToLower(strings.TrimSpace(a.TLSMode))
	if a.Port == 0 {
		a.Port = defaultAccountPort(a.Protocol)
	}
	a.Auth.Type = strings.ToLower(strings.TrimSpace(a.Auth.Type))
	a.Auth.Username = strings.TrimSpace(a.Auth.Username)
	a.Auth.KeyPath = strings.TrimSpace(a.Auth.KeyPath)
	a.Auth.PasswordEnv = strings.TrimSpace(a.Auth.PasswordEnv)
	return a
}

// validateAccount checks field rules mirroring account_form.go: id,
// protocol sftp/ftp/ftps with 22/21 defaulting, port range, keepalive
// 0-or-10..3600 (via EffectiveKeepAliveInterval), key needs
// username+key_path, agent and password need username (the Phase 4
// contract requires a username for agent auth too, where the TUI form
// tolerates an empty one), and TLS explicit/implicit only for ftps.
// Uniqueness is checked by the caller against the live config.
func validateAccount(a config.Account) *manageErr {
	if a.ID == "" {
		return badRequest("account.id is required")
	}
	switch a.Protocol {
	case "sftp", "ftp", "ftps":
	default:
		return badRequest(fmt.Sprintf("account.protocol %q must be sftp, ftp or ftps", a.Protocol))
	}
	if a.Host == "" {
		return badRequest("account.host is required")
	}
	if a.Port < 1 || a.Port > 65535 {
		return badRequest(fmt.Sprintf("account.port must be 1-65535, got %d", a.Port))
	}
	if _, _, err := a.EffectiveKeepAliveInterval(); err != nil {
		return badRequest(err.Error())
	}
	switch a.Auth.Type {
	case "key", "agent", "password":
	default:
		return badRequest(fmt.Sprintf("account.auth.type %q must be key, agent or password", a.Auth.Type))
	}
	if strings.TrimSpace(a.Auth.Username) == "" {
		return badRequest(fmt.Sprintf("account.auth.username is required for %s auth", a.Auth.Type))
	}
	if a.Auth.Type == "key" && strings.TrimSpace(a.Auth.KeyPath) == "" {
		return badRequest("account.auth.key_path is required for key auth")
	}
	switch a.TLSMode {
	case "", "explicit", "implicit":
	default:
		return badRequest(fmt.Sprintf("account.tls_mode %q must be explicit or implicit", a.TLSMode))
	}
	if (a.TLSMode == "explicit" || a.TLSMode == "implicit") && a.Protocol != "ftps" {
		return badRequest(fmt.Sprintf("account.tls_mode %q requires ftps protocol", a.TLSMode))
	}
	return nil
}

// accountFromDTO converts a manage DTO to a stored account.
func accountFromDTO(d ManageAccountDTO) config.Account {
	return config.Account{
		ID:                strings.TrimSpace(d.ID),
		Name:              strings.TrimSpace(d.Name),
		Protocol:          d.Protocol,
		Host:              d.Host,
		Port:              d.Port,
		TLSMode:           d.TLSMode,
		KeepAliveInterval: d.KeepAliveInterval,
		Auth: config.Auth{
			Type:             d.Auth.Type,
			Username:         d.Auth.Username,
			KeyPath:          d.Auth.KeyPath,
			PassphrasePrompt: d.Auth.PassphrasePrompt,
			PasswordEnv:      d.Auth.PasswordEnv,
		},
	}
}

// normalizeExclusions splits comma/newline separated entries like the
// project form's splitList, trims, and drops empties.
func normalizeExclusions(in []string) []string {
	var out []string
	for _, entry := range in {
		for _, part := range strings.FieldsFunc(entry, func(r rune) bool { return r == ',' || r == '\n' }) {
			if part = strings.TrimSpace(part); part != "" {
				out = append(out, part)
			}
		}
	}
	return out
}

// normalizeProject trims, defaults the diff mode to text, and
// normalizes exclusions like the project form.
func normalizeProject(p config.Project) config.Project {
	p.ID = strings.TrimSpace(p.ID)
	p.Name = strings.TrimSpace(p.Name)
	p.AccountID = strings.TrimSpace(p.AccountID)
	p.LocalRoot = strings.TrimSpace(p.LocalRoot)
	p.RemoteRoot = strings.TrimSpace(p.RemoteRoot)
	for i := range p.PathMappings {
		local := strings.TrimSpace(p.PathMappings[i].LocalPath)
		if local == "." {
			local = ""
		}
		p.PathMappings[i] = config.PathMapping{LocalPath: local, RemotePath: strings.TrimSpace(p.PathMappings[i].RemotePath)}
	}
	if strings.TrimSpace(p.DefaultDiffMode) == "" {
		p.DefaultDiffMode = "text"
	} else {
		p.DefaultDiffMode = strings.ToLower(strings.TrimSpace(p.DefaultDiffMode))
	}
	p.Exclusions = normalizeExclusions(p.Exclusions)
	return p
}

// validateProject checks field rules mirroring project_form.go: id,
// local_root, account existence, ValidatePathMappings (inside
// local_root, non-overlapping), and the diff mode enum.
func validateProject(cfg *config.Config, p config.Project) *manageErr {
	if p.ID == "" {
		return badRequest("project.id is required")
	}
	if p.LocalRoot == "" {
		return badRequest("project.local_root is required")
	}
	if _, err := cfg.Account(p.AccountID); err != nil {
		return badRequest(fmt.Sprintf("project.account_id %q does not match an account", p.AccountID))
	}
	switch p.DefaultDiffMode {
	case "text", "binary", "size", "modtime":
	default:
		return badRequest(fmt.Sprintf("project.default_diff_mode %q must be text, binary, size or modtime", p.DefaultDiffMode))
	}
	if err := p.ValidatePathMappings(); err != nil {
		return badRequest(err.Error())
	}
	return nil
}

// projectFromDTO converts a manage DTO to a stored project.
func projectFromDTO(d ManageProjectDTO) config.Project {
	mappings := make([]config.PathMapping, 0, len(d.PathMappings))
	for _, m := range d.PathMappings {
		mappings = append(mappings, config.PathMapping{LocalPath: m.LocalPath, RemotePath: m.RemotePath})
	}
	var excl []string
	if len(d.Exclusions) > 0 {
		excl = append([]string(nil), d.Exclusions...)
	}
	return config.Project{
		ID:              d.ID,
		Name:            d.Name,
		AccountID:       d.AccountID,
		LocalRoot:       d.LocalRoot,
		RemoteRoot:      d.RemoteRoot,
		PathMappings:    mappings,
		DefaultDiffMode: d.DefaultDiffMode,
		TextDiffOptions: config.TextDiffOptions{
			IgnoreWhitespace: d.TextDiffOptions.IgnoreWhitespace,
			IgnoreBlankLines: d.TextDiffOptions.IgnoreBlankLines,
			StripComments:    d.TextDiffOptions.StripComments,
		},
		Exclusions: excl,
		GitStatus:  d.GitStatus,
	}
}

// normalizeTask trims and defaults on_error to stop.
func normalizeTask(t config.Task) config.Task {
	t.ID = strings.TrimSpace(t.ID)
	t.Name = strings.TrimSpace(t.Name)
	onErr := strings.ToLower(strings.TrimSpace(t.OnError))
	if onErr == "" {
		onErr = "stop"
	}
	t.OnError = onErr
	for i := range t.Steps {
		t.Steps[i].AccountID = strings.TrimSpace(t.Steps[i].AccountID)
		t.Steps[i].Workdir = strings.TrimSpace(t.Steps[i].Workdir)
		t.Steps[i].Run = strings.TrimSpace(t.Steps[i].Run)
		t.Steps[i].Shell = strings.TrimSpace(t.Steps[i].Shell)
		t.Steps[i].Upload = strings.TrimSpace(t.Steps[i].Upload)
		t.Steps[i].Remote = strings.TrimSpace(t.Steps[i].Remote)
	}
	return t
}

// taskFromDTO converts a manage DTO to a stored task.
func taskFromDTO(d ManageTaskDTO) config.Task {
	steps := make([]config.TaskStep, 0, len(d.Steps))
	for _, s := range d.Steps {
		steps = append(steps, config.TaskStep{
			AccountID: s.AccountID,
			Workdir:   s.Workdir,
			Run:       s.Run,
			Shell:     s.Shell,
			Upload:    s.Upload,
			Remote:    s.Remote,
			Become:    s.Become,
		})
	}
	return config.Task{ID: d.ID, Name: d.Name, OnError: d.OnError, Steps: steps}
}

// validateTask checks id presence plus run/upload step discrimination
// and account existence via ValidateTasks on a probe copy (mirroring
// task_form.go, which rejects the save when the probe fails so a
// rejected save leaves the config untouched).
func validateTask(cfg *config.Config, t config.Task, idx int) *manageErr {
	if t.ID == "" {
		return badRequest("task.id is required")
	}
	if len(t.Steps) == 0 {
		return badRequest(fmt.Sprintf("task %q has no steps", t.ID))
	}
	probe := *cfg
	applied := append([]config.Task(nil), cfg.Tasks...)
	if idx >= 0 && idx < len(applied) {
		applied[idx] = t
	} else {
		applied = append(applied, t)
	}
	probe.Tasks = applied
	if err := probe.ValidateTasks(); err != nil {
		return badRequest(err.Error())
	}
	return nil
}

// accountEnvelope builds the transact response payload for an account.
func (s *Server) accountEnvelope(id string) (any, *manageErr) {
	cfg, err := config.Load(s.ConfigPath)
	if err != nil {
		return nil, &manageErr{status: http.StatusInternalServerError, msg: "cannot read " + s.ConfigPath}
	}
	a, err := cfg.Account(id)
	if err != nil {
		return nil, &manageErr{status: http.StatusNotFound, msg: fmt.Sprintf("account %q not found", id)}
	}
	return manageAccountDTO(cfg, s.manageSecrets(), *a), nil
}

// handleManageAccounts dispatches GET (list) and POST (create) on the
// exact /api/manage/accounts path.
func (s *Server) handleManageAccounts(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		s.withAuth(s.handleManageAccountsRead, false)(w, r)
	case http.MethodPost:
		s.withAuth(s.handleManageAccountCreate, true)(w, r)
	default:
		securityHeaders(w)
		w.Header().Set("Allow", "GET, POST")
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
	}
}

// handleManageAccountCreate validates a new account (id unique,
// protocol/auth/port/keepalive/TLS rules) and persists it.
func (s *Server) handleManageAccountCreate(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Account   ManageAccountDTO `json:"account"`
		BaseMTime string           `json:"base_mtime"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad json"})
		return
	}
	a := normalizeAccount(accountFromDTO(body.Account))
	if merr := validateAccount(a); merr != nil {
		writeJSON(w, merr.status, map[string]string{"error": merr.msg})
		return
	}
	s.manageTransact(w, body.BaseMTime, func(cfg *config.Config) (any, *manageErr) {
		if _, err := cfg.Account(a.ID); err == nil {
			return nil, &manageErr{status: http.StatusBadRequest, msg: fmt.Sprintf("account %q already exists", a.ID)}
		}
		cfg.Accounts = append(cfg.Accounts, a)
		return s.accountEnvelopePost(cfg, a.ID)
	})
}

// accountEnvelopePost builds the response payload from the just-written
// config (avoids re-reading inside the lock).
func (s *Server) accountEnvelopePost(cfg *config.Config, id string) (any, *manageErr) {
	a, err := cfg.Account(id)
	if err != nil {
		return nil, &manageErr{status: http.StatusNotFound, msg: fmt.Sprintf("account %q not found", id)}
	}
	return manageAccountDTO(cfg, s.manageSecrets(), *a), nil
}

// handleManageAccountsSub dispatches PUT/DELETE on
// /api/manage/accounts/:id plus the secrets and reveal children.
func (s *Server) handleManageAccountsSub(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.EscapedPath(), "/api/manage/accounts/")
	segs := strings.Split(strings.Trim(rest, "/"), "/")
	if len(segs) == 0 || segs[0] == "" {
		securityHeaders(w)
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
		return
	}
	id := unescapeKey(segs[0])
	route := func(next func(http.ResponseWriter, *http.Request), csrf bool) {
		s.withAuth(next, csrf)(w, r)
	}
	switch {
	case len(segs) == 1 && r.Method == http.MethodPut:
		route(func(w http.ResponseWriter, r *http.Request) { s.handleManageAccountUpdate(w, r, id) }, true)
		return
	case len(segs) == 1 && r.Method == http.MethodDelete:
		route(func(w http.ResponseWriter, r *http.Request) { s.handleManageAccountDelete(w, r, id) }, true)
		return
	case len(segs) == 2 && segs[1] == "secrets" && r.Method == http.MethodPost:
		route(func(w http.ResponseWriter, r *http.Request) { s.handleManageSecretsSet(w, r, id) }, true)
		return
	case len(segs) == 2 && segs[1] == "reveal" && r.Method == http.MethodPost:
		route(func(w http.ResponseWriter, r *http.Request) { s.handleManageSecretsReveal(w, r, id) }, true)
		return
	}
	securityHeaders(w)
	if r.Method != http.MethodGet && r.Method != http.MethodPut && r.Method != http.MethodDelete && r.Method != http.MethodPost {
		w.Header().Set("Allow", "GET, PUT, DELETE, POST")
	}
	writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
}

// handleManageAccountUpdate replaces the account (renames rejected: the
// DTO id must match the path, mirroring the TUI rename guard that
// refuses to orphan projects).
func (s *Server) handleManageAccountUpdate(w http.ResponseWriter, r *http.Request, id string) {
	var body struct {
		Account   ManageAccountDTO `json:"account"`
		BaseMTime string           `json:"base_mtime"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad json"})
		return
	}
	a := normalizeAccount(accountFromDTO(body.Account))
	if a.ID != id {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": fmt.Sprintf("account id %q does not match path %q (renames are not supported; update referencing projects first)", body.Account.ID, id)})
		return
	}
	if merr := validateAccount(a); merr != nil {
		writeJSON(w, merr.status, map[string]string{"error": merr.msg})
		return
	}
	s.manageTransact(w, body.BaseMTime, func(cfg *config.Config) (any, *manageErr) {
		idx := -1
		for i := range cfg.Accounts {
			if cfg.Accounts[i].ID == id {
				idx = i
				break
			}
		}
		if idx < 0 {
			return nil, &manageErr{status: http.StatusNotFound, msg: fmt.Sprintf("account %q not found", id)}
		}
		// The account form does not edit become, so carry the stored block
		// over: dropping it would silently remove the account's privilege
		// escalation on any unrelated edit.
		a.Become = cfg.Accounts[idx].Become
		cfg.Accounts[idx] = a
		return manageAccountDTO(cfg, s.manageSecrets(), cfg.Accounts[idx]), nil
	})
}

// handleManageAccountDelete removes the account. Without ?force=true it
// warns 409 with referenced_by (project ids and task:<id> entries,
// mirroring the TUI "used by" confirmation); force deletes anyway.
// Stored secrets for the id are dropped too. base_mtime comes from the
// query (?base_mtime=) since DELETE carries no body.
func (s *Server) handleManageAccountDelete(w http.ResponseWriter, r *http.Request, id string) {
	base := r.URL.Query().Get("base_mtime")
	force := strings.EqualFold(strings.TrimSpace(r.URL.Query().Get("force")), "true")
	s.manageTransact(w, base, func(cfg *config.Config) (any, *manageErr) {
		idx := -1
		for i := range cfg.Accounts {
			if cfg.Accounts[i].ID == id {
				idx = i
				break
			}
		}
		if idx < 0 {
			return nil, &manageErr{status: http.StatusNotFound, msg: fmt.Sprintf("account %q not found", id)}
		}
		if refs := accountRefs(cfg, id); len(refs) > 0 && !force {
			return nil, &manageErr{status: http.StatusConflict, msg: fmt.Sprintf("account %q is still referenced", id), extra: map[string]any{"referenced_by": refs}}
		}
		cfg.Accounts = append(cfg.Accounts[:idx], cfg.Accounts[idx+1:]...)
		s.dropSecrets(id)
		return map[string]string{"deleted": id}, nil
	})
}

// dropSecrets removes stored secrets for an id (delete path) from disk
// and the in-memory snapshot. Failures are swallowed: the config
// delete already succeeded and secrets without an account are inert.
func (s *Server) dropSecrets(id string) {
	s.secretsMu.Lock()
	defer s.secretsMu.Unlock()
	fresh, err := config.LoadSecrets(config.SecretsPath(s.ConfigPath))
	if err != nil || fresh == nil {
		fresh = &config.Secrets{Accounts: map[string]config.AccountSecret{}}
	}
	if fresh.Accounts == nil {
		fresh.Accounts = map[string]config.AccountSecret{}
	}
	delete(fresh.Accounts, id)
	_ = fresh.Save(config.SecretsPath(s.ConfigPath))
	if s.Secrets != nil && s.Secrets.Accounts != nil {
		delete(s.Secrets.Accounts, id)
	}
}

// handleManageSecretsSet sets/replaces stored secrets for an account:
// {password?, passphrase?} where an empty string clears that field and
// an absent field leaves it unchanged. Writes secrets.yaml 0600 under
// the lock. The response echoes has_secret booleans only, never values.
func (s *Server) handleManageSecretsSet(w http.ResponseWriter, r *http.Request, id string) {
	var body struct {
		Password   *string `json:"password"`
		Passphrase *string `json:"passphrase"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad json"})
		return
	}
	lock, err := config.Lock(s.ConfigPath)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "cannot lock config: " + err.Error()})
		return
	}
	defer func() { _ = lock.Unlock() }()
	cfg, err := config.Load(s.ConfigPath)
	if err != nil {
		if os.IsNotExist(err) {
			cfg = &config.Config{}
		} else {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "cannot read " + s.ConfigPath})
			return
		}
	}
	if _, err := cfg.Account(id); err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": fmt.Sprintf("account %q not found", id)})
		return
	}
	sec, err := config.LoadSecrets(config.SecretsPath(s.ConfigPath))
	if err != nil && !os.IsNotExist(err) {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "cannot read secrets"})
		return
	}
	if sec == nil || sec.Accounts == nil {
		sec = &config.Secrets{Accounts: map[string]config.AccountSecret{}}
	}
	cur := sec.Accounts[id]
	if body.Password != nil {
		cur.Password = *body.Password
	}
	if body.Passphrase != nil {
		cur.Passphrase = *body.Passphrase
	}
	if cur.Password == "" && cur.Passphrase == "" {
		delete(sec.Accounts, id)
	} else {
		sec.Accounts[id] = cur
	}
	if err := sec.Save(config.SecretsPath(s.ConfigPath)); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "cannot save secrets"})
		return
	}
	s.setSecretsMemory(id, cur)
	writeJSON(w, http.StatusOK, map[string]any{
		"account_id":     id,
		"has_password":   cur.Password != "",
		"has_passphrase": cur.Passphrase != "",
	})
}

// setSecretsMemory mirrors a secrets write into the server snapshot so
// scan/browse prompts see it without a restart.
func (s *Server) setSecretsMemory(id string, cred config.AccountSecret) {
	s.secretsMu.Lock()
	defer s.secretsMu.Unlock()
	if s.Secrets == nil {
		s.Secrets = &config.Secrets{Accounts: map[string]config.AccountSecret{}}
	}
	if s.Secrets.Accounts == nil {
		s.Secrets.Accounts = map[string]config.AccountSecret{}
	}
	if cred.Password == "" && cred.Passphrase == "" {
		delete(s.Secrets.Accounts, id)
	} else {
		s.Secrets.Accounts[id] = cred
	}
}

// handleManageSecretsReveal returns plaintext secrets ONLY for
// explicitly requested fields ({password:true, passphrase:true}).
// POST-only, session-gated + CSRF by routing; the response is never
// stored and the audit log below records the event without values.
func (s *Server) handleManageSecretsReveal(w http.ResponseWriter, r *http.Request, id string) {
	var body struct {
		Password   bool `json:"password"`
		Passphrase bool `json:"passphrase"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad json"})
		return
	}
	if !body.Password && !body.Passphrase {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "request at least one of password, passphrase"})
		return
	}
	cfg := s.configOr500(w)
	if cfg == nil {
		return
	}
	if _, err := cfg.Account(id); err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": fmt.Sprintf("account %q not found", id)})
		return
	}
	sec, err := config.LoadSecrets(config.SecretsPath(s.ConfigPath))
	if err != nil && !os.IsNotExist(err) {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "cannot read secrets"})
		return
	}
	var stored config.AccountSecret
	if sec != nil {
		stored = sec.Accounts[id]
	}
	fields := []string{}
	if body.Password {
		fields = append(fields, "password")
	}
	if body.Passphrase {
		fields = append(fields, "passphrase")
	}
	log.Printf("web: secret reveal account=%s fields=%s", id, strings.Join(fields, ","))
	out := map[string]string{}
	if body.Password {
		out["password"] = stored.Password
	}
	if body.Passphrase {
		out["passphrase"] = stored.Passphrase
	}
	writeJSON(w, http.StatusOK, out)
}

// handleManageProjects dispatches GET (list) and POST (create) on the
// exact /api/manage/projects path.
func (s *Server) handleManageProjects(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		s.withAuth(s.handleManageProjectsRead, false)(w, r)
	case http.MethodPost:
		s.withAuth(s.handleManageProjectCreate, true)(w, r)
	default:
		securityHeaders(w)
		w.Header().Set("Allow", "GET, POST")
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
	}
}

// handleManageProjectCreate validates a new project (id unique,
// account must exist, path mappings non-overlapping + inside
// local_root, diff mode enum) and persists it.
func (s *Server) handleManageProjectCreate(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Project   ManageProjectDTO `json:"project"`
		BaseMTime string           `json:"base_mtime"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad json"})
		return
	}
	p := normalizeProject(projectFromDTO(body.Project))
	s.manageTransact(w, body.BaseMTime, func(cfg *config.Config) (any, *manageErr) {
		if _, err := cfg.Project(p.ID); err == nil {
			return nil, &manageErr{status: http.StatusBadRequest, msg: fmt.Sprintf("project %q already exists", p.ID)}
		}
		if merr := validateProject(cfg, p); merr != nil {
			return nil, merr
		}
		cfg.Projects = append(cfg.Projects, p)
		saved, _ := cfg.Project(p.ID)
		return manageProjectDTO(*saved), nil
	})
}

// handleManageProjectsSub dispatches PUT/DELETE on
// /api/manage/projects/:id.
func (s *Server) handleManageProjectsSub(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.EscapedPath(), "/api/manage/projects/")
	segs := strings.Split(strings.Trim(rest, "/"), "/")
	if len(segs) != 1 || segs[0] == "" {
		securityHeaders(w)
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
		return
	}
	id := unescapeKey(segs[0])
	route := func(next func(http.ResponseWriter, *http.Request), csrf bool) {
		s.withAuth(next, csrf)(w, r)
	}
	switch r.Method {
	case http.MethodPut:
		route(func(w http.ResponseWriter, r *http.Request) { s.handleManageProjectUpdate(w, r, id) }, true)
	case http.MethodDelete:
		route(func(w http.ResponseWriter, r *http.Request) { s.handleManageProjectDelete(w, r, id) }, true)
	default:
		securityHeaders(w)
		w.Header().Set("Allow", "PUT, DELETE")
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
	}
}

// handleManageProjectUpdate replaces the project (renames rejected:
// the DTO id must match the path).
func (s *Server) handleManageProjectUpdate(w http.ResponseWriter, r *http.Request, id string) {
	var body struct {
		Project   ManageProjectDTO `json:"project"`
		BaseMTime string           `json:"base_mtime"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad json"})
		return
	}
	p := normalizeProject(projectFromDTO(body.Project))
	if p.ID != id {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": fmt.Sprintf("project id %q does not match path %q (renames are not supported)", body.Project.ID, id)})
		return
	}
	s.manageTransact(w, body.BaseMTime, func(cfg *config.Config) (any, *manageErr) {
		idx := -1
		for i := range cfg.Projects {
			if cfg.Projects[i].ID == id {
				idx = i
				break
			}
		}
		if idx < 0 {
			return nil, &manageErr{status: http.StatusNotFound, msg: fmt.Sprintf("project %q not found", id)}
		}
		if merr := validateProject(cfg, p); merr != nil {
			return nil, merr
		}
		cfg.Projects[idx] = p
		return manageProjectDTO(cfg.Projects[idx]), nil
	})
}

// handleManageProjectDelete removes the project (?force is accepted but
// projects have no dependents, so it deletes unconditionally).
func (s *Server) handleManageProjectDelete(w http.ResponseWriter, r *http.Request, id string) {
	base := r.URL.Query().Get("base_mtime")
	s.manageTransact(w, base, func(cfg *config.Config) (any, *manageErr) {
		idx := -1
		for i := range cfg.Projects {
			if cfg.Projects[i].ID == id {
				idx = i
				break
			}
		}
		if idx < 0 {
			return nil, &manageErr{status: http.StatusNotFound, msg: fmt.Sprintf("project %q not found", id)}
		}
		cfg.Projects = append(cfg.Projects[:idx], cfg.Projects[idx+1:]...)
		return map[string]string{"deleted": id}, nil
	})
}

// handleManageTasks dispatches GET (list) and POST (create) on the
// exact /api/manage/tasks path.
func (s *Server) handleManageTasks(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		s.withAuth(s.handleManageTasksRead, false)(w, r)
	case http.MethodPost:
		s.withAuth(s.handleManageTaskCreate, true)(w, r)
	default:
		securityHeaders(w)
		w.Header().Set("Allow", "GET, POST")
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
	}
}

// handleManageTaskCreate validates a new task (id unique, steps
// discriminate run/upload like TaskStep.Validate, on_error
// stop/continue) and persists it.
func (s *Server) handleManageTaskCreate(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Task      ManageTaskDTO `json:"task"`
		BaseMTime string        `json:"base_mtime"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad json"})
		return
	}
	t := normalizeTask(taskFromDTO(body.Task))
	s.manageTransact(w, body.BaseMTime, func(cfg *config.Config) (any, *manageErr) {
		if _, err := cfg.Task(t.ID); err == nil {
			return nil, &manageErr{status: http.StatusBadRequest, msg: fmt.Sprintf("task %q already exists", t.ID)}
		}
		if merr := validateTask(cfg, t, -1); merr != nil {
			return nil, merr
		}
		cfg.Tasks = append(cfg.Tasks, t)
		saved, _ := cfg.Task(t.ID)
		return manageTaskDTO(*saved), nil
	})
}

// handleManageTasksSub dispatches PUT/DELETE on /api/manage/tasks/:id.
func (s *Server) handleManageTasksSub(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.EscapedPath(), "/api/manage/tasks/")
	segs := strings.Split(strings.Trim(rest, "/"), "/")
	if len(segs) != 1 || segs[0] == "" {
		securityHeaders(w)
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
		return
	}
	id := unescapeKey(segs[0])
	route := func(next func(http.ResponseWriter, *http.Request), csrf bool) {
		s.withAuth(next, csrf)(w, r)
	}
	switch r.Method {
	case http.MethodPut:
		route(func(w http.ResponseWriter, r *http.Request) { s.handleManageTaskUpdate(w, r, id) }, true)
	case http.MethodDelete:
		route(func(w http.ResponseWriter, r *http.Request) { s.handleManageTaskDelete(w, r, id) }, true)
	default:
		securityHeaders(w)
		w.Header().Set("Allow", "PUT, DELETE")
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
	}
}

// handleManageTaskUpdate replaces the task (renames rejected).
func (s *Server) handleManageTaskUpdate(w http.ResponseWriter, r *http.Request, id string) {
	var body struct {
		Task      ManageTaskDTO `json:"task"`
		BaseMTime string        `json:"base_mtime"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad json"})
		return
	}
	t := normalizeTask(taskFromDTO(body.Task))
	if t.ID != id {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": fmt.Sprintf("task id %q does not match path %q (renames are not supported)", body.Task.ID, id)})
		return
	}
	s.manageTransact(w, body.BaseMTime, func(cfg *config.Config) (any, *manageErr) {
		idx := -1
		for i := range cfg.Tasks {
			if cfg.Tasks[i].ID == id {
				idx = i
				break
			}
		}
		if idx < 0 {
			return nil, &manageErr{status: http.StatusNotFound, msg: fmt.Sprintf("task %q not found", id)}
		}
		if merr := validateTask(cfg, t, idx); merr != nil {
			return nil, merr
		}
		cfg.Tasks[idx] = t
		return manageTaskDTO(cfg.Tasks[idx]), nil
	})
}

// handleManageTaskDelete removes the task.
func (s *Server) handleManageTaskDelete(w http.ResponseWriter, r *http.Request, id string) {
	base := r.URL.Query().Get("base_mtime")
	s.manageTransact(w, base, func(cfg *config.Config) (any, *manageErr) {
		idx := -1
		for i := range cfg.Tasks {
			if cfg.Tasks[i].ID == id {
				idx = i
				break
			}
		}
		if idx < 0 {
			return nil, &manageErr{status: http.StatusNotFound, msg: fmt.Sprintf("task %q not found", id)}
		}
		cfg.Tasks = append(cfg.Tasks[:idx], cfg.Tasks[idx+1:]...)
		return map[string]string{"deleted": id}, nil
	})
}

// webEffectiveDTO is the resolved web runtime view: the stored block
// plus the effective addr/timeouts after defaults.
type webEffectiveDTO struct {
	Addr              string `json:"addr"`
	BrowseTimeoutSecs int    `json:"browse_timeout_secs"`
	Workers           int    `json:"workers"`
	Compare           int    `json:"compare"`
}

// handleManageWebConfig serves GET /api/manage/web-config: the stored
// validated WebConfig plus the effective addr/timeouts.
func (s *Server) handleManageWebConfig(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		s.withAuth(s.handleManageWebConfigGet, false)(w, r)
	case http.MethodPut:
		s.withAuth(s.handleManageWebConfigPut, true)(w, r)
	default:
		securityHeaders(w)
		w.Header().Set("Allow", "GET, PUT")
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
	}
}

func (s *Server) handleManageWebConfigGet(w http.ResponseWriter, r *http.Request) {
	cfg := s.configOr500(w)
	if cfg == nil {
		return
	}
	eff := cfg.Web.WithDefaults()
	writeJSON(w, http.StatusOK, map[string]any{
		"mtime": s.mtimeWrapped(),
		"web":   cfg.Web,
		"effective": webEffectiveDTO{
			Addr:              eff.Addr,
			BrowseTimeoutSecs: eff.BrowseTimeoutSecs,
			Workers:           eff.Workers,
			Compare:           eff.Compare,
		},
	})
}

// mtimeWrapped returns the config file mtime for the web-config GET.
func (s *Server) mtimeWrapped() string {
	return mtimeOf(s.ConfigPath)
}

// handleManageWebConfigPut validates ranges (WebConfig.Validate) and
// Saves under the lock. The response notes requires_restart: the
// server applies web settings on restart only and never hot-reloads
// listeners.
func (s *Server) handleManageWebConfigPut(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Web       config.WebConfig `json:"web"`
		BaseMTime string           `json:"base_mtime"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad json"})
		return
	}
	if err := body.Web.Validate(); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	s.manageTransact(w, body.BaseMTime, func(cfg *config.Config) (any, *manageErr) {
		cfg.Web = body.Web
		if err := cfg.Web.Validate(); err != nil {
			return nil, badRequest(err.Error())
		}
		eff := cfg.Web.WithDefaults()
		return map[string]any{
			"web": cfg.Web,
			"effective": webEffectiveDTO{
				Addr:              eff.Addr,
				BrowseTimeoutSecs: eff.BrowseTimeoutSecs,
				Workers:           eff.Workers,
				Compare:           eff.Compare,
			},
			"requires_restart": true,
		}, nil
	})
}
