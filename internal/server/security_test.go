package server

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"testing"
)

// doWith is env.do with extra request headers.
func (e *env) doWith(t *testing.T, c *http.Client, method, path string, body any, headers map[string]string) *http.Response {
	t.Helper()
	var r io.Reader
	if body != nil {
		buf, _ := json.Marshal(body)
		r = bytes.NewReader(buf)
	}
	req, _ := http.NewRequest(method, e.srv.URL+path, r)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

func trustLoopback(s *Server) {
	s.opts.TrustedProxies = []netip.Prefix{netip.MustParsePrefix("127.0.0.0/8"), netip.MustParsePrefix("::1/128")}
}

func TestClientIP(t *testing.T) {
	s := New(Options{TrustedProxies: []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8")}})
	for _, c := range []struct{ peer, xff, real, want string }{
		{"203.0.113.9:4000", "198.51.100.1", "", "203.0.113.9"},          // not a proxy: headers ignored
		{"10.0.0.2:4000", "198.51.100.1", "", "198.51.100.1"},            // through the proxy
		{"10.0.0.2:4000", "6.6.6.6, 198.51.100.1", "", "198.51.100.1"},   // a forged entry on the left is skipped
		{"10.0.0.2:4000", "198.51.100.1, 10.0.0.3", "", "198.51.100.1"},  // two trusted hops
		{"10.0.0.2:4000", "", "198.51.100.7", "198.51.100.7"},            // X-Real-IP
		{"10.0.0.2:4000", "", "", "10.0.0.2"},                            // the proxy itself
		{"10.0.0.2:4000", "junk, 198.51.100.1:5555", "", "198.51.100.1"}, // with a port
		{"[2001:db8::1]:4000", "198.51.100.1", "", "2001:db8::1"},        // IPv6, untrusted
		{"10.0.0.2:4000", "not-an-ip", "", "10.0.0.2"},                   // garbage
	} {
		r := httptest.NewRequest("POST", "/", nil)
		r.RemoteAddr = c.peer
		if c.xff != "" {
			r.Header.Set("X-Forwarded-For", c.xff)
		}
		if c.real != "" {
			r.Header.Set("X-Real-IP", c.real)
		}
		if got := s.clientIP(r); got != c.want {
			t.Errorf("peer %s, XFF %q, X-Real-IP %q: %s, want %s", c.peer, c.xff, c.real, got, c.want)
		}
	}
	if ipKey("2001:db8:1:2:3:4:5:6") != ipKey("2001:db8:1:2:ffff::1") || ipKey("1.2.3.4") == ipKey("1.2.3.5") {
		t.Error("IPv6 clients should be throttled by /64, IPv4 by address")
	}
	if p, err := ParseTrustedProxies("127.0.0.1, 10.0.0.0/8 ::1"); err != nil || len(p) != 3 {
		t.Errorf("ParseTrustedProxies = %v, %v", p, err)
	}
	if p, err := ParseTrustedProxies("none"); err != nil || len(p) != 0 {
		t.Errorf("none = %v, %v", p, err)
	}
	if _, err := ParseTrustedProxies("10.0.0.0/8, proxy.local"); err == nil {
		t.Error("a host name was accepted")
	}
}

// Behind a reverse proxy every client connects from the proxy: one client's
// failures mustn't lock everyone out, and without trust, X-Forwarded-For
// can't be used to dodge the limit.
func TestLoginThrottleBehindProxy(t *testing.T) {
	e := newEnv(t, trustLoopback)
	c := e.client()
	fail := func(email, ip string) int {
		return status(t, e.doWith(t, c, "POST", "/api/auth/login",
			map[string]string{"email": email, "password": "wrong password"}, map[string]string{"X-Forwarded-For": ip}))
	}
	for i := range loginMaxFailures {
		fail("u"+itoa(int64(i))+"@example.com", "198.51.100.1")
	}
	if got := fail("other@example.com", "198.51.100.1"); got != 429 {
		t.Fatalf("the guessing client: %d, want 429", got)
	}
	if got := fail("other@example.com", "198.51.100.2"); got != 401 {
		t.Fatalf("another client behind the same proxy: %d, want 401", got)
	}

	direct := newEnv(t) // no trusted proxies: the header is the client's own claim
	for i := range loginMaxFailures {
		status(t, direct.doWith(t, c, "POST", "/api/auth/login",
			map[string]string{"email": "u" + itoa(int64(i)) + "@example.com", "password": "wrong password"},
			map[string]string{"X-Forwarded-For": "198.51.100." + itoa(int64(i))}))
	}
	if got := status(t, direct.do(t, c, "POST", "/api/auth/login", map[string]string{"email": "x@example.com", "password": "x"})); got != 429 {
		t.Fatalf("forged X-Forwarded-For dodged the limit: %d", got)
	}
}

// Signing in to one's own account between guesses doesn't clear the guesses.
func TestLoginSuccessKeepsAddressFailures(t *testing.T) {
	e := newEnv(t)
	if _, err := e.st.CreateUser(t.Context(), "me@example.com", "", testPassword, false); err != nil {
		t.Fatal(err)
	}
	c := e.client()
	for i := range loginMaxFailures - 1 {
		status(t, e.do(t, c, "POST", "/api/auth/login", map[string]string{"email": "v" + itoa(int64(i)) + "@example.com", "password": "guess"}))
	}
	if got := status(t, e.do(t, c, "POST", "/api/auth/login", map[string]string{"email": "me@example.com", "password": testPassword})); got != 200 {
		t.Fatalf("own sign-in: %d", got)
	}
	status(t, e.do(t, c, "POST", "/api/auth/login", map[string]string{"email": "victim@example.com", "password": "guess"}))
	if got := status(t, e.do(t, c, "POST", "/api/auth/login", map[string]string{"email": "victim@example.com", "password": "guess"})); got != 429 {
		t.Fatalf("after a sign-in in between: %d, want 429", got)
	}
}

func TestChangePasswordIsThrottled(t *testing.T) {
	e := newEnv(t)
	c := e.signIn(t, "a@example.com", false)
	for range loginMaxFailures {
		if got := status(t, e.do(t, c, "PUT", "/api/me/password", map[string]string{"current": "guess guess", "new": "new password!"})); got != 400 {
			t.Fatalf("wrong current password: %d", got)
		}
	}
	if got := status(t, e.do(t, c, "PUT", "/api/me/password", map[string]string{"current": testPassword, "new": "new password!"})); got != 429 {
		t.Fatalf("after %d wrong passwords: %d, want 429", loginMaxFailures, got)
	}
}

func TestSecurityHeaders(t *testing.T) {
	e := newEnv(t)
	c := e.signIn(t, "a@example.com", false)
	for _, path := range []string{"/", "/api/me"} {
		resp := e.do(t, c, "GET", path, nil)
		resp.Body.Close()
		h := resp.Header
		if h.Get("X-Frame-Options") != "SAMEORIGIN" || h.Get("Content-Security-Policy") != "frame-ancestors 'self'" || h.Get("X-Content-Type-Options") != "nosniff" {
			t.Errorf("%s: headers %v", path, h)
		}
		if noStore := h.Get("Cache-Control") == "no-store"; noStore != strings.HasPrefix(path, "/api/") {
			t.Errorf("%s: Cache-Control %q", path, h.Get("Cache-Control"))
		}
	}
}

// Behind a TLS proxy the session cookie is Secure, but only when the proxy
// saying so is trusted.
func TestSecureCookieBehindProxy(t *testing.T) {
	for _, trust := range []bool{true, false} {
		var setup []func(*Server)
		if trust {
			setup = append(setup, trustLoopback)
		}
		e := newEnv(t, setup...)
		if _, err := e.st.CreateUser(t.Context(), "a@example.com", "", testPassword, false); err != nil {
			t.Fatal(err)
		}
		resp := e.doWith(t, e.client(), "POST", "/api/auth/login", map[string]string{"email": "a@example.com", "password": testPassword},
			map[string]string{"X-Forwarded-Proto": "https"})
		resp.Body.Close()
		cookies := resp.Cookies()
		if len(cookies) != 1 || !cookies[0].HttpOnly || cookies[0].SameSite != http.SameSiteLaxMode || cookies[0].Secure != trust {
			t.Fatalf("trusted proxy %v: cookies %+v", trust, cookies)
		}
	}
}

// A base URL can't lead the server to its own network, and what a server
// there answers isn't repeated to the user.
func TestModelBaseURLKeptOffPrivateNetwork(t *testing.T) {
	var hits int
	var mu sync.Mutex
	internal := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hits++
		mu.Unlock()
		w.WriteHeader(500)
		w.Write([]byte("<html>internal admin console: secret-token-123</html>"))
	}))
	defer internal.Close()
	e := newEnv(t)
	c := e.signIn(t, "a@example.com", false)
	for _, kind := range []string{"openai", "anthropic"} {
		key := "sk-test"
		if got := status(t, e.do(t, c, "PUT", "/api/me/model", map[string]any{
			"preset": kind + "-custom", "kind": kind, "base_url": internal.URL + "/v1", "model": "m", "api_key": key,
		})); got != 200 {
			t.Fatalf("save %s: %d", kind, got)
		}
		resp := e.do(t, c, "POST", "/api/lookup", map[string]string{"term": "apple", "sentence": "An apple."})
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != 400 || !strings.Contains(string(body), "private network") {
			t.Fatalf("%s lookup through a loopback base URL: %d %s", kind, resp.StatusCode, body)
		}
	}
	mu.Lock()
	reached := hits
	mu.Unlock()
	if reached != 0 {
		t.Fatalf("the internal server was reached %d times", reached)
	}
	if got := status(t, e.do(t, c, "PUT", "/api/me/model", map[string]any{
		"preset": "custom", "kind": "openai", "base_url": "file:///etc/passwd", "model": "m",
	})); got != 400 {
		t.Fatalf("a file: base URL: %d", got)
	}

	// Allowed (Ollama on the same machine, say), its answer still isn't echoed.
	open := newEnv(t, func(s *Server) { s.http = &http.Client{} })
	oc := open.signIn(t, "a@example.com", false)
	status(t, open.do(t, oc, "PUT", "/api/me/model", map[string]any{
		"preset": "custom", "kind": "openai", "base_url": internal.URL + "/v1", "model": "m", "api_key": "sk",
	}))
	resp := open.do(t, oc, "POST", "/api/lookup", map[string]string{"term": "apple", "sentence": "An apple."})
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if strings.Contains(string(body), "secret-token-123") || resp.StatusCode < 400 {
		t.Fatalf("response body echoed: %d %s", resp.StatusCode, body)
	}
}

// A saved key isn't sent to a new base URL until it is entered again.
func TestModelKeyStaysWithItsBaseURL(t *testing.T) {
	e := newEnv(t)
	c := e.signIn(t, "a@example.com", false)
	save := func(base string, key *string) int {
		body := map[string]any{"preset": "openai", "kind": "openai", "base_url": base, "model": "gpt"}
		if key != nil {
			body["api_key"] = *key
		}
		return status(t, e.do(t, c, "PUT", "/api/me/model", body))
	}
	key := "sk-real"
	if save("https://api.openai.com/v1", &key) != 200 || save("https://api.openai.com/v1", nil) != 200 {
		t.Fatal("saving with the same base URL failed")
	}
	if got := save("https://attacker.example/v1", nil); got != 400 {
		t.Fatalf("new base URL without the key: %d, want 400", got)
	}
	if got := save("https://attacker.example/v1", &key); got != 200 {
		t.Fatalf("new base URL with the key: %d", got)
	}
}

// An admin's password reset also revokes the account's agent tokens.
func TestPasswordResetRevokesAgentTokens(t *testing.T) {
	e := newEnv(t)
	admin := e.signIn(t, "admin@example.com", true)
	user := e.signIn(t, "user@example.com", false)
	tok := decodeJSON[struct {
		Token string `json:"token"`
	}](t, e.do(t, user, "POST", "/api/me/tokens", map[string]string{"name": "agent"}))
	u, _ := e.st.GetUserByEmail(t.Context(), "user@example.com")
	if got := status(t, e.do(t, admin, "PUT", "/api/admin/users/"+itoa(u.ID)+"/password", map[string]string{"password": "brand new password"})); got != 200 {
		t.Fatalf("reset: %d", got)
	}
	if got := status(t, e.doWith(t, e.client(), "GET", "/api/agent/whoami", nil, map[string]string{"Authorization": "Bearer " + tok.Token})); got != 401 {
		t.Fatalf("agent token after a reset: %d, want 401", got)
	}
	if got := status(t, e.do(t, user, "GET", "/api/me", nil)); got != 401 {
		t.Fatalf("session after a reset: %d, want 401", got)
	}
}

// fakeTurnstile stands in for Cloudflare's siteverify: it accepts the token
// "good" and records what it was sent.
type fakeTurnstile struct {
	mu    sync.Mutex
	calls []url.Values
}

func (f *fakeTurnstile) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	r.ParseForm()
	f.mu.Lock()
	f.calls = append(f.calls, r.PostForm)
	f.mu.Unlock()
	ok := r.PostForm.Get("secret") == "test-secret" && r.PostForm.Get("response") == "good"
	writeJSON(w, 200, map[string]any{"success": ok, "error-codes": []string{}})
}

func TestTurnstile(t *testing.T) {
	// Off unless both keys are set.
	for _, opts := range []Options{{}, {TurnstileSiteKey: "site"}, {TurnstileSecret: "secret"}} {
		e := newEnv(t, func(s *Server) {
			s.opts.TurnstileSiteKey, s.opts.TurnstileSecret = opts.TurnstileSiteKey, opts.TurnstileSecret
		})
		cfg := decodeJSON[map[string]any](t, e.do(t, e.client(), "GET", "/api/config", nil))
		if cfg["turnstile_site_key"] != "" {
			t.Fatalf("site key %q shown with %+v", cfg["turnstile_site_key"], opts)
		}
		e.signIn(t, "a@example.com", false) // signs in without a token
	}

	cf := &fakeTurnstile{}
	verify := httptest.NewServer(cf)
	defer verify.Close()
	on := func(s *Server) {
		s.opts.TurnstileSiteKey, s.opts.TurnstileSecret, s.opts.TurnstileVerifyURL = "test-site", "test-secret", verify.URL
	}
	e := newEnv(t, on)
	c := e.client()
	if cfg := decodeJSON[map[string]any](t, e.do(t, c, "GET", "/api/config", nil)); cfg["turnstile_site_key"] != "test-site" {
		t.Fatalf("config: %v", cfg)
	}
	// First-run setup asks too.
	setup := map[string]string{"email": "admin@example.com", "password": testPassword}
	if got := status(t, e.do(t, c, "POST", "/api/auth/setup", setup)); got != 403 {
		t.Fatalf("setup without a token: %d, want 403", got)
	}
	setup["turnstile"] = "good"
	if got := status(t, e.do(t, c, "POST", "/api/auth/setup", setup)); got != 201 {
		t.Fatalf("setup with a token: %d", got)
	}

	login := func(password, token string) *http.Response {
		return e.do(t, e.client(), "POST", "/api/auth/login", map[string]string{"email": "admin@example.com", "password": password, "turnstile": token})
	}
	for _, token := range []string{"", "bad"} {
		resp := login(testPassword, token)
		out := decodeJSON[map[string]string](t, resp)
		if resp.StatusCode != 403 || out["code"] != "turnstile" {
			t.Fatalf("token %q: %d %v", token, resp.StatusCode, out)
		}
	}
	if got := status(t, login(testPassword, "good")); got != 200 {
		t.Fatalf("good token: %d", got)
	}
	cf.mu.Lock()
	last := cf.calls[len(cf.calls)-1]
	cf.mu.Unlock()
	if last.Get("secret") != "test-secret" || last.Get("response") != "good" || last.Get("remoteip") != "127.0.0.1" {
		t.Fatalf("siteverify got %v", last)
	}

	// The rate limit comes first: a blocked client doesn't reach Cloudflare.
	for range loginMaxFailures {
		status(t, login("wrong password", "good"))
	}
	cf.mu.Lock()
	before := len(cf.calls)
	cf.mu.Unlock()
	if got := status(t, login(testPassword, "good")); got != 429 {
		t.Fatalf("after %d failures: %d, want 429", loginMaxFailures, got)
	}
	cf.mu.Lock()
	after := len(cf.calls)
	cf.mu.Unlock()
	if after != before {
		t.Fatal("a throttled sign-in was sent to Cloudflare")
	}

	// It fails closed when Cloudflare can't be reached.
	down := newEnv(t, on, func(s *Server) { s.opts.TurnstileVerifyURL = "http://127.0.0.1:1/siteverify" })
	if _, err := down.st.CreateUser(t.Context(), "a@example.com", "", testPassword, false); err != nil {
		t.Fatal(err)
	}
	resp := down.do(t, down.client(), "POST", "/api/auth/login", map[string]string{"email": "a@example.com", "password": testPassword, "turnstile": "good"})
	out := decodeJSON[map[string]string](t, resp)
	if resp.StatusCode != 503 || out["code"] != "turnstile_unavailable" {
		t.Fatalf("Cloudflare unreachable: %d %v", resp.StatusCode, out)
	}
}
