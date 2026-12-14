package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/xavier-niu/lingolens/internal/store"
)

const (
	sessionCookie = "lingolens_session"
	sessionTTL    = 30 * 24 * time.Hour
)

type ctxKey int

const (
	userKey ctxKey = iota
	tokenKey
)

func currentUser(ctx context.Context) *store.User {
	u, _ := ctx.Value(userKey).(*store.User)
	return u
}

func currentToken(ctx context.Context) string {
	t, _ := ctx.Value(tokenKey).(string)
	return t
}

// requireUser rejects requests without a valid session.
func (s *Server) requireUser(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		c, err := r.Cookie(sessionCookie)
		if err != nil {
			writeError(w, http.StatusUnauthorized, "Sign in to continue.")
			return
		}
		u, err := s.opts.Store.UserBySession(r.Context(), c.Value, sessionTTL)
		if err != nil {
			s.clearSessionCookie(w, r)
			writeError(w, http.StatusUnauthorized, "Your session has ended. Sign in again.")
			return
		}
		ctx := context.WithValue(context.WithValue(r.Context(), userKey, u), tokenKey, c.Value)
		next(w, r.WithContext(ctx))
	}
}

func (s *Server) requireAdmin(next http.HandlerFunc) http.HandlerFunc {
	return s.requireUser(func(w http.ResponseWriter, r *http.Request) {
		if !currentUser(r.Context()).IsAdmin {
			writeError(w, http.StatusForbidden, "Only admins can manage accounts and server settings.")
			return
		}
		next(w, r)
	})
}

// secureCookie is whether the browser reached the server over HTTPS: directly,
// through a trusted proxy that says so, or as LINGOLENS_SECURE_COOKIES says.
func (s *Server) secureCookie(r *http.Request) bool {
	return s.opts.SecureCookies || s.https(r)
}

func (s *Server) https(r *http.Request) bool {
	if r.TLS != nil {
		return true
	}
	proto, _, _ := strings.Cut(r.Header.Get("X-Forwarded-Proto"), ",")
	return s.trusted(peerAddr(r)) && strings.EqualFold(strings.TrimSpace(proto), "https")
}

func (s *Server) setSessionCookie(w http.ResponseWriter, r *http.Request, token string) {
	http.SetCookie(w, &http.Cookie{
		Name: sessionCookie, Value: token, Path: "/", MaxAge: int(sessionTTL.Seconds()),
		HttpOnly: true, SameSite: http.SameSiteLaxMode, Secure: s.secureCookie(r),
	})
}

func (s *Server) clearSessionCookie(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{
		Name: sessionCookie, Value: "", Path: "/", MaxAge: -1,
		HttpOnly: true, SameSite: http.SameSiteLaxMode, Secure: s.secureCookie(r),
	})
}

// csrfGuard blocks cross-site writes. Session cookies are SameSite=Lax, and every
// state-changing request must either carry a JSON body (which a cross-site form
// can't send without a CORS preflight) or use a non-simple method; a present
// Origin header must match the host.
func csrfGuard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet || r.Method == http.MethodHead || r.Method == http.MethodOptions {
			next.ServeHTTP(w, r)
			return
		}
		if origin := r.Header.Get("Origin"); origin != "" {
			u, err := url.Parse(origin)
			if err != nil || !strings.EqualFold(u.Host, r.Host) {
				writeError(w, http.StatusForbidden, "Cross-site request blocked.")
				return
			}
		}
		// Cross-site forms can only send form encodings and text/plain; JSON (and the
		// EPUB upload's own type) need a CORS preflight, which this server never grants.
		ctype := r.Header.Get("Content-Type")
		epubUpload := r.URL.Path == "/api/books/import/epub" && ctype == "application/epub+zip"
		// Agent calls authenticate with a bearer token, never the cookie, so a
		// cross-site page can't make them on the user's behalf.
		agentCall := strings.HasPrefix(r.URL.Path, "/api/agent/")
		if r.Method == http.MethodPost && !strings.HasPrefix(ctype, "application/json") && !epubUpload && !agentCall {
			writeError(w, http.StatusUnsupportedMediaType, "Send JSON with Content-Type: application/json.")
			return
		}
		next.ServeHTTP(w, r)
	})
}

// ---------------------------------------------------------------- login throttling

// loginLimiter allows a few failed attempts per key in a window: per client IP
// and per email at sign-in, and per IP and account for the current password
// when changing it.
type loginLimiter struct {
	mu       sync.Mutex
	failures map[string][]time.Time
}

const (
	loginWindow      = 15 * time.Minute
	loginMaxFailures = 8
	// Past this many keys, a failure sweeps out the ones gone quiet, so
	// guesses at made-up emails can't grow the map without bound.
	loginSweepAt = 10_000
)

func newLoginLimiter() *loginLimiter { return &loginLimiter{failures: map[string][]time.Time{}} }

func (l *loginLimiter) recent(key string, now time.Time) []time.Time {
	kept := l.failures[key][:0]
	for _, t := range l.failures[key] {
		if now.Sub(t) < loginWindow {
			kept = append(kept, t)
		}
	}
	if len(kept) == 0 {
		delete(l.failures, key)
	} else {
		l.failures[key] = kept
	}
	return kept
}

func (l *loginLimiter) blocked(keys ...string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	for _, k := range keys {
		if len(l.recent(k, now)) >= loginMaxFailures {
			return true
		}
	}
	return false
}

func (l *loginLimiter) fail(keys ...string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	if len(l.failures) >= loginSweepAt {
		for k := range l.failures {
			l.recent(k, now)
		}
	}
	for _, k := range keys {
		l.failures[k] = append(l.failures[k], now)
	}
}

func (l *loginLimiter) reset(keys ...string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, k := range keys {
		delete(l.failures, k)
	}
}

// ---------------------------------------------------------------- client address

// DefaultTrustedProxies are the peers trusted to say who the client is when
// LINGOLENS_TRUSTED_PROXIES isn't set: loopback and private addresses, where a
// reverse proxy on the same machine or a Docker host connects from. On a server
// that people reach directly, those are never a client's own address.
var DefaultTrustedProxies = []netip.Prefix{
	netip.MustParsePrefix("127.0.0.0/8"),
	netip.MustParsePrefix("::1/128"),
	netip.MustParsePrefix("10.0.0.0/8"),
	netip.MustParsePrefix("172.16.0.0/12"),
	netip.MustParsePrefix("192.168.0.0/16"),
	netip.MustParsePrefix("fc00::/7"),
}

// ParseTrustedProxies reads a comma-separated list of addresses and CIDR
// ranges ("127.0.0.1, 10.0.0.0/8"); "none" trusts no proxy.
func ParseTrustedProxies(list string) ([]netip.Prefix, error) {
	if strings.EqualFold(strings.TrimSpace(list), "none") {
		return []netip.Prefix{}, nil
	}
	var out []netip.Prefix
	for _, f := range strings.FieldsFunc(list, func(r rune) bool { return r == ',' || r == ' ' }) {
		if p, err := netip.ParsePrefix(f); err == nil {
			out = append(out, p.Masked())
		} else if a, err := netip.ParseAddr(f); err == nil {
			out = append(out, netip.PrefixFrom(a.Unmap(), a.Unmap().BitLen()))
		} else {
			return nil, fmt.Errorf("%q is not an IP address or CIDR range", f)
		}
	}
	return out, nil
}

func (s *Server) trusted(a netip.Addr) bool {
	if !a.IsValid() {
		return false
	}
	a = a.Unmap()
	for _, p := range s.opts.TrustedProxies {
		if p.Contains(a) {
			return true
		}
	}
	return false
}

func peerAddr(r *http.Request) netip.Addr {
	ap, err := netip.ParseAddrPort(r.RemoteAddr)
	if err != nil {
		return netip.Addr{}
	}
	return ap.Addr().Unmap()
}

func parseForwarded(v string) (netip.Addr, bool) {
	v = strings.TrimSpace(v)
	if a, err := netip.ParseAddr(v); err == nil {
		return a.Unmap(), true
	}
	if ap, err := netip.ParseAddrPort(v); err == nil { // "1.2.3.4:5678", "[::1]:80"
		return ap.Addr().Unmap(), true
	}
	return netip.Addr{}, false
}

// clientIP is the address of the client. Behind a trusted proxy it comes from
// X-Forwarded-For, read from the right (what the nearest proxy saw) past any
// trusted proxies, or else X-Real-IP; from anyone else those headers are
// ignored, since a client can send whatever it likes.
func (s *Server) clientIP(r *http.Request) string {
	addr := peerAddr(r)
	if !addr.IsValid() {
		return r.RemoteAddr
	}
	if !s.trusted(addr) {
		return addr.String()
	}
	if xff := r.Header.Values("X-Forwarded-For"); len(xff) > 0 {
		hops := strings.Split(strings.Join(xff, ","), ",")
		for i := len(hops) - 1; i >= 0; i-- {
			a, ok := parseForwarded(hops[i])
			if !ok {
				break // garbage: the last address that made sense
			}
			addr = a
			if !s.trusted(a) {
				break
			}
		}
		return addr.String()
	}
	if a, ok := parseForwarded(r.Header.Get("X-Real-IP")); ok {
		return a.String()
	}
	return addr.String()
}

// ipKey is a client's key for throttling: its address, or for IPv6 its /64,
// since anyone with one /64 has all its addresses to change between.
func ipKey(ip string) string {
	a, err := netip.ParseAddr(ip)
	if err != nil || a.Is4() {
		return "ip:" + ip
	}
	p, _ := a.Prefix(64)
	return "ip:" + p.String()
}

// ---------------------------------------------------------------- handlers

type loginRequest struct {
	Email     string `json:"email"`
	Password  string `json:"password"`
	Turnstile string `json:"turnstile"` // the Turnstile widget's token, when it's on
}

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	var req loginRequest
	if !decode(w, r, &req) {
		return
	}
	email := strings.ToLower(strings.TrimSpace(req.Email))
	ip := s.clientIP(r)
	keys := []string{ipKey(ip), "email:" + email}
	if s.limiter.blocked(keys...) {
		writeError(w, http.StatusTooManyRequests, "Too many failed attempts. Wait 15 minutes and try again.")
		return
	}
	if !s.checkTurnstile(w, r, req.Turnstile, ip) {
		return
	}
	u, err := s.opts.Store.Authenticate(r.Context(), email, req.Password)
	if errors.Is(err, store.ErrInvalidCredentials) {
		s.limiter.fail(keys...)
		writeError(w, http.StatusUnauthorized, "Email or password is incorrect.")
		return
	}
	if err != nil {
		s.internalError(w, err)
		return
	}
	// The email's failures go; the address's stay, or someone could clear them
	// between guesses by signing in to an account of their own.
	s.limiter.reset("email:" + email)
	token, err := s.opts.Store.CreateSession(r.Context(), u.ID, sessionTTL)
	if err != nil {
		s.internalError(w, err)
		return
	}
	s.setSessionCookie(w, r, token)
	writeJSON(w, http.StatusOK, map[string]any{"user": u})
}

// handleSetup is first-run setup: while the server has no accounts, anyone who
// reaches it can create the first admin (and is signed in as it). Once any
// account exists it refuses, so it can't be used to add more admins.
func (s *Server) handleSetup(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Email     string `json:"email"`
		Name      string `json:"name"`
		Password  string `json:"password"`
		Turnstile string `json:"turnstile"`
	}
	if !decode(w, r, &req) {
		return
	}
	if !s.needsSetup(r) {
		writeError(w, http.StatusConflict, "This server is already set up. Sign in instead.")
		return
	}
	if !s.checkTurnstile(w, r, req.Turnstile, s.clientIP(r)) {
		return
	}
	u, err := s.opts.Store.CreateFirstAdmin(r.Context(), req.Email, req.Name, req.Password)
	if errors.Is(err, store.ErrSetupDone) {
		writeError(w, http.StatusConflict, "This server is already set up. Sign in instead.")
		return
	}
	if err != nil {
		writeError(w, http.StatusBadRequest, sentence(err))
		return
	}
	s.opts.Logger.Info("created the first admin through first-run setup", "email", u.Email, "ip", s.clientIP(r))
	token, err := s.opts.Store.CreateSession(r.Context(), u.ID, sessionTTL)
	if err != nil {
		s.internalError(w, err)
		return
	}
	s.setSessionCookie(w, r, token)
	writeJSON(w, http.StatusCreated, map[string]any{"user": u})
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(sessionCookie); err == nil {
		_ = s.opts.Store.DeleteSession(r.Context(), c.Value)
	}
	s.clearSessionCookie(w, r)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) internalError(w http.ResponseWriter, err error) {
	s.opts.Logger.Error("internal error", "err", err)
	writeError(w, http.StatusInternalServerError, "Something went wrong on the server. Try again.")
}
