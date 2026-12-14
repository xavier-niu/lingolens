package main

import (
	"context"
	"testing"

	"github.com/xavier-niu/lingolens/internal/store"
)

// `lingolens settings turnstile off` is the way back in when the sign-in
// check locks everyone out.
func TestSettingsTurnstileOff(t *testing.T) {
	t.Setenv("LINGOLENS_SECRET", "")
	dir := t.TempDir()
	st, err := openStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	on := store.ServerSettings{TurnstileOn: true, TurnstileSiteKey: "site", TurnstileSecret: "secret"}
	if err := st.SaveServerSettings(context.Background(), on); err != nil {
		t.Fatal(err)
	}
	st.Close()

	if err := settingsCmd([]string{"-data", dir, "turnstile", "off"}); err != nil {
		t.Fatal(err)
	}
	if err := settingsCmd([]string{"-data", dir, "show"}); err != nil {
		t.Fatal(err)
	}
	if err := settingsCmd([]string{"-data", dir, "turnstile", "on"}); err == nil {
		t.Fatal("turnstile on accepted from the command line, without a check")
	}

	st, err = openStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	v, err := st.ServerSettings(context.Background())
	if err != nil || v.TurnstileOn || v.TurnstileSiteKey != "site" || v.TurnstileSecret != "secret" {
		t.Fatalf("after turnstile off: %+v %v", v, err)
	}
}
