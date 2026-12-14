package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/xavier-niu/lingolens/internal/store"
)

// Server settings: how the app behaves, which an admin changes in Settings →
// Server (store.ServerSettings): the public URL, whether AI base URLs may
// reach private addresses, and Cloudflare Turnstile at sign-in. Each may also
// be given by the environment, which wins: the admin page shows it locked.
// Deployment settings (address, data, secret, proxies, cookies) stay in the
// environment only.
//
//   GET /api/admin/settings   what's in effect; never the Turnstile secret
//   PUT /api/admin/settings   change what isn't locked; turning Turnstile on,
//                             or changing its keys, needs a token from the
//                             widget drawn with the new site key

// EnvSettings are the server settings given by the environment; nil leaves
// one to the admin.
type EnvSettings struct {
	PublicURL         *string // LINGOLENS_PUBLIC_URL
	AllowPrivateModel *bool   // LINGOLENS_MODEL_ALLOW_PRIVATE
	// LINGOLENS_TURNSTILE_SITE_KEY and LINGOLENS_TURNSTILE_SECRET: either
	// locks Turnstile, which is on only with both.
	TurnstileSiteKey *string
	TurnstileSecret  *string
}

func (e EnvSettings) turnstileLocked() bool {
	return e.TurnstileSiteKey != nil || e.TurnstileSecret != nil
}

// settings are those in effect: the stored ones, overridden by the environment.
type settings struct {
	PublicURL         string
	AllowPrivateModel bool
	TurnstileSiteKey  string // both keys set: Turnstile is on
	TurnstileSecret   string
}

func (v settings) turnstileOn() bool { return v.TurnstileSiteKey != "" && v.TurnstileSecret != "" }

// The settings are read on every request, from a cache kept this long: a save
// in Settings refreshes it at once, and `lingolens settings` (another
// process) takes effect within this time.
const settingsTTL = 5 * time.Second

type settingsCache struct {
	mu     sync.Mutex
	stored store.ServerSettings
	at     time.Time
}

// storedSettings returns what an admin saved, from the cache while it's fresh.
// If the database can't be read, the last copy stands.
func (s *Server) storedSettings(ctx context.Context) store.ServerSettings {
	c := &s.settingsCache
	c.mu.Lock()
	defer c.mu.Unlock()
	if s.opts.Store == nil || (!c.at.IsZero() && time.Since(c.at) < settingsTTL) {
		return c.stored
	}
	v, err := s.opts.Store.ServerSettings(ctx)
	if err != nil {
		s.opts.Logger.Error("read server settings", "err", err)
		return c.stored
	}
	c.stored, c.at = v, time.Now()
	return v
}

func (s *Server) settings(ctx context.Context) settings {
	st := s.storedSettings(ctx)
	v := settings{PublicURL: st.PublicURL, AllowPrivateModel: st.AllowPrivateModel}
	if st.TurnstileOn {
		v.TurnstileSiteKey, v.TurnstileSecret = st.TurnstileSiteKey, st.TurnstileSecret
	}
	env := s.opts.Env
	if env.PublicURL != nil {
		v.PublicURL = *env.PublicURL
	}
	if env.AllowPrivateModel != nil {
		v.AllowPrivateModel = *env.AllowPrivateModel
	}
	if env.turnstileLocked() {
		v.TurnstileSiteKey, v.TurnstileSecret = "", ""
		if env.TurnstileSiteKey != nil && env.TurnstileSecret != nil {
			v.TurnstileSiteKey, v.TurnstileSecret = *env.TurnstileSiteKey, *env.TurnstileSecret
		}
	}
	return v
}

// ---------------------------------------------------------------- admin API

type settingOut[T any] struct {
	Value  T    `json:"value"`
	Locked bool `json:"locked"` // set by the environment, so not here
}

type turnstileOut struct {
	On        bool   `json:"on"`
	SiteKey   string `json:"site_key"`
	HasSecret bool   `json:"has_secret"` // the secret itself is never sent
	Locked    bool   `json:"locked"`
}

type settingsOut struct {
	PublicURL         settingOut[string] `json:"public_url"`
	AllowPrivateModel settingOut[bool]   `json:"allow_private_model"`
	Turnstile         turnstileOut       `json:"turnstile"`
}

func (s *Server) settingsView(ctx context.Context) settingsOut {
	st, eff, env := s.storedSettings(ctx), s.settings(ctx), s.opts.Env
	out := settingsOut{
		PublicURL:         settingOut[string]{eff.PublicURL, env.PublicURL != nil},
		AllowPrivateModel: settingOut[bool]{eff.AllowPrivateModel, env.AllowPrivateModel != nil},
		Turnstile: turnstileOut{
			On: st.TurnstileOn, SiteKey: st.TurnstileSiteKey, HasSecret: st.TurnstileSecret != "",
		},
	}
	if env.turnstileLocked() {
		out.Turnstile = turnstileOut{On: eff.turnstileOn(), SiteKey: deref(env.TurnstileSiteKey), HasSecret: env.TurnstileSecret != nil, Locked: true}
	}
	return out
}

func deref(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func (s *Server) handleGetSettings(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.settingsView(r.Context()))
}

type settingsIn struct {
	PublicURL         *string      `json:"public_url"`
	AllowPrivateModel *bool        `json:"allow_private_model"`
	Turnstile         *turnstileIn `json:"turnstile"`
}

type turnstileIn struct {
	On      bool    `json:"on"`
	SiteKey string  `json:"site_key"`
	Secret  *string `json:"secret"` // left out: keep the saved one
	Token   string  `json:"token"`  // from the widget drawn with SiteKey, to turn it on or change keys
}

func (s *Server) handleSaveSettings(w http.ResponseWriter, r *http.Request) {
	var req settingsIn
	if !decode(w, r, &req) {
		return
	}
	env := s.opts.Env
	locked := func(what, name string) {
		writeError(w, http.StatusConflict, fmt.Sprintf("%s is set on the server (%s), so it can't be changed here.", what, name))
	}
	switch {
	case req.PublicURL != nil && env.PublicURL != nil:
		locked("The public URL", "LINGOLENS_PUBLIC_URL")
		return
	case req.AllowPrivateModel != nil && env.AllowPrivateModel != nil:
		locked("Private AI addresses", "LINGOLENS_MODEL_ALLOW_PRIVATE")
		return
	case req.Turnstile != nil && env.turnstileLocked():
		locked("Turnstile", "LINGOLENS_TURNSTILE_SITE_KEY, LINGOLENS_TURNSTILE_SECRET")
		return
	}
	// Read afresh, not from the cache: this is what gets written back.
	v, err := s.opts.Store.ServerSettings(r.Context())
	if err != nil {
		s.internalError(w, err)
		return
	}
	if req.PublicURL != nil {
		u, err := cleanPublicURL(*req.PublicURL)
		if err != nil {
			writeError(w, http.StatusBadRequest, sentence(err))
			return
		}
		v.PublicURL = u
	}
	if req.AllowPrivateModel != nil {
		v.AllowPrivateModel = *req.AllowPrivateModel
	}
	if t := req.Turnstile; t != nil && !s.saveTurnstile(w, r, &v, t) {
		return
	}
	if err := s.opts.Store.SaveServerSettings(r.Context(), v); err != nil {
		s.internalError(w, err)
		return
	}
	c := &s.settingsCache
	c.mu.Lock()
	c.stored, c.at = v, time.Now()
	c.mu.Unlock()
	s.opts.Logger.Info("server settings changed", "by", currentUser(r.Context()).Email,
		"public_url", v.PublicURL, "allow_private_model", v.AllowPrivateModel, "turnstile", v.TurnstileOn)
	writeJSON(w, http.StatusOK, s.settingsView(r.Context()))
}

// saveTurnstile applies a Turnstile change to v. Turning it on, or changing
// the keys it runs with, needs a token from the widget drawn with the new site
// key, which Cloudflare accepts with the new secret: proof that the keys
// belong together and allow this hostname, so sign-in won't lock everyone out.
func (s *Server) saveTurnstile(w http.ResponseWriter, r *http.Request, v *store.ServerSettings, t *turnstileIn) bool {
	site := strings.TrimSpace(t.SiteKey)
	secret := v.TurnstileSecret
	if t.Secret != nil {
		secret = strings.TrimSpace(*t.Secret)
	}
	if !keyLike(site) || !keyLike(secret) {
		writeError(w, http.StatusBadRequest, "Turnstile keys are a single word of letters, digits, - and _, as Cloudflare shows them.")
		return false
	}
	if t.On {
		if site == "" || secret == "" {
			writeError(w, http.StatusBadRequest, "Enter the Turnstile site key and secret key to turn it on.")
			return false
		}
		if !v.TurnstileOn || site != v.TurnstileSiteKey || secret != v.TurnstileSecret {
			ok, err := s.verifyTurnstileWith(r.Context(), secret, t.Token, s.clientIP(r))
			if err != nil {
				s.opts.Logger.Warn("turnstile check of new keys failed", "err", err)
				writeJSON(w, http.StatusServiceUnavailable, map[string]any{
					"error": "Cloudflare couldn't check the keys right now. Try again in a moment.",
					"code":  "turnstile_unavailable",
				})
				return false
			}
			if !ok {
				writeJSON(w, http.StatusBadRequest, map[string]any{
					"error": "The check with these keys didn't pass. Complete it with the new site key; if it keeps failing, " +
						"make sure the site key and secret belong to the same widget and that it allows this hostname.",
					"code": "turnstile",
				})
				return false
			}
		}
	}
	v.TurnstileOn, v.TurnstileSiteKey, v.TurnstileSecret = t.On, site, secret
	return true
}

// keyLike is whether s could be a Turnstile key (or is empty).
func keyLike(s string) bool {
	if len(s) > 200 {
		return false
	}
	for _, r := range s {
		if r > unicode.MaxASCII || !(unicode.IsLetter(r) || unicode.IsDigit(r) || r == '-' || r == '_' || r == '.') {
			return false
		}
	}
	return true
}

// cleanPublicURL checks a public URL as an admin typed it: "" (work it out
// from each request) or http(s) with a host, without a trailing slash.
func cleanPublicURL(raw string) (string, error) {
	raw = strings.TrimRight(strings.TrimSpace(raw), "/")
	if raw == "" {
		return "", nil
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return "", errors.New("enter the public URL as http:// or https:// and the address people use, such as https://read.example.com")
	}
	return raw, nil
}
