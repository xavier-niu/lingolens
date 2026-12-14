package server

import (
	"archive/zip"
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"github.com/xavier-niu/lingolens/internal/provider"
	"github.com/xavier-niu/lingolens/internal/store"
)

const testPassword = "correct horse battery"

type env struct {
	srv *httptest.Server
	st  *store.Store
}

// newEnv starts a server on a fresh store; setup, if given, adjusts the
// server before it starts.
func newEnv(t *testing.T, setup ...func(*Server)) *env {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "t.db"), bytes.Repeat([]byte{1}, 32))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	static := fstest.MapFS{"index.html": {Data: []byte("<!doctype html><title>LingoLens</title>")}}
	server := New(Options{Store: st, Static: static, AllowFake: true, AllowPrivateFetch: true})
	for _, f := range setup {
		f(server)
	}
	srv := httptest.NewServer(server.Handler())
	t.Cleanup(srv.Close)
	return &env{srv, st}
}

// client returns an HTTP client with its own cookie jar (a separate browser).
func (e *env) client() *http.Client {
	jar, _ := cookiejar.New(nil)
	return &http.Client{Jar: jar}
}

// signIn creates an account, signs in, and selects the fake model.
func (e *env) signIn(t *testing.T, email string, admin bool) *http.Client {
	t.Helper()
	if _, err := e.st.CreateUser(t.Context(), email, "", testPassword, admin); err != nil {
		t.Fatal(err)
	}
	c := e.client()
	resp := e.do(t, c, "POST", "/api/auth/login", map[string]string{"email": email, "password": testPassword})
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("login %s: %d", email, resp.StatusCode)
	}
	resp = e.do(t, c, "PUT", "/api/me/model", map[string]string{"preset": "fake", "kind": "fake"})
	resp.Body.Close()
	return c
}

func (e *env) do(t *testing.T, c *http.Client, method, path string, body any) *http.Response {
	t.Helper()
	var r io.Reader
	switch b := body.(type) {
	case nil:
	case string:
		r = strings.NewReader(b)
	default:
		buf, _ := json.Marshal(b)
		r = bytes.NewReader(buf)
	}
	req, _ := http.NewRequest(method, e.srv.URL+path, r)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

func status(t *testing.T, resp *http.Response) int {
	t.Helper()
	resp.Body.Close()
	return resp.StatusCode
}

func decodeJSON[T any](t *testing.T, resp *http.Response) T {
	t.Helper()
	defer resp.Body.Close()
	var v T
	if err := json.NewDecoder(resp.Body).Decode(&v); err != nil {
		t.Fatalf("decode: %v", err)
	}
	return v
}

func readEvents(t *testing.T, resp *http.Response) []map[string]any {
	t.Helper()
	defer resp.Body.Close()
	var out []map[string]any
	sc := bufio.NewScanner(resp.Body)
	for sc.Scan() {
		var ev map[string]any
		if err := json.Unmarshal(sc.Bytes(), &ev); err != nil {
			t.Fatalf("bad ndjson line %q: %v", sc.Text(), err)
		}
		out = append(out, ev)
	}
	return out
}

// ---------------------------------------------------------------- accounts

func TestConfigAndStatic(t *testing.T) {
	e := newEnv(t)
	cfg := decodeJSON[struct {
		Levels       []struct{ ID string } `json:"levels"`
		GlossVersion string                `json:"gloss_version"`
		NeedsSetup   bool                  `json:"needs_setup"`
	}](t, e.do(t, e.client(), "GET", "/api/config", nil))
	if len(cfg.Levels) != 6 || !cfg.NeedsSetup || cfg.GlossVersion == "" {
		t.Fatalf("config = %+v", cfg)
	}
	if status(t, e.do(t, e.client(), "GET", "/", nil)) != 200 {
		t.Fatal("static index not served")
	}
}

func TestSignInAndOut(t *testing.T) {
	e := newEnv(t)
	c := e.client()
	if status(t, e.do(t, c, "GET", "/api/me", nil)) != 401 {
		t.Fatal("me without a session should be 401")
	}
	if _, err := e.st.CreateUser(t.Context(), "a@example.com", "Ada", testPassword, false); err != nil {
		t.Fatal(err)
	}
	if status(t, e.do(t, c, "POST", "/api/auth/login", map[string]string{"email": "a@example.com", "password": "nope nope"})) != 401 {
		t.Fatal("wrong password accepted")
	}
	resp := e.do(t, c, "POST", "/api/auth/login", map[string]string{"email": "A@Example.com", "password": testPassword})
	cookie := resp.Header.Get("Set-Cookie")
	if status(t, resp) != 200 || !strings.Contains(cookie, "HttpOnly") || !strings.Contains(cookie, "SameSite=Lax") {
		t.Fatalf("login cookie = %q", cookie)
	}
	me := decodeJSON[struct {
		User store.User `json:"user"`
	}](t, e.do(t, c, "GET", "/api/me", nil))
	if me.User.Email != "a@example.com" || me.User.Name != "Ada" {
		t.Fatalf("me = %+v", me)
	}
	if status(t, e.do(t, c, "POST", "/api/auth/logout", map[string]string{})) != 200 {
		t.Fatal("logout failed")
	}
	if status(t, e.do(t, c, "GET", "/api/me", nil)) != 401 {
		t.Fatal("still signed in after logout")
	}
}

func TestFirstRunSetup(t *testing.T) {
	e := newEnv(t)
	c := e.client()
	setup := func(c *http.Client, email, pw string) *http.Response {
		return e.do(t, c, "POST", "/api/auth/setup", map[string]string{"email": email, "password": pw})
	}
	if got := status(t, setup(c, "admin@example.com", "short")); got != 400 {
		t.Fatalf("short password: status %d, want 400", got)
	}
	if got := status(t, setup(c, "not an email", testPassword)); got != 400 {
		t.Fatalf("bad email: status %d, want 400", got)
	}
	if got := status(t, setup(c, "Admin@Example.com", testPassword)); got != 201 {
		t.Fatalf("setup: status %d, want 201", got)
	}
	me := decodeJSON[struct {
		User store.User `json:"user"`
	}](t, e.do(t, c, "GET", "/api/me", nil))
	if me.User.Email != "admin@example.com" || !me.User.IsAdmin {
		t.Fatalf("setup should sign in as the new admin, got %+v", me.User)
	}
	// Done once: nobody can use it again, signed in or not.
	if got := status(t, setup(e.client(), "intruder@example.com", testPassword)); got != 409 {
		t.Fatalf("second setup: status %d, want 409", got)
	}
	if got := status(t, setup(c, "intruder@example.com", testPassword)); got != 409 {
		t.Fatalf("setup while signed in: status %d, want 409", got)
	}
	cfg := decodeJSON[struct {
		NeedsSetup bool `json:"needs_setup"`
	}](t, e.do(t, e.client(), "GET", "/api/config", nil))
	if cfg.NeedsSetup {
		t.Fatal("config still says the server needs setup")
	}
	if n, _ := e.st.CountUsers(t.Context()); n != 1 {
		t.Fatalf("%d accounts, want 1", n)
	}
}

func TestPrefs(t *testing.T) {
	e := newEnv(t)
	c := e.signIn(t, "p@example.com", false)
	me := decodeJSON[struct {
		User store.User `json:"user"`
	}](t, e.do(t, c, "GET", "/api/me", nil))
	if got := me.User.Prefs; got != (store.Prefs{Level: "B1", Lang: "en", ReadSize: "m", ReadWidth: "m", Theme: "system", ReadFont: "sans", GlossFont: "sans"}) {
		t.Fatalf("default prefs = %+v", got)
	}
	got := decodeJSON[store.Prefs](t, e.do(t, c, "PUT", "/api/me/prefs", map[string]string{"theme": "dark", "level": "C1"}))
	if got.Theme != "dark" || got.Level != "C1" || got.Lang != "en" {
		t.Fatalf("after update = %+v", got)
	}
	got = decodeJSON[store.Prefs](t, e.do(t, c, "PUT", "/api/me/prefs", map[string]string{"readWidth": "w"}))
	if got.ReadWidth != "w" || got.Theme != "dark" {
		t.Fatalf("after width update = %+v", got)
	}
	got = decodeJSON[store.Prefs](t, e.do(t, c, "PUT", "/api/me/prefs", map[string]string{"readFont": "legible", "glossFont": "kai", "readSize": "sm"}))
	if got.ReadFont != "legible" || got.GlossFont != "kai" || got.ReadSize != "sm" || got.ReadWidth != "w" {
		t.Fatalf("after font update = %+v", got)
	}
	// Unknown values are ignored rather than stored.
	got = decodeJSON[store.Prefs](t, e.do(t, c, "PUT", "/api/me/prefs", map[string]string{"theme": "purple", "lang": "fr", "readWidth": "huge", "readFont": "comic", "glossFont": "x"}))
	if got.Theme != "dark" || got.Lang != "en" || got.ReadWidth != "w" || got.ReadFont != "legible" || got.GlossFont != "kai" {
		t.Fatalf("invalid values stored: %+v", got)
	}
	// Fonts that were dropped: the nearest one kept.
	got = decodeJSON[store.Prefs](t, e.do(t, c, "PUT", "/api/me/prefs", map[string]string{"readFont": "classic"}))
	if got.ReadFont != "serif" {
		t.Fatalf("old font kept as %q, want serif", got.ReadFont)
	}
	// The gloss switches: on until turned off, and left alone when not sent.
	got = decodeJSON[store.Prefs](t, e.do(t, c, "PUT", "/api/me/prefs", map[string]any{"hideWords": true}))
	if !got.HideWords || got.HidePhrases {
		t.Fatalf("after hiding word glosses = %+v", got)
	}
	got = decodeJSON[store.Prefs](t, e.do(t, c, "PUT", "/api/me/prefs", map[string]any{"hidePhrases": true, "readSize": "l"}))
	if !got.HideWords || !got.HidePhrases || got.ReadSize != "l" {
		t.Fatalf("after hiding phrase glosses = %+v", got)
	}
	got = decodeJSON[store.Prefs](t, e.do(t, c, "PUT", "/api/me/prefs", map[string]any{"hideWords": false}))
	if got.HideWords || !got.HidePhrases {
		t.Fatalf("after showing word glosses = %+v", got)
	}
	me = decodeJSON[struct {
		User store.User `json:"user"`
	}](t, e.do(t, c, "GET", "/api/me", nil))
	if me.User.Prefs.Theme != "dark" || !me.User.Prefs.HidePhrases {
		t.Fatalf("prefs not persisted: %+v", me.User.Prefs)
	}
}

func TestLoginIsThrottled(t *testing.T) {
	e := newEnv(t)
	c := e.client()
	bad := map[string]string{"email": "x@example.com", "password": "wrong password"}
	for range loginMaxFailures {
		status(t, e.do(t, c, "POST", "/api/auth/login", bad))
	}
	if got := status(t, e.do(t, c, "POST", "/api/auth/login", bad)); got != 429 {
		t.Fatalf("after %d failures: %d, want 429", loginMaxFailures, got)
	}
}

func TestCrossSiteWritesBlocked(t *testing.T) {
	e := newEnv(t)
	c := e.signIn(t, "a@example.com", false)
	req, _ := http.NewRequest("POST", e.srv.URL+"/api/books", strings.NewReader("title=x"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if resp, _ := c.Do(req); status(t, resp) != 415 {
		t.Fatal("form-encoded POST accepted")
	}
	req, _ = http.NewRequest("DELETE", e.srv.URL+"/api/known", nil)
	req.Header.Set("Origin", "https://evil.example")
	if resp, _ := c.Do(req); status(t, resp) != 403 {
		t.Fatal("cross-origin DELETE accepted")
	}
}

func TestUsersCannotSeeEachOthersData(t *testing.T) {
	e := newEnv(t)
	a := e.signIn(t, "a@example.com", false)
	b := e.signIn(t, "b@example.com", false)
	book := decodeJSON[store.Book](t, e.do(t, a, "POST", "/api/books", map[string]string{"content": "A private letter\n\nHello."}))
	if book.Title != "A private letter" {
		t.Fatalf("book = %+v", book)
	}
	if status(t, e.do(t, b, "GET", "/api/books/"+book.ID, nil)) != 404 {
		t.Fatal("b read a's book")
	}
	if status(t, e.do(t, b, "PUT", "/api/books/"+book.ID+"/progress", map[string]float64{"pos": .5, "progress": .5})) != 404 {
		t.Fatal("b wrote a's progress")
	}
	if status(t, e.do(t, b, "DELETE", "/api/books/"+book.ID, nil)) != 404 {
		t.Fatal("b deleted a's book")
	}
	if list := decodeJSON[[]store.Book](t, e.do(t, b, "GET", "/api/books", nil)); len(list) != 0 {
		t.Fatal("b sees a's books")
	}
	status(t, e.do(t, a, "PUT", "/api/known/mitigate", nil))
	if known := decodeJSON[[]string](t, e.do(t, b, "GET", "/api/known", nil)); len(known) != 0 {
		t.Fatal("b sees a's known words")
	}
	if list := decodeJSON[[]store.Book](t, e.do(t, a, "GET", "/api/books", nil)); len(list) != 1 {
		t.Fatal("a lost their book")
	}
}

func TestAPIKeyIsNeverSentBack(t *testing.T) {
	e := newEnv(t)
	c := e.signIn(t, "a@example.com", false)
	key := "sk-top-secret-value"
	resp := e.do(t, c, "PUT", "/api/me/model", map[string]any{"preset": "deepseek", "kind": "openai", "model": "deepseek-chat", "api_key": key})
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	me, _ := io.ReadAll(e.do(t, c, "GET", "/api/me", nil).Body)
	if bytes.Contains(body, []byte(key)) || bytes.Contains(me, []byte(key)) {
		t.Fatal("API key returned to the browser")
	}
	if !bytes.Contains(me, []byte(`"has_key":{"deepseek":true}`)) {
		t.Fatalf("me = %s", me)
	}
}

func TestAdminManagesAccounts(t *testing.T) {
	e := newEnv(t)
	admin := e.signIn(t, "admin@example.com", true)
	member := e.signIn(t, "m@example.com", false)
	if status(t, e.do(t, member, "GET", "/api/admin/users", nil)) != 403 {
		t.Fatal("member reached admin API")
	}
	created := decodeJSON[store.User](t, e.do(t, admin, "POST", "/api/admin/users",
		map[string]any{"email": "new@example.com", "password": testPassword}))
	if created.Email != "new@example.com" || created.IsAdmin {
		t.Fatalf("created = %+v", created)
	}
	if status(t, e.do(t, admin, "POST", "/api/admin/users", map[string]any{"email": "new@example.com", "password": testPassword})) != 409 {
		t.Fatal("duplicate email accepted")
	}
	if status(t, e.do(t, e.client(), "POST", "/api/auth/login", map[string]string{"email": "new@example.com", "password": testPassword})) != 200 {
		t.Fatal("new account can't sign in")
	}
	users := decodeJSON[[]store.User](t, e.do(t, admin, "GET", "/api/admin/users", nil))
	if len(users) != 3 {
		t.Fatalf("users = %d", len(users))
	}
	self := users[0].ID
	if status(t, e.do(t, admin, "DELETE", "/api/admin/users/"+itoa(self), nil)) != 400 {
		t.Fatal("admin deleted their own account")
	}
	if status(t, e.do(t, admin, "DELETE", "/api/admin/users/"+itoa(created.ID), nil)) != 200 {
		t.Fatal("admin couldn't delete an account")
	}
}

func itoa(n int64) string { b, _ := json.Marshal(n); return string(b) }

// ---------------------------------------------------------------- LLM features

func TestAnnotateStreamsSegments(t *testing.T) {
	e := newEnv(t)
	c := e.signIn(t, "a@example.com", false)
	resp := e.do(t, c, "POST", "/api/annotate", map[string]any{
		"level":    "B1",
		"segments": []map[string]string{{"id": "s0", "text": "By and large, extraordinary results take time."}, {"id": "s1", "text": "Short one."}},
	})
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/x-ndjson") {
		t.Fatalf("content-type %q", ct)
	}
	events := readEvents(t, resp)
	if events[len(events)-1]["type"] != "done" {
		t.Fatal("stream must end with done")
	}
	seen := map[string]int{}
	for _, ev := range events {
		if ev["type"] == "segment" {
			seen[ev["id"].(string)] = len(ev["annotations"].([]any))
		}
	}
	if seen["s0"] < 2 {
		t.Errorf("s0 annotations = %d, want phrase + word", seen["s0"])
	}
	if _, ok := seen["s1"]; !ok {
		t.Error("s1 should be reported (with zero annotations)")
	}
}

func TestAnnotateValidation(t *testing.T) {
	e := newEnv(t)
	if status(t, e.do(t, e.client(), "POST", "/api/annotate", map[string]any{"segments": []any{}})) != 401 {
		t.Fatal("annotate without a session should be 401")
	}
	c := e.signIn(t, "a@example.com", false)
	if got := status(t, e.do(t, c, "POST", "/api/annotate", "not json")); got != 400 {
		t.Errorf("bad json -> %d", got)
	}
	if got := status(t, e.do(t, c, "POST", "/api/annotate", map[string]any{"segments": []any{}})); got != 400 {
		t.Errorf("no segments -> %d", got)
	}
	// A user who hasn't chosen a model is told to.
	e.st.CreateUser(t.Context(), "nomodel@example.com", "", testPassword, false)
	n := e.client()
	status(t, e.do(t, n, "POST", "/api/auth/login", map[string]string{"email": "nomodel@example.com", "password": testPassword}))
	resp := e.do(t, n, "POST", "/api/annotate", map[string]any{"segments": []map[string]string{{"id": "a", "text": "hello there"}}})
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 400 || !bytes.Contains(body, []byte("Settings")) {
		t.Errorf("no model -> %d %s", resp.StatusCode, body)
	}
}

func TestChatStreams(t *testing.T) {
	e := newEnv(t)
	c := e.signIn(t, "a@example.com", false)
	events := readEvents(t, e.do(t, c, "POST", "/api/chat", map[string]any{
		"level": "B2", "passage": "The policy was, by and large, a success.", "selection": "by and large",
		"messages": []map[string]string{{"role": "user", "content": "这是什么意思？"}},
	}))
	var text strings.Builder
	for _, ev := range events {
		if ev["type"] == "delta" {
			text.WriteString(ev["text"].(string))
		}
	}
	if !strings.Contains(text.String(), "这是什么意思？") || events[len(events)-1]["type"] != "done" {
		t.Fatalf("unexpected chat output %q", text.String())
	}
}

// toUpstream sends the server's model calls to upstream, whatever host they
// name (OpenRouter's, here).
type toUpstream struct{ url *url.URL }

func (u toUpstream) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.URL.Scheme, r.URL.Host = u.url.Scheme, u.url.Host
	return http.DefaultTransport.RoundTrip(r)
}

// Through OpenRouter: the routing saved in Settings (checked and tidied),
// sent with every call; Ask AI's conversation as its session, and its cache
// mark for Claude. A gloss has neither.
func TestOpenRouterRouting(t *testing.T) {
	type call struct {
		body    map[string]any
		session string
	}
	var mu sync.Mutex
	var calls []call
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		calls = append(calls, call{body, r.Header.Get("X-Session-Id")})
		mu.Unlock()
		if body["stream"] == true {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"}}]}\n\ndata: [DONE]\n\n")
			return
		}
		_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"{\"segments\":[]}"}}]}`)
	}))
	defer up.Close()
	upURL, _ := url.Parse(up.URL)
	e := newEnv(t, func(s *Server) { s.http = &http.Client{Transport: toUpstream{upURL}} })
	c := e.signIn(t, "a@example.com", false)

	model := func(routing any) *http.Response {
		return e.do(t, c, "PUT", "/api/me/model", map[string]any{
			"preset": "openrouter", "kind": "openai", "base_url": "https://openrouter.ai/api/v1",
			"model": "anthropic/claude-sonnet-5.5", "api_key": "sk-or-test", "routing": routing,
		})
	}
	for _, bad := range []map[string]any{
		{"sort": "cheapest"},
		{"order": []string{"deep infra"}},
		{"ignore": []string{"a,b"}},
		{"order": strings.Fields("a b c d e f g h i j k l m n o p q r s t u")},
	} {
		if got := status(t, model(bad)); got != 400 {
			t.Errorf("routing %v -> %d, want 400", bad, got)
		}
	}
	type settings struct {
		Model struct {
			Providers map[string]struct {
				Routing *store.Routing `json:"routing"`
			} `json:"providers"`
		} `json:"model"`
	}
	if got := status(t, model(map[string]any{"sort": " Price ", "order": []string{" DeepInfra", "deepinfra", "novita", ""}, "ignore": []string{"flaky"}})); got != 200 {
		t.Fatalf("save routing: %d", got)
	}
	saved := decodeJSON[settings](t, e.do(t, c, "GET", "/api/me", nil)).Model.Providers["openrouter"].Routing
	if saved == nil || saved.Sort != "price" || strings.Join(saved.Order, ",") != "deepinfra,novita" || strings.Join(saved.Ignore, ",") != "flaky" {
		t.Fatalf("saved routing: %+v", saved)
	}

	events := readEvents(t, e.do(t, c, "POST", "/api/chat", map[string]any{
		"chat": "chat0001abc", "level": "B2", "passage": "By and large, it worked.", "selection": "by and large",
		"messages": []map[string]string{{"role": "user", "content": "What does it mean?"}},
	}))
	if events[len(events)-1]["type"] != "done" || len(calls) != 1 {
		t.Fatalf("chat: %v, %d calls", events, len(calls))
	}
	chat := calls[0]
	p, _ := chat.body["provider"].(map[string]any)
	if p["sort"] != "price" || p["allow_fallbacks"] != true || len(p["order"].([]any)) != 2 {
		t.Errorf("chat provider: %v", chat.body["provider"])
	}
	if cc, _ := chat.body["cache_control"].(map[string]any); cc["type"] != "ephemeral" {
		t.Errorf("chat cache_control: %v", chat.body["cache_control"])
	}
	if !strings.HasPrefix(chat.session, "lingolens-") || !strings.HasSuffix(chat.session, "-chat0001abc") {
		t.Errorf("chat session: %q", chat.session)
	}

	readEvents(t, e.do(t, c, "POST", "/api/annotate", map[string]any{
		"level": "B1", "segments": []map[string]string{{"id": "s0", "text": "By and large, extraordinary results take time."}},
	}))
	if len(calls) != 2 {
		t.Fatalf("annotate: %d calls", len(calls))
	}
	gloss := calls[1]
	if p, _ := gloss.body["provider"].(map[string]any); p["sort"] != "price" || gloss.body["cache_control"] != nil || gloss.session != "" {
		t.Errorf("gloss: %v %v %q", gloss.body["provider"], gloss.body["cache_control"], gloss.session)
	}

	// Saved without routing, the choice is OpenRouter's again.
	if got := status(t, model(map[string]any{"sort": "", "order": []string{}})); got != 200 {
		t.Fatalf("clear routing: %d", got)
	}
	if saved := decodeJSON[settings](t, e.do(t, c, "GET", "/api/me", nil)).Model.Providers["openrouter"].Routing; saved != nil {
		t.Errorf("cleared routing: %+v", saved)
	}
}

func TestChatValidation(t *testing.T) {
	e := newEnv(t)
	c := e.signIn(t, "a@example.com", false)
	bad := []map[string]any{
		{"selection": "", "messages": []map[string]string{{"role": "user", "content": "q"}}},
		{"selection": "x", "messages": []any{}},
		{"selection": "x", "messages": []map[string]string{{"role": "assistant", "content": "q"}}},
		{"selection": "x", "messages": []map[string]string{{"role": "user", "content": "q"}, {"role": "assistant", "content": "a"}}},
	}
	for _, body := range bad {
		if got := status(t, e.do(t, c, "POST", "/api/chat", body)); got != 400 {
			t.Errorf("%v -> %d, want 400", body, got)
		}
	}
}

func TestLookup(t *testing.T) {
	e := newEnv(t)
	c := e.signIn(t, "a@example.com", false)
	resp := e.do(t, c, "POST", "/api/lookup", map[string]string{"level": "C1", "term": "harbour", "sentence": "Ships harbour here."})
	if resp.StatusCode != 200 {
		t.Fatalf("status %d", resp.StatusCode)
	}
	entry := decodeJSON[struct {
		Lemma, ZH string
		Examples  []struct{ EN, ZH string }
	}](t, resp)
	if entry.Lemma != "harbour" || entry.ZH == "" || len(entry.Examples) == 0 {
		t.Fatalf("entry = %+v", entry)
	}
	if status(t, e.do(t, c, "POST", "/api/lookup", map[string]string{"term": "  "})) != 400 {
		t.Fatal("empty term accepted")
	}
}

// What the model spends on a text (glosses, lookups, Ask AI) adds up on it.
func TestReadLater(t *testing.T) {
	e := newEnv(t)
	a := e.signIn(t, "a@example.com", false)
	b := e.signIn(t, "b@example.com", false)
	book := decodeJSON[store.Book](t, e.do(t, a, "POST", "/api/books", map[string]string{"content": "Notes\n\nSomething to read."}))
	listed := func() store.Book {
		for _, x := range decodeJSON[[]store.Book](t, e.do(t, a, "GET", "/api/books", nil)) {
			if x.ID == book.ID {
				return x
			}
		}
		t.Fatal("book gone")
		return store.Book{}
	}
	if listed().ReadLaterAt != "" {
		t.Fatalf("new text already marked: %q", listed().ReadLaterAt)
	}

	at := time.Now().Add(-time.Hour).UTC().Truncate(time.Second)
	if c := status(t, e.do(t, a, "PUT", "/api/books/"+book.ID+"/later", map[string]any{"later": true, "at": at})); c != 200 {
		t.Fatalf("mark: %d", c)
	}
	got := listed()
	if got.ReadLaterAt != at.Format(time.RFC3339) {
		t.Errorf("readLaterAt = %q, want %q (when it was marked)", got.ReadLaterAt, at.Format(time.RFC3339))
	}
	if got.UpdatedAt != book.UpdatedAt {
		t.Errorf("marking changed updatedAt: %s -> %s", book.UpdatedAt, got.UpdatedAt)
	}

	if c := status(t, e.do(t, b, "PUT", "/api/books/"+book.ID+"/later", map[string]any{"later": false})); c != 404 {
		t.Errorf("someone else's text: %d, want 404", c)
	}
	if listed().ReadLaterAt == "" {
		t.Error("someone else cleared the mark")
	}

	if c := status(t, e.do(t, a, "PUT", "/api/books/"+book.ID+"/later", map[string]any{"later": false})); c != 200 {
		t.Fatalf("clear: %d", c)
	}
	if got := listed().ReadLaterAt; got != "" {
		t.Errorf("cleared, yet readLaterAt = %q", got)
	}
}

func TestTokensCountedPerBook(t *testing.T) {
	e := newEnv(t)
	a := e.signIn(t, "a@example.com", false)
	b := e.signIn(t, "b@example.com", false)
	book := decodeJSON[store.Book](t, e.do(t, a, "POST", "/api/books", map[string]string{"content": "Notes\n\nBy and large, it worked."}))
	type tokens = store.BookTokens
	last := func(events []map[string]any) *tokens {
		done := events[len(events)-1]
		if done["type"] != "done" {
			t.Fatalf("last event %v", done)
		}
		bt, ok := done["bookTokens"].(map[string]any)
		if !ok {
			return nil
		}
		return &tokens{Input: int(bt["input"].(float64)), Cached: int(bt["cached"].(float64)), Output: int(bt["output"].(float64))}
	}
	stored := func() tokens {
		for _, x := range decodeJSON[[]store.Book](t, e.do(t, a, "GET", "/api/books", nil)) {
			if x.ID == book.ID {
				if x.UpdatedAt != book.UpdatedAt {
					t.Errorf("counting tokens changed updatedAt: %s -> %s", book.UpdatedAt, x.UpdatedAt)
				}
				return tokens{Input: x.TokensIn, Cached: x.TokensCached, Output: x.TokensOut}
			}
		}
		t.Fatal("book gone")
		return tokens{}
	}

	got := last(readEvents(t, e.do(t, a, "POST", "/api/annotate", map[string]any{
		"book": book.ID, "level": "B1", "segments": []map[string]string{{"id": "s0", "text": "By and large, extraordinary results take time."}},
	})))
	if got == nil || got.Input == 0 || got.Cached == 0 || got.Output == 0 || *got != stored() {
		t.Fatalf("after annotating: sent %+v, stored %+v", got, stored())
	}
	before := *got

	entry := decodeJSON[struct {
		Lemma      string
		BookTokens *tokens `json:"bookTokens"`
	}](t, e.do(t, a, "POST", "/api/lookup", map[string]string{"book": book.ID, "term": "worked", "sentence": "By and large, it worked."}))
	if entry.Lemma != "worked" || entry.BookTokens == nil || entry.BookTokens.Input <= before.Input || entry.BookTokens.Cached <= before.Cached || *entry.BookTokens != stored() {
		t.Fatalf("after lookup: %+v, stored %+v", entry, stored())
	}
	before = *entry.BookTokens

	got = last(readEvents(t, e.do(t, a, "POST", "/api/chat", map[string]any{
		"book": book.ID, "passage": "By and large, it worked.", "selection": "By and large",
		"messages": []map[string]string{{"role": "user", "content": "意思？"}},
	})))
	if got == nil || got.Output <= before.Output || *got != stored() {
		t.Fatalf("after chat: sent %+v, stored %+v", got, stored())
	}
	before = *got

	// Someone else's text, or none: counted nowhere.
	if got := last(readEvents(t, e.do(t, b, "POST", "/api/annotate", map[string]any{
		"book": book.ID, "segments": []map[string]string{{"id": "s0", "text": "Somebody else entirely."}},
	}))); got != nil {
		t.Errorf("b's annotation reported a's book: %+v", got)
	}
	if got := last(readEvents(t, e.do(t, a, "POST", "/api/annotate", map[string]any{
		"segments": []map[string]string{{"id": "s0", "text": "Without any book at all."}},
	}))); got != nil {
		t.Errorf("no book, yet totals sent: %+v", got)
	}
	if stored() != before {
		t.Errorf("totals moved: %+v -> %+v", before, stored())
	}
}

func TestClipAround(t *testing.T) {
	passage := strings.Repeat("a", 5000) + "TARGET" + strings.Repeat("b", 5000)
	got := clipAround(passage, "TARGET", 1000)
	if !strings.Contains(got, "TARGET") || len([]rune(got)) > 1002 {
		t.Fatalf("clip lost selection or too long: %d", len([]rune(got)))
	}
}

// ---------------------------------------------------------------- imports

func TestImportWebPage(t *testing.T) {
	e := newEnv(t)
	c := e.signIn(t, "w@example.com", false)
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Write([]byte(`<html><head><title>A Quiet Morning</title></head><body><nav>Menu Login</nav><article>
			<h1>A Quiet Morning</h1>
			<p>The street was empty when she stepped outside, and the air still carried the cool smell of last night's rain on the pavement.</p>
			<p>She walked to the bakery on the corner, where the owner was just turning on the lights and stacking fresh loaves in the window.</p>
			<p>It was the kind of morning that made the whole city feel like a small town, if only for an hour or so before the traffic began.</p>
			</article></body></html>`))
	}))
	defer site.Close()

	resp := e.do(t, c, "POST", "/api/books/import/url", map[string]string{"url": site.URL + "/story"})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("import: %d", status(t, resp))
	}
	b := decodeJSON[store.Book](t, resp)
	if b.Title != "A Quiet Morning" || b.Format != "markdown" || b.Words < 50 {
		t.Fatalf("book = %+v", b)
	}
	got := decodeJSON[store.Book](t, e.do(t, c, "GET", "/api/books/"+b.ID, nil))
	if !strings.Contains(got.Content, "the bakery on the corner") || strings.Contains(got.Content, "Login") {
		t.Fatalf("content = %q", got.Content)
	}

	resp = e.do(t, c, "POST", "/api/books/import/url", map[string]string{"url": "not a link at all", "title": "x"})
	if resp.StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("bad link: %d", status(t, resp))
	}
	msg := decodeJSON[map[string]string](t, resp)["error"]
	if !strings.Contains(msg, "web address") && !strings.Contains(msg, "website") {
		t.Fatalf("bad link message = %q", msg)
	}
}

func TestImportPageFromBrowser(t *testing.T) {
	e := newEnv(t)
	c := e.signIn(t, "p@example.com", false)
	page := `<!doctype html><html><head><title>Rain on the Coast | Weekly</title></head><body>
		<nav>Menu Login Subscribe</nav><article><h1>Rain on the Coast</h1>
		<p>The rain arrived in the afternoon, soft at first and then heavy enough to empty the beach of everyone but the gulls.</p>
		<p>Down by the harbour, fishermen pulled their boats higher onto the sand and tied them to the old iron rings in the wall.</p>
		<p>By evening the storm had passed, and the whole town came out to walk along the shining, washed-clean promenade.</p>
		</article><footer>All rights reserved</footer></body></html>`

	resp := e.do(t, c, "POST", "/api/books/import/page", map[string]string{"url": "https://weekly.example/rain", "html": page})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("import: %d", status(t, resp))
	}
	b := decodeJSON[store.Book](t, resp)
	got := decodeJSON[store.Book](t, e.do(t, c, "GET", "/api/books/"+b.ID, nil))
	if !strings.Contains(got.Title, "Rain on the Coast") || got.Format != "markdown" ||
		!strings.Contains(got.Content, "old iron rings") || strings.Contains(got.Content, "Subscribe") {
		t.Fatalf("book = %+v", got)
	}

	// With a selection, only that part is kept, under the page's title.
	resp = e.do(t, c, "POST", "/api/books/import/page", map[string]string{
		"url": "https://weekly.example/rain", "title": "Rain on the Coast | Weekly",
		"selection": "<p>By evening the storm had passed.</p>"})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("selection: %d", status(t, resp))
	}
	b = decodeJSON[store.Book](t, resp)
	got = decodeJSON[store.Book](t, e.do(t, c, "GET", "/api/books/"+b.ID, nil))
	if got.Title != "Rain on the Coast | Weekly" || got.Content != "By evening the storm had passed." {
		t.Fatalf("selection book = %+v", got)
	}

	for name, body := range map[string]map[string]string{
		"no article":  {"url": "https://weekly.example/", "html": "<html><body><nav>Home</nav></body></html>"},
		"bad address": {"url": "file:///etc/passwd", "html": page},
	} {
		if code := status(t, e.do(t, c, "POST", "/api/books/import/page", body)); code != http.StatusUnprocessableEntity {
			t.Errorf("%s: %d", name, code)
		}
	}

	// Other sites can't post pages to the shelf with the reader's cookie.
	req, _ := http.NewRequest("POST", e.srv.URL+"/api/books/import/page", strings.NewReader(`{"url":"https://x.example/","html":"x"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", "https://weekly.example")
	if resp, _ := c.Do(req); status(t, resp) != http.StatusForbidden {
		t.Fatal("cross-site page import accepted")
	}
	if code := status(t, e.do(t, http.DefaultClient, "POST", "/api/books/import/page", map[string]string{"url": "https://weekly.example/", "html": page})); code != http.StatusUnauthorized {
		t.Fatalf("signed out: %d", code)
	}
}

func TestImportEPUB(t *testing.T) {
	e := newEnv(t)
	c := e.signIn(t, "e@example.com", false)
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, body := range map[string]string{
		"META-INF/container.xml": `<container><rootfiles><rootfile full-path="book.opf"/></rootfiles></container>`,
		"book.opf": `<package><metadata><title>Tiny Tales</title></metadata>
			<manifest><item id="a" href="a.xhtml" media-type="application/xhtml+xml"/></manifest>
			<spine><itemref idref="a"/></spine></package>`,
		"a.xhtml": `<html><body><h1>One</h1><p>Once upon a time there was a fox.</p></body></html>`,
	} {
		w, _ := zw.Create(name)
		w.Write([]byte(body))
	}
	zw.Close()

	upload := func(ctype, query string, body []byte) *http.Response {
		req, _ := http.NewRequest("POST", e.srv.URL+"/api/books/import/epub"+query, bytes.NewReader(body))
		req.Header.Set("Content-Type", ctype)
		resp, err := c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}
	resp := upload("application/epub+zip", "", buf.Bytes())
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("upload: %d", status(t, resp))
	}
	b := decodeJSON[store.Book](t, resp)
	if b.Title != "Tiny Tales" || b.Format != "markdown" {
		t.Fatalf("book = %+v", b)
	}
	b = decodeJSON[store.Book](t, upload("application/epub+zip", "?title=My+Copy", buf.Bytes()))
	if b.Title != "My Copy" {
		t.Fatalf("title override = %q", b.Title)
	}
	if got := status(t, upload("application/epub+zip", "", []byte("not a zip"))); got != http.StatusUnprocessableEntity {
		t.Fatalf("junk upload: %d", got)
	}
	// Form encodings (what a cross-site form could send) are still refused.
	if got := status(t, upload("multipart/form-data; boundary=x", "", buf.Bytes())); got != http.StatusUnsupportedMediaType {
		t.Fatalf("multipart upload: %d", got)
	}
	// The EPUB content type is only accepted on the upload route.
	req, _ := http.NewRequest("POST", e.srv.URL+"/api/books", strings.NewReader("{}"))
	req.Header.Set("Content-Type", "application/epub+zip")
	resp, _ = c.Do(req)
	if status(t, resp) != http.StatusUnsupportedMediaType {
		t.Fatal("epub content type accepted elsewhere")
	}
	// Signed-out uploads are refused.
	req, _ = http.NewRequest("POST", e.srv.URL+"/api/books/import/epub", bytes.NewReader(buf.Bytes()))
	req.Header.Set("Content-Type", "application/epub+zip")
	resp, _ = http.DefaultClient.Do(req)
	if status(t, resp) != http.StatusUnauthorized {
		t.Fatal("anonymous upload accepted")
	}
}

func TestPastedMarkdownDetected(t *testing.T) {
	e := newEnv(t)
	c := e.signIn(t, "m@example.com", false)
	b := decodeJSON[store.Book](t, e.do(t, c, "POST", "/api/books", map[string]string{"content": "# Notes\n\nSome text.", "format": "auto"}))
	if b.Format != "markdown" {
		t.Fatalf("format = %q", b.Format)
	}
	b = decodeJSON[store.Book](t, e.do(t, c, "PUT", "/api/books/"+b.ID, map[string]string{"content": "Plain words now."}))
	if b.Format != "markdown" {
		t.Fatalf("edit without a format changed it to %q", b.Format)
	}
	b = decodeJSON[store.Book](t, e.do(t, c, "PUT", "/api/books/"+b.ID, map[string]string{"content": "Plain words now.", "format": "text"}))
	if b.Format != "text" {
		t.Fatalf("explicit format ignored: %q", b.Format)
	}
}

// ---------------------------------------------------------------- agent API

func TestAgentAPI(t *testing.T) {
	e := newEnv(t)
	c := e.signIn(t, "agent@example.com", false)
	other := e.signIn(t, "other@example.com", false)

	created := decodeJSON[struct {
		Token string           `json:"token"`
		Info  store.AgentToken `json:"info"`
	}](t, e.do(t, c, "POST", "/api/me/tokens", map[string]string{"name": "Claude Code"}))
	if !strings.HasPrefix(created.Token, "llat_") || created.Info.Name != "Claude Code" {
		t.Fatalf("created = %+v", created)
	}
	list := decodeJSON[[]map[string]any](t, e.do(t, c, "GET", "/api/me/tokens", nil))
	if len(list) != 1 || list[0]["token"] != nil {
		t.Fatalf("token list = %+v (the token itself must never be listed)", list)
	}

	agent := func(method, path, ctype, token string, body string) *http.Response {
		req, _ := http.NewRequest(method, e.srv.URL+path, strings.NewReader(body))
		if ctype != "" {
			req.Header.Set("Content-Type", ctype)
		}
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		resp, err := http.DefaultClient.Do(req) // no cookies: a script, not a browser
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}

	who := decodeJSON[map[string]any](t, agent("GET", "/api/agent/whoami", "", created.Token, ""))
	if who["user"] != "agent@example.com" {
		t.Fatalf("whoami = %+v", who)
	}

	// Raw Markdown.
	resp := agent("POST", "/api/agent/texts?title=Phrasal+Verbs", "text/markdown", created.Token, "# Phrasal verbs\n\n- **give up**: stop trying\n- **look into**: investigate\n")
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("upload: %d", status(t, resp))
	}
	up := decodeJSON[map[string]any](t, resp)
	if up["title"] != "Phrasal Verbs" || up["format"] != "markdown" || !strings.HasPrefix(up["url"].(string), e.srv.URL+"/#/read/") {
		t.Fatalf("upload = %+v", up)
	}
	// JSON.
	up = decodeJSON[map[string]any](t, agent("POST", "/api/agent/texts", "application/json", created.Token, `{"markdown": "## Hello\n\nA short reply."}`))
	if up["title"] != "Hello" {
		t.Fatalf("json upload = %+v", up)
	}
	// Both are on the owner's shelf, not anyone else's.
	if books := decodeJSON[[]store.Book](t, e.do(t, c, "GET", "/api/books", nil)); len(books) != 2 {
		t.Fatalf("owner has %d books", len(books))
	}
	if books := decodeJSON[[]store.Book](t, e.do(t, other, "GET", "/api/books", nil)); len(books) != 0 {
		t.Fatal("another user sees the agent's texts")
	}

	// Refusals.
	for name, tc := range map[string]struct {
		resp *http.Response
		want int
	}{
		"no token":         {agent("POST", "/api/agent/texts", "text/markdown", "", "x"), 401},
		"wrong token":      {agent("POST", "/api/agent/texts", "text/markdown", "llat_nope", "x"), 401},
		"empty text":       {agent("POST", "/api/agent/texts", "text/markdown", created.Token, "  "), 400},
		"unsupported type": {agent("POST", "/api/agent/texts", "image/png", created.Token, "x"), 415},
		"token elsewhere":  {agent("GET", "/api/books", "", created.Token, ""), 401},
		"cookie on agent":  {e.do(t, c, "POST", "/api/agent/texts", map[string]string{"markdown": "x"}), 401},
	} {
		if got := status(t, tc.resp); got != tc.want {
			t.Errorf("%s: %d, want %d", name, got, tc.want)
		}
	}

	// Adding more to an agent's text: listed, appended after a --- line, same id.
	mine := decodeJSON[store.Book](t, e.do(t, c, "POST", "/api/books", map[string]string{"title": "My Notes", "content": "My own words."}))
	texts := decodeJSON[[]map[string]any](t, agent("GET", "/api/agent/texts", "", created.Token, ""))
	byTitle := map[any]map[string]any{}
	for _, x := range texts {
		byTitle[x["title"]] = x
	}
	if len(texts) != 2 || byTitle["Hello"] == nil || byTitle["Phrasal Verbs"] == nil || texts[0]["url"] == nil {
		t.Fatalf("agent texts = %+v (the user's own text must not be listed)", texts)
	}
	pv := byTitle["Phrasal Verbs"]["id"].(string)
	resp = agent("POST", "/api/agent/texts/"+pv+"/append?title=Ignored", "text/markdown", created.Token, "## More verbs\n\n- **put off**: delay\n")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("append: %d", status(t, resp))
	}
	if up = decodeJSON[map[string]any](t, resp); up["id"] != pv || up["title"] != "Phrasal Verbs" {
		t.Fatalf("append = %+v", up)
	}
	up = decodeJSON[map[string]any](t, agent("POST", "/api/agent/texts/"+pv+"/append", "application/json", created.Token, `{"markdown": "One more line."}`))
	book := decodeJSON[store.Book](t, e.do(t, c, "GET", "/api/books/"+pv, nil))
	if want := "investigate\n\n---\n\n## More verbs\n\n- **put off**: delay\n\n---\n\nOne more line."; !strings.HasSuffix(book.Content, want) {
		t.Fatalf("appended content = %q", book.Content)
	}
	otherTok := decodeJSON[struct {
		Token string `json:"token"`
	}](t, e.do(t, other, "POST", "/api/me/tokens", map[string]string{"name": "Other"})).Token
	if texts = decodeJSON[[]map[string]any](t, agent("GET", "/api/agent/texts", "", otherTok, "")); len(texts) != 0 {
		t.Fatalf("another user's agent sees %+v", texts)
	}
	for name, tc := range map[string]struct {
		resp *http.Response
		want int
	}{
		"the user's own text":  {agent("POST", "/api/agent/texts/"+mine.ID+"/append", "text/markdown", created.Token, "x"), 404},
		"another user's agent": {agent("POST", "/api/agent/texts/"+pv+"/append", "text/markdown", otherTok, "x"), 404},
		"no such text":         {agent("POST", "/api/agent/texts/nope/append", "text/markdown", created.Token, "x"), 404},
		"empty addition":       {agent("POST", "/api/agent/texts/"+pv+"/append", "text/markdown", created.Token, " "), 400},
		"no token":             {agent("POST", "/api/agent/texts/"+pv+"/append", "text/markdown", "", "x"), 401},
		"no token, list":       {agent("GET", "/api/agent/texts", "", "", ""), 401},
		"cookie on append":     {e.do(t, c, "POST", "/api/agent/texts/"+pv+"/append", map[string]string{"markdown": "x"}), 401},
		"too long together":    {agent("POST", "/api/agent/texts/"+pv+"/append", "text/markdown", created.Token, strings.Repeat("x", store.MaxBookChars)), 413},
	} {
		if got := status(t, tc.resp); got != tc.want {
			t.Errorf("%s: %d, want %d", name, got, tc.want)
		}
	}

	// Reading and rewriting an agent's text: same id and link, a title renames it.
	got := decodeJSON[map[string]any](t, agent("GET", "/api/agent/texts/"+pv, "", created.Token, ""))
	if got["id"] != pv || !strings.HasSuffix(got["markdown"].(string), "One more line.") || got["url"] == nil {
		t.Fatalf("get = %+v", got)
	}
	req, _ := http.NewRequest("GET", e.srv.URL+"/api/agent/texts/"+pv, nil)
	req.Header.Set("Authorization", "Bearer "+created.Token)
	req.Header.Set("Accept", "text/markdown")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/markdown") || string(raw) != got["markdown"] {
		t.Fatalf("markdown = %q (%s)", raw, resp.Header.Get("Content-Type"))
	}
	resp = agent("PUT", "/api/agent/texts/"+pv, "text/markdown", created.Token, "# Phrasal verbs\n\n- **give up**: stop trying\n")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("replace: %d", status(t, resp))
	}
	if up = decodeJSON[map[string]any](t, resp); up["id"] != pv || up["title"] != "Phrasal Verbs" || up["url"] != got["url"] {
		t.Fatalf("replace = %+v", up)
	}
	if book := decodeJSON[store.Book](t, e.do(t, c, "GET", "/api/books/"+pv, nil)); book.Content != "# Phrasal verbs\n\n- **give up**: stop trying\n" {
		t.Fatalf("replaced content = %q", book.Content)
	}
	up = decodeJSON[map[string]any](t, agent("PUT", "/api/agent/texts/"+pv, "application/json", created.Token, `{"title": "Verbs", "markdown": "Short now."}`))
	if up["title"] != "Verbs" {
		t.Fatalf("rename = %+v", up)
	}
	for name, tc := range map[string]struct {
		resp *http.Response
		want int
	}{
		"get the user's own text":     {agent("GET", "/api/agent/texts/"+mine.ID, "", created.Token, ""), 404},
		"replace the user's own text": {agent("PUT", "/api/agent/texts/"+mine.ID, "text/markdown", created.Token, "x"), 404},
		"another user's agent, get":   {agent("GET", "/api/agent/texts/"+pv, "", otherTok, ""), 404},
		"another user's agent, put":   {agent("PUT", "/api/agent/texts/"+pv, "text/markdown", otherTok, "x"), 404},
		"empty rewrite":               {agent("PUT", "/api/agent/texts/"+pv, "text/markdown", created.Token, " "), 400},
		"no token, get":               {agent("GET", "/api/agent/texts/"+pv, "", "", ""), 401},
		"cookie on get":               {e.do(t, c, "GET", "/api/agent/texts/"+pv, nil), 401},
		"cookie on put":               {e.do(t, c, "PUT", "/api/agent/texts/"+pv, map[string]string{"markdown": "x"}), 401},
		"too long":                    {agent("PUT", "/api/agent/texts/"+pv, "text/markdown", created.Token, strings.Repeat("x", store.MaxBookChars+1)), 413},
	} {
		if got := status(t, tc.resp); got != tc.want {
			t.Errorf("%s: %d, want %d", name, got, tc.want)
		}
	}
	if book := decodeJSON[store.Book](t, e.do(t, c, "GET", "/api/books/"+mine.ID, nil)); book.Content != "My own words." {
		t.Fatalf("the user's own text changed: %q", book.Content)
	}

	// Revoking stops it working; another user can't revoke it.
	id := strconv.FormatInt(created.Info.ID, 10)
	if status(t, e.do(t, other, "DELETE", "/api/me/tokens/"+id, nil)) != 404 {
		t.Fatal("another user revoked the token")
	}
	if status(t, e.do(t, c, "DELETE", "/api/me/tokens/"+id, nil)) != 200 {
		t.Fatal("revoke failed")
	}
	if status(t, agent("GET", "/api/agent/whoami", "", created.Token, "")) != 401 {
		t.Fatal("revoked token still works")
	}
}

func TestBookTTL(t *testing.T) {
	e := newEnv(t)
	c := e.signIn(t, "ttl@example.com", false)
	days := func(b store.Book) float64 {
		if b.ExpiresAt == "" {
			return 0
		}
		at, err := time.Parse(time.RFC3339, b.ExpiresAt)
		if err != nil {
			t.Fatal(err)
		}
		return math.Round(time.Until(at).Hours() / 24)
	}

	b := decodeJSON[store.Book](t, e.do(t, c, "POST", "/api/books", map[string]any{"content": "Forever."}))
	if b.ExpiresAt != "" {
		t.Fatalf("new text expires: %q", b.ExpiresAt)
	}
	b = decodeJSON[store.Book](t, e.do(t, c, "POST", "/api/books", map[string]any{"content": "A week.", "ttlDays": 7}))
	if days(b) != 7 {
		t.Fatalf("ttlDays 7 → %v days", days(b))
	}
	// Editing without ttlDays keeps it; with it, changes it.
	b = decodeJSON[store.Book](t, e.do(t, c, "PUT", "/api/books/"+b.ID, map[string]any{"content": "A week, edited."}))
	if days(b) != 7 {
		t.Fatalf("edit dropped the ttl: %q", b.ExpiresAt)
	}
	b = decodeJSON[store.Book](t, e.do(t, c, "PUT", "/api/books/"+b.ID, map[string]any{"content": "Kept.", "ttlDays": 0}))
	if b.ExpiresAt != "" {
		t.Fatalf("ttlDays 0 should keep it: %q", b.ExpiresAt)
	}
	b = decodeJSON[store.Book](t, e.do(t, c, "PUT", "/api/books/"+b.ID, map[string]any{"content": "Kept.", "ttlDays": 365}))
	if days(b) != 365 {
		t.Fatalf("ttlDays 365 → %v", days(b))
	}
	for name, body := range map[string]map[string]any{
		"negative": {"content": "x", "ttlDays": -1},
		"too long": {"content": "x", "ttlDays": 3651},
	} {
		if got := status(t, e.do(t, c, "POST", "/api/books", body)); got != 400 {
			t.Errorf("%s: %d, want 400", name, got)
		}
	}

	// Agents: 30 days unless they ask otherwise.
	tok := decodeJSON[struct {
		Token string `json:"token"`
	}](t, e.do(t, c, "POST", "/api/me/tokens", map[string]string{"name": "A"})).Token
	agent := func(path, body string) store.Book {
		req, _ := http.NewRequest("POST", e.srv.URL+path, strings.NewReader(body))
		req.Header.Set("Content-Type", "text/markdown")
		req.Header.Set("Authorization", "Bearer "+tok)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return decodeJSON[store.Book](t, resp)
	}
	if b = agent("/api/agent/texts", "# Agent"); days(b) != 30 {
		t.Fatalf("agent text: %v days", days(b))
	}
	if b = agent("/api/agent/texts?ttlDays=0", "# Kept"); b.ExpiresAt != "" {
		t.Fatalf("agent ttlDays=0: %q", b.ExpiresAt)
	}
	if b = agent("/api/agent/texts?ttlDays=3", "# Short"); days(b) != 3 {
		t.Fatalf("agent ttlDays=3: %v", days(b))
	}
	if b = agent("/api/agent/texts/"+b.ID+"/append", "More."); days(b) != 30 {
		t.Fatalf("adding should renew to 30 days: %v", days(b))
	}
}

func TestSkillDownload(t *testing.T) {
	e := newEnv(t)
	resp := e.do(t, e.client(), "GET", "/skills/lingolens.zip", nil)
	if resp.StatusCode != 200 || resp.Header.Get("Content-Type") != "application/zip" {
		t.Fatalf("skill zip: %d %s", status(t, resp), resp.Header.Get("Content-Type"))
	}
	data, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	found := map[string]bool{}
	for _, f := range zr.File {
		found[f.Name] = true
		if f.Name == "lingolens/scripts/upload.sh" && f.Mode()&0o111 == 0 {
			t.Error("upload.sh is not executable")
		}
	}
	if !found["lingolens/SKILL.md"] || !found["lingolens/scripts/upload.sh"] {
		t.Fatalf("zip contents: %v", found)
	}
	if status(t, e.do(t, e.client(), "GET", "/skills/other.zip", nil)) != 404 {
		t.Fatal("unknown skill served")
	}
}

// Syncing offline changes: a retried create returns the first book, and a late
// reading position doesn't overwrite newer reading.
func TestOfflineSync(t *testing.T) {
	e := newEnv(t)
	c := e.signIn(t, "o@example.com", false)
	other := e.signIn(t, "p@example.com", false)
	body := map[string]string{"title": "On the Train", "content": "Written offline.", "clientRef": "local-abc123"}
	first := decodeJSON[store.Book](t, e.do(t, c, "POST", "/api/books", body))
	again := decodeJSON[store.Book](t, e.do(t, c, "POST", "/api/books", body))
	if again.ID != first.ID {
		t.Fatalf("retried create made a second book: %s, %s", first.ID, again.ID)
	}
	if books := decodeJSON[[]store.Book](t, e.do(t, c, "GET", "/api/books", nil)); len(books) != 1 {
		t.Fatalf("shelf has %d books", len(books))
	}
	theirs := decodeJSON[store.Book](t, e.do(t, other, "POST", "/api/books", body))
	if theirs.ID == first.ID {
		t.Fatal("another user's ref returned this user's book")
	}

	path := "/api/books/" + first.ID + "/progress"
	e.do(t, c, "PUT", path, map[string]any{"pos": .5, "progress": .5}).Body.Close()
	old := time.Now().Add(-2 * time.Hour).UTC().Format(time.RFC3339)
	resp := e.do(t, c, "PUT", path, map[string]any{"pos": .9, "progress": .9, "at": old})
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("progress with at: %d", resp.StatusCode)
	}
	got := decodeJSON[store.Book](t, e.do(t, c, "GET", "/api/books/"+first.ID, nil))
	if got.Progress != .9 || got.Pos != .5 {
		t.Fatalf("late sync: progress %v pos %v", got.Progress, got.Pos)
	}
}

func TestChatHistory(t *testing.T) {
	e := newEnv(t)
	a := e.signIn(t, "a@example.com", false)
	b := e.signIn(t, "b@example.com", false)
	book := decodeJSON[map[string]any](t, e.do(t, a, "POST", "/api/books", map[string]string{"title": "Habits", "content": "Small habits compound over time."}))
	turn := []map[string]string{{"role": "user", "content": "Translate this"}, {"role": "assistant", "content": "习惯会累积。"}}
	save := map[string]any{"bookId": book["id"], "selection": "compound", "passage": "Small habits compound over time.", "messages": turn}

	c := decodeJSON[map[string]any](t, e.do(t, a, "PUT", "/api/chats/abcd1234", save))
	if c["bookTitle"] != "Habits" || c["question"] != "Translate this" || c["messages"] != nil {
		t.Fatalf("saved: %v", c)
	}
	list := decodeJSON[[]map[string]any](t, e.do(t, a, "GET", "/api/chats?book="+book["id"].(string), nil))
	if len(list) != 1 || list[0]["id"] != "abcd1234" {
		t.Fatalf("list: %v", list)
	}
	full := decodeJSON[map[string]any](t, e.do(t, a, "GET", "/api/chats/abcd1234", nil))
	if msgs, _ := full["messages"].([]any); len(msgs) != 2 || full["passage"] == "" {
		t.Fatalf("get: %v", full)
	}
	if got := status(t, e.do(t, b, "GET", "/api/chats/abcd1234", nil)); got != 404 {
		t.Fatalf("another account read the chat: %d", got)
	}
	if got := status(t, e.do(t, b, "DELETE", "/api/chats/abcd1234", nil)); got != 404 {
		t.Fatalf("another account deleted the chat: %d", got)
	}

	bad := []struct {
		id   string
		body map[string]any
	}{
		{"short", save},
		{"abcd1234", map[string]any{"selection": "x", "messages": turn[:1]}},                              // no answer yet
		{"abcd1234", map[string]any{"selection": "", "messages": turn}},                                   // no selection
		{"abcd1234", map[string]any{"selection": "x", "messages": []map[string]string{turn[1], turn[0]}}}, // wrong order
	}
	for _, tc := range bad {
		if got := status(t, e.do(t, a, "PUT", "/api/chats/"+tc.id, tc.body)); got != 400 {
			t.Errorf("PUT %s %v: %d, want 400", tc.id, tc.body, got)
		}
	}
	if got := status(t, e.do(t, a, "DELETE", "/api/chats/abcd1234", nil)); got != 200 {
		t.Fatalf("delete: %d", got)
	}
	if list := decodeJSON[[]map[string]any](t, e.do(t, a, "GET", "/api/chats", nil)); len(list) != 0 {
		t.Fatalf("after delete: %v", list)
	}
}

// lockedBuffer is a log the server writes while the test reads it.
type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// A model call that fails is in the server's log with why, for its admin to
// read, but not the key or the text being read.
func TestModelErrorsLogged(t *testing.T) {
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusTooManyRequests)
		io.WriteString(w, `{"error":{"message":"Slow down"}}`)
	}))
	defer model.Close()
	var log lockedBuffer
	var srv *Server
	e := newEnv(t, func(s *Server) {
		srv = s
		s.http = &http.Client{}
		s.opts.Logger = slog.New(slog.NewTextHandler(&log, nil))
	})
	c := e.signIn(t, "a@example.com", false)
	status(t, e.do(t, c, "PUT", "/api/me/model", map[string]any{
		"preset": "custom", "kind": "openai", "base_url": model.URL + "/v1", "model": "tiny-model", "api_key": "sk-secret-key",
	}))
	readEvents(t, e.do(t, c, "POST", "/api/annotate", map[string]any{
		"segments": []map[string]string{{"id": "s0", "text": "Private reading matter here."}},
	}))
	readEvents(t, e.do(t, c, "POST", "/api/chat", map[string]any{
		"passage": "Private reading matter here.", "selection": "matter",
		"messages": []map[string]string{{"role": "user", "content": "意思？"}},
	}))
	// Through OpenRouter: which providers it was told to try, too.
	req := httptest.NewRequestWithContext(context.WithValue(t.Context(), userKey, &store.User{ID: 7}), "POST", "/api/annotate", nil)
	srv.logModelError(req, "routed", provider.Config{Kind: "openai", BaseURL: "https://openrouter.ai/api/v1", Model: "m",
		Routing: &provider.Routing{Order: []string{"google-vertex"}, Ignore: []string{"meta"}}}, 503, "down")
	got := log.String()
	for _, want := range []string{`msg="glosses failed"`, `msg="Ask AI failed"`, "order=google-vertex ignore=meta", "host=openrouter.ai", "model=tiny-model", "status=429", "Slow down", "paragraphs=1", "host=127.0.0.1"} {
		if !strings.Contains(got, want) {
			t.Errorf("log lacks %q:\n%s", want, got)
		}
	}
	for _, never := range []string{"sk-secret-key", "Private reading", "意思"} {
		if strings.Contains(got, never) {
			t.Errorf("log has %q:\n%s", never, got)
		}
	}
}

// A model slow over its first answer: the stream starts at once and carries
// blank lines meanwhile, so no proxy in between gives up on the silence. A
// browser that hangs up anyway is logged, as the browser shows a failure.
func TestSlowModelKeepsStreamAlive(t *testing.T) {
	release := make(chan struct{})
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer model.Close()
	defer close(release)
	old := keepAliveEvery
	keepAliveEvery = 20 * time.Millisecond
	defer func() { keepAliveEvery = old }()
	var log lockedBuffer
	e := newEnv(t, func(s *Server) {
		s.http = &http.Client{}
		s.opts.Logger = slog.New(slog.NewTextHandler(&log, nil))
	})
	c := e.signIn(t, "a@example.com", false)
	status(t, e.do(t, c, "PUT", "/api/me/model", map[string]any{
		"preset": "custom", "kind": "openai", "base_url": model.URL + "/v1", "model": "slow-model", "api_key": "sk-k",
	}))
	ctx, cancel := context.WithCancel(t.Context())
	body, _ := json.Marshal(map[string]any{"segments": []map[string]string{{"id": "s0", "text": "Some words to gloss."}}})
	req, _ := http.NewRequestWithContext(ctx, "POST", e.srv.URL+"/api/annotate", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.Do(req) // answers while the model still thinks
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != 200 || !strings.HasPrefix(resp.Header.Get("Content-Type"), "application/x-ndjson") {
		t.Fatalf("status %d, type %q", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	buf := make([]byte, 3)
	if _, err := io.ReadFull(resp.Body, buf); err != nil || string(buf) != "\n\n\n" {
		t.Fatalf("read %q, %v; want blank lines", buf, err)
	}
	cancel()
	resp.Body.Close()
	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(log.String(), "glosses abandoned") && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	got := log.String()
	for _, want := range []string{`msg="glosses abandoned: the browser hung up"`, "model=slow-model", "after=", "paragraphs=1"} {
		if !strings.Contains(got, want) {
			t.Errorf("log lacks %q:\n%s", want, got)
		}
	}
}

// Saved models: added, edited, switched and deleted, each with its own key,
// which never comes back; only their owner reaches them.
func TestSavedModelsAPI(t *testing.T) {
	e := newEnv(t)
	a := e.signIn(t, "a@example.com", false) // with the fake model saved
	b := e.signIn(t, "b@example.com", false)
	type settings struct {
		Active    string
		Saved     string
		Providers map[string]map[string]any
		HasKey    map[string]bool `json:"has_key"`
	}
	or := "https://openrouter.ai/api/v1"
	add := func(body map[string]any) (settings, *http.Response) {
		resp := e.do(t, a, "POST", "/api/me/models", body)
		if resp.StatusCode != 200 {
			return settings{}, resp
		}
		return decodeJSON[settings](t, resp), resp
	}
	first, _ := add(map[string]any{"preset": "openrouter", "kind": "openai", "base_url": or, "model": "x:free", "api_key": "sk-free-key",
		"routing": map[string]any{"order": []string{"google-vertex"}, "ignore": []string{"meta"}}})
	free := first.Saved
	ms, _ := add(map[string]any{"preset": "openrouter", "name": "  Paid   one ", "kind": "openai", "base_url": or, "model": "x", "api_key": "sk-paid-key"})
	paid := ms.Saved
	// Saving another leaves the default (the fake model) as it was.
	if free == "" || paid == "" || free == paid || ms.Active != "fake" || len(ms.Providers) != 3 || !ms.HasKey[free] || !ms.HasKey[paid] {
		t.Fatalf("added: %+v", ms)
	}
	if ms.Providers[paid]["name"] != "Paid one" || ms.Providers[free]["preset"] != "openrouter" || ms.Providers[free]["routing"] == nil {
		t.Fatalf("confs: %+v", ms.Providers)
	}

	use := func(c *http.Client, id string) int {
		return status(t, e.do(t, c, "PUT", "/api/me/models/active", map[string]string{"id": id}))
	}
	if got := use(a, free); got != 200 {
		t.Fatalf("use: %d", got)
	}
	me := decodeJSON[struct{ Model settings }](t, e.do(t, a, "GET", "/api/me", nil))
	if me.Model.Active != free {
		t.Fatalf("in use: %q", me.Model.Active)
	}
	resp := e.do(t, a, "PUT", "/api/me/models/"+paid, map[string]any{"preset": "openrouter", "kind": "openai", "base_url": or, "model": "x-2"})
	ms = decodeJSON[settings](t, resp)
	if ms.Active != free || ms.Providers[paid]["model"] != "x-2" || !ms.HasKey[paid] {
		t.Fatalf("edited: %+v", ms)
	}
	if got := status(t, e.do(t, a, "PUT", "/api/me/models/"+paid, map[string]any{"preset": "openrouter", "kind": "openai", "base_url": "https://elsewhere.example/v1", "model": "x"})); got != 400 {
		t.Errorf("key sent to a new address: %d", got)
	}
	if _, r := add(map[string]any{"preset": "openrouter", "name": strings.Repeat("n", 61), "kind": "openai", "model": "x"}); r.StatusCode != 400 {
		t.Errorf("long name: %d", r.StatusCode)
	}
	if _, r := add(map[string]any{"preset": "../etc", "kind": "openai", "model": "x"}); r.StatusCode != 400 {
		t.Errorf("bad preset: %d", r.StatusCode)
	}

	// Another account reaches none of them.
	if got := use(b, free); got != 404 {
		t.Errorf("b used a's model: %d", got)
	}
	if got := status(t, e.do(t, b, "DELETE", "/api/me/models/"+free, nil)); got != 404 {
		t.Errorf("b deleted a's model: %d", got)
	}
	if got := status(t, e.do(t, b, "PUT", "/api/me/models/"+free, map[string]any{"preset": "openrouter", "kind": "openai", "model": "x"})); got != 404 {
		t.Errorf("b edited a's model: %d", got)
	}

	// Deleting the default makes the first saved the default (the fake
	// model, saved at sign-in).
	use(a, paid)
	ms = decodeJSON[settings](t, e.do(t, a, "DELETE", "/api/me/models/"+paid, nil))
	if ms.Active != "fake" || len(ms.Providers) != 2 {
		t.Fatalf("deleted: %+v", ms)
	}
	raw, _ := io.ReadAll(e.do(t, a, "GET", "/api/me", nil).Body)
	if strings.Contains(string(raw), "sk-free-key") || strings.Contains(string(raw), "sk-paid-key") {
		t.Fatalf("a key came back: %s", raw)
	}
	// The way from before still saves the preset's own model.
	ms = decodeJSON[settings](t, e.do(t, a, "PUT", "/api/me/model", map[string]any{"preset": "deepseek", "kind": "openai", "base_url": "https://api.deepseek.com/v1", "model": "deepseek-chat"}))
	if ms.Active != "deepseek" || ms.Providers["deepseek"]["preset"] != "deepseek" || len(ms.Providers) != 3 {
		t.Fatalf("by preset: %+v", ms)
	}
}

// Ask AI answers with the saved model it's given, or the default; never with
// another account's.
func TestChatWithChosenModel(t *testing.T) {
	var mu sync.Mutex
	var asked []string
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct{ Model string }
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		asked = append(asked, body.Model)
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"Hi\"}}]}\n\ndata: [DONE]\n\n")
	}))
	defer model.Close()
	e := newEnv(t, func(s *Server) { s.http = &http.Client{} })
	a := e.signIn(t, "a@example.com", false) // the fake model is the default
	b := e.signIn(t, "b@example.com", false)
	other := decodeJSON[struct{ Saved string }](t, e.do(t, a, "POST", "/api/me/models", map[string]any{
		"preset": "custom", "kind": "openai", "base_url": model.URL + "/v1", "model": "chosen-model",
	})).Saved
	chat := func(c *http.Client, id string) []map[string]any {
		return readEvents(t, e.do(t, c, "POST", "/api/chat", map[string]any{
			"model": id, "passage": "By and large.", "selection": "By and large",
			"messages": []map[string]string{{"role": "user", "content": "?"}},
		}))
	}
	chat(a, "")
	chat(a, other)
	mu.Lock()
	got := strings.Join(asked, ",")
	mu.Unlock()
	if got != "chosen-model" {
		t.Fatalf("models asked: %q (the default is the fake one)", got)
	}
	if got := status(t, e.do(t, b, "POST", "/api/chat", map[string]any{
		"model": other, "passage": "By and large.", "selection": "By and large",
		"messages": []map[string]string{{"role": "user", "content": "?"}},
	})); got != 404 {
		t.Errorf("b chatted with a's model: %d", got)
	}
}
