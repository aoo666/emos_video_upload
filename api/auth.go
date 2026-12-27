package api

import (
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	maxLoginFailures = 10
	loginWindow      = 10 * time.Minute
	loginBlock       = 10 * time.Minute
	sessionCookie    = "emos_session"
	sessionLifetime  = 7 * 24 * time.Hour
)

type Auth struct {
	username string
	password string
	limiter  *loginLimiter
}

func NewAuth(username, password string) *Auth {
	return &Auth{username: username, password: password, limiter: newLoginLimiter()}
}

func (a *Auth) Enabled() bool {
	return strings.TrimSpace(a.username) != "" || strings.TrimSpace(a.password) != ""
}

func (a *Auth) ValidCredentials(username, password string) bool {
	if !a.Enabled() {
		return true
	}
	// Compare hashes so the comparison time does not leak credential length.
	usernameHash := sha256.Sum256([]byte(username))
	expectedUsernameHash := sha256.Sum256([]byte(a.username))
	passwordHash := sha256.Sum256([]byte(password))
	expectedPasswordHash := sha256.Sum256([]byte(a.password))
	usernameOK := subtle.ConstantTimeCompare(usernameHash[:], expectedUsernameHash[:])
	passwordOK := subtle.ConstantTimeCompare(passwordHash[:], expectedPasswordHash[:])
	return usernameOK&passwordOK == 1
}

// checkRequest validates the request credentials and applies login rate
// limiting. It returns whether the request is authenticated and, when the
// client is temporarily blocked, how long to wait before retrying.
func (a *Auth) checkRequest(r *http.Request) (authenticated bool, retryAfter time.Duration, viaCookie bool) {
	if !a.Enabled() {
		return true, 0, false
	}
	if a.validSessionCookie(r) {
		return true, 0, true
	}
	client := clientIP(r)
	if retryAfter := a.limiter.retryAfter(client); retryAfter > 0 {
		return false, retryAfter, false
	}
	username, password, ok := r.BasicAuth()
	if ok && a.ValidCredentials(username, password) {
		a.limiter.reset(client)
		return true, 0, false
	}
	// Only count requests that actually presented credentials; anonymous
	// requests (for example the first auth-status probe) are not failures.
	if ok {
		a.limiter.recordFailure(client)
	}
	return false, 0, false
}

// Session cookies are stateless: an expiry timestamp signed with a key
// derived from the configured credentials. Changing the password therefore
// invalidates all existing sessions.
func (a *Auth) sessionKey() []byte {
	key := sha256.Sum256([]byte(a.username + "\x00" + a.password))
	return key[:]
}

func (a *Auth) signSession(expiry int64) string {
	payload := strconv.FormatInt(expiry, 10)
	mac := hmac.New(sha256.New, a.sessionKey())
	mac.Write([]byte(payload))
	return payload + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

func (a *Auth) validSessionCookie(r *http.Request) bool {
	cookie, err := r.Cookie(sessionCookie)
	if err != nil {
		return false
	}
	payload, signature, ok := strings.Cut(cookie.Value, ".")
	if !ok {
		return false
	}
	expiry, err := strconv.ParseInt(payload, 10, 64)
	if err != nil || time.Now().Unix() > expiry {
		return false
	}
	expected := a.signSession(expiry)
	return hmac.Equal([]byte(cookie.Value), []byte(expected)) && signature != ""
}

func (a *Auth) setSessionCookie(w http.ResponseWriter, r *http.Request) {
	expiry := time.Now().Add(sessionLifetime)
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookie,
		Value:    a.signSession(expiry.Unix()),
		Path:     "/",
		Expires:  expiry,
		MaxAge:   int(sessionLifetime.Seconds()),
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https"),
	})
}

func clearSessionCookie(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookie,
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https"),
	})
}

func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

type loginFailures struct {
	count        int
	windowStart  time.Time
	blockedUntil time.Time
}

type loginLimiter struct {
	mu       sync.Mutex
	failures map[string]*loginFailures
	now      func() time.Time
}

func newLoginLimiter() *loginLimiter {
	return &loginLimiter{failures: map[string]*loginFailures{}, now: time.Now}
}

func (l *loginLimiter) retryAfter(client string) time.Duration {
	l.mu.Lock()
	defer l.mu.Unlock()
	entry := l.failures[client]
	if entry == nil {
		return 0
	}
	if remaining := entry.blockedUntil.Sub(l.now()); remaining > 0 {
		return remaining
	}
	return 0
}

func (l *loginLimiter) recordFailure(client string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	// Opportunistically drop stale entries so the map cannot grow forever.
	for key, entry := range l.failures {
		if now.Sub(entry.windowStart) > loginWindow && now.After(entry.blockedUntil) {
			delete(l.failures, key)
		}
	}
	entry := l.failures[client]
	if entry == nil || now.Sub(entry.windowStart) > loginWindow {
		entry = &loginFailures{windowStart: now}
		l.failures[client] = entry
	}
	entry.count++
	if entry.count >= maxLoginFailures {
		entry.blockedUntil = now.Add(loginBlock)
		entry.count = 0
		entry.windowStart = now
	}
}

func (l *loginLimiter) reset(client string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.failures, client)
}

// authenticate writes the appropriate error response and reports whether the
// request may proceed.
func (s *Server) authenticate(w http.ResponseWriter, r *http.Request) bool {
	authenticated, retryAfter, _ := s.auth.checkRequest(r)
	if authenticated {
		return true
	}
	if retryAfter > 0 {
		slog.Warn("login blocked after repeated failures", "client", clientIP(r))
		w.Header().Set("Retry-After", strconv.Itoa(int(retryAfter.Seconds())+1))
		writeError(w, http.StatusTooManyRequests, "too many failed login attempts; try again later")
		return false
	}
	s.requireAuth(w)
	return false
}

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if !s.authenticate(w, r) {
		return
	}
	if s.auth.Enabled() {
		s.auth.setSessionCookie(w, r)
	}
	writeJSON(w, http.StatusOK, map[string]bool{"authenticated": true})
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	clearSessionCookie(w, r)
	writeJSON(w, http.StatusOK, map[string]bool{"authenticated": false})
}

func (s *Server) handleAuthStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	authenticated, retryAfter, _ := s.auth.checkRequest(r)
	if retryAfter > 0 {
		w.Header().Set("Retry-After", strconv.Itoa(int(retryAfter.Seconds())+1))
		writeError(w, http.StatusTooManyRequests, "too many failed login attempts; try again later")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"authenticated": authenticated,
		"enabled":       s.auth.Enabled(),
		"file_storages": s.cfg.EMOSFileStorage,
	})
}

func (s *Server) authMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authenticated, retryAfter, viaCookie := s.auth.checkRequest(r)
		if !authenticated {
			if retryAfter > 0 {
				slog.Warn("login blocked after repeated failures", "client", clientIP(r))
				w.Header().Set("Retry-After", strconv.Itoa(int(retryAfter.Seconds())+1))
				writeError(w, http.StatusTooManyRequests, "too many failed login attempts; try again later")
				return
			}
			s.requireAuth(w)
			return
		}
		// Cookie-authenticated writes require a custom header, which
		// cross-site forms cannot set; SameSite=Lax is the second layer.
		if viaCookie && r.Method != http.MethodGet && r.Method != http.MethodHead &&
			r.Header.Get("X-Requested-With") == "" {
			writeError(w, http.StatusForbidden, "missing X-Requested-With header")
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) requireAuth(w http.ResponseWriter) {
	w.Header().Set("WWW-Authenticate", `Basic realm="EMOS Upload"`)
	writeError(w, http.StatusUnauthorized, "valid Authorization Basic credentials are required")
}
