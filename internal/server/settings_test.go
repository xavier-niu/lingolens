package server

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/xavier-niu/lingolens/internal/store"
)

func TestSettingsAdminsOnly(t *testing.T) {
	e := newEnv(t)
	e.signIn(t, "admin@example.com", true)
	member := e.signIn(t, "member@example.com", false)
	for _, method := range []string{"GET", "PUT"} {
		var body any
		if method == "PUT" {
			body = map[string]any{"public_url": "https://evil.example"}
		}
		if got := status(t, e.do(t, member, method, "/api/admin/settings", body)); got != 403 {
			t.Errorf("member %s: %d, want 403", method, got)
		}
		if got := status(t, e.do(t, e.client(), method, "/api/admin/settings", body)); got != 401 {
			t.Errorf("signed out %s: %d, want 401", method, got)
		}
	}
	if v, _ := e.st.ServerSettings(t.Context()); v.PublicURL != "" {
		t.Fatalf("a member changed the public URL: %q", v.PublicURL)
	}
}

// Saved settings take effect on the next request, without a restart.
func TestSettingsSaveAndApply(t *testing.T) {
	e := newEnv(t)
	admin := e.signIn(t, "admin@example.com", true)
	got := decodeJSON[settingsOut](t, e.do(t, admin, "PUT", "/api/admin/settings", map[string]any{"public_url": "https://read.example.com/"}))
	if got.PublicURL.Value != "https://read.example.com" || got.PublicURL.Locked {
		t.Fatalf("saved: %+v", got)
	}
	tok := decodeJSON[struct {
		Endpoint string `json:"endpoint"`
	}](t, e.do(t, admin, "POST", "/api/me/tokens", map[string]string{"name": "agent"}))
	if tok.Endpoint != "https://read.example.com" {
		t.Fatalf("agent endpoint %q doesn't use the saved public URL", tok.Endpoint)
	}
	for _, bad := range []string{"read.example.com", "ftp://x", "https://u:p@x", "https://x/?a=1"} {
		if got := status(t, e.do(t, admin, "PUT", "/api/admin/settings", map[string]any{"public_url": bad})); got != 400 {
			t.Errorf("public URL %q: %d, want 400", bad, got)
		}
	}

	// Private AI addresses: refused until an admin allows them.
	var hits atomic.Int32
	local := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(500)
	}))
	defer local.Close()
	status(t, e.do(t, admin, "PUT", "/api/me/model", map[string]any{"preset": "ollama", "kind": "openai", "base_url": local.URL + "/v1", "model": "m"}))
	lookup := func() string {
		resp := e.do(t, admin, "POST", "/api/lookup", map[string]string{"term": "apple", "sentence": "An apple."})
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		return string(b)
	}
	if body := lookup(); !strings.Contains(body, "private network") || hits.Load() != 0 {
		t.Fatalf("before allowing: %s (hits %d)", body, hits.Load())
	}
	status(t, e.do(t, admin, "PUT", "/api/admin/settings", map[string]any{"allow_private_model": true}))
	if lookup(); hits.Load() == 0 {
		t.Fatal("allowed, but the local model wasn't reached")
	}
}

// The environment wins over what an admin saved, and the page shows it locked.
func TestSettingsEnvironmentWins(t *testing.T) {
	e := newEnv(t, func(s *Server) {
		s.opts.Env = EnvSettings{PublicURL: ptr("https://env.example.com"), AllowPrivateModel: ptr(false),
			TurnstileSiteKey: ptr("env-site")}
	})
	// Saved by an admin before the environment set them: the environment wins.
	if err := e.st.SaveServerSettings(t.Context(), store.ServerSettings{PublicURL: "https://saved.example.com",
		AllowPrivateModel: true, TurnstileOn: true, TurnstileSiteKey: "saved-site", TurnstileSecret: "saved-secret"}); err != nil {
		t.Fatal(err)
	}
	admin := e.signIn(t, "admin@example.com", true)
	got := decodeJSON[settingsOut](t, e.do(t, admin, "GET", "/api/admin/settings", nil))
	if got.PublicURL != (settingOut[string]{"https://env.example.com", true}) || got.AllowPrivateModel != (settingOut[bool]{false, true}) ||
		!got.Turnstile.Locked || got.Turnstile.On || got.Turnstile.SiteKey != "env-site" {
		t.Fatalf("settings: %+v", got)
	}
	for _, change := range []map[string]any{
		{"public_url": "https://other.example.com"},
		{"allow_private_model": true},
		{"turnstile": map[string]any{"on": false}},
	} {
		if got := status(t, e.do(t, admin, "PUT", "/api/admin/settings", change)); got != 409 {
			t.Errorf("locked %v: %d, want 409", change, got)
		}
	}
	// One Turnstile key in the environment keeps it off (and locked), even if
	// an admin had turned it on.
	if cfg := decodeJSON[map[string]any](t, e.do(t, e.client(), "GET", "/api/config", nil)); cfg["turnstile_site_key"] != "" {
		t.Fatalf("Turnstile on with one key from the environment: %v", cfg["turnstile_site_key"])
	}
}

// Turning Turnstile on, or changing its keys, needs a token from the widget
// drawn with the new site key that Cloudflare accepts with the new secret.
// The secret is never sent back.
func TestSettingsTurnstileNeedsPassedCheck(t *testing.T) {
	cf := &fakeTurnstile{}
	verify := httptest.NewServer(cf)
	defer verify.Close()
	e := newEnv(t, func(s *Server) { s.opts.TurnstileVerifyURL = verify.URL })
	admin := e.signIn(t, "admin@example.com", true)
	save := func(ts map[string]any) (int, string) {
		resp := e.do(t, admin, "PUT", "/api/admin/settings", map[string]any{"turnstile": ts})
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		return resp.StatusCode, string(b)
	}
	siteKey := func() any {
		return decodeJSON[map[string]any](t, e.do(t, e.client(), "GET", "/api/config", nil))["turnstile_site_key"]
	}

	for _, token := range []string{"", "bad"} {
		if code, body := save(map[string]any{"on": true, "site_key": "test-site", "secret": "test-secret", "token": token}); code != 400 || !strings.Contains(body, `"turnstile"`) {
			t.Fatalf("token %q: %d %s", token, code, body)
		}
	}
	// The right token but a secret from other keys: Cloudflare refuses it.
	if code, _ := save(map[string]any{"on": true, "site_key": "test-site", "secret": "other-secret", "token": "good"}); code != 400 {
		t.Fatalf("mismatched secret saved: %d", code)
	}
	if siteKey() != "" {
		t.Fatal("Turnstile on after failed checks")
	}
	code, body := save(map[string]any{"on": true, "site_key": "test-site", "secret": "test-secret", "token": "good"})
	if code != 200 || strings.Contains(body, "test-secret") || !strings.Contains(body, `"has_secret":true`) {
		t.Fatalf("passed check: %d %s", code, body)
	}
	if siteKey() != "test-site" {
		t.Fatal("Turnstile not on right after saving")
	}
	if get := e.do(t, admin, "GET", "/api/admin/settings", nil); func() bool {
		b, _ := io.ReadAll(get.Body)
		get.Body.Close()
		return strings.Contains(string(b), "test-secret")
	}() {
		t.Fatal("the secret was sent back")
	}
	// Sign-in now needs a token.
	if got := status(t, e.do(t, e.client(), "POST", "/api/auth/login", map[string]string{"email": "admin@example.com", "password": testPassword})); got != 403 {
		t.Fatalf("sign-in without a token: %d", got)
	}
	// New keys need a new check; other settings, and turning it off, don't.
	if code, _ := save(map[string]any{"on": true, "site_key": "new-site", "token": ""}); code != 400 {
		t.Fatalf("new site key without a check: %d", code)
	}
	if got := status(t, e.do(t, admin, "PUT", "/api/admin/settings", map[string]any{"public_url": "https://read.example.com"})); got != 200 {
		t.Fatalf("other settings while Turnstile is on: %d", got)
	}
	if code, _ := save(map[string]any{"on": true, "site_key": "test-site"}); code != 200 {
		t.Fatalf("saving the same keys: %d", code)
	}
	if code, _ := save(map[string]any{"on": false, "site_key": "test-site"}); code != 200 || siteKey() != "" {
		t.Fatalf("turning it off: %d, site key %v", code, siteKey())
	}
	// It fails closed when Cloudflare can't be asked.
	e2 := newEnv(t, func(s *Server) { s.opts.TurnstileVerifyURL = "http://127.0.0.1:1/siteverify" })
	a2 := e2.signIn(t, "admin@example.com", true)
	if got := status(t, e2.do(t, a2, "PUT", "/api/admin/settings", map[string]any{"turnstile": map[string]any{
		"on": true, "site_key": "test-site", "secret": "test-secret", "token": "good"}})); got != 503 {
		t.Fatalf("Cloudflare unreachable: %d, want 503", got)
	}
}
