package web

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	sessionCookieName = "sentryvault_session"
	sessionTTL        = 7 * 24 * time.Hour
	maxSessions       = 100
	pbkdf2Iterations  = 120000
	pbkdf2KeyLen      = 32
)

type authAttemptState struct {
	failures    int
	lockedUntil time.Time
	lastSeen    time.Time
}

type authRateLimiter struct {
	mu      sync.Mutex
	clients map[string]*authAttemptState
}

func newAuthRateLimiter() *authRateLimiter {
	return &authRateLimiter{
		clients: make(map[string]*authAttemptState),
	}
}

func clientIPFromRequest(r *http.Request) string {
	host, _, err := net.SplitHostPort(strings.TrimSpace(r.RemoteAddr))
	if err == nil && host != "" {
		return host
	}
	if r.RemoteAddr != "" {
		return strings.TrimSpace(r.RemoteAddr)
	}
	return "unknown"
}

func (l *authRateLimiter) check(ip string) (bool, time.Duration) {
	now := time.Now()
	l.mu.Lock()
	defer l.mu.Unlock()
	st, ok := l.clients[ip]
	if !ok {
		return true, 0
	}
	if now.Before(st.lockedUntil) {
		return false, st.lockedUntil.Sub(now)
	}
	return true, 0
}

func (l *authRateLimiter) recordFailure(ip string) {
	now := time.Now()
	l.mu.Lock()
	defer l.mu.Unlock()

	if len(l.clients) >= 512 {
		for k, v := range l.clients {
			if now.Sub(v.lastSeen) > 30*time.Minute {
				delete(l.clients, k)
			}
		}
	}

	st, ok := l.clients[ip]
	if !ok {
		st = &authAttemptState{}
		l.clients[ip] = st
	}
	if !st.lastSeen.IsZero() && now.Sub(st.lastSeen) > 30*time.Minute {
		st.failures = 0
		st.lockedUntil = time.Time{}
	}
	st.failures++
	st.lastSeen = now
	switch {
	case st.failures >= 11:
		st.lockedUntil = now.Add(5 * time.Minute)
	case st.failures >= 8:
		st.lockedUntil = now.Add(60 * time.Second)
	case st.failures >= 5:
		st.lockedUntil = now.Add(30 * time.Second)
	}
}

func (l *authRateLimiter) recordSuccess(ip string) {
	l.mu.Lock()
	delete(l.clients, ip)
	l.mu.Unlock()
}

type sessionManager struct {
	mu       sync.RWMutex
	sessions map[string]time.Time
}

func newSessionManager() *sessionManager {
	return &sessionManager{
		sessions: make(map[string]time.Time),
	}
}

func (m *sessionManager) create() (string, error) {
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	tok := hex.EncodeToString(raw[:])
	now := time.Now()
	m.mu.Lock()
	defer m.mu.Unlock()
	for k, exp := range m.sessions {
		if now.After(exp) {
			delete(m.sessions, k)
		}
	}
	for len(m.sessions) >= maxSessions {
		var oldestKey string
		var oldestExp time.Time
		for k, exp := range m.sessions {
			if oldestKey == "" || exp.Before(oldestExp) {
				oldestKey = k
				oldestExp = exp
			}
		}
		if oldestKey == "" {
			break
		}
		delete(m.sessions, oldestKey)
	}
	m.sessions[tok] = now.Add(sessionTTL)
	return tok, nil
}

func (m *sessionManager) valid(tok string) bool {
	if tok == "" {
		return false
	}
	now := time.Now()
	m.mu.RLock()
	exp, ok := m.sessions[tok]
	m.mu.RUnlock()
	if !ok || now.After(exp) {
		if ok {
			m.mu.Lock()
			delete(m.sessions, tok)
			m.mu.Unlock()
		}
		return false
	}
	return true
}

func (m *sessionManager) revoke(tok string) {
	if tok == "" {
		return
	}
	m.mu.Lock()
	delete(m.sessions, tok)
	m.mu.Unlock()
}

func (m *sessionManager) clearAll() {
	m.mu.Lock()
	m.sessions = make(map[string]time.Time)
	m.mu.Unlock()
}

// HashPassword hashes a dashboard password or PIN with PBKDF2-HMAC-SHA256 using a random 16-byte salt.
func HashPassword(password string) (string, error) {
	if len(password) < 4 {
		return "", errors.New("password/PIN must be at least 4 characters")
	}
	var salt [16]byte
	if _, err := rand.Read(salt[:]); err != nil {
		return "", err
	}
	dk := pbkdf2HMACSHA256([]byte(password), salt[:], pbkdf2Iterations, pbkdf2KeyLen)
	return fmt.Sprintf("pbkdf2$sha256$%d$%s$%s", pbkdf2Iterations, hex.EncodeToString(salt[:]), hex.EncodeToString(dk)), nil
}

// VerifyPassword checks password against an encoded PBKDF2-HMAC-SHA256 hash in constant time.
func VerifyPassword(password, encoded string) bool {
	parts := strings.Split(encoded, "$")
	if len(parts) != 5 || parts[0] != "pbkdf2" || parts[1] != "sha256" {
		return false
	}
	iters, err := strconv.Atoi(parts[2])
	if err != nil || iters < 10000 || iters > 2000000 {
		return false
	}
	salt, err := hex.DecodeString(parts[3])
	if err != nil || len(salt) < 8 {
		return false
	}
	want, err := hex.DecodeString(parts[4])
	if err != nil || len(want) == 0 {
		return false
	}
	got := pbkdf2HMACSHA256([]byte(password), salt, iters, len(want))
	return subtle.ConstantTimeCompare(got, want) == 1
}

// pbkdf2HMACSHA256 implements RFC 2898 PBKDF2 with HMAC-SHA256 using only Go stdlib.
func pbkdf2HMACSHA256(password, salt []byte, iter, keyLen int) []byte {
	const hashLen = 32
	numBlocks := (keyLen + hashLen - 1) / hashLen
	dk := make([]byte, 0, numBlocks*hashLen)
	var blockBuf [4]byte
	u := make([]byte, hashLen)
	t := make([]byte, hashLen)

	for block := 1; block <= numBlocks; block++ {
		mac := hmac.New(sha256.New, password)
		mac.Write(salt)
		binary.BigEndian.PutUint32(blockBuf[:], uint32(block))
		mac.Write(blockBuf[:])
		u = mac.Sum(u[:0])
		copy(t, u)

		for i := 1; i < iter; i++ {
			mac.Reset()
			mac.Write(u)
			u = mac.Sum(u[:0])
			for j := range t {
				t[j] ^= u[j]
			}
		}
		dk = append(dk, t...)
	}
	return dk[:keyLen]
}

func (s *Server) isAuthEnabled() bool {
	cfg := s.store.Get()
	return cfg.Auth.Enabled && cfg.Auth.PasswordHash != ""
}

func (s *Server) isAuthenticated(r *http.Request) bool {
	if !s.isAuthEnabled() {
		return true
	}
	c, err := r.Cookie(sessionCookieName)
	if err != nil {
		return false
	}
	return s.sessions.valid(c.Value)
}

func setSessionCookie(w http.ResponseWriter, r *http.Request, token string) {
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    token,
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
		Secure:   r.TLS != nil,
		MaxAge:   int(sessionTTL.Seconds()),
	})
}

func clearSessionCookie(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    "",
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
		Secure:   r != nil && r.TLS != nil,
		MaxAge:   -1,
	})
}

func (s *Server) tryAcquirePBKDF2() (func(), bool) {
	if s.pbkdf2Sem == nil {
		return func() {}, true
	}
	select {
	case s.pbkdf2Sem <- struct{}{}:
		return func() { <-s.pbkdf2Sem }, true
	default:
		return nil, false
	}
}

func (s *Server) handleAuthStatus(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]bool{
		"enabled":       s.isAuthEnabled(),
		"authenticated": s.isAuthenticated(r),
	})
}

func (s *Server) handleAuthLogin(w http.ResponseWriter, r *http.Request) {
	if !s.isAuthEnabled() {
		writeJSON(w, http.StatusOK, map[string]bool{"enabled": false, "authenticated": true})
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 4<<10)
	var body struct {
		Password string `json:"password"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid login request")
		return
	}

	clientIP := clientIPFromRequest(r)
	if allowed, retryAfter := s.authLimiter.check(clientIP); !allowed {
		secs := int(retryAfter.Seconds()) + 1
		w.Header().Set("Retry-After", strconv.Itoa(secs))
		writeError(w, http.StatusTooManyRequests, fmt.Sprintf("too many failed login attempts — try again in %ds", secs))
		return
	}

	release, ok := s.tryAcquirePBKDF2()
	if !ok {
		w.Header().Set("Retry-After", "2")
		writeError(w, http.StatusTooManyRequests, "authentication busy — please try again in a moment")
		return
	}
	defer release()

	cfg := s.store.Get()
	if !VerifyPassword(body.Password, cfg.Auth.PasswordHash) {
		s.authLimiter.recordFailure(clientIP)
		writeError(w, http.StatusUnauthorized, "incorrect password or PIN")
		return
	}
	s.authLimiter.recordSuccess(clientIP)

	tok, err := s.sessions.create()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to create session")
		return
	}
	setSessionCookie(w, r, tok)
	if s.logger != nil {
		s.logger.Info("web", "Dashboard session unlocked")
	}
	writeJSON(w, http.StatusOK, map[string]bool{"enabled": true, "authenticated": true})
}

func (s *Server) handleAuthLogout(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(sessionCookieName); err == nil {
		s.sessions.revoke(c.Value)
	}
	clearSessionCookie(w, r)
	writeJSON(w, http.StatusOK, map[string]bool{"enabled": s.isAuthEnabled(), "authenticated": false})
}

func (s *Server) handleAuthPassword(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 4<<10)
	var body struct {
		Enabled         bool   `json:"enabled"`
		CurrentPassword string `json:"current_password"`
		NewPassword     string `json:"new_password"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	cfg := s.store.Get()
	currentlyEnabled := cfg.Auth.Enabled && cfg.Auth.PasswordHash != ""
	clientIP := clientIPFromRequest(r)

	if currentlyEnabled {
		if allowed, retryAfter := s.authLimiter.check(clientIP); !allowed {
			secs := int(retryAfter.Seconds()) + 1
			w.Header().Set("Retry-After", strconv.Itoa(secs))
			writeError(w, http.StatusTooManyRequests, fmt.Sprintf("too many failed attempts — try again in %ds", secs))
			return
		}
	}

	release, ok := s.tryAcquirePBKDF2()
	if !ok {
		w.Header().Set("Retry-After", "2")
		writeError(w, http.StatusTooManyRequests, "authentication busy — please try again in a moment")
		return
	}
	defer release()

	if currentlyEnabled {
		if !VerifyPassword(body.CurrentPassword, cfg.Auth.PasswordHash) {
			s.authLimiter.recordFailure(clientIP)
			writeError(w, http.StatusForbidden, "current password or PIN is incorrect")
			return
		}
		s.authLimiter.recordSuccess(clientIP)
	}

	if !body.Enabled {
		cfg.Auth.Enabled = false
		cfg.Auth.PasswordHash = ""
		if err := s.store.Update(cfg); err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		s.sessions.clearAll()
		clearSessionCookie(w, r)
		if s.logger != nil {
			s.logger.Info("web", "Dashboard password protection disabled")
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"enabled":       false,
			"authenticated": true,
			"message":       "Dashboard password protection disabled.",
		})
		return
	}

	hash, err := HashPassword(body.NewPassword)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	cfg.Auth.Enabled = true
	cfg.Auth.PasswordHash = hash
	if err := s.store.Update(cfg); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	// Revoke older sessions and issue a fresh cookie so the current browser stays signed in
	s.sessions.clearAll()
	tok, err := s.sessions.create()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to create session")
		return
	}
	setSessionCookie(w, r, tok)
	if s.logger != nil {
		s.logger.Info("web", "Dashboard password protection enabled/updated")
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"enabled":       true,
		"authenticated": true,
		"message":       "Dashboard password saved and active.",
	})
}
