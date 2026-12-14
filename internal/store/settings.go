package store

import (
	"context"
	"errors"
)

// ServerSettings is how the server behaves, as an admin set it in Settings.
// Deployment settings (address, data directory, secret, proxies, cookies)
// stay in the environment, and the server lets the environment override
// these too.
type ServerSettings struct {
	// PublicURL is how people reach the app, for links given to agents; ""
	// works it out from each request.
	PublicURL string
	// AllowPrivateModel lets AI base URLs reach private and loopback addresses.
	AllowPrivateModel bool
	// Cloudflare Turnstile at sign-in: on only with both keys. The secret
	// never leaves the server.
	TurnstileOn      bool
	TurnstileSiteKey string
	TurnstileSecret  string
}

// The additional data the Turnstile secret is sealed with.
var turnstileAD = []byte("lingolens/server-settings/turnstile-secret")

func (s *Store) ServerSettings(ctx context.Context) (ServerSettings, error) {
	var v ServerSettings
	var sealed []byte
	err := s.db.QueryRowContext(ctx, `SELECT public_url, allow_private_model, turnstile_on, turnstile_site_key, turnstile_secret
		FROM server_settings WHERE id = 1`).Scan(&v.PublicURL, &v.AllowPrivateModel, &v.TurnstileOn, &v.TurnstileSiteKey, &sealed)
	if err != nil {
		return ServerSettings{}, err
	}
	if len(sealed) > 0 {
		plain, err := s.sealer.openFor(sealed, turnstileAD)
		if err != nil {
			return ServerSettings{}, errors.New("the stored Turnstile secret can't be decrypted; was LINGOLENS_SECRET changed?")
		}
		v.TurnstileSecret = string(plain)
	}
	return v, nil
}

func (s *Store) SaveServerSettings(ctx context.Context, v ServerSettings) error {
	var sealed []byte
	if v.TurnstileSecret != "" {
		sealed = s.sealer.sealFor([]byte(v.TurnstileSecret), turnstileAD)
	}
	_, err := s.db.ExecContext(ctx, `UPDATE server_settings SET public_url = ?, allow_private_model = ?,
		turnstile_on = ?, turnstile_site_key = ?, turnstile_secret = ? WHERE id = 1`,
		v.PublicURL, v.AllowPrivateModel, v.TurnstileOn, v.TurnstileSiteKey, sealed)
	return err
}

// TurnstileOff turns the sign-in check off, keeping its keys: the way back in
// (`lingolens settings turnstile off`) when it locks people out.
func (s *Store) TurnstileOff(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, `UPDATE server_settings SET turnstile_on = 0 WHERE id = 1`)
	return err
}
