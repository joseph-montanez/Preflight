package web

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"net/http"
	"strings"
	"sync"
	"time"
)

// Session lifetime on the server side. The cookie itself is a
// browser-session cookie (no MaxAge); expiry here bounds the
// server-side map entry.
const sessionLifetime = 24 * time.Hour

const (
	sessionCookieName = "preflight_session"
	csrfHeaderName    = "X-CSRF-Token"
)

// session is one logged-in browser session.
type session struct {
	id      string
	csrf    string
	created time.Time
}

// sessions is the server-side session store.
type sessions struct {
	mu   sync.Mutex
	byID map[string]session
}

func newSessions() *sessions {
	return &sessions{byID: map[string]session{}}
}

// randomHex returns n random bytes as hex. It panics on a CSPRNG
// failure: auth tokens must never silently degrade to weak randomness.
func randomHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic("web: crypto/rand: " + err.Error())
	}
	return hex.EncodeToString(b)
}

// ResolveToken applies the startup-token precedence: explicit flag >
// PREFLIGHT_WEB_TOKEN env > secrets.yaml web token > generated random.
// It reports whether the token was generated (caller prints it to
// stderr in that case).
func ResolveToken(flagToken, envToken, secretsToken string) (token string, generated bool) {
	switch {
	case strings.TrimSpace(flagToken) != "":
		return strings.TrimSpace(flagToken), false
	case strings.TrimSpace(envToken) != "":
		return strings.TrimSpace(envToken), false
	case strings.TrimSpace(secretsToken) != "":
		return strings.TrimSpace(secretsToken), false
	default:
		return randomHex(32), true
	}
}

// create mints a session and returns it for cookie + CSRF issuance.
func (s *sessions) create() session {
	sess := session{id: randomHex(32), csrf: randomHex(32), created: time.Now()}
	s.mu.Lock()
	s.byID[sess.id] = sess
	s.mu.Unlock()
	return sess
}

// valid reports whether the request carries a live session, returning
// it when so. Expired entries are dropped.
func (s *sessions) valid(r *http.Request) (session, bool) {
	c, err := r.Cookie(sessionCookieName)
	if err != nil || c.Value == "" {
		return session{}, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	sess, ok := s.byID[c.Value]
	if !ok {
		return session{}, false
	}
	if time.Since(sess.created) > sessionLifetime {
		delete(s.byID, c.Value)
		return session{}, false
	}
	// Constant-time compare on the id so a near-miss reveals nothing
	// about a live session through timing.
	if subtle.ConstantTimeCompare([]byte(sess.id), []byte(c.Value)) != 1 {
		return session{}, false
	}
	return sess, true
}

// checkCSRF requires the per-session CSRF token on mutating API calls.
// The /api/login exchange is exempt: it presents the startup token
// instead (handled by routing, not here).
func (s *sessions) checkCSRF(r *http.Request, sess session) bool {
	got := r.Header.Get(csrfHeaderName)
	if got == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(sess.csrf), []byte(got)) == 1
}

// drop removes one session (logout).
func (s *sessions) drop(id string) {
	s.mu.Lock()
	delete(s.byID, id)
	s.mu.Unlock()
}

// setSessionCookie writes the session cookie. Secure is set only over
// TLS: a Secure cookie on plain HTTP would never be sent back.
func setSessionCookie(w http.ResponseWriter, id string, useTLS bool) {
	c := &http.Cookie{
		Name:     sessionCookieName,
		Value:    id,
		Path:     "/",
		HttpOnly: true,
		Secure:   useTLS,
		SameSite: http.SameSiteLaxMode,
	}
	http.SetCookie(w, c)
}

// clearSessionCookie expires the session cookie (logout).
func clearSessionCookie(w http.ResponseWriter, useTLS bool) {
	c := &http.Cookie{
		Name:     sessionCookieName,
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		HttpOnly: true,
		Secure:   useTLS,
		SameSite: http.SameSiteLaxMode,
	}
	http.SetCookie(w, c)
}

// verifyToken constant-time compares a presented login token against
// the startup token.
func verifyToken(presented, startup string) bool {
	if presented == "" || startup == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(presented), []byte(startup)) == 1
}
