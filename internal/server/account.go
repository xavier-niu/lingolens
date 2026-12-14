package server

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/xavier-niu/lingolens/internal/levels"
	"github.com/xavier-niu/lingolens/internal/provider"
	"github.com/xavier-niu/lingolens/internal/store"
)

// ---------------------------------------------------------------- me, profile, password

func (s *Server) handleMe(w http.ResponseWriter, r *http.Request) {
	u := currentUser(r.Context())
	model, err := s.opts.Store.GetModelSettings(r.Context(), u.ID)
	if err != nil {
		s.internalError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"user": u, "model": model})
}

func (s *Server) handlePrefs(w http.ResponseWriter, r *http.Request) {
	u := currentUser(r.Context())
	// The switches as pointers, so "not sent" differs from false. These outer
	// fields take their JSON names from the embedded Prefs.
	var req struct {
		store.Prefs
		HideWords   *bool `json:"hideWords"`
		HidePhrases *bool `json:"hidePhrases"`
	}
	if !decode(w, r, &req) {
		return
	}
	p := u.Prefs
	if req.HideWords != nil {
		p.HideWords = *req.HideWords
	}
	if req.HidePhrases != nil {
		p.HidePhrases = *req.HidePhrases
	}
	if req.Level != "" {
		p.Level = levels.Get(req.Level).ID
	}
	if req.Lang == "en" || req.Lang == "zh" {
		p.Lang = req.Lang
	}
	if req.ReadSize == "s" || req.ReadSize == "sm" || req.ReadSize == "m" || req.ReadSize == "l" {
		p.ReadSize = req.ReadSize
	}
	if req.ReadWidth == "n" || req.ReadWidth == "m" || req.ReadWidth == "w" {
		p.ReadWidth = req.ReadWidth
	}
	if req.Theme == "system" || req.Theme == "light" || req.Theme == "dark" {
		p.Theme = req.Theme
	}
	if f := store.ReadFont(req.ReadFont); f != "" {
		p.ReadFont = f
	}
	switch req.GlossFont {
	case "sans", "song", "kai":
		p.GlossFont = req.GlossFont
	}
	p, err := s.opts.Store.UpdatePrefs(r.Context(), u.ID, p)
	if err != nil {
		s.internalError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, p)
}

func (s *Server) handleChangePassword(w http.ResponseWriter, r *http.Request) {
	u := currentUser(r.Context())
	var req struct {
		Current string `json:"current"`
		New     string `json:"new"`
	}
	if !decode(w, r, &req) {
		return
	}
	// Guesses at the current password are throttled like sign-ins, so a
	// session left open can't be used to find it.
	keys := []string{ipKey(s.clientIP(r)), fmt.Sprintf("passwd:%d", u.ID)}
	if s.limiter.blocked(keys...) {
		writeError(w, http.StatusTooManyRequests, "Too many wrong passwords. Wait 15 minutes and try again.")
		return
	}
	if _, err := s.opts.Store.Authenticate(r.Context(), u.Email, req.Current); err != nil {
		if errors.Is(err, store.ErrInvalidCredentials) {
			s.limiter.fail(keys...)
		}
		writeError(w, http.StatusBadRequest, "Your current password is incorrect.")
		return
	}
	if err := s.opts.Store.SetPassword(r.Context(), u.ID, req.New, currentToken(r.Context())); err != nil {
		writeError(w, http.StatusBadRequest, sentence(err))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// ---------------------------------------------------------------- model settings

type modelRequest struct {
	Preset  string  `json:"preset"`
	Name    string  `json:"name"` // empty: the page shows "{preset}/{model}"
	Kind    string  `json:"kind"`
	BaseURL string  `json:"base_url"`
	Model   string  `json:"model"`
	APIKey  *string `json:"api_key"` // omitted: keep the stored key; "": remove it
	// Routing, through OpenRouter: how it picks among the model's providers.
	Routing *store.Routing `json:"routing"`
}

// A provider's slug on OpenRouter: "deepinfra", "google-vertex", "deepinfra/turbo".
var slugRe = regexp.MustCompile(`^[a-z0-9][a-z0-9._/-]{0,59}$`)

// cleanRouting checks OpenRouter routing as given: a sort it knows, and
// providers by slug (lower case, each once, at most 20). None when it says
// nothing.
func cleanRouting(r *store.Routing) (*store.Routing, error) {
	if r == nil {
		return nil, nil
	}
	sort := strings.ToLower(strings.TrimSpace(r.Sort))
	if !slices.Contains(provider.Sorts, sort) {
		return nil, fmt.Errorf("unknown provider routing %q: choose lowest price, fastest output or quickest to start", r.Sort)
	}
	slugs := func(in []string) ([]string, error) {
		var out []string
		for _, s := range in {
			s = strings.ToLower(strings.TrimSpace(s))
			if s == "" || slices.Contains(out, s) {
				continue
			}
			if !slugRe.MatchString(s) {
				return nil, fmt.Errorf("%q isn't a provider's slug, such as deepinfra", s)
			}
			out = append(out, s)
		}
		if len(out) > 20 {
			return nil, errors.New("name at most 20 providers")
		}
		return out, nil
	}
	order, err := slugs(r.Order)
	if err != nil {
		return nil, err
	}
	ignore, err := slugs(r.Ignore)
	if err != nil {
		return nil, err
	}
	if sort == "" && len(order) == 0 && len(ignore) == 0 {
		return nil, nil
	}
	return &store.Routing{Sort: sort, Order: order, Ignore: ignore}, nil
}

// A preset's name, as the page knows them: "openrouter", "deepseek".
var presetRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,39}$`)

// modelConf checks a saved model as given, answering the request if it
// can't be saved.
func (s *Server) modelConf(w http.ResponseWriter, req modelRequest) (store.ProviderConf, bool) {
	switch req.Kind {
	case "openai", "anthropic":
	case "fake":
		if !s.opts.AllowFake {
			writeError(w, http.StatusBadRequest, "The fake provider is not enabled on this server.")
			return store.ProviderConf{}, false
		}
	default:
		writeError(w, http.StatusBadRequest, "Choose a provider.")
		return store.ProviderConf{}, false
	}
	preset := strings.TrimSpace(req.Preset)
	if !presetRe.MatchString(preset) {
		writeError(w, http.StatusBadRequest, "Choose a provider.")
		return store.ProviderConf{}, false
	}
	name := strings.Join(strings.Fields(req.Name), " ")
	if utf8.RuneCountInString(name) > 60 {
		writeError(w, http.StatusBadRequest, "Keep the name to 60 characters.")
		return store.ProviderConf{}, false
	}
	conf := store.ProviderConf{Preset: preset, Name: name, Kind: req.Kind, BaseURL: strings.TrimSpace(req.BaseURL), Model: strings.TrimSpace(req.Model)}
	if conf.BaseURL != "" {
		u, err := url.Parse(conf.BaseURL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil {
			writeError(w, http.StatusBadRequest, "Enter the base URL as http:// or https:// and an address, such as https://api.openai.com/v1.")
			return store.ProviderConf{}, false
		}
	}
	if req.Kind == "openai" {
		routing, err := cleanRouting(req.Routing)
		if err != nil {
			writeError(w, http.StatusBadRequest, sentence(err))
			return store.ProviderConf{}, false
		}
		conf.Routing = routing
	}
	return conf, true
}

// writeModelResult answers a change to the saved models.
func (s *Server) writeModelResult(w http.ResponseWriter, ms store.ModelSettings, err error) {
	switch {
	case errors.Is(err, store.ErrNotFound):
		writeError(w, http.StatusNotFound, "That model isn't saved.")
	case err != nil:
		writeError(w, http.StatusBadRequest, sentence(err))
	default:
		writeJSON(w, http.StatusOK, ms)
	}
}

// handleSaveModel saves the model of a preset, as when there was one of each:
// its ID is the preset's name.
func (s *Server) handleSaveModel(w http.ResponseWriter, r *http.Request) {
	var req modelRequest
	if !decode(w, r, &req) {
		return
	}
	conf, ok := s.modelConf(w, req)
	if !ok {
		return
	}
	ms, err := s.opts.Store.SaveProvider(r.Context(), currentUser(r.Context()).ID, conf.Preset, conf, req.APIKey)
	s.writeModelResult(w, ms, err)
}

// handleAddModel saves another model: the default only if there was none.
func (s *Server) handleAddModel(w http.ResponseWriter, r *http.Request) {
	var req modelRequest
	if !decode(w, r, &req) {
		return
	}
	conf, ok := s.modelConf(w, req)
	if !ok {
		return
	}
	ms, err := s.opts.Store.AddProvider(r.Context(), currentUser(r.Context()).ID, store.NewModelID(), conf, req.APIKey)
	s.writeModelResult(w, ms, err)
}

// handleEditModel changes a saved model, leaving the default as it was.
func (s *Server) handleEditModel(w http.ResponseWriter, r *http.Request) {
	var req modelRequest
	if !decode(w, r, &req) {
		return
	}
	conf, ok := s.modelConf(w, req)
	if !ok {
		return
	}
	ms, err := s.opts.Store.UpdateProvider(r.Context(), currentUser(r.Context()).ID, r.PathValue("id"), conf, req.APIKey)
	s.writeModelResult(w, ms, err)
}

// handleUseModel makes a saved model the default: {id}.
func (s *Server) handleUseModel(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ID string `json:"id"`
	}
	if !decode(w, r, &req) {
		return
	}
	ms, err := s.opts.Store.UseProvider(r.Context(), currentUser(r.Context()).ID, req.ID)
	s.writeModelResult(w, ms, err)
}

func (s *Server) handleDeleteModel(w http.ResponseWriter, r *http.Request) {
	ms, err := s.opts.Store.DeleteProvider(r.Context(), currentUser(r.Context()).ID, r.PathValue("id"))
	s.writeModelResult(w, ms, err)
}

// providerClient builds a client from the signed-in user's default model
// and its key.
func (s *Server) providerClient(r *http.Request) (provider.Client, provider.Config, error) {
	return s.providerClientFor(r, "")
}

// providerClientFor builds a client from one of the user's saved models (""
// for the default).
func (s *Server) providerClientFor(r *http.Request, id string) (provider.Client, provider.Config, error) {
	u := currentUser(r.Context())
	var conf store.ProviderConf
	var key string
	var err error
	if id == "" {
		_, conf, key, err = s.opts.Store.ActiveProvider(r.Context(), u.ID)
	} else if conf, key, err = s.opts.Store.Provider(r.Context(), u.ID, id); errors.Is(err, store.ErrNotFound) {
		return nil, provider.Config{}, &provider.Error{Msg: "That model isn't saved any more. Choose another.", Status: http.StatusNotFound}
	}
	if errors.Is(err, store.ErrNotFound) {
		return nil, provider.Config{}, &provider.Error{Msg: "Choose an AI model in Settings first.", Status: http.StatusBadRequest}
	}
	if err != nil {
		return nil, provider.Config{}, &provider.Error{Msg: sentence(err), Status: http.StatusInternalServerError}
	}
	cfg := provider.Config{Kind: conf.Kind, BaseURL: conf.BaseURL, Model: conf.Model, APIKey: key}
	if r := conf.Routing; r != nil {
		cfg.Routing = &provider.Routing{Sort: r.Sort, Order: r.Order, Ignore: r.Ignore}
	}
	hc := s.http
	if s.settings(r.Context()).AllowPrivateModel {
		hc = s.httpPrivate
	}
	client, err := provider.New(cfg, s.opts.AllowFake, hc)
	return client, cfg, err
}

// ---------------------------------------------------------------- admin: accounts

type userRequest struct {
	Email    string `json:"email"`
	Name     string `json:"name"`
	Password string `json:"password"`
	IsAdmin  bool   `json:"is_admin"`
}

func (s *Server) handleListUsers(w http.ResponseWriter, r *http.Request) {
	users, err := s.opts.Store.ListUsers(r.Context())
	if err != nil {
		s.internalError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, users)
}

func (s *Server) handleCreateUser(w http.ResponseWriter, r *http.Request) {
	var req userRequest
	if !decode(w, r, &req) {
		return
	}
	u, err := s.opts.Store.CreateUser(r.Context(), req.Email, req.Name, req.Password, req.IsAdmin)
	if err != nil {
		status := http.StatusBadRequest
		if errors.Is(err, store.ErrEmailTaken) {
			status = http.StatusConflict
		}
		writeError(w, status, sentence(err))
		return
	}
	writeJSON(w, http.StatusCreated, u)
}

func pathUserID(w http.ResponseWriter, r *http.Request) (int64, bool) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeError(w, http.StatusNotFound, "No such account.")
		return 0, false
	}
	return id, true
}

func (s *Server) handleResetPassword(w http.ResponseWriter, r *http.Request) {
	id, ok := pathUserID(w, r)
	if !ok {
		return
	}
	var req struct {
		Password string `json:"password"`
	}
	if !decode(w, r, &req) {
		return
	}
	keep := ""
	if id == currentUser(r.Context()).ID {
		keep = currentToken(r.Context())
	}
	if err := s.opts.Store.ResetPassword(r.Context(), id, req.Password, keep); err != nil {
		status := http.StatusBadRequest
		if errors.Is(err, store.ErrNotFound) {
			status = http.StatusNotFound
		}
		writeError(w, status, sentence(err))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleDeleteUser(w http.ResponseWriter, r *http.Request) {
	id, ok := pathUserID(w, r)
	if !ok {
		return
	}
	if id == currentUser(r.Context()).ID {
		writeError(w, http.StatusBadRequest, "You can't delete your own account while signed in to it.")
		return
	}
	if err := s.opts.Store.DeleteUser(r.Context(), id); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, "No such account.")
			return
		}
		s.internalError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// sentence capitalises an error for display ("password must be…" -> "Password must be….").
func sentence(err error) string {
	msg := err.Error()
	if msg == "" {
		return msg
	}
	msg = strings.ToUpper(msg[:1]) + msg[1:]
	if !strings.HasSuffix(msg, ".") && !strings.HasSuffix(msg, "?") {
		msg += "."
	}
	return msg
}

// ---------------------------------------------------------------- library

func (s *Server) handleListBooks(w http.ResponseWriter, r *http.Request) {
	books, err := s.opts.Store.ListBooks(r.Context(), currentUser(r.Context()).ID)
	if err != nil {
		s.internalError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, books)
}

type bookRequest struct {
	Title   string `json:"title"`
	Format  string `json:"format"`
	Content string `json:"content"`
	// The device's own id for a text added offline; sending it again returns the
	// same book instead of a copy.
	ClientRef string `json:"clientRef"`
	// Days until the text deletes itself; 0 keeps it forever. Left out: forever
	// for a new text, unchanged for an edit.
	TTLDays *int `json:"ttlDays"`
}

// ttl reads a ttlDays value: nil is "not given".
func ttl(days *int) (time.Duration, error) {
	if days == nil {
		return 0, nil
	}
	if *days < 0 || time.Duration(*days)*24*time.Hour > store.MaxTTL {
		return 0, errors.New("the days to keep a text (ttlDays) must be 0 for forever, or 1 to 3650")
	}
	return time.Duration(*days) * 24 * time.Hour, nil
}

// setTTL applies a ttlDays given with a create or an edit.
func (s *Server) setTTL(r *http.Request, b *store.Book, days *int) (*store.Book, error) {
	d, err := ttl(days)
	if err != nil || days == nil {
		return b, err
	}
	return s.opts.Store.SetBookTTL(r.Context(), currentUser(r.Context()).ID, b.ID, d)
}

func (s *Server) handleCreateBook(w http.ResponseWriter, r *http.Request) {
	var req bookRequest
	if !decodeLimit(w, r, &req, maxBookBodyBytes) {
		return
	}
	if _, err := ttl(req.TTLDays); err != nil {
		writeError(w, http.StatusBadRequest, sentence(err))
		return
	}
	b, err := s.opts.Store.CreateBookRef(r.Context(), currentUser(r.Context()).ID, req.Title, req.Format, req.Content, req.ClientRef)
	if err == nil {
		b, err = s.setTTL(r, b, req.TTLDays)
	}
	if err != nil {
		writeError(w, http.StatusBadRequest, sentence(err))
		return
	}
	writeJSON(w, http.StatusCreated, b)
}

func (s *Server) bookError(w http.ResponseWriter, err error) {
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, "This text isn't on your shelf.")
		return
	}
	writeError(w, http.StatusBadRequest, sentence(err))
}

func (s *Server) handleGetBook(w http.ResponseWriter, r *http.Request) {
	b, err := s.opts.Store.GetBook(r.Context(), currentUser(r.Context()).ID, r.PathValue("id"))
	if err != nil {
		s.bookError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, b)
}

func (s *Server) handleUpdateBook(w http.ResponseWriter, r *http.Request) {
	var req bookRequest
	if !decodeLimit(w, r, &req, maxBookBodyBytes) {
		return
	}
	if _, err := ttl(req.TTLDays); err != nil {
		writeError(w, http.StatusBadRequest, sentence(err))
		return
	}
	b, err := s.opts.Store.UpdateBook(r.Context(), currentUser(r.Context()).ID, r.PathValue("id"), req.Title, req.Format, req.Content)
	if err == nil {
		b, err = s.setTTL(r, b, req.TTLDays)
	}
	if err != nil {
		s.bookError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, b)
}

func (s *Server) handleBookProgress(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Pos      float64   `json:"pos"`
		Progress float64   `json:"progress"`
		At       time.Time `json:"at"` // when the reading happened; a device syncing offline reading sends it
	}
	if !decode(w, r, &req) {
		return
	}
	if err := s.opts.Store.SaveProgressAt(r.Context(), currentUser(r.Context()).ID, r.PathValue("id"), req.Pos, req.Progress, req.At); err != nil {
		s.bookError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// handleBookLater marks a text to read later, or clears the mark.
func (s *Server) handleBookLater(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Later bool      `json:"later"`
		At    time.Time `json:"at"` // when it was marked; a device syncing offline changes sends it
	}
	if !decode(w, r, &req) {
		return
	}
	if err := s.opts.Store.SetReadLater(r.Context(), currentUser(r.Context()).ID, r.PathValue("id"), req.Later, req.At); err != nil {
		s.bookError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleDeleteBook(w http.ResponseWriter, r *http.Request) {
	if err := s.opts.Store.DeleteBook(r.Context(), currentUser(r.Context()).ID, r.PathValue("id")); err != nil {
		s.bookError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// ---------------------------------------------------------------- known words

func (s *Server) handleListKnown(w http.ResponseWriter, r *http.Request) {
	words, err := s.opts.Store.ListKnown(r.Context(), currentUser(r.Context()).ID)
	if err != nil {
		s.internalError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, words)
}

func (s *Server) handleSetKnown(known bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if err := s.opts.Store.SetKnown(r.Context(), currentUser(r.Context()).ID, r.PathValue("lemma"), known); err != nil {
			writeError(w, http.StatusBadRequest, sentence(err))
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	}
}

func (s *Server) handleClearKnown(w http.ResponseWriter, r *http.Request) {
	if err := s.opts.Store.ClearKnown(r.Context(), currentUser(r.Context()).ID); err != nil {
		s.internalError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}
