package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
)

// Cloudflare Turnstile: while it's on (Settings → Server, or the environment;
// see settings.go), sign-in and first-run setup ask Cloudflare whether the
// browser is a person's before checking a password. The page shows the widget
// (the site key comes from /api/config) and sends its token with the form; a
// token is good for one try.

const turnstileVerifyURL = "https://challenges.cloudflare.com/turnstile/v0/siteverify"

var errTurnstileUnreachable = errors.New("turnstile: Cloudflare couldn't be asked")

// turnstileSiteKey is the key the page shows the widget with; "" when the check is off.
func (s *Server) turnstileSiteKey(ctx context.Context) string {
	if v := s.settings(ctx); v.turnstileOn() {
		return v.TurnstileSiteKey
	}
	return ""
}

// checkTurnstile passes when the check is off or Cloudflare accepts the token,
// and answers the request itself otherwise. It fails closed: when Cloudflare
// can't be reached, nobody signs in (`lingolens settings turnstile off` is the
// way back in).
func (s *Server) checkTurnstile(w http.ResponseWriter, r *http.Request, token, ip string) bool {
	v := s.settings(r.Context())
	if !v.turnstileOn() {
		return true
	}
	ok, err := s.verifyTurnstileWith(r.Context(), v.TurnstileSecret, token, ip)
	if err != nil {
		s.opts.Logger.Warn("turnstile check failed", "err", err)
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{
			"error": "The check that you're a person isn't working right now. Try again in a moment.",
			"code":  "turnstile_unavailable",
		})
		return false
	}
	if !ok {
		writeJSON(w, http.StatusForbidden, map[string]any{
			"error": "Confirm that you're a person, then try again.",
			"code":  "turnstile",
		})
		return false
	}
	return true
}

// verifyTurnstileWith asks Cloudflare about a widget's token, with the secret
// of the widget's keys.
func (s *Server) verifyTurnstileWith(ctx context.Context, secret, token, ip string) (bool, error) {
	token = strings.TrimSpace(token)
	if token == "" || len(token) > 2048 { // Cloudflare's tokens are at most 2048 characters
		return false, nil
	}
	form := url.Values{"secret": {secret}, "response": {token}}
	if ip != "" {
		form.Set("remoteip", ip)
	}
	endpoint := s.opts.TurnstileVerifyURL
	if endpoint == "" {
		endpoint = turnstileVerifyURL
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return false, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := s.turnstile.Do(req)
	if err != nil {
		return false, fmt.Errorf("%w: %v", errTurnstileUnreachable, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return false, fmt.Errorf("%w: HTTP %d", errTurnstileUnreachable, resp.StatusCode)
	}
	var out struct {
		Success    bool     `json:"success"`
		ErrorCodes []string `json:"error-codes"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&out); err != nil {
		return false, fmt.Errorf("%w: %v", errTurnstileUnreachable, err)
	}
	for _, c := range out.ErrorCodes {
		// The server's own configuration, not the visitor: say so in the log.
		if c == "missing-input-secret" || c == "invalid-input-secret" {
			return false, fmt.Errorf("%w: Cloudflare refused the secret (%s); check the Turnstile secret key", errTurnstileUnreachable, c)
		}
	}
	return out.Success, nil
}
