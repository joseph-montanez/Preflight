package web

import (
	"crypto/tls"
	"embed"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"preflight/internal/config"
)

//go:embed static
var staticFiles embed.FS

// Server is the Phase 1 web tier: dashboard DTOs over a fresh config
// read per request plus a single-active-job manager with SSE.
type Server struct {
	// ConfigPath is the config.yaml path (flags override in memory only).
	ConfigPath string
	// Config is the startup snapshot holding the effective web settings.
	Config *config.Config
	// Secrets holds the loaded secrets (web token entry included).
	Secrets *config.Secrets
	// Listener is the bound socket (plain or TLS-wrapped at Serve).
	Listener net.Listener
	// Fingerprint is the SHA-256 fingerprint of the serving cert
	// (TLS mode only), printed at startup for trust-on-first-use.
	Fingerprint string

	token    string
	sessions *sessions
	jobs     *Manager
	browse   *browsePool
	// testPend holds parked connection-test secret round-trips
	// (single-use, TTL-bounded; never persisted).
	testPendMu sync.Mutex
	testPend   map[string]testPending
	mux        *http.ServeMux
	http       *http.Server
	useTLS     bool
	cert       tls.Certificate

	secretsMu sync.Mutex // guards Secrets (job input save:true writes)
}

// New builds a Server. token is the resolved startup token (see
// ResolveToken); useTLS selects Secure cookies and the TLS path in
// ServeTLS. When useTLS is true, certPEM/keyPEM select the serving
// certificate: both set means use them, otherwise a self-signed cert
// persisted next to the config is used.
func New(configPath string, cfg *config.Config, secrets *config.Secrets, token string, useTLS bool, certPEM, keyPEM string) (*Server, error) {
	w := cfg.Web.WithDefaults()
	s := &Server{
		ConfigPath: configPath,
		Config:     cfg,
		Secrets:    secrets,
		token:      token,
		sessions:   newSessions(),
		jobs:       newManager(),
		browse:     newBrowsePool(),
		mux:        http.NewServeMux(),
		useTLS:     useTLS,
	}
	if useTLS {
		cert, fp, err := tlsConfig(filepath.Dir(config.ExpandPath(configPath)), certPEM, keyPEM)
		if err != nil {
			return nil, err
		}
		s.cert = cert
		s.Fingerprint = fp
	}
	browse := w.BrowseTimeoutSecs
	if browse < 1 {
		browse = config.DefaultWebBrowseTimeoutSecs
	}
	s.http = &http.Server{
		Handler:      s.mux,
		ReadTimeout:  time.Duration(browse) * time.Second,
		WriteTimeout: time.Duration(browse) * time.Second,
		IdleTimeout:  120 * time.Second,
	}
	s.routes()
	return s, nil
}

// routes registers every route.
func (s *Server) routes() {
	s.mux.HandleFunc("/", s.handleShell)
	s.mux.HandleFunc("/login", s.handleLoginPage)
	s.mux.HandleFunc("/api/login", s.handleAPILogin)
	s.mux.HandleFunc("/api/logout", s.withAuth(s.handleAPILogout, true))
	s.mux.HandleFunc("/api/projects", s.withAuth(s.handleProjects, false))
	s.mux.HandleFunc("/api/projects/", s.handleProjectsSub)
	s.mux.HandleFunc("/api/accounts", s.withAuth(s.handleAccounts, false))
	s.mux.HandleFunc("/api/tasks", s.withAuth(s.handleTasks, false))
	s.mux.HandleFunc("/api/jobs", s.handleJobs) // method-dispatched, auth inside
	s.mux.HandleFunc("/api/jobs/", s.handleJobSub)
	s.mux.HandleFunc("/api/local-fs-tree", s.withAuth(s.handleLocalFSTree, false))
	s.mux.HandleFunc("/api/files/local", s.handleLocalFile) // method-dispatched, auth inside
	s.mux.HandleFunc("/api/manage/accounts", s.handleManageAccounts)
	s.mux.HandleFunc("/api/manage/accounts/", s.handleManageAccountsSub)
	s.mux.HandleFunc("/api/manage/accounts/test", s.withAuth(s.handleManageAccountTest, true))
	s.mux.HandleFunc("/api/manage/projects", s.handleManageProjects)
	s.mux.HandleFunc("/api/manage/projects/", s.handleManageProjectsSub)
	s.mux.HandleFunc("/api/manage/tasks", s.handleManageTasks)
	s.mux.HandleFunc("/api/manage/tasks/", s.handleManageTasksSub)
	s.mux.HandleFunc("/api/manage/complete/", s.handleManageComplete)
	s.mux.HandleFunc("/api/manage/web-config", s.handleManageWebConfig)
	s.mux.Handle("/static/", s.withAuth(s.handleStatic(), false))
}

// withAuth enforces a valid session and (for mutating methods other
// than login) the per-session CSRF token. requireCSRF forces the check
// regardless of method (used where routing already split methods).
func (s *Server) withAuth(next http.HandlerFunc, requireCSRF bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		securityHeaders(w)
		sess, ok := s.sessions.valid(r)
		if !ok {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "login required"})
			return
		}
		if requireCSRF || r.Method == http.MethodPost || r.Method == http.MethodPut || r.Method == http.MethodPatch || r.Method == http.MethodDelete {
			if !s.sessions.checkCSRF(r, sess) {
				writeJSON(w, http.StatusForbidden, map[string]string{"error": "bad csrf token"})
				return
			}
		}
		next(w, r)
	}
}

// handleJobs dispatches GET (list, auth only) and POST (create, +CSRF).
func (s *Server) handleJobs(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		s.withAuth(s.handleJobList, false)(w, r)
	case http.MethodPost:
		s.withAuth(s.handleJobCreate, true)(w, r)
	default:
		securityHeaders(w)
		w.Header().Set("Allow", "GET, POST")
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
	}
}

// handleJobSub dispatches /api/jobs/{id} (GET), /api/jobs/{id}/events
// (GET SSE), /api/jobs/{id}/cancel (POST +CSRF), and the Phase 2 sync
// plan/execute/input routes. The {key} segment may contain slashes, so
// routing splits the escaped path and unescapes the key afterwards.
func (s *Server) handleJobSub(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.EscapedPath(), "/api/jobs/")
	segs := strings.Split(strings.Trim(rest, "/"), "/")
	if len(segs) == 0 || segs[0] == "" {
		securityHeaders(w)
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
		return
	}
	id := segs[0]
	tail := segs[1:]
	route := func(next func(http.ResponseWriter, *http.Request), csrf bool) {
		s.withAuth(next, csrf)(w, r)
	}
	switch {
	case len(tail) == 1 && tail[0] == "events" && r.Method == http.MethodGet:
		route(func(w http.ResponseWriter, r *http.Request) { s.handleJobEvents(w, r, id) }, false)
		return
	case len(tail) == 1 && tail[0] == "cancel" && r.Method == http.MethodPost:
		route(func(w http.ResponseWriter, r *http.Request) { s.handleJobCancel(w, r, id) }, true)
		return
	case len(tail) == 1 && tail[0] == "input" && r.Method == http.MethodPost:
		route(func(w http.ResponseWriter, r *http.Request) { s.handleJobInput(w, r, id) }, true)
		return
	case len(tail) == 1 && tail[0] == "plan" && (r.Method == http.MethodGet || r.Method == http.MethodPatch):
		route(func(w http.ResponseWriter, r *http.Request) { s.handlePlan(w, r, id) }, r.Method != http.MethodGet)
		return
	case len(tail) == 2 && tail[0] == "plan" && tail[1] == "skip-all" && r.Method == http.MethodPost:
		route(func(w http.ResponseWriter, r *http.Request) { s.handlePlanSkipAll(w, r, id) }, true)
		return
	case len(tail) == 2 && tail[0] == "plan" && tail[1] == "ignore" && r.Method == http.MethodPost:
		route(func(w http.ResponseWriter, r *http.Request) { s.handlePlanIgnore(w, r, id) }, true)
		return
	case len(tail) == 3 && tail[0] == "plan" && tail[2] == "diff" && r.Method == http.MethodGet:
		route(func(w http.ResponseWriter, r *http.Request) { s.handlePlanDiff(w, r, id, unescapeKey(tail[1])) }, false)
		return
	case len(tail) == 3 && tail[0] == "plan" && tail[2] == "pull" && r.Method == http.MethodPost:
		route(func(w http.ResponseWriter, r *http.Request) { s.handlePlanPull(w, r, id, unescapeKey(tail[1])) }, true)
		return
	case len(tail) == 1 && tail[0] == "summary" && r.Method == http.MethodGet:
		route(func(w http.ResponseWriter, r *http.Request) { s.handleJobSummary(w, r, id) }, false)
		return
	case len(tail) == 1 && tail[0] == "execute" && r.Method == http.MethodPost:
		route(func(w http.ResponseWriter, r *http.Request) { s.handleJobExecute(w, r, id) }, true)
		return
	case len(tail) == 0 && r.Method == http.MethodGet:
		route(func(w http.ResponseWriter, r *http.Request) { s.handleJobGet(w, r, id) }, false)
		return
	}
	securityHeaders(w)
	writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
}

// unescapeKey decodes a plan key from its escaped path segment.
func unescapeKey(seg string) string {
	if un, err := url.PathUnescape(seg); err == nil {
		return un
	}
	return seg
}

// handleStatic serves the embedded SPA assets.
func (s *Server) handleStatic() http.HandlerFunc {
	sub, err := fs.Sub(staticFiles, "static")
	if err != nil {
		return func(w http.ResponseWriter, r *http.Request) {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "static unavailable"})
		}
	}
	return http.StripPrefix("/static/", http.FileServer(http.FS(sub))).ServeHTTP
}

// securityHeaders applies the tier-wide response headers.
func securityHeaders(w http.ResponseWriter) {
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("Content-Security-Policy", "default-src 'self'; script-src 'self'; style-src 'self'; img-src 'self' data:; connect-src 'self'")
	w.Header().Set("Referrer-Policy", "no-referrer")
}

// Serve runs the HTTP loop on ln (Listener field is set for inspection).
func (s *Server) Serve(ln net.Listener) error {
	s.Listener = ln
	return s.http.Serve(ln)
}

// ServeTLS runs the HTTPS loop on ln with the resolved certificate.
func (s *Server) ServeTLS(ln net.Listener) error {
	s.Listener = ln
	tlsLn := tls.NewListener(ln, &tls.Config{Certificates: []tls.Certificate{s.cert}})
	return s.http.Serve(tlsLn)
}

// Addr returns the configured listen address.
func (s *Server) Addr() string {
	return s.Config.Web.WithDefaults().Addr
}

// UseTLS reports whether the server serves HTTPS.
func (s *Server) UseTLS() bool { return s.useTLS }

// Scheme returns https or http for URL printing.
func (s *Server) Scheme() string {
	if s.useTLS {
		return "https"
	}
	return "http"
}

// freshConfig reloads config.yaml per request (reload-per-op, matching
// Manage semantics). A missing file yields an empty config, not an
// error, so the dashboard still renders.
func (s *Server) freshConfig() *config.Config {
	cfg, err := config.Load(s.ConfigPath)
	if err != nil {
		if os.IsNotExist(err) {
			return &config.Config{}
		}
		// Unreadable (permissions, invalid YAML): surface nothing
		// secret-bearing; handlers report a 500 naming the path only.
		return nil
	}
	return cfg
}

// statFile is a seam for mtimeOf.
func statFile(path string) (os.FileInfo, error) {
	return os.Stat(config.ExpandPath(path))
}
