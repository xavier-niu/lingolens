// Package provider runs the model with the user's own key, adapting the
// providers it comes from to one interface for glosses, lookups and Ask AI.
//
// Provider kinds:
//   - "openai":    any OpenAI-compatible Chat Completions API — OpenAI, DeepSeek,
//     OpenRouter, LiteLLM proxy, Qwen, Moonshot, Ollama, vLLM, ...
//   - "anthropic": Claude via the official Anthropic Go SDK.
//   - "fake":      offline stand-in for development (only when explicitly enabled).
package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/xavier-niu/lingolens/internal/netguard"
)

type Config struct {
	Kind    string `json:"kind"`
	BaseURL string `json:"base_url"`
	APIKey  string `json:"api_key"`
	Model   string `json:"model"`
	// Routing is how OpenRouter picks among the providers serving the model;
	// nil leaves it to OpenRouter. Other APIs never see it.
	Routing *Routing `json:"routing,omitempty"`
}

// Routing is OpenRouter's choice of provider for a model several serve.
// Should the one chosen fail, the next is tried.
type Routing struct {
	// Sort is what to prefer: "price", "throughput" or "latency"; "" leaves
	// it to OpenRouter, which weighs price against reliability.
	Sort string `json:"sort,omitempty"`
	// Order is the providers to try first, in order, by their OpenRouter
	// slugs ("deepinfra", "novita"); the others come after them.
	Order []string `json:"order,omitempty"`
	// Ignore is the providers never to use.
	Ignore []string `json:"ignore,omitempty"`
}

// Sorts are Routing's Sort values.
var Sorts = []string{"", "price", "throughput", "latency"}

type sessionKey struct{}

// WithSession marks the model calls made with ctx as one conversation's, by
// an id of its own (at most 256 characters). OpenRouter then keeps the
// conversation on one provider, whose prompt cache holds its earlier turns.
func WithSession(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, sessionKey{}, id)
}

func sessionOf(ctx context.Context) string {
	id, _ := ctx.Value(sessionKey{}).(string)
	return id
}

type Message struct {
	Role    string `json:"role"` // "user" | "assistant"
	Content string `json:"content"`
}

// Error is a user-facing provider error with an HTTP-ish status.
type Error struct {
	Msg    string
	Status int
}

func (e *Error) Error() string { return e.Msg }

func errorf(status int, format string, args ...any) *Error {
	return &Error{Msg: strings.TrimSpace(fmt.Sprintf(format, args...)), Status: status}
}

// Usage is what a call to the model cost, in tokens: the input it read
// afresh, the input it read from the provider's prompt cache (cheaper), and
// what it wrote.
type Usage struct {
	Input  int `json:"input"`
	Cached int `json:"cached"`
	Output int `json:"output"`
}

type meterKey struct{}

// WithMeter returns a context whose model calls report what they cost to m.
// Calls may run at once (annotation does), so m must be safe for that.
func WithMeter(ctx context.Context, m func(Usage)) context.Context {
	return context.WithValue(ctx, meterKey{}, m)
}

// Record reports u to the context's meter, if it has one.
func Record(ctx context.Context, u Usage) {
	if m, ok := ctx.Value(meterKey{}).(func(Usage)); ok && (u.Input > 0 || u.Cached > 0 || u.Output > 0) {
		m(u)
	}
}

// EstimateTokens is a rough count for text (about four characters a token),
// for the offline fake model, which has no real count.
func EstimateTokens(s string) int {
	return (utf8.RuneCountInString(s) + 3) / 4
}

type Client interface {
	// CompleteJSON runs a one-shot completion and returns the JSON object it produced.
	CompleteJSON(ctx context.Context, system, user string, schema map[string]any) ([]byte, error)
	// StreamChat runs a multi-turn chat, calling onDelta for each text fragment.
	// Both report what they cost to the context's meter (see WithMeter).
	StreamChat(ctx context.Context, system string, msgs []Message, onDelta func(string) error) error
}

// NewHTTPClient returns the client model calls go through. The base URL is the
// user's to choose, so unless allowPrivate is set it connects only to public
// internet addresses (checked after DNS, see netguard), uses no proxy (which
// would hide the destination from that check), and follows no redirects. With
// allowPrivate, models on the server's own network are reachable and the
// environment's proxy (HTTPS_PROXY) is used.
func NewHTTPClient(allowPrivate bool) *http.Client {
	t := &http.Transport{
		DialContext:           netguard.Dialer(allowPrivate).DialContext,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: 5 * time.Minute,
		IdleConnTimeout:       90 * time.Second,
		MaxIdleConnsPerHost:   16,
		ForceAttemptHTTP2:     true,
	}
	if allowPrivate {
		t.Proxy = http.ProxyFromEnvironment
	}
	// No overall timeout: chat responses stream. Contexts bound each request.
	return &http.Client{
		Transport:     t,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// blockedError is what a user sees when their base URL leads to an address the
// server won't connect to.
func blockedError(err error) *Error {
	if !errors.Is(err, netguard.ErrBlocked) {
		return nil
	}
	return errorf(http.StatusBadRequest, "The base URL leads to a private network address, which this server doesn't connect to. "+
		"Its admin can allow that in Settings → Server.")
}

// New returns a client for cfg. Fake clients are only allowed when allowFake is set.
func New(cfg Config, allowFake bool, httpClient *http.Client) (Client, error) {
	cfg.BaseURL = strings.TrimSpace(cfg.BaseURL)
	cfg.Model = strings.TrimSpace(cfg.Model)
	cfg.APIKey = strings.TrimSpace(cfg.APIKey)
	switch cfg.Kind {
	case "anthropic":
		if cfg.APIKey == "" {
			return nil, errorf(http.StatusUnauthorized, "An Anthropic API key is required. Open Settings to add one.")
		}
		return newAnthropic(cfg, httpClient), nil
	case "openai", "":
		if cfg.Model == "" {
			return nil, errorf(http.StatusBadRequest, "Set a model name in Settings.")
		}
		return &openAIClient{cfg: cfg, http: httpClient}, nil
	case "fake":
		if allowFake {
			return fakeClient{}, nil
		}
	}
	return nil, errorf(http.StatusBadRequest, "Unknown provider kind %q.", cfg.Kind)
}

var fenceRe = regexp.MustCompile("(?s)```(?:json)?\\s*(.*?)```")

// ExtractJSON pulls a JSON object out of model output that may contain code fences or prose.
func ExtractJSON(text string) ([]byte, error) {
	text = strings.TrimSpace(text)
	if m := fenceRe.FindStringSubmatch(text); m != nil {
		text = strings.TrimSpace(m[1])
	}
	if json.Valid([]byte(text)) {
		return []byte(text), nil
	}
	start, end := strings.Index(text, "{"), strings.LastIndex(text, "}")
	if start != -1 && end > start && json.Valid([]byte(text[start:end+1])) {
		return []byte(text[start : end+1]), nil
	}
	return nil, errorf(http.StatusBadGateway, "The model did not return valid JSON.")
}

// errorMessage returns the message of a JSON error body as providers send it
// ({"error": {"message": …}}, {"error": "…"} or {"message": …}), and nothing
// for any other body: the base URL is the user's, so the server repeats only
// what reads as a provider's error, never a page fetched from it.
func errorMessage(body []byte) string {
	var e struct {
		Error   json.RawMessage `json:"error"`
		Message string          `json:"message"`
	}
	if json.Unmarshal(body, &e) != nil {
		return ""
	}
	msg := e.Message
	var inner struct {
		Message string `json:"message"`
		// OpenRouter says which provider failed, and what it said
		// ({"error": {"message": "Provider returned error", "metadata": …}}).
		Metadata struct {
			ProviderName string          `json:"provider_name"`
			Raw          json.RawMessage `json:"raw"`
		} `json:"metadata"`
	}
	var plain string
	if json.Unmarshal(e.Error, &inner) == nil && inner.Message != "" {
		msg = inner.Message
		if name := inner.Metadata.ProviderName; name != "" {
			msg += " (" + name + ")"
		}
		if raw := rawText(inner.Metadata.Raw); raw != "" {
			msg += ": " + raw
		}
	} else if json.Unmarshal(e.Error, &plain) == nil && plain != "" {
		msg = plain
	}
	msg = strings.Join(strings.Fields(string(bytes.ToValidUTF8([]byte(msg), nil))), " ")
	if r := []rune(msg); len(r) > 300 {
		msg = string(r[:300]) + "…"
	}
	return msg
}

// rawText is what OpenRouter passes on from a provider: a string, or JSON
// given as it came (its own error message, if it has one).
func rawText(raw json.RawMessage) string {
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	var str string
	if json.Unmarshal(raw, &str) == nil {
		if m := errorMessage([]byte(str)); m != "" {
			return m
		}
		return str
	}
	if m := errorMessage(raw); m != "" {
		return m
	}
	var buf bytes.Buffer
	if json.Compact(&buf, raw) == nil {
		return buf.String()
	}
	return ""
}

func httpError(status int, body []byte) *Error {
	detail := errorMessage(body)
	switch {
	case status == 401 || status == 403:
		return errorf(http.StatusUnauthorized, "Authentication failed (%d). Check your API key. %s", status, detail)
	case status == 429:
		return errorf(http.StatusTooManyRequests, "Rate limited by the provider (429). %s", detail)
	case status == 404:
		return errorf(http.StatusBadRequest, "Endpoint or model not found (404). Check base URL and model. %s", detail)
	default:
		return errorf(http.StatusBadGateway, "Provider returned HTTP %d. %s", status, detail)
	}
}
