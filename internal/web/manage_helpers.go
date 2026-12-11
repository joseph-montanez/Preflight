// Manage helpers for the Phase 4 web tier: autocompletion endpoints
// and the unsaved-values connection test.
//
// GET /api/manage/complete/local-dirs?prefix= completes server-PC
// directories (pathcomp.LocalPath dirs-only, same base-relative
// handling as the TUI Tab key).
// GET /api/manage/complete/ssh-keys?prefix= completes ~/.ssh key
// files. GET /api/manage/complete/env?prefix= completes environment
// variable names (completeEnvName semantics). All three are auth-gated
// GETs with no side effects.
//
// GET /api/manage/complete/remote-dirs?account_id=&prefix= completes
// live remote directories over the browse-session pool with stored
// credentials only; a listing that needs an interactive secret fails
// closed with 503 like the Phase 3 browsers.
//
// POST /api/manage/accounts/test runs testAccountConnection semantics
// against the supplied (unsaved) values using stored-or-provided
// secrets without persisting anything. When no secret is available it
// answers 409 with a needs_input payload (job-style input request
// shape); the client retries with input_id + input_value and the value
// is used for that test only, never stored.
package web

import (
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"preflight/internal/appservice"
	"preflight/internal/config"
	"preflight/internal/domain"
	"preflight/internal/pathcomp"
	"preflight/internal/remote"
)

// errTestNeedSecret reports a connection test that needs an
// interactive secret; the handler converts it to a needs_input round.
var errTestNeedSecret = errors.New("secret required")

// testPending is one connection test parked for a secret answer.
type testPending struct {
	account    config.Account
	label      string
	password   string
	passphrase string
	expires    time.Time
}

// testPendTTL bounds how long a parked test input stays valid.
const testPendTTL = 5 * time.Minute

// putTestPending stashes a parked test and returns its input id,
// sweeping expired entries first.
func (s *Server) putTestPending(p testPending) string {
	s.testPendMu.Lock()
	defer s.testPendMu.Unlock()
	if s.testPend == nil {
		s.testPend = map[string]testPending{}
	}
	now := time.Now()
	for id, old := range s.testPend {
		if now.After(old.expires) {
			delete(s.testPend, id)
		}
	}
	p.expires = now.Add(testPendTTL)
	id := randomHex(8)
	s.testPend[id] = p
	return id
}

// takeTestPending consumes a parked test input (single-use).
func (s *Server) takeTestPending(id string) (testPending, bool) {
	s.testPendMu.Lock()
	defer s.testPendMu.Unlock()
	p, ok := s.testPend[id]
	if !ok {
		return testPending{}, false
	}
	delete(s.testPend, id)
	if time.Now().After(p.expires) {
		return testPending{}, false
	}
	return p, true
}

// handleManageComplete dispatches the completion endpoints (session
// gate applied once here so every kind, including unknown ones,
// answers 401 to anonymous callers).
func (s *Server) handleManageComplete(w http.ResponseWriter, r *http.Request) {
	s.withAuth(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", "GET")
			writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
			return
		}
		rest := strings.TrimPrefix(r.URL.EscapedPath(), "/api/manage/complete/")
		kind := strings.Trim(rest, "/")
		if i := strings.Index(kind, "/"); i >= 0 {
			kind = kind[:i]
		}
		switch kind {
		case "local-dirs":
			s.handleCompleteLocalDirs(w, r)
		case "ssh-keys":
			s.handleCompleteSSHKeys(w, r)
		case "env":
			s.handleCompleteEnv(w, r)
		case "remote-dirs":
			s.handleCompleteRemoteDirs(w, r)
		default:
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
		}
	}, false)(w, r)
}

// completeShape is the JSON shape for every completion endpoint.
func completeShape(prefix string, items []string) map[string]any {
	if items == nil {
		items = []string{}
	}
	return map[string]any{"prefix": prefix, "items": items}
}

// handleCompleteLocalDirs serves dirs-only local completion.
func (s *Server) handleCompleteLocalDirs(w http.ResponseWriter, r *http.Request) {
	prefix := r.URL.Query().Get("prefix")
	items, err := pathcomp.LocalPath(prefix, true)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "cannot complete: " + err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, completeShape(prefix, items))
}

// handleCompleteSSHKeys serves ~/.ssh key-file completion (regular
// files only, *.pub excluded, prefix-matched on the file name).
func (s *Server) handleCompleteSSHKeys(w http.ResponseWriter, r *http.Request) {
	prefix := r.URL.Query().Get("prefix")
	dir := ""
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		dir = filepath.Join(home, ".ssh")
	}
	items := []string{}
	if dir != "" {
		entries, err := os.ReadDir(dir)
		if err == nil {
			want := ""
			if prefix != "" {
				want = filepath.Base(prefix)
			}
			for _, e := range entries {
				if e.IsDir() {
					continue
				}
				name := e.Name()
				if strings.HasSuffix(name, ".pub") {
					continue
				}
				if !strings.HasPrefix(name, want) {
					continue
				}
				full := filepath.Join(dir, name)
				if prefix == "" || strings.HasPrefix(full, prefix) || strings.HasPrefix(name, prefix) {
					items = append(items, full)
				}
			}
			sort.Strings(items)
		}
	}
	writeJSON(w, http.StatusOK, completeShape(prefix, items))
}

// handleCompleteEnv serves environment-name completion with
// completeEnvName semantics (prefix match, exact match excluded).
func (s *Server) handleCompleteEnv(w http.ResponseWriter, r *http.Request) {
	prefix := r.URL.Query().Get("prefix")
	var names []string
	for _, kv := range os.Environ() {
		name, _, _ := strings.Cut(kv, "=")
		if strings.HasPrefix(name, prefix) && name != prefix {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	writeJSON(w, http.StatusOK, completeShape(prefix, names))
}

// handleCompleteRemoteDirs serves live remote directory completion over
// the browse pool with stored credentials only (503 fail-closed when
// an interactive secret or host-key decision would be needed).
func (s *Server) handleCompleteRemoteDirs(w http.ResponseWriter, r *http.Request) {
	accountID := strings.TrimSpace(r.URL.Query().Get("account_id"))
	if accountID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "account_id is required"})
		return
	}
	prefix := r.URL.Query().Get("prefix")
	cfg := s.configOr500(w)
	if cfg == nil {
		return
	}
	account, err := cfg.Account(accountID)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": fmt.Sprintf("account %q not found", accountID)})
		return
	}
	base, last := remote.SplitRemote(prefix)
	items := []string{}
	berr := s.withBrowse(*account, func(c domain.RemoteClient) error {
		infos, err := c.ReadDir(base)
		if err != nil {
			return err
		}
		for _, info := range infos {
			if !info.IsDir() {
				continue
			}
			if !strings.HasPrefix(info.Name(), last) {
				continue
			}
			items = append(items, remote.JoinRemote(base, info.Name()+"/"))
		}
		sort.Strings(items)
		return nil
	})
	if berr != nil {
		if errors.Is(berr, errBrowseNoSecret) {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": berr.Error()})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "cannot list " + base + ": " + berr.Error()})
		return
	}
	writeJSON(w, http.StatusOK, completeShape(prefix, items))
}

// handleManageAccountTest serves POST /api/manage/accounts/test: it
// dials with the supplied (unsaved) account values plus
// provided-or-stored secrets, persisting nothing. Missing secrets yield
// a 409 needs_input round-trip; dial outcomes yield 200 with ok/message.
func (s *Server) handleManageAccountTest(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	var body struct {
		Account    ManageAccountDTO `json:"account"`
		Password   string           `json:"password"`
		Passphrase string           `json:"passphrase"`
		InputID    string           `json:"input_id"`
		InputValue string           `json:"input_value"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad json"})
		return
	}
	acc := normalizeAccount(accountFromDTO(body.Account))
	password, passphrase := body.Password, body.Passphrase
	if body.InputID != "" {
		pend, ok := s.takeTestPending(body.InputID)
		if !ok {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "input expired; retry the test"})
			return
		}
		acc = pend.account
		password, passphrase = pend.password, pend.passphrase
		if strings.Contains(strings.ToLower(pend.label), "passphrase") {
			passphrase = body.InputValue
		} else {
			password = body.InputValue
		}
	} else {
		switch acc.Protocol {
		case "sftp", "ftp", "ftps":
		default:
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": fmt.Sprintf("account.protocol %q must be sftp, ftp or ftps", body.Account.Protocol)})
			return
		}
		if acc.Port < 1 || acc.Port > 65535 {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": fmt.Sprintf("account.port must be 1-65535, got %d", acc.Port)})
			return
		}
	}
	prompt := s.testSecretPrompt(acc, password, passphrase)
	client, err := syncDial(acc, prompt, browseHostKey)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "message": "connection failed: " + err.Error()})
		return
	}
	cerr := client.Connect()
	_ = client.Close()
	if cerr != nil {
		if errors.Is(cerr, errTestNeedSecret) {
			label := secretLabelFor(acc, password, passphrase)
			id := s.putTestPending(testPending{account: acc, label: label, password: password, passphrase: passphrase})
			writeJSON(w, http.StatusConflict, map[string]any{
				"error": "secret required",
				"needs_input": map[string]string{
					"input_id": id,
					"kind":     InputSecret,
					"account":  acc.ID,
					"label":    label,
				},
			})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "message": "connection failed: " + cerr.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"message": fmt.Sprintf("OK - %s connected as %s@%s:%d", strings.ToUpper(acc.Protocol), acc.Auth.Username, acc.Host, acc.Port),
	})
}

// testSecretPrompt resolves test secrets: explicitly provided values
// first, then the secrets file and env via PromptFor, then the parked
// sentinel (which the caller converts to a needs_input round-trip).
// Nothing is ever written back.
func (s *Server) testSecretPrompt(acc config.Account, password, passphrase string) remote.SecretPrompt {
	provided := func(label string) (string, bool) {
		if strings.Contains(strings.ToLower(label), "passphrase") {
			return passphrase, passphrase != ""
		}
		return password, password != ""
	}
	return func(label string) (string, error) {
		if v, ok := provided(label); ok {
			return v, nil
		}
		return appservice.PromptFor(acc, s.manageSecrets(), func(label string) (string, error) {
			return "", fmt.Errorf("%w: %s", errTestNeedSecret, label)
		})(label)
	}
}

// secretLabelFor names the missing credential for the needs_input
// payload, mirroring the TUI secret labels (passphrase for key auth,
// password otherwise).
func secretLabelFor(acc config.Account, password, passphrase string) string {
	if strings.EqualFold(acc.Auth.Type, "key") && passphrase == "" {
		return "key passphrase"
	}
	if password == "" {
		return "password"
	}
	return "password"
}
