package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestExtractJSON(t *testing.T) {
	for _, in := range []string{
		`{"a":1}`,
		"```json\n{\"a\":1}\n```",
		"Sure! Here you go:\n{\"a\":1}\nHope that helps.",
	} {
		out, err := ExtractJSON(in)
		if err != nil || string(out) != `{"a":1}` {
			t.Errorf("ExtractJSON(%q) = %q, %v", in, out, err)
		}
	}
	if _, err := ExtractJSON("no json here"); err == nil {
		t.Error("expected error")
	}
}

func TestNewValidation(t *testing.T) {
	if _, err := New(Config{Kind: "anthropic"}, false, nil); err == nil {
		t.Error("anthropic without key should fail")
	}
	if _, err := New(Config{Kind: "openai"}, false, nil); err == nil {
		t.Error("openai without model should fail")
	}
	if _, err := New(Config{Kind: "fake"}, false, nil); err == nil {
		t.Error("fake must be disabled unless allowed")
	}
}

func TestOpenAICompleteJSONFallsBackWithoutJSONMode(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.URL.Path != "/v1/chat/completions" || r.Header.Get("Authorization") != "Bearer sk-test" {
			t.Errorf("bad request: %s %q", r.URL.Path, r.Header.Get("Authorization"))
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if _, ok := body["response_format"]; ok {
			w.WriteHeader(400)
			fmt.Fprint(w, `{"error":{"message":"response_format is not supported"}}`)
			return
		}
		fmt.Fprint(w, `{"choices":[{"message":{"content":"`+"```json\\n{\\\"segments\\\":[]}\\n```"+`"}}]}`)
	}))
	defer srv.Close()

	c, err := New(Config{Kind: "openai", BaseURL: srv.URL + "/v1/", APIKey: "sk-test", Model: "m"}, false, srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	out, err := c.CompleteJSON(context.Background(), "sys", "user", nil)
	if err != nil || string(out) != `{"segments":[]}` || calls != 2 {
		t.Fatalf("out=%s err=%v calls=%d", out, err, calls)
	}
}

func TestOpenAIErrors(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(401)
		fmt.Fprint(w, `{"error":"invalid key"}`)
	}))
	defer srv.Close()
	c, _ := New(Config{Kind: "openai", BaseURL: srv.URL, Model: "m"}, false, srv.Client())
	_, err := c.CompleteJSON(context.Background(), "s", "u", nil)
	var le *Error
	if !errors.As(err, &le) || le.Status != 401 {
		t.Fatalf("want 401 provider.Error, got %v", err)
	}
}

func TestOpenAIStreamChat(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Stream   bool      `json:"stream"`
			Messages []Message `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		if !body.Stream || len(body.Messages) != 2 || body.Messages[0].Role != "system" {
			t.Errorf("bad body: %+v", body)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		for _, part := range []string{"你好", "，", "world"} {
			fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":%q}}]}\n\n", part)
		}
		fmt.Fprint(w, ": keep-alive\n\ndata: {\"choices\":[{\"delta\":{}}]}\n\ndata: [DONE]\n\n")
	}))
	defer srv.Close()
	c, _ := New(Config{Kind: "openai", BaseURL: srv.URL, Model: "m"}, false, srv.Client())
	var sb strings.Builder
	err := c.StreamChat(context.Background(), "sys", []Message{{Role: "user", Content: "hi"}}, func(s string) error {
		sb.WriteString(s)
		return nil
	})
	if err != nil || sb.String() != "你好，world" {
		t.Fatalf("got %q, %v", sb.String(), err)
	}
}

// An error partway through the stream (as OpenRouter sends one) names the
// provider behind the model when it's given, and keeps what came before.
func TestOpenAIStreamError(t *testing.T) {
	for _, tc := range []struct{ chunk, want string }{
		{`{"error":{"code":502,"message":"Upstream broke","metadata":{"provider_name":"Google"}},"choices":[{"delta":{"content":""},"finish_reason":"error"}]}`,
			"Provider error (Google, partway through the answer): Upstream broke"},
		{`{"error":{"message":"Upstream broke"}}`, "Provider error (partway through the answer): Upstream broke"},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"Hi\"}}]}\n\n")
			fmt.Fprintf(w, "data: %s\n\n", tc.chunk)
		}))
		c, _ := New(Config{Kind: "openai", BaseURL: srv.URL, Model: "m"}, false, srv.Client())
		var sb strings.Builder
		err := c.StreamChat(context.Background(), "sys", []Message{{Role: "user", Content: "hi"}}, func(s string) error {
			sb.WriteString(s)
			return nil
		})
		srv.Close()
		if err == nil || err.Error() != tc.want || sb.String() != "Hi" {
			t.Errorf("got %q, %v; want %q", sb.String(), err, tc.want)
		}
	}
}

func TestAnthropicRequestShape(t *testing.T) {
	var got map[string]any
	var beta string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &got)
		beta = r.Header.Get("anthropic-beta")
		if r.Header.Get("x-api-key") != "sk-ant-test" && r.Header.Get("Authorization") != "Bearer sk-ant-test" {
			t.Errorf("missing api key header")
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"id":"msg_1","type":"message","role":"assistant","model":"claude-opus-5-5",
			"content":[{"type":"text","text":"{\"segments\":[]}"}],
			"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`)
	}))
	defer srv.Close()

	c, err := New(Config{Kind: "anthropic", BaseURL: srv.URL, APIKey: "sk-ant-test"}, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	out, err := c.CompleteJSON(context.Background(), "sys", "user", map[string]any{"type": "object"})
	if err != nil || string(out) != `{"segments":[]}` {
		t.Fatalf("out=%s err=%v", out, err)
	}
	if got["model"] != DefaultAnthropicModel {
		t.Errorf("model = %v", got["model"])
	}
	oc, _ := got["output_config"].(map[string]any)
	if oc["effort"] != "low" || oc["format"] == nil {
		t.Errorf("output_config = %v", oc)
	}
	// Custom base URL (a gateway) must not receive Anthropic-only beta fields.
	if beta != "" || got["fallbacks"] != nil {
		t.Errorf("unexpected fallback opt-in on custom base URL: beta=%q fallbacks=%v", beta, got["fallbacks"])
	}
}

// meter collects what calls under ctx report they cost.
func meter() (context.Context, *Usage) {
	var u Usage
	return WithMeter(context.Background(), func(x Usage) { u.Input += x.Input; u.Cached += x.Cached; u.Output += x.Output }), &u
}

func TestUsageIsMetered(t *testing.T) {
	strictServer := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body["stream"] != true {
			fmt.Fprint(w, `{"choices":[{"message":{"content":"{}"}}],"usage":{"prompt_tokens":120,"completion_tokens":30,"prompt_tokens_details":{"cached_tokens":100}}}`)
			return
		}
		// A server without stream_options turns the request down; the retry
		// goes without it, and without a count.
		if body["stream_options"] != nil && strictServer {
			w.WriteHeader(400)
			fmt.Fprint(w, `{"error":{"message":"Unrecognized request argument: stream_options"}}`)
			return
		}
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n")
		if body["stream_options"] != nil {
			fmt.Fprint(w, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":50,\"completion_tokens\":7}}\n\n")
		}
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()
	c, _ := New(Config{Kind: "openai", BaseURL: srv.URL, Model: "m"}, false, srv.Client())
	ctx, used := meter()
	if _, err := c.CompleteJSON(ctx, "s", "u", nil); err != nil {
		t.Fatal(err)
	}
	if err := c.StreamChat(ctx, "s", []Message{{Role: "user", Content: "q"}}, func(string) error { return nil }); err != nil {
		t.Fatal(err)
	}
	// Of the 170 read, 100 came from the cache (the stream didn't say).
	if want := (Usage{Input: 70, Cached: 100, Output: 37}); *used != want {
		t.Errorf("used = %+v, want %+v", *used, want)
	}

	strictServer = true
	ctx, used = meter()
	var got strings.Builder
	if err := c.StreamChat(ctx, "s", []Message{{Role: "user", Content: "q"}}, func(s string) error { got.WriteString(s); return nil }); err != nil || got.String() != "hi" {
		t.Fatalf("strict server: %q, %v", got.String(), err)
	}
	if *used != (Usage{}) {
		t.Errorf("strict server used = %+v, want nothing", *used)
	}

	// Anthropic: prompt-cache reads are cached; cache writes, input.
	ant := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"id":"msg_1","type":"message","role":"assistant","model":"m",
			"content":[{"type":"text","text":"{}"}],"stop_reason":"end_turn",
			"usage":{"input_tokens":10,"cache_creation_input_tokens":200,"cache_read_input_tokens":5,"output_tokens":9}}`)
	}))
	defer ant.Close()
	a, _ := New(Config{Kind: "anthropic", BaseURL: ant.URL, APIKey: "k", Model: "m"}, false, nil)
	ctx, used = meter()
	if _, err := a.CompleteJSON(ctx, "s", "u", nil); err != nil {
		t.Fatal(err)
	}
	if want := (Usage{Input: 210, Cached: 5, Output: 9}); *used != want {
		t.Errorf("anthropic used = %+v, want %+v", *used, want)
	}
}

// Through OpenRouter: the routing chosen, the conversation's session, and a
// cache mark for Claude, on Ask AI only. Elsewhere none of it.
func TestOpenRouterRequest(t *testing.T) {
	var body map[string]any
	var session string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		body = nil
		_ = json.Unmarshal(b, &body)
		session = r.Header.Get("X-Session-Id")
		if body["stream"] == true {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"}}]}\n\ndata: [DONE]\n\n")
			return
		}
		_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"{\"segments\":[]}"}}]}`)
	}))
	defer srv.Close()
	ctx := WithSession(context.Background(), "lingolens-1-chat0001")
	msgs := []Message{{Role: "user", Content: "hi"}}
	chat := func(c *openAIClient) {
		t.Helper()
		if err := c.StreamChat(ctx, "sys", msgs, func(string) error { return nil }); err != nil {
			t.Fatal(err)
		}
	}
	gloss := func(c *openAIClient) {
		t.Helper()
		if _, err := c.CompleteJSON(ctx, "sys", "text", nil); err != nil {
			t.Fatal(err)
		}
	}

	// The path stands in for OpenRouter's host.
	c := &openAIClient{cfg: Config{BaseURL: srv.URL + "/openrouter.ai/api/v1", Model: "anthropic/claude-sonnet-5.5",
		Routing: &Routing{Sort: "price", Ignore: []string{"flaky"}}}, http: srv.Client()}
	chat(c)
	p, _ := body["provider"].(map[string]any)
	if p["sort"] != "price" || p["allow_fallbacks"] != true || p["order"] != nil || len(p["ignore"].([]any)) != 1 {
		t.Errorf("chat provider: %v", body["provider"])
	}
	if cc, _ := body["cache_control"].(map[string]any); cc["type"] != "ephemeral" {
		t.Errorf("chat cache_control: %v", body["cache_control"])
	}
	if session != "lingolens-1-chat0001" {
		t.Errorf("chat session: %q", session)
	}

	// Glosses and lookups are routed the same, but not marked for the cache:
	// each prompt is new, so writing it there would only cost more.
	gloss(c)
	if p, _ := body["provider"].(map[string]any); p["sort"] != "price" || body["cache_control"] != nil {
		t.Errorf("gloss: %v %v", body["provider"], body["cache_control"])
	}

	// No routing chosen, another model: OpenRouter's own choice, its cache by itself.
	c.cfg.Routing, c.cfg.Model = nil, "deepseek/deepseek-chat"
	chat(c)
	if body["provider"] != nil || body["cache_control"] != nil || session != "lingolens-1-chat0001" {
		t.Errorf("plain: %v %v %q", body["provider"], body["cache_control"], session)
	}

	// Not OpenRouter: none of it, for chats or glosses.
	c.cfg = Config{BaseURL: srv.URL + "/v1", Model: "anthropic/claude", Routing: &Routing{Sort: "price", Order: []string{"a"}}}
	chat(c)
	if body["provider"] != nil || body["cache_control"] != nil || session != "" {
		t.Errorf("elsewhere, chat: %v %v %q", body["provider"], body["cache_control"], session)
	}
	gloss(c)
	if body["provider"] != nil || body["cache_control"] != nil || session != "" {
		t.Errorf("elsewhere, gloss: %v %v %q", body["provider"], body["cache_control"], session)
	}
}

// Only a provider's JSON error message is repeated to the user, never another
// kind of page the base URL answered with.
func TestErrorMessage(t *testing.T) {
	for body, want := range map[string]string{
		`{"error": {"message": "model  not\nfound", "type": "x"}}`: "model not found",
		`{"error": "insufficient credits"}`:                        "insufficient credits",
		`{"message": "bad request"}`:                               "bad request",
		`<html>internal console: secret</html>`:                    "",
		`{"items": ["secret"]}`:                                    "",
		// OpenRouter: which provider failed, and what it said.
		`{"error": {"code": 503, "message": "Provider returned error", "metadata": {"provider_name": "Meta", "raw": "{\"error\":{\"message\":\"Model overloaded\"}}"}}}`: "Provider returned error (Meta): Model overloaded",
		`{"error": {"message": "Provider returned error", "metadata": {"provider_name": "Meta", "raw": "upstream timed out"}}}`:                                          "Provider returned error (Meta): upstream timed out",
		`{"error": {"message": "Provider returned error", "metadata": {"provider_name": "Meta", "raw": {"code": "busy"}}}}`:                                              `Provider returned error (Meta): {"code":"busy"}`,
		`{"error": {"message": "Provider returned error", "metadata": {"provider_name": "Meta"}}}`:                                                                       "Provider returned error (Meta)",
	} {
		if got := errorMessage([]byte(body)); got != want {
			t.Errorf("errorMessage(%s) = %q, want %q", body, got, want)
		}
	}
}

// The model client follows no redirects (a redirect is an error), and keeps
// off loopback addresses.
func TestHTTPClientGuards(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://169.254.169.254/latest/meta-data/", http.StatusFound)
	}))
	defer srv.Close()
	c, _ := New(Config{Kind: "openai", BaseURL: srv.URL, Model: "m"}, false, NewHTTPClient(true))
	if _, err := c.CompleteJSON(context.Background(), "s", "u", nil); err == nil || !strings.Contains(err.Error(), "302") {
		t.Fatalf("redirect: err = %v", err)
	}
	c, _ = New(Config{Kind: "openai", BaseURL: srv.URL, Model: "m"}, false, NewHTTPClient(false))
	if _, err := c.CompleteJSON(context.Background(), "s", "u", nil); err == nil || !strings.Contains(err.Error(), "private network") {
		t.Fatalf("loopback: err = %v", err)
	}
}
