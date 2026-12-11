package config

import (
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

type Config struct {
	Accounts []Account `yaml:"accounts"`
	Projects []Project `yaml:"projects"`
	// Web is the non-secret web tier configuration (Phase 0: parsed and
	// validated only; no HTTP code reads it yet).
	Web WebConfig `yaml:"web,omitempty"`
	// Tasks are named ordered sets of remote commands (run configurations).
	// Absent means no tasks are defined.
	Tasks []Task `yaml:"tasks,omitempty"`
	// Editor is the terminal editor command line launched by the [E] editor
	// keys in the browsers (e.g. "hx" for helix). Empty means the editor
	// keys only show a status hint. GUI editors that detach need a wait
	// flag (e.g. "code --wait").
	Editor string `yaml:"editor"`
}

type Account struct {
	ID       string `yaml:"id"`
	Name     string `yaml:"name"`
	Protocol string `yaml:"protocol"`
	Host     string `yaml:"host"`
	Port     int    `yaml:"port"`
	TLSMode  string `yaml:"tls_mode,omitempty"`
	Auth     Auth   `yaml:"auth"`
	// KeepAliveInterval is the idle keep-alive period in seconds for
	// the account's connections. Nil means the default; 0 disables
	// keep-alive and restores the previous behaviour.
	KeepAliveInterval *int `yaml:"keepalive_interval,omitempty"`
	// Become holds default settings for running task run steps as
	// another user (su). It is settings only: no step runs as another
	// user unless that step opts in with its own become block, so a
	// privileged step is always visible in the task definition.
	Become BecomeConfig `yaml:"become,omitempty"`
}

// Keep-alive defaults and bounds shared by every transport. The count
// is fixed (not another knob): three missed replies then give up.
const (
	DefaultKeepAliveInterval = 60
	KeepAliveCountMax        = 3
	MinKeepAliveInterval     = 10
	MaxKeepAliveInterval     = 3600
)

// KeepAliveIntervalPtr builds a KeepAliveInterval value for tests and forms.
func KeepAliveIntervalPtr(v int) *int { return &v }

// Become modes and defaults. Su is the only implemented mode; empty
// normalises to it so a config that omits mode is not a second failure
// mode. BecomeModeSu is also the reason there is no silent fallback for
// other values: a typo must fail loudly instead of quietly becoming su.
const (
	BecomeModeSu           = "su"
	DefaultBecomeUser      = "root"
	DefaultBecomePrompt    = "(?i)password:"
	DefaultBecomeTimeout   = 10 * time.Second
	MinBecomeTimeout       = 1 * time.Second
	MaxBecomeTimeout       = 120 * time.Second
	becomePromptMaxLiteral = 512
)

// BecomeConfig configures running a run step as another user through an
// interactive password prompt (su -l <user> -c <command>). The password
// itself is never stored here: it comes from PasswordEnv or from
// secrets.yaml (accounts.<id>.become_password).
type BecomeConfig struct {
	User          string `yaml:"user,omitempty"`
	Mode          string `yaml:"mode,omitempty"`
	PromptRegex   string `yaml:"prompt_regex,omitempty"`
	PromptTimeout string `yaml:"prompt_timeout,omitempty"`
	PasswordEnv   string `yaml:"password_env,omitempty"`
	// Enabled is the step-level opt-in used when the step wants the
	// account's default user rather than naming one. It is ignored on
	// Account.Become, which is settings only.
	Enabled bool `yaml:"enabled,omitempty"`
}

// StepBecomeActive reports whether a step opted in to becoming another
// user. A non-nil block that names a user is active even though Enabled
// is false: a YAML bool absent from the block is the zero value, so
// gating on Enabled alone would silently ignore `become: {user: root}`.
func StepBecomeActive(step *BecomeConfig) bool {
	if step == nil {
		return false
	}
	return step.Enabled || strings.TrimSpace(step.User) != ""
}

// EffectiveBecome resolves the step's become block over the account's
// defaults. It returns enabled=false when the step did not opt in, so
// callers never run a step as another user by accident. The returned
// prompt regex and timeout always have usable defaults, and mode is
// normalised so callers never compare against the empty string.
func (a Account) EffectiveBecome(step *BecomeConfig) (spec BecomeSpecConfig, enabled bool, err error) {
	if !StepBecomeActive(step) {
		return BecomeSpecConfig{}, false, nil
	}
	merged := a.Become
	if step != nil {
		if v := strings.TrimSpace(step.User); v != "" {
			merged.User = v
		}
		if v := strings.TrimSpace(step.Mode); v != "" {
			merged.Mode = v
		}
		if v := strings.TrimSpace(step.PromptRegex); v != "" {
			merged.PromptRegex = v
		}
		if v := strings.TrimSpace(step.PromptTimeout); v != "" {
			merged.PromptTimeout = v
		}
		if v := strings.TrimSpace(step.PasswordEnv); v != "" {
			merged.PasswordEnv = v
		}
	}
	spec.User = strings.TrimSpace(merged.User)
	if spec.User == "" {
		return BecomeSpecConfig{}, false, fmt.Errorf("account %q become.user is required", a.ID)
	}
	spec.Mode = strings.ToLower(strings.TrimSpace(merged.Mode))
	if spec.Mode == "" {
		spec.Mode = BecomeModeSu
	}
	if spec.Mode != BecomeModeSu {
		return BecomeSpecConfig{}, false, fmt.Errorf("account %q become.mode %q is not supported (only %q)",
			a.ID, spec.Mode, BecomeModeSu)
	}
	spec.PromptRegex = strings.TrimSpace(merged.PromptRegex)
	if spec.PromptRegex == "" {
		spec.PromptRegex = DefaultBecomePrompt
	}
	if _, err := regexp.Compile(spec.PromptRegex); err != nil {
		return BecomeSpecConfig{}, false, fmt.Errorf("account %q become.prompt_regex: %w", a.ID, err)
	}
	spec.Timeout = DefaultBecomeTimeout
	if raw := strings.TrimSpace(merged.PromptTimeout); raw != "" {
		d, err := time.ParseDuration(raw)
		if err != nil {
			return BecomeSpecConfig{}, false, fmt.Errorf("account %q become.prompt_timeout: %w", a.ID, err)
		}
		if d < MinBecomeTimeout || d > MaxBecomeTimeout {
			return BecomeSpecConfig{}, false, fmt.Errorf("account %q become.prompt_timeout must be %s-%s, got %s",
				a.ID, MinBecomeTimeout, MaxBecomeTimeout, d)
		}
		spec.Timeout = d
	}
	spec.PasswordEnv = strings.TrimSpace(merged.PasswordEnv)
	return spec, true, nil
}

// BecomeSpecConfig is the resolved, transport-independent become request
// produced by EffectiveBecome. The domain layer converts it to its own
// spec so config types never leak into transport code.
type BecomeSpecConfig struct {
	User        string
	Mode        string
	PromptRegex string
	Timeout     time.Duration
	PasswordEnv string
}

// NeedsBecomePassword reports whether resolving this spec can require a
// password from the user. It is false when su cannot prompt: the login
// user is already the target, or the login user is root (pam_rootok
// authorises su with no password at all).
func (s BecomeSpecConfig) NeedsBecomePassword(loginUser string) bool {
	target := strings.TrimSpace(s.User)
	login := strings.TrimSpace(loginUser)
	if target == "" || login == "" {
		return true
	}
	if strings.EqualFold(target, login) {
		return false
	}
	return !loginUsesRootok(login)
}

// loginUsesRootok reports whether su from this login user is authorised by
// pam_rootok, which skips the password prompt whenever the calling uid is
// 0. That covers root -> root and root -> any other user.
func loginUsesRootok(loginUser string) bool {
	return strings.TrimSpace(loginUser) == "root"
}

// EffectiveKeepAliveInterval resolves the account's keep-alive setting:
// unset means the default, 0 means disabled, otherwise the configured
// seconds. Out-of-range values are an error, never silently clamped.
func (a Account) EffectiveKeepAliveInterval() (int, bool, error) {
	if a.KeepAliveInterval == nil {
		return DefaultKeepAliveInterval, true, nil
	}
	v := *a.KeepAliveInterval
	if v == 0 {
		return 0, false, nil
	}
	if v < MinKeepAliveInterval || v > MaxKeepAliveInterval {
		return 0, false, fmt.Errorf("account %q keepalive_interval must be 0 (off) or %d-%d seconds, got %d",
			a.ID, MinKeepAliveInterval, MaxKeepAliveInterval, v)
	}
	return v, true, nil
}

type Auth struct {
	Type             string `yaml:"type"`
	Username         string `yaml:"username"`
	KeyPath          string `yaml:"key_path,omitempty"`
	PassphrasePrompt bool   `yaml:"passphrase_prompt,omitempty"`
	PasswordEnv      string `yaml:"password_env,omitempty"`
}

type Project struct {
	ID              string          `yaml:"id"`
	Name            string          `yaml:"name"`
	AccountID       string          `yaml:"account_id"`
	LocalRoot       string          `yaml:"local_root"`
	RemoteRoot      string          `yaml:"remote_root,omitempty"`
	PathMappings    []PathMapping   `yaml:"path_mappings,omitempty"`
	DefaultDiffMode string          `yaml:"default_diff_mode"`
	TextDiffOptions TextDiffOptions `yaml:"text_diff_options"`
	Exclusions      []string        `yaml:"exclusions"`
	GitStatus       bool            `yaml:"git_status,omitempty"`
}

// PathMapping links a project-relative local folder to an independent
// remote directory. LocalPath may be "." (or empty in memory) for the
// project root.
type PathMapping struct {
	LocalPath  string `yaml:"local_path"`
	RemotePath string `yaml:"remote_path"`
}

// EffectivePathMappings returns the configured mappings, or adapts the
// original single remote_root format into a root mapping. Keeping this in
// one place makes older config files continue to work unchanged.
func (p Project) EffectivePathMappings() []PathMapping {
	if len(p.PathMappings) > 0 {
		out := make([]PathMapping, len(p.PathMappings))
		for i, mapping := range p.PathMappings {
			localPath := strings.Trim(strings.ReplaceAll(mapping.LocalPath, "\\", "/"), "/")
			if localPath == "." {
				localPath = ""
			}
			out[i] = PathMapping{LocalPath: localPath, RemotePath: strings.TrimSpace(mapping.RemotePath)}
		}
		return out
	}
	if strings.TrimSpace(p.RemoteRoot) == "" {
		return nil
	}
	return []PathMapping{{RemotePath: strings.TrimSpace(p.RemoteRoot)}}
}

// RemoteSummary is a compact label for project lists and review headers.
func (p Project) RemoteSummary() string {
	mappings := p.EffectivePathMappings()
	if len(mappings) == 0 {
		return "(no remote mapping)"
	}
	if len(mappings) == 1 {
		return mappings[0].RemotePath
	}
	return fmt.Sprintf("%d mapped targets", len(mappings))
}

// ValidatePathMappings checks that every configured local folder is safely
// inside local_root and that mappings do not overlap (which would otherwise
// plan the same file twice when a parent folder is selected).
func (p Project) ValidatePathMappings() error {
	mappings := p.EffectivePathMappings()
	if len(mappings) == 0 {
		return errors.New("at least one remote_root or path_mapping is required")
	}
	for i, mapping := range mappings {
		rawLocal := strings.TrimSpace(mapping.LocalPath)
		if len(p.PathMappings) > 0 {
			rawLocal = strings.TrimSpace(p.PathMappings[i].LocalPath)
		}
		localPath := strings.Trim(strings.ReplaceAll(rawLocal, "\\", "/"), "/")
		if localPath == "." {
			localPath = ""
		}
		if filepath.IsAbs(rawLocal) || localPath == ".." || strings.HasPrefix(localPath, "../") || strings.Contains(localPath, "/../") || strings.HasSuffix(localPath, "/..") {
			return fmt.Errorf("path_mappings[%d].local_path must be relative to local_root", i)
		}
		if strings.TrimSpace(mapping.RemotePath) == "" {
			return fmt.Errorf("path_mappings[%d].remote_path is required", i)
		}
		for j := i + 1; j < len(mappings); j++ {
			other := mappings[j].LocalPath
			if localPath == other || (localPath != "" && other != "" && (strings.HasPrefix(other, localPath+"/") || strings.HasPrefix(localPath, other+"/"))) {
				return fmt.Errorf("overlapping path_mappings: %q and %q", mapping.LocalPath, mappings[j].LocalPath)
			}
		}
	}
	return nil
}

// IsPathCovered reports whether relPath (relative to local_root) is covered by
// at least one of the project's effective path mappings. isDir indicates whether
// relPath represents a directory.
func (p Project) IsPathCovered(relPath string, isDir bool) bool {
	return IsMappingCovered(relPath, isDir, p.EffectivePathMappings())
}

// IsMappingCovered reports whether relPath is covered by mappings.
// If mappings is empty, it returns false.
// If any mapping has LocalPath == "" (root mapping), all paths are covered.
// A file is covered if it lies under or matches a mapping's LocalPath.
// A directory is covered if it lies under a mapping, matches a mapping, or
// is an ancestor directory of a mapping (meaning it contains that mapping).
func IsMappingCovered(relPath string, isDir bool, mappings []PathMapping) bool {
	if len(mappings) == 0 {
		return false
	}
	rel := cleanMappingRel(relPath)
	for _, m := range mappings {
		base := cleanMappingRel(m.LocalPath)
		if base == "" {
			return true // root mapping covers everything in the project
		}
		if base == rel || strings.HasPrefix(rel, base+"/") {
			return true // rel is inside or equals this mapping
		}
		if isDir && (rel == "" || strings.HasPrefix(base, rel+"/")) {
			return true // directory contains this mapping (ancestor of base)
		}
	}
	return false
}

func cleanMappingRel(value string) string {
	value = strings.Trim(strings.ReplaceAll(value, "\\", "/"), "/")
	if value == "." {
		return ""
	}
	return value
}

func pathContains(parent, child string) bool {
	return parent == "" || strings.HasPrefix(child, parent+"/")
}

func displayLocal(value string) string {
	if value == "" {
		return "."
	}
	return value
}

// WebConfig is the non-secret web tier configuration reserved for a
// future net/http UI. Phase 0 only parses and validates it; no HTTP code
// reads it yet.
type WebConfig struct {
	// Addr is the listen address, e.g. ":8443".
	Addr string `yaml:"addr,omitempty"`
	// TLSCertFile and TLSKeyFile are the TLS certificate and key paths.
	// Either both are set (TLS on) or both are empty (generated
	// self-signed cert, unless AllowPlainHTTP opts into plain HTTP).
	TLSCertFile string `yaml:"tls_cert_file,omitempty"`
	TLSKeyFile  string `yaml:"tls_key_file,omitempty"`
	// BrowseTimeoutSecs bounds remote directory listings in seconds.
	BrowseTimeoutSecs int `yaml:"browse_timeout_secs,omitempty"`
	// Workers and Compare seed the transfer worker and parallel compare
	// connection counts when flags do not override them.
	Workers int `yaml:"workers,omitempty"`
	Compare int `yaml:"compare,omitempty"`
	// AllowPlainHTTP opts into plain HTTP when no TLS cert/key is
	// configured. Default is false: without configured cert/key the
	// server generates a self-signed cert. Plain HTTP sends the login
	// token and session cookie unencrypted — LAN-only at most.
	AllowPlainHTTP bool `yaml:"allow_plain_http,omitempty"`
}

// Web defaults for a future net/http tier. BrowseTimeoutSecs is
// deliberately generous: listings cross the network per directory.
const (
	DefaultWebAddr              = ":8443"
	DefaultWebBrowseTimeoutSecs = 30
	DefaultWebWorkers           = 4
	DefaultWebCompare           = 4
)

// WithDefaults returns the config with zero values replaced by defaults.
func (w WebConfig) WithDefaults() WebConfig {
	if strings.TrimSpace(w.Addr) == "" {
		w.Addr = DefaultWebAddr
	}
	if w.BrowseTimeoutSecs == 0 {
		w.BrowseTimeoutSecs = DefaultWebBrowseTimeoutSecs
	}
	if w.Workers == 0 {
		w.Workers = DefaultWebWorkers
	}
	if w.Compare == 0 {
		w.Compare = DefaultWebCompare
	}
	return w
}

// Validate checks the web section. Zero values are valid here (they mean
// "use defaults"); out-of-range or half-configured TLS settings are not.
func (w WebConfig) Validate() error {
	w = w.WithDefaults()
	if _, _, err := net.SplitHostPort(w.Addr); err != nil {
		return fmt.Errorf("web.addr %q must be a valid host:port: %w", w.Addr, err)
	}
	certSet := strings.TrimSpace(w.TLSCertFile) != ""
	keySet := strings.TrimSpace(w.TLSKeyFile) != ""
	if certSet != keySet {
		return fmt.Errorf("web.tls_cert_file and web.tls_key_file must be set together")
	}
	if w.BrowseTimeoutSecs < 1 || w.BrowseTimeoutSecs > 600 {
		return fmt.Errorf("web.browse_timeout_secs must be 1-600 seconds, got %d", w.BrowseTimeoutSecs)
	}
	if w.Workers < 1 || w.Workers > 64 {
		return fmt.Errorf("web.workers must be 1-64, got %d", w.Workers)
	}
	if w.Compare < 1 || w.Compare > 64 {
		return fmt.Errorf("web.compare must be 1-64, got %d", w.Compare)
	}
	return nil
}

// Task is a named ordered set of remote commands (a run configuration),
// e.g. build on one account then restart a service on another. Steps run
// sequentially in order; a failing step stops the run unless OnError is
// "continue".
type Task struct {
	ID      string     `yaml:"id"`
	Name    string     `yaml:"name"`
	OnError string     `yaml:"on_error,omitempty"`
	Steps   []TaskStep `yaml:"steps"`
}

// TaskStep runs one command on an account, or uploads one file to it.
// A run step sets Run (Workdir is entered with cd before Run, and Shell
// optionally wraps the step in another interpreter, e.g. `bash -lc` for
// a login shell). An upload step sets Upload (local source) and Remote
// (absolute remote destination) instead; exactly one of Run / Upload is
// required, and Workdir/Shell are run-only.
type TaskStep struct {
	AccountID string `yaml:"account_id"`
	Workdir   string `yaml:"workdir,omitempty"`
	Run       string `yaml:"run,omitempty"`
	Shell     string `yaml:"shell,omitempty"`
	Upload    string `yaml:"upload,omitempty"`
	Remote    string `yaml:"remote,omitempty"`
	// Become opts this run step into running as another user. Nil means
	// the step runs as the account's login user; a non-nil block is
	// active when it names a user or sets enabled: true, so root is
	// never accidental. Settings omitted here fall back to the
	// account's become block.
	Become *BecomeConfig `yaml:"become,omitempty"`
}

// Step kinds. A step is an upload step when Upload is set, otherwise a
// run step. Kind centralizes the discrimination so validation, the
// runner, and the editor agree on it (SRP: shape knowledge lives here).
const (
	TaskStepRun    = "run"
	TaskStepUpload = "upload"
)

// Kind reports the step kind from its set fields.
func (s TaskStep) Kind() string {
	if strings.TrimSpace(s.Upload) != "" {
		return TaskStepUpload
	}
	return TaskStepRun
}

// IsUpload reports whether the step uploads a file.
func (s TaskStep) IsUpload() bool { return s.Kind() == TaskStepUpload }

// Validate checks the step's own shape against its account. Task-level
// concerns (ids, account existence) stay in ValidateTasks; protocol and
// field rules live here so every caller shares them.
func (s TaskStep) Validate(account Account, taskID string, index int) error {
	prefix := fmt.Sprintf("task %q steps[%d]", taskID, index)
	hasRun := strings.TrimSpace(s.Run) != ""
	hasUpload := strings.TrimSpace(s.Upload) != ""
	hasRemote := strings.TrimSpace(s.Remote) != ""
	switch {
	case !hasRun && !hasUpload:
		return fmt.Errorf("%s.run is required", prefix)
	case hasRun && hasUpload:
		return fmt.Errorf("%s: run and upload are mutually exclusive", prefix)
	}
	if hasUpload {
		if !hasRemote {
			return fmt.Errorf("%s.remote is required", prefix)
		}
		if !strings.HasPrefix(strings.TrimSpace(s.Remote), "/") {
			return fmt.Errorf("%s.remote must be an absolute path", prefix)
		}
		if strings.TrimSpace(s.Workdir) != "" || strings.TrimSpace(s.Shell) != "" {
			return fmt.Errorf("%s: workdir/shell apply to run steps only", prefix)
		}
		if s.Become != nil {
			// Uploads go through the SFTP subsystem, which runs as the
			// login user server-side: there is no escalation point, so a
			// become block here would silently do nothing.
			return fmt.Errorf("%s: become applies to run steps only", prefix)
		}
		switch strings.ToLower(strings.TrimSpace(account.Protocol)) {
		case "sftp", "ftp", "ftps":
		default:
			return fmt.Errorf("%s: account %q uses %q, only sftp/ftp/ftps accounts can upload files",
				prefix, account.ID, account.Protocol)
		}
		return nil
	}
	if hasRemote {
		return fmt.Errorf("%s.remote requires upload", prefix)
	}
	if !strings.EqualFold(account.Protocol, "sftp") {
		return fmt.Errorf("%s: account %q uses %q, only sftp accounts can run commands",
			prefix, account.ID, account.Protocol)
	}
	return s.validateStepBecome(account, prefix)
}

// validateStepBecome checks a run step's become block against the account
// defaults. A block that neither names a user nor opts in is a mistake, not
// a no-op, so it is rejected rather than silently ignored.
func (s TaskStep) validateStepBecome(account Account, prefix string) error {
	if s.Become == nil {
		return nil
	}
	if !StepBecomeActive(s.Become) {
		return fmt.Errorf("%s.become needs user or enabled: true", prefix)
	}
	if _, _, err := account.EffectiveBecome(s.Become); err != nil {
		return fmt.Errorf("%s.become: %w", prefix, err)
	}
	// A missing password is not an error: secrets.yaml or the interactive
	// prompt can still supply it at run time, and both pam_rootok cases
	// (login user is already the target, or the login user is root) never
	// need one at all.
	return nil
}

// ContinueOnError reports whether a failing step lets later steps run.
// Empty and "stop" mean stop; "continue" means carry on. Anything else is
// rejected by ValidateTasks.
func (t Task) ContinueOnError() bool {
	return strings.EqualFold(strings.TrimSpace(t.OnError), "continue")
}

// ValidateTasks checks task ids, steps, and referenced accounts. Remote
// execution needs a shell, so only SFTP accounts are accepted.
func (c *Config) ValidateTasks() error {
	// Account become blocks are validated once here, not per step, so a
	// typo in the account defaults fails even when no step opts in yet.
	for i := range c.Accounts {
		account := &c.Accounts[i]
		if !StepBecomeActive(&account.Become) {
			continue
		}
		if _, _, err := account.EffectiveBecome(&account.Become); err != nil {
			return fmt.Errorf("accounts[%d]: %w", i, err)
		}
		if !strings.EqualFold(account.Protocol, "sftp") {
			return fmt.Errorf("account %q: become requires an sftp account, not %q",
				account.ID, account.Protocol)
		}
	}
	seen := map[string]bool{}
	for i := range c.Tasks {
		task := &c.Tasks[i]
		if strings.TrimSpace(task.ID) == "" {
			return fmt.Errorf("tasks[%d].id is required", i)
		}
		if seen[task.ID] {
			return fmt.Errorf("duplicate task id %q", task.ID)
		}
		seen[task.ID] = true
		switch normalized := strings.ToLower(strings.TrimSpace(task.OnError)); normalized {
		case "", "stop", "continue":
		default:
			return fmt.Errorf("task %q on_error must be stop or continue", task.ID)
		}
		if len(task.Steps) == 0 {
			return fmt.Errorf("task %q has no steps", task.ID)
		}
		for j := range task.Steps {
			step := &task.Steps[j]
			account, err := c.Account(step.AccountID)
			if err != nil {
				return fmt.Errorf("task %q steps[%d]: %w", task.ID, j, err)
			}
			if err := step.Validate(*account, task.ID, j); err != nil {
				return err
			}
		}
	}
	return nil
}

type TextDiffOptions struct {
	IgnoreWhitespace bool `yaml:"ignore_whitespace"`
	IgnoreBlankLines bool `yaml:"ignore_blank_lines"`
	StripComments    bool `yaml:"strip_comments"`
}

func DefaultPath() string {
	if xdg := os.Getenv("XDG_CONFIG_HOME"); xdg != "" {
		return filepath.Join(xdg, "preflight", "config.yaml")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return filepath.Join(".config", "preflight", "config.yaml")
	}
	return filepath.Join(home, ".config", "preflight", "config.yaml")
}

func ExpandPath(value string) string {
	if value == "~" || strings.HasPrefix(value, "~/") || strings.HasPrefix(value, `~\`) {
		if home, err := os.UserHomeDir(); err == nil {
			if value == "~" {
				return home
			}
			return filepath.Join(home, value[2:])
		}
	}
	return value
}

func Load(path string) (*Config, error) {
	data, err := os.ReadFile(ExpandPath(path))
	if err != nil {
		return nil, err
	}
	var cfg Config
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return nil, err
	}
	for i := range cfg.Projects {
		cfg.Projects[i].LocalRoot = ExpandPath(cfg.Projects[i].LocalRoot)
	}
	for i := range cfg.Accounts {
		cfg.Accounts[i].Auth.KeyPath = ExpandPath(cfg.Accounts[i].Auth.KeyPath)
		if cfg.Accounts[i].Port == 0 {
			switch strings.ToLower(cfg.Accounts[i].Protocol) {
			case "sftp":
				cfg.Accounts[i].Port = 22
			case "ftp", "ftps":
				cfg.Accounts[i].Port = 21
			}
		}
	}
	return &cfg, nil
}

// Save marshals the config back to YAML and writes it to path,
// creating parent directories as needed. It holds the advisory config
// lock while writing. Note that Save rewrites the file from the marshaled
// struct: YAML comments and formatting in the original file are lost.
// That behavior is kept deliberately so later web-tier writes stay
// byte-identical to TUI writes.
func (c *Config) Save(path string) error {
	lock, err := Lock(path)
	if err != nil {
		return err
	}
	defer func() { _ = lock.Unlock() }()
	path = ExpandPath(path)
	data, err := yaml.Marshal(c)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, data, 0o644)
}

// LoadOrEmpty loads the config at path, returning an empty config when
// the file does not exist yet (so a manager can create it).
func LoadOrEmpty(path string) (*Config, error) {
	_, err := os.Stat(ExpandPath(path))
	switch {
	case err == nil:
		return Load(path)
	case errors.Is(err, os.ErrNotExist):
		return &Config{}, nil
	default:
		return nil, err
	}
}

func (c *Config) Project(id string) (*Project, error) {
	for i := range c.Projects {
		if c.Projects[i].ID == id {
			return &c.Projects[i], nil
		}
	}
	return nil, fmt.Errorf("project %q not found", id)
}

func (c *Config) Account(id string) (*Account, error) {
	for i := range c.Accounts {
		if c.Accounts[i].ID == id {
			return &c.Accounts[i], nil
		}
	}
	return nil, fmt.Errorf("account %q not found", id)
}

func (c *Config) Task(id string) (*Task, error) {
	for i := range c.Tasks {
		if c.Tasks[i].ID == id {
			return &c.Tasks[i], nil
		}
	}
	return nil, fmt.Errorf("task %q not found", id)
}
