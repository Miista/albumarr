package soulsync

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/rs/zerolog"

	"github.com/Miista/soulseerr/internal/db"
	"github.com/Miista/soulseerr/internal/settings"
)

func clearSoulEnv(t *testing.T) {
	t.Helper()
	t.Setenv("SOULSEERR_SETTING_SOULSYNC_URL", "")
	t.Setenv("SOULSEERR_SETTING_SOULSYNC_API_KEY", "")
	t.Setenv("SOULSEERR_SETTINGS_READONLY", "")
}

func settingsRig(t *testing.T) (*Settings, *Client, *SettingsStore) {
	t.Helper()
	d, err := db.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	store := NewSettingsStore(d)
	client := New("", "")
	s, err := NewSettings(store, client, zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	return s, client, store
}

func sp(s string) *string { return &s }

func TestSavedSettingsReachTheClientAtOnce(t *testing.T) {
	clearSoulEnv(t)
	s, client, store := settingsRig(t)
	if client.Enabled() || s.View().Configured {
		t.Fatal("a fresh install has no SoulSync")
	}
	v, err := s.Patch(context.Background(), Patch{URL: sp(" http://soulsync:8008/ "), APIKey: sp("sk_admin")})
	if err != nil {
		t.Fatal(err)
	}
	if !client.Enabled() || !v.Configured || v.Values.URL != "http://soulsync:8008" {
		t.Errorf("view %+v, client enabled %v", v, client.Enabled())
	}
	if base, key := client.conf(); base != "http://soulsync:8008" || key != "sk_admin" {
		t.Errorf("client points at %q with %q", base, key)
	}
	if saved, _ := store.Load(); saved.URL != "http://soulsync:8008" || saved.APIKey != "sk_admin" {
		t.Errorf("saved %+v", saved)
	}
	// The key is never sent to the page, only that one is set.
	if v.Values.APIKey == "sk_admin" || !v.Values.APIKeySet || strings.Contains(v.Values.APIKey, "sk") {
		t.Errorf("the key leaked: %+v", v.Values)
	}
	// A restart reads what was saved.
	again, err := NewSettings(store, New("", ""), zerolog.Nop())
	if err != nil || !again.View().Configured {
		t.Errorf("after a restart: %+v, %v", again.View(), err)
	}
}

func TestAnEmptyKeyKeepsTheSavedOne(t *testing.T) {
	clearSoulEnv(t)
	s, client, _ := settingsRig(t)
	s.Patch(context.Background(), Patch{URL: sp("http://soulsync:8008"), APIKey: sp("sk_admin")})
	if _, err := s.Patch(context.Background(), Patch{URL: sp("http://soulsync:8008"), APIKey: sp("")}); err != nil {
		t.Fatal(err)
	}
	if _, key := client.conf(); key != "sk_admin" {
		t.Errorf("key = %q", key)
	}
}

func TestANewAddressNeedsTheKeyTypedAgain(t *testing.T) {
	clearSoulEnv(t)
	s, client, _ := settingsRig(t)
	s.Patch(context.Background(), Patch{URL: sp("http://soulsync:8008"), APIKey: sp("sk_admin")})
	_, err := s.Patch(context.Background(), Patch{URL: sp("http://elsewhere:9000")})
	var invalid *settings.ValidationError
	if !errors.As(err, &invalid) || !strings.Contains(invalid.Message, "Type the API key again") {
		t.Fatalf("err = %v", err)
	}
	if base, _ := client.conf(); base != "http://soulsync:8008" {
		t.Errorf("the saved key would now go to %q", base)
	}
	if _, err := s.Patch(context.Background(), Patch{URL: sp("http://elsewhere:9000"), APIKey: sp("sk_other")}); err != nil {
		t.Errorf("with the key typed: %v", err)
	}
}

func TestBadAddressesAreRefused(t *testing.T) {
	clearSoulEnv(t)
	s, _, _ := settingsRig(t)
	for _, u := range []string{"soulsync:8008", "ftp://soulsync", "http://", "http://user:pw@soulsync:8008", "javascript:alert(1)"} {
		var invalid *settings.ValidationError
		if _, err := s.Patch(context.Background(), Patch{URL: sp(u), APIKey: sp("k")}); !errors.As(err, &invalid) {
			t.Errorf("%q: %v", u, err)
		}
	}
}

func TestTheEnvironmentPinsAddressAndKeyTogether(t *testing.T) {
	clearSoulEnv(t)
	t.Setenv("SOULSEERR_SETTING_SOULSYNC_URL", "http://pinned:8008")
	s, client, _ := settingsRig(t)
	v := s.View()
	if v.Locks[KeyURL].Reason != settings.LockEnv || v.Locks[KeyAPIKey].Reason != settings.LockPaired {
		t.Fatalf("locks %+v", v.Locks)
	}
	if base, _ := client.conf(); base != "http://pinned:8008" {
		t.Errorf("client at %q", base)
	}
	var invalid *settings.ValidationError
	if _, err := s.Patch(context.Background(), Patch{APIKey: sp("sk_typed")}); !errors.As(err, &invalid) {
		t.Errorf("a key typed next to a pinned address must be refused: %v", err)
	}
	if _, err := s.Test(context.Background(), "", "sk_typed"); !errors.As(err, &invalid) {
		t.Errorf("nor tested: %v", err)
	}
}

func TestReadOnlyRefusesEveryChange(t *testing.T) {
	clearSoulEnv(t)
	t.Setenv("SOULSEERR_SETTINGS_READONLY", "true")
	s, _, _ := settingsRig(t)
	if _, err := s.Patch(context.Background(), Patch{URL: sp("http://soulsync:8008"), APIKey: sp("k")}); !errors.Is(err, settings.ErrReadOnly) {
		t.Errorf("err = %v", err)
	}
	if v := s.View(); !v.ReadOnly || v.Locks[KeyURL].Reason != settings.LockReadOnly {
		t.Errorf("view %+v", v)
	}
}

func TestTestConnectionSaysWhatTheKeyIs(t *testing.T) {
	clearSoulEnv(t)
	s, _, _ := settingsRig(t)
	c, _ := rig(t) // a fake SoulSync: sk_test is an admin key, sk_read a read key
	base, _ := c.conf()

	res, err := s.Test(context.Background(), base, "sk_test")
	if err != nil || !res.OK || !res.Admin || res.Profiles != 2 || !strings.Contains(res.Message, "2 profiles") {
		t.Errorf("admin key: %+v, %v", res, err)
	}
	if res, _ := s.Test(context.Background(), base, "sk_read"); res.OK || !strings.Contains(res.Message, "read-only") {
		t.Errorf("read key: %+v", res)
	}
	if res, _ := s.Test(context.Background(), base, "sk_revoked"); res.OK || !strings.Contains(res.Message, "did not accept") {
		t.Errorf("refused key: %+v", res)
	}
	if res, _ := s.Test(context.Background(), "http://127.0.0.1:1", "sk_test"); res.OK || !strings.Contains(res.Message, "could not be reached") {
		t.Errorf("nothing there: %+v", res)
	}
	if res, _ := s.Test(context.Background(), "", ""); res.OK {
		t.Errorf("nothing set, nothing to test: %+v", res)
	}

	// With a key saved, a typed address alone is refused rather than tried with it.
	s.Patch(context.Background(), Patch{URL: sp(base), APIKey: sp("sk_test")})
	var invalid *settings.ValidationError
	if _, err := s.Test(context.Background(), "http://elsewhere:9000", ""); !errors.As(err, &invalid) {
		t.Errorf("the saved key must not be sent elsewhere: %v", err)
	}
	if res, err := s.Test(context.Background(), "", ""); err != nil || !res.OK {
		t.Errorf("the saved settings: %+v, %v", res, err)
	}
}
