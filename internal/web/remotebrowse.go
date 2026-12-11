// Remote file browsers for the Phase 3 web tier.
//
// GET /api/projects/:id/remote-tree lists one remote level with mapping
// labels (where each entry would land locally); the empty path shows the
// virtual root of mapping roots plus "/" like the TUI, so whole-server
// reach stays available. GET /api/projects/:id/remote-dest-tree is the
// same lister for the unmapped-download destination picker (starting at
// "/" when no path is given, no mapping labels).
//
// Name filtering and marking stay client-side: the server stores no marks.
// Connections reuse one serialized RemoteClient per account (the FTP
// single-control-connection rule), idle-expired after browseIdleTTL and
// closed by CloseBrowse on server stop. Secrets come from the secrets
// file/env via PromptFor; a listing that needs an interactive secret or
// host-key decision fails closed with a 503 naming what is missing (run
// a scan job for the modal round-trips).
package web

import (
	"errors"
	"net/http"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"preflight/internal/appservice"
	"preflight/internal/config"
	"preflight/internal/domain"
	"preflight/internal/remote"
	"preflight/internal/remote/sftpclient"
	"preflight/internal/remotebrowser"
)

// browseIdleTTL bounds how long an unused browse connection is kept.
const browseIdleTTL = 5 * time.Minute

// browseClient is one cached connection plus its serialization mutex.
type browseClient struct {
	mu      sync.Mutex
	client  domain.RemoteClient
	lastUse time.Time
}

// browsePool caches one RemoteClient per account.
type browsePool struct {
	mu        sync.Mutex
	byAccount map[string]*browseClient
}

func newBrowsePool() *browsePool {
	return &browsePool{byAccount: map[string]*browseClient{}}
}

// errBrowseNoSecret reports a listing that needs an interactive secret.
var errBrowseNoSecret = errors.New("secret required: save it to the secrets file or run a scan first")

// browsePrompt resolves browse secrets from the secrets file and env
// only: GET listings cannot pause into the scan-job modal round-trips.
func (s *Server) browsePrompt(account config.Account) remote.SecretPrompt {
	return appservice.PromptFor(account, s.currentSecrets(), func(label string) (string, error) {
		return "", errBrowseNoSecret
	})
}

// browseHostKey fails closed: unknown or changed keys never auto-trust
// on a fire-and-forget listing.
func browseHostKey(sftpclient.UnknownOrChangedKeyError) (bool, bool) {
	return false, false
}

// withBrowse runs fn with the account's serialized browse connection,
// dialing (and caching) it on first use or after the idle TTL.
func (s *Server) withBrowse(account config.Account, fn func(domain.RemoteClient) error) error {
	var bc *browseClient
	s.browse.mu.Lock()
	bc = s.browse.byAccount[account.ID]
	if bc != nil && time.Since(bc.lastUse) > browseIdleTTL {
		_ = bc.client.Close()
		delete(s.browse.byAccount, account.ID)
		bc = nil
	}
	if bc == nil {
		c, err := syncDial(account, s.browsePrompt(account), browseHostKey)
		if err != nil {
			s.browse.mu.Unlock()
			return err
		}
		if err := c.Connect(); err != nil {
			_ = c.Close()
			s.browse.mu.Unlock()
			return err
		}
		bc = &browseClient{client: c, lastUse: time.Now()}
		s.browse.byAccount[account.ID] = bc
	}
	bc.mu.Lock()
	s.browse.mu.Unlock()
	defer bc.mu.Unlock()
	bc.lastUse = time.Now()
	return fn(bc.client)
}

// closeAll drops every cached browse connection.
func (p *browsePool) closeAll() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for id, bc := range p.byAccount {
		bc.mu.Lock()
		_ = bc.client.Close()
		bc.mu.Unlock()
		delete(p.byAccount, id)
	}
}

// CloseBrowse closes cached browse connections; it is the server-stop
// hook for the Phase 3 browsers.
func (s *Server) CloseBrowse() {
	if s.browse != nil {
		s.browse.closeAll()
	}
}

// remoteEntryDTO is one row of a remote listing. MappedLocal is the
// project-relative local path the entry maps to, or null when the entry
// lies outside every mapping. The destination picker omits the field.
type remoteEntryDTO struct {
	Name        string  `json:"name"`
	Abs         string  `json:"abs"`
	IsDir       bool    `json:"is_dir"`
	MappedLocal *string `json:"mapped_local,omitempty"`
	Size        int64   `json:"size"`
	MTime       string  `json:"mtime,omitempty"`
}

// cleanRemoteAbs normalizes a remote browser path: "" stays "" (virtual
// root), anything else becomes a clean absolute path.
func cleanRemoteAbs(raw string) string {
	raw = strings.TrimSpace(strings.ReplaceAll(raw, "\\", "/"))
	if raw == "" {
		return ""
	}
	if !strings.HasPrefix(raw, "/") {
		raw = "/" + raw
	}
	return path.Clean(raw)
}

// listRemoteLevel reads one remote level. At the virtual root ("") it
// synthesizes the mapping roots plus "/", mirroring the TUI.
func listRemoteLevel(client domain.RemoteClient, project config.Project, abs string, withLabels bool) ([]remoteEntryDTO, error) {
	mappings := project.EffectivePathMappings()
	if abs == "" {
		out := make([]remoteEntryDTO, 0, len(mappings)+1)
		for _, mapping := range mappings {
			root := strings.TrimSuffix(strings.ReplaceAll(mapping.RemotePath, "\\", "/"), "/")
			if root == "" {
				root = "/"
			}
			out = append(out, remoteEntryDTO{Name: root, Abs: root, IsDir: true, MappedLocal: remoteLabel(project, mappings, root, withLabels)})
		}
		out = append(out, remoteEntryDTO{Name: "/", Abs: "/", IsDir: true})
		return out, nil
	}
	infos, err := client.ReadDir(abs)
	if err != nil {
		return nil, err
	}
	out := make([]remoteEntryDTO, 0, len(infos))
	for _, info := range infos {
		if info.Name() == "." || info.Name() == ".." {
			continue
		}
		full := path.Join(abs, info.Name())
		row := remoteEntryDTO{Name: info.Name(), Abs: full, IsDir: info.IsDir(), Size: info.Size()}
		if !info.ModTime().IsZero() {
			row.MTime = info.ModTime().UTC().Format("2006-01-02T15:04:05Z07:00")
		}
		if withLabels {
			row.MappedLocal = remoteLabel(project, mappings, full, true)
		}
		out = append(out, row)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].IsDir != out[j].IsDir {
			return out[i].IsDir
		}
		return strings.ToLower(out[i].Name) < strings.ToLower(out[j].Name)
	})
	return out, nil
}

// remoteLabel maps one absolute remote path to its project-relative
// local path, or nil when it lies outside every mapping.
func remoteLabel(project config.Project, mappings []config.PathMapping, abs string, withLabels bool) *string {
	if !withLabels {
		return nil
	}
	local, ok := remotebrowser.ResolveLocalPath(abs, mappings, project.LocalRoot)
	if !ok {
		return nil
	}
	rel, err := filepath.Rel(project.LocalRoot, local)
	if err != nil {
		return nil
	}
	s := filepath.ToSlash(rel)
	return &s
}

// serveRemoteTree answers a remote listing, with or without labels.
func (s *Server) serveRemoteTree(w http.ResponseWriter, r *http.Request, id string, withLabels bool, defaultRoot string) {
	project := s.lookupProject(w, id)
	if project == nil {
		return
	}
	account, aerr := func() (*config.Account, error) {
		fresh := s.freshConfig()
		if fresh == nil {
			return nil, errors.New("cannot read " + s.ConfigPath)
		}
		return fresh.Account(project.AccountID)
	}()
	if aerr != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "account not found"})
		return
	}
	raw := r.URL.Query().Get("path")
	abs := cleanRemoteAbs(raw)
	if raw != "" && abs == "" {
		abs = defaultRoot
	}
	if abs == "" && defaultRoot != "" {
		abs = defaultRoot
	}
	var entries []remoteEntryDTO
	if berr := s.withBrowse(*account, func(c domain.RemoteClient) error {
		var lerr error
		entries, lerr = listRemoteLevel(c, *project, abs, withLabels)
		return lerr
	}); berr != nil {
		if errors.Is(berr, errBrowseNoSecret) {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": berr.Error()})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "cannot list " + abs + ": " + berr.Error()})
		return
	}
	if entries == nil {
		entries = []remoteEntryDTO{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"project_id": project.ID,
		"path":       abs,
		"entries":    entries,
	})
}
