package api

import (
	"crypto/sha256"
	"crypto/subtle"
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
func (a *Auth) checkRequest(r *http.Request) (bool, time.Duration) {
	if !a.Enabled() {
		return true, 0
	}
	client := clientIP(r)
	if retryAfter := a.limiter.retryAfter(client); retryAfter > 0 {
		return false, retryAfter
	}
	username, password, ok := r.BasicAuth()
	if ok && a.ValidCredentials(username, password) {
		a.limiter.reset(client)
		return true, 0
	}
	// Only count requests that actually presented credentials; anonymous
	// requests (for example the first auth-status probe) are not failures.
	if ok {
		a.limiter.recordFailure(client)
	}
	return false, 0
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
	authenticated, retryAfter := s.auth.checkRequest(r)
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
	writeJSON(w, http.StatusOK, map[string]bool{"authenticated": true})
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"authenticated": false})
}

func (s *Server) handleAuthStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	authenticated, retryAfter := s.auth.checkRequest(r)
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
		if !s.authenticate(w, r) {
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) requireAuth(w http.ResponseWriter) {
	w.Header().Set("WWW-Authenticate", `Basic realm="EMOS Upload"`)
	writeError(w, http.StatusUnauthorized, "valid Authorization Basic credentials are required")
}
