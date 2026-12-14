// Package server exposes the HTTP API and serves the web UI.
package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/xavier-niu/lingolens/internal/annotate"
	"github.com/xavier-niu/lingolens/internal/importer"
	"github.com/xavier-niu/lingolens/internal/levels"
	"github.com/xavier-niu/lingolens/internal/provider"
	"github.com/xavier-niu/lingolens/internal/store"
)

const (
	maxBodyBytes     = 2 << 20  // 2 MiB
	maxBookBodyBytes = 12 << 20 // a 2M-character text, JSON-encoded
	maxTotalChars    = 150_000
	maxSegments      = 4000
	maxChatMessages  = 40
	maxChatMsgChars  = 8000
	maxPassageChars  = 6000
	maxSelectionChar = 2000
)

type Options struct {
	Store         *store.Store // users, sessions and their reading data
	Static        fs.FS        // web UI files
	AllowFake     bool         // enable the offline "fake" provider (development only)
	SecureCookies bool         // mark the session cookie Secure (set when served over HTTPS)
	// AllowPrivateFetch lets web-page import reach private and loopback addresses.
	// Off in production (it would let users probe the server's network); on in tests.
	AllowPrivateFetch bool
	// Env holds the server settings the environment gives (public URL,
	// private AI addresses, Turnstile), which override what an admin saved in
	// Settings (settings.go).
	Env EnvSettings
	// TrustedProxies are the peers (reverse proxies) whose X-Forwarded-For,
	// X-Real-IP and X-Forwarded-Proto headers are believed; none when empty.
	TrustedProxies []netip.Prefix
	// TurnstileVerifyURL replaces Cloudflare's siteverify endpoint (for tests).
	TurnstileVerifyURL string
	Logger             *slog.Logger
}

type Server struct {
	opts      Options
	annotator *annotate.Service
	// Model calls: http keeps them off private addresses (see
	// provider.NewHTTPClient); httpPrivate is for when the settings allow those.
	http          *http.Client
	httpPrivate   *http.Client
	limiter       *loginLimiter
	fetcher       *importer.Fetcher
	turnstile     *http.Client
	settingsCache settingsCache
}

func New(opts Options) *Server {
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	return &Server{
		opts:        opts,
		annotator:   annotate.NewService(),
		limiter:     newLoginLimiter(),
		fetcher:     importer.NewFetcher(opts.AllowPrivateFetch),
		http:        provider.NewHTTPClient(false),
		httpPrivate: provider.NewHTTPClient(true),
		turnstile:   &http.Client{Timeout: 10 * time.Second},
	}
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/health", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	})
	mux.HandleFunc("GET /api/config", s.handleConfig)

	// Accounts
	mux.HandleFunc("POST /api/auth/login", s.handleLogin)
	mux.HandleFunc("POST /api/auth/logout", s.handleLogout)
	mux.HandleFunc("POST /api/auth/setup", s.handleSetup)
	mux.HandleFunc("GET /api/me", s.requireUser(s.handleMe))
	mux.HandleFunc("PUT /api/me/prefs", s.requireUser(s.handlePrefs))
	mux.HandleFunc("PUT /api/me/password", s.requireUser(s.handleChangePassword))
	mux.HandleFunc("PUT /api/me/model", s.requireUser(s.handleSaveModel))
	mux.HandleFunc("POST /api/me/models", s.requireUser(s.handleAddModel))
	mux.HandleFunc("PUT /api/me/models/{id}", s.requireUser(s.handleEditModel))
	mux.HandleFunc("DELETE /api/me/models/{id}", s.requireUser(s.handleDeleteModel))
	mux.HandleFunc("PUT /api/me/models/active", s.requireUser(s.handleUseModel))
	mux.HandleFunc("GET /api/admin/users", s.requireAdmin(s.handleListUsers))
	mux.HandleFunc("POST /api/admin/users", s.requireAdmin(s.handleCreateUser))
	mux.HandleFunc("PUT /api/admin/users/{id}/password", s.requireAdmin(s.handleResetPassword))
	mux.HandleFunc("DELETE /api/admin/users/{id}", s.requireAdmin(s.handleDeleteUser))
	mux.HandleFunc("GET /api/admin/settings", s.requireAdmin(s.handleGetSettings))
	mux.HandleFunc("PUT /api/admin/settings", s.requireAdmin(s.handleSaveSettings))

	// The user's library
	mux.HandleFunc("GET /api/books", s.requireUser(s.handleListBooks))
	mux.HandleFunc("POST /api/books", s.requireUser(s.handleCreateBook))
	mux.HandleFunc("GET /api/me/tokens", s.requireUser(s.handleListTokens))
	mux.HandleFunc("POST /api/me/tokens", s.requireUser(s.handleCreateToken))
	mux.HandleFunc("DELETE /api/me/tokens/{id}", s.requireUser(s.handleDeleteToken))
	mux.HandleFunc("GET /skills/{file}", s.handleSkillZip)
	mux.HandleFunc("GET /api/agent/whoami", s.requireAgent(s.handleAgentWhoami))
	mux.HandleFunc("POST /api/agent/texts", s.requireAgent(s.handleAgentText))
	mux.HandleFunc("GET /api/agent/texts", s.requireAgent(s.handleAgentListTexts))
	mux.HandleFunc("GET /api/agent/texts/{id}", s.requireAgent(s.handleAgentGetText))
	mux.HandleFunc("PUT /api/agent/texts/{id}", s.requireAgent(s.handleAgentReplace))
	mux.HandleFunc("POST /api/agent/texts/{id}/append", s.requireAgent(s.handleAgentAppend))
	mux.HandleFunc("DELETE /api/agent/texts/{id}", s.requireAgent(s.handleAgentDelete))
	// The agent API as an MCP server (Streamable HTTP), for agents that speak MCP.
	mcpHandler := s.mcpHandler()
	for _, method := range []string{"POST", "GET", "DELETE"} {
		mux.Handle(method+" /mcp", mcpHandler)
	}
	mux.HandleFunc("POST /api/books/import/url", s.requireUser(s.handleImportURL))
	mux.HandleFunc("POST /api/books/import/page", s.requireUser(s.handleImportPage))
	mux.HandleFunc("POST /api/books/import/epub", s.requireUser(s.handleImportEPUB))
	mux.HandleFunc("GET /api/books/{id}", s.requireUser(s.handleGetBook))
	mux.HandleFunc("PUT /api/books/{id}", s.requireUser(s.handleUpdateBook))
	mux.HandleFunc("PUT /api/books/{id}/progress", s.requireUser(s.handleBookProgress))
	mux.HandleFunc("PUT /api/books/{id}/later", s.requireUser(s.handleBookLater))
	mux.HandleFunc("DELETE /api/books/{id}", s.requireUser(s.handleDeleteBook))
	mux.HandleFunc("GET /api/known", s.requireUser(s.handleListKnown))
	mux.HandleFunc("PUT /api/known/{lemma}", s.requireUser(s.handleSetKnown(true)))
	mux.HandleFunc("DELETE /api/known/{lemma}", s.requireUser(s.handleSetKnown(false)))
	mux.HandleFunc("DELETE /api/known", s.requireUser(s.handleClearKnown))
	mux.HandleFunc("GET /api/chats", s.requireUser(s.handleListChats))
	mux.HandleFunc("GET /api/chats/{id}", s.requireUser(s.handleGetChat))
	mux.HandleFunc("PUT /api/chats/{id}", s.requireUser(s.handlePutChat))
	mux.HandleFunc("DELETE /api/chats/{id}", s.requireUser(s.handleDeleteChat))

	// LLM features, using the signed-in user's provider and key
	mux.HandleFunc("POST /api/annotate", s.requireUser(s.handleAnnotate))
	mux.HandleFunc("POST /api/lookup", s.requireUser(s.handleLookup))
	mux.HandleFunc("POST /api/chat", s.requireUser(s.handleChat))

	if s.opts.Static != nil {
		mux.Handle("GET /", http.FileServerFS(s.opts.Static))
	}
	return s.logRequests(securityHeaders(csrfGuard(mux)))
}

// securityHeaders keeps the app out of other sites' frames (clickjacking; its
// own pages may frame it, as the browser tests do), stops browsers guessing
// content types, and keeps API answers, which hold the user's own data, out of
// every cache.
func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Frame-Options", "SAMEORIGIN")
		h.Set("Content-Security-Policy", "frame-ancestors 'self'")
		h.Set("X-Content-Type-Options", "nosniff")
		if strings.HasPrefix(r.URL.Path, "/api/") || r.URL.Path == "/mcp" {
			h.Set("Cache-Control", "no-store")
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) logRequests(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		next.ServeHTTP(w, r)
		if strings.HasPrefix(r.URL.Path, "/api/") || r.URL.Path == "/mcp" {
			s.opts.Logger.Info("request", "method", r.Method, "path", r.URL.Path, "dur", time.Since(start).Round(time.Millisecond))
		}
	})
}

// ---------------------------------------------------------------- handlers

func (s *Server) handleConfig(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"levels":        levels.All,
		"default_level": levels.Default,
		"gloss_version": annotate.PromptVersion,
		"allow_fake":    s.opts.AllowFake,
		"needs_setup":   s.needsSetup(r),
		// Set when sign-in asks Cloudflare Turnstile whether this is a person.
		"turnstile_site_key": s.turnstileSiteKey(r.Context()),
	})
}

type annotateRequest struct {
	Book     string             `json:"book"` // the text these are from, to count its tokens; "" for none
	Level    string             `json:"level"`
	Segments []annotate.Segment `json:"segments"`
}

func (s *Server) handleAnnotate(w http.ResponseWriter, r *http.Request) {
	var req annotateRequest
	if !decode(w, r, &req) {
		return
	}
	if len(req.Segments) == 0 {
		writeError(w, http.StatusBadRequest, "No text to annotate.")
		return
	}
	if len(req.Segments) > maxSegments {
		writeError(w, http.StatusRequestEntityTooLarge, fmt.Sprintf("Too many paragraphs (max %d).", maxSegments))
		return
	}
	total := 0
	for _, seg := range req.Segments {
		total += utf8.RuneCountInString(seg.Text)
	}
	if total > maxTotalChars {
		writeError(w, http.StatusRequestEntityTooLarge, fmt.Sprintf("Text is too long (%d characters, max %d).", total, maxTotalChars))
		return
	}
	client, cfg, err := s.providerClient(r)
	if err != nil {
		writeProviderError(w, err)
		return
	}

	start := time.Now()
	nd := newNDJSON(w)
	defer nd.close()
	lv := levels.Get(req.Level)
	ctx, meter := s.bookMeter(r, req.Book)
	left := len(req.Segments)
	err = s.annotator.Stream(ctx, client, cfg, lv, req.Segments, func(res annotate.Result) error {
		left -= max(len(res.IDs), 1)
		if res.Error != "" {
			s.logModelError(r, "glosses failed", cfg, res.Status, res.Error, "paragraphs", len(res.IDs))
			return nd.send(map[string]any{"type": "error", "ids": res.IDs, "error": res.Error, "status": res.Status})
		}
		return nd.send(map[string]any{"type": "segment", "id": res.ID, "annotations": res.Annotations})
	})
	if err != nil && r.Context().Err() == nil {
		s.logModelError(r, "glosses failed", cfg, http.StatusBadGateway, err.Error())
		_ = nd.send(map[string]any{"type": "error", "error": err.Error()})
	}
	s.logGone(r, "glosses abandoned: the browser hung up", cfg, start, "paragraphs", left)
	_ = nd.send(map[string]any{"type": "done", "bookTokens": meter.save()})
}

type lookupRequest struct {
	Book     string `json:"book"`
	Level    string `json:"level"`
	Term     string `json:"term"`
	Sentence string `json:"sentence"`
}

// handleLookup returns a detailed entry for a word the learner clicked.
func (s *Server) handleLookup(w http.ResponseWriter, r *http.Request) {
	var req lookupRequest
	if !decode(w, r, &req) {
		return
	}
	req.Term = strings.TrimSpace(req.Term)
	if req.Term == "" || utf8.RuneCountInString(req.Term) > 80 {
		writeError(w, http.StatusBadRequest, "Pick a word or short phrase to look up.")
		return
	}
	req.Sentence = clipAround(strings.TrimSpace(req.Sentence), req.Term, 600)
	client, cfg, err := s.providerClient(r)
	if err != nil {
		writeProviderError(w, err)
		return
	}
	ctx, meter := s.bookMeter(r, req.Book)
	entry, err := s.annotator.Lookup(ctx, client, cfg, levels.Get(req.Level), req.Term, req.Sentence)
	tokens := meter.save()
	if err != nil {
		if r.Context().Err() == nil {
			status := http.StatusBadGateway
			var le *provider.Error
			if errors.As(err, &le) {
				status = le.Status
			}
			s.logModelError(r, "look-up failed", cfg, status, err.Error())
		}
		writeProviderError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, struct {
		*annotate.Entry
		BookTokens *store.BookTokens `json:"bookTokens,omitempty"`
	}{entry, tokens})
}

type chatRequest struct {
	Chat      string             `json:"chat"`  // the conversation's id, as saved (chats.go)
	Model     string             `json:"model"` // a saved model's ID; empty: the default
	Book      string             `json:"book"`
	Level     string             `json:"level"`
	Passage   string             `json:"passage"`
	Selection string             `json:"selection"`
	Messages  []provider.Message `json:"messages"`
}

func (s *Server) handleChat(w http.ResponseWriter, r *http.Request) {
	var req chatRequest
	if !decode(w, r, &req) {
		return
	}
	if msg := validateChat(&req); msg != "" {
		writeError(w, http.StatusBadRequest, msg)
		return
	}
	client, cfg, err := s.providerClientFor(r, req.Model)
	if err != nil {
		writeProviderError(w, err)
		return
	}
	start := time.Now()
	nd := newNDJSON(w)
	defer nd.close()
	system := ChatSystemPrompt(levels.Get(req.Level), req.Passage, req.Selection)
	ctx, meter := s.bookMeter(r, req.Book)
	if chatIDRe.MatchString(req.Chat) {
		// Through OpenRouter, the conversation stays on one provider, whose
		// cache holds its earlier turns.
		ctx = provider.WithSession(ctx, fmt.Sprintf("lingolens-%d-%s", currentUser(r.Context()).ID, req.Chat))
	}
	err = client.StreamChat(ctx, system, req.Messages, func(delta string) error {
		return nd.send(map[string]any{"type": "delta", "text": delta})
	})
	if err != nil && r.Context().Err() == nil {
		status := http.StatusBadGateway
		var le *provider.Error
		if errors.As(err, &le) {
			status = le.Status
		}
		s.logModelError(r, "Ask AI failed", cfg, status, err.Error())
		_ = nd.send(map[string]any{"type": "error", "error": err.Error(), "status": status})
	}
	s.logGone(r, "Ask AI abandoned: the browser hung up", cfg, start)
	_ = nd.send(map[string]any{"type": "done", "bookTokens": meter.save()})
}

// meter adds up what a request's model calls cost, for the text they were for.
type meter struct {
	s    *Server
	r    *http.Request
	book string
	mu   sync.Mutex
	used provider.Usage
}

// bookMeter returns a context that counts the tokens spent under it towards
// book ("" counts nothing: a page being clipped, say).
func (s *Server) bookMeter(r *http.Request, book string) (context.Context, *meter) {
	m := &meter{s: s, r: r, book: strings.TrimSpace(book)}
	if m.book == "" || len(m.book) > 100 {
		return r.Context(), m
	}
	return provider.WithMeter(r.Context(), func(u provider.Usage) {
		m.mu.Lock()
		m.used.Input += u.Input
		m.used.Cached += u.Cached
		m.used.Output += u.Output
		m.mu.Unlock()
	}), m
}

// save adds what was spent to the book and returns its new totals; nil if
// nothing was spent or the book isn't the user's (a text not yet synced).
func (m *meter) save() *store.BookTokens {
	m.mu.Lock()
	used := m.used
	m.mu.Unlock()
	if used == (provider.Usage{}) {
		return nil
	}
	// Spent even if the reader left: count it all the same.
	ctx := context.WithoutCancel(m.r.Context())
	t, err := m.s.opts.Store.AddBookTokens(ctx, currentUser(ctx).ID, m.book, store.BookTokens(used))
	if err != nil {
		if !errors.Is(err, store.ErrNotFound) {
			m.s.opts.Logger.Warn("count tokens", "book", m.book, "err", err)
		}
		return nil
	}
	return t
}

func validateChat(req *chatRequest) string {
	req.Selection = strings.TrimSpace(req.Selection)
	if req.Selection == "" {
		return "Select some text to ask about."
	}
	if utf8.RuneCountInString(req.Selection) > maxSelectionChar {
		return fmt.Sprintf("Selection is too long (max %d characters).", maxSelectionChar)
	}
	req.Passage = clipAround(req.Passage, req.Selection, maxPassageChars)
	if len(req.Messages) == 0 || len(req.Messages) > maxChatMessages {
		return fmt.Sprintf("A chat needs 1–%d messages.", maxChatMessages)
	}
	for i, m := range req.Messages {
		want := "user"
		if i%2 == 1 {
			want = "assistant"
		}
		if m.Role != want {
			return "Chat messages must alternate user/assistant, starting with user."
		}
		if strings.TrimSpace(m.Content) == "" || utf8.RuneCountInString(m.Content) > maxChatMsgChars {
			return fmt.Sprintf("Each message must be 1–%d characters.", maxChatMsgChars)
		}
	}
	if req.Messages[len(req.Messages)-1].Role != "user" {
		return "The last chat message must be from the user."
	}
	return ""
}

// clipAround trims passage to at most limit runes, keeping the selection in view.
func clipAround(passage, selection string, limit int) string {
	runes := []rune(passage)
	if len(runes) <= limit {
		return passage
	}
	center := 0
	if i := strings.Index(passage, selection); i >= 0 {
		center = utf8.RuneCountInString(passage[:i])
	}
	start := max(0, center-limit/2)
	end := min(len(runes), start+limit)
	start = max(0, end-limit)
	return "…" + string(runes[start:end]) + "…"
}

// needsSetup reports whether no accounts exist yet, so the sign-in page offers
// first-run setup instead.
func (s *Server) needsSetup(r *http.Request) bool {
	n, err := s.opts.Store.CountUsers(r.Context())
	return err == nil && n == 0
}

// ---------------------------------------------------------------- helpers

func decode(w http.ResponseWriter, r *http.Request, v any) bool {
	return decodeLimit(w, r, v, maxBodyBytes)
}

func decodeLimit(w http.ResponseWriter, r *http.Request, v any, limit int64) bool {
	r.Body = http.MaxBytesReader(w, r.Body, limit)
	if err := json.NewDecoder(r.Body).Decode(v); err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			writeError(w, http.StatusRequestEntityTooLarge, "Request is too large.")
		} else {
			writeError(w, http.StatusBadRequest, "Invalid JSON body.")
		}
		return false
	}
	return true
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]any{"error": msg})
}

func writeProviderError(w http.ResponseWriter, err error) {
	var le *provider.Error
	if errors.As(err, &le) {
		writeError(w, le.Status, le.Msg)
		return
	}
	writeError(w, http.StatusBadGateway, err.Error())
}

// ndjson streams newline-delimited JSON, flushing after each line.
//
// A model can take minutes over its first answer. Proxies in front of the
// server (Cloudflare gives up after 100s of silence, nginx after 60s) would
// cut the stream off and answer the browser themselves, and the server would
// never hear why. So the headers go out at once, and a blank line, which the
// browser skips, every keepAliveEvery while nothing else is sent.
type ndjson struct {
	mu   sync.Mutex
	w    http.ResponseWriter
	rc   *http.ResponseController
	stop chan struct{}
}

var keepAliveEvery = 15 * time.Second

func newNDJSON(w http.ResponseWriter) *ndjson {
	n := &ndjson{w: w, rc: http.NewResponseController(w), stop: make(chan struct{})}
	h := w.Header()
	h.Set("Content-Type", "application/x-ndjson; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	_ = n.rc.Flush()
	go n.keepAlive()
	return n
}

func (n *ndjson) keepAlive() {
	t := time.NewTicker(keepAliveEvery)
	defer t.Stop()
	for {
		select {
		case <-n.stop:
			return
		case <-t.C:
			if n.write([]byte("\n")) != nil {
				return
			}
		}
	}
}

func (n *ndjson) write(b []byte) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	select {
	case <-n.stop:
		return http.ErrHandlerTimeout // closed: the handler has returned
	default:
	}
	if _, err := n.w.Write(b); err != nil {
		return err
	}
	return n.rc.Flush()
}

func (n *ndjson) send(v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return n.write(append(b, '\n'))
}

// close stops the keep-alive lines; call it before the handler returns.
func (n *ndjson) close() {
	n.mu.Lock()
	defer n.mu.Unlock()
	select {
	case <-n.stop:
	default:
		close(n.stop)
	}
}

// logGone notes a stream the browser (or a proxy between) hung up on before
// it was done, which the browser may show as a failure the server never saw.
func (s *Server) logGone(r *http.Request, msg string, cfg provider.Config, start time.Time, more ...any) {
	if r.Context().Err() == nil {
		return
	}
	args := []any{"user", currentUser(r.Context()).ID, "model", cfg.Model, "after", time.Since(start).Round(time.Millisecond)}
	s.opts.Logger.Warn(msg, append(args, more...)...)
}

// logModelError notes a model call that failed, so the server's admin can see
// why (docker logs), not only the browser that met it: which provider, model
// and host, the status and the provider's message. Never the key or the text.
func (s *Server) logModelError(r *http.Request, msg string, cfg provider.Config, status int, errMsg string, more ...any) {
	host := ""
	if u, err := url.Parse(cfg.BaseURL); err == nil {
		host = u.Host
	}
	args := []any{"user", currentUser(r.Context()).ID, "kind", cfg.Kind, "model", cfg.Model, "host", host}
	if rt := cfg.Routing; rt != nil {
		// Which providers it was told to try (OpenRouter), to tell why it chose one.
		args = append(args, "sort", rt.Sort, "order", strings.Join(rt.Order, ","), "ignore", strings.Join(rt.Ignore, ","))
	}
	args = append(args, "status", status, "err", errMsg)
	s.opts.Logger.Warn(msg, append(args, more...)...)
}
