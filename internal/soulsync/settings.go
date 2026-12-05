package soulsync

import (
	"context"
	"errors"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"

	"github.com/rs/zerolog"

	"github.com/Miista/soulseerr/internal/db"
	"github.com/Miista/soulseerr/internal/settings"
)

// The settings' keys. Their environment variables follow the usual rule:
// SOULSEERR_SETTING_SOULSYNC_URL and SOULSEERR_SETTING_SOULSYNC_API_KEY.
const (
	KeyURL    = "soulsync.url"
	KeyAPIKey = "soulsync.api_key"
)

var allKeys = []string{KeyURL, KeyAPIKey}

// Config is where SoulSync is and the key soulseerr uses with it.
type Config struct {
	URL    string
	APIKey string
}

// SettingsStore is the soulsync table: one row.
type SettingsStore struct{ db *db.DB }

// NewSettingsStore returns the store on the database.
func NewSettingsStore(d *db.DB) *SettingsStore { return &SettingsStore{db: d} }

// Load reads what was saved from the page.
func (s *SettingsStore) Load() (Config, error) {
	var c Config
	err := s.db.QueryRow(`SELECT url, api_key FROM soulsync WHERE id = 1`).Scan(&c.URL, &c.APIKey)
	return c, err
}

// Save writes it.
func (s *SettingsStore) Save(c Config) error {
	_, err := s.db.Exec(`UPDATE soulsync SET url = ?, api_key = ? WHERE id = 1`, c.URL, c.APIKey)
	return err
}

// Resolved is the effective settings: what was saved, with the environment's
// pins over it, and what is locked and why.
type Resolved struct {
	Config Config
	Locks  map[string]settings.Lock
}

// Configured reports whether there is a SoulSync to talk to.
func (r Resolved) Configured() bool { return r.Config.URL != "" && r.Config.APIKey != "" }

// Resolve applies SOULSEERR_SETTING_SOULSYNC_* over what was saved. The address
// and the key move together: if the environment pins either, both are locked, so
// a pinned key can never be sent to an address typed into the page.
func Resolve(stored Config) Resolved {
	r := Resolved{Config: stored, Locks: map[string]settings.Lock{}}
	if v := os.Getenv(settings.EnvVar(KeyURL)); v != "" {
		r.Config.URL = strings.TrimSpace(v)
		r.Locks[KeyURL] = settings.Lock{Reason: settings.LockEnv, EnvVar: settings.EnvVar(KeyURL)}
	}
	if v := os.Getenv(settings.EnvVar(KeyAPIKey)); v != "" {
		r.Config.APIKey = strings.TrimSpace(v)
		r.Locks[KeyAPIKey] = settings.Lock{Reason: settings.LockEnv, EnvVar: settings.EnvVar(KeyAPIKey)}
	}
	for _, k := range allKeys {
		if l, ok := r.Locks[k]; ok && l.Reason == settings.LockEnv {
			for _, other := range allKeys {
				if _, locked := r.Locks[other]; !locked {
					r.Locks[other] = settings.Lock{Reason: settings.LockPaired, EnvVar: l.EnvVar}
				}
			}
			break
		}
	}
	if settings.ReadOnly() {
		for _, k := range allKeys {
			if _, ok := r.Locks[k]; !ok {
				r.Locks[k] = settings.Lock{Reason: settings.LockReadOnly, EnvVar: "SOULSEERR_SETTINGS_READONLY"}
			}
		}
	}
	return r
}

// Settings is the SoulSync connection as the settings page sees it: the saved
// values with the environment over them, applied to the client whenever they
// change, so a change takes effect at once.
type Settings struct {
	store  *SettingsStore
	client *Client
	log    zerolog.Logger

	mu     sync.Mutex
	stored Config
}

// NewSettings loads what was saved and points the client at the result.
func NewSettings(store *SettingsStore, client *Client, log zerolog.Logger) (*Settings, error) {
	stored, err := store.Load()
	if err != nil {
		return nil, err
	}
	s := &Settings{store: store, client: client, log: log, stored: stored}
	s.apply()
	return s, nil
}

func (s *Settings) apply() {
	r := Resolve(s.stored)
	s.client.SetConfig(r.Config.URL, r.Config.APIKey)
}

// Resolved is the effective settings now.
func (s *Settings) Resolved() Resolved {
	s.mu.Lock()
	defer s.mu.Unlock()
	return Resolve(s.stored)
}

// View is what the page is sent. The key itself never is.
type View struct {
	Values struct {
		URL       string `json:"url"`
		APIKey    string `json:"api_key"` // a mask, or empty when none is set
		APIKeySet bool   `json:"api_key_set"`
	} `json:"values"`
	Locks      map[string]settings.Lock `json:"locks"`
	Configured bool                     `json:"configured"`
	ReadOnly   bool                     `json:"read_only"`
}

// View returns what the page shows.
func (s *Settings) View() View {
	r := s.Resolved()
	var v View
	v.Values.URL = r.Config.URL
	v.Values.APIKey = settings.MaskSecret(r.Config.APIKey)
	v.Values.APIKeySet = r.Config.APIKey != ""
	v.Locks = r.Locks
	v.Configured = r.Configured()
	v.ReadOnly = settings.ReadOnly()
	return v
}

// Patch is a change from the page. Nil leaves a value as it is; an empty key
// means "keep the saved one".
type Patch struct {
	URL    *string
	APIKey *string
}

func invalid(msg string) error { return &settings.ValidationError{Message: msg} }

// errRetypeKey is the refusal for a new address without a key: the saved key is
// only ever sent to the address it was saved with.
var errRetypeKey = invalid("Type the API key again: a saved key is only ever sent to the address it was saved for.")

// ValidateURL checks a SoulSync address: http(s) with a host, or empty.
func ValidateURL(raw string) (string, error) {
	raw = strings.TrimRight(strings.TrimSpace(raw), "/")
	if raw == "" {
		return "", nil
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", invalid("The address must start with http:// or https://, for example http://soulsync:8008.")
	}
	if u.User != nil {
		return "", invalid("Leave the user and password out of the address: soulseerr uses the API key.")
	}
	return raw, nil
}

// Patch saves a change and applies it at once.
func (s *Settings) Patch(_ context.Context, p Patch) (View, error) {
	if settings.ReadOnly() {
		return View{}, settings.ErrReadOnly
	}
	s.mu.Lock()
	r := Resolve(s.stored)
	next := s.stored
	keyTyped := p.APIKey != nil && strings.TrimSpace(*p.APIKey) != ""
	if p.URL != nil {
		u, err := ValidateURL(*p.URL)
		if err != nil {
			s.mu.Unlock()
			return View{}, err
		}
		if u != next.URL {
			if !r.Editable(KeyURL) {
				s.mu.Unlock()
				return View{}, invalid("The address is locked: " + r.Locks[KeyURL].EnvVar + " sets it.")
			}
			if next.APIKey != "" && !keyTyped {
				s.mu.Unlock()
				return View{}, errRetypeKey
			}
			next.URL = u
		}
	}
	if keyTyped {
		if !r.Editable(KeyAPIKey) {
			s.mu.Unlock()
			return View{}, invalid("The API key is locked: " + r.Locks[KeyAPIKey].EnvVar + " sets it.")
		}
		next.APIKey = strings.TrimSpace(*p.APIKey)
	}
	if next == s.stored {
		s.mu.Unlock()
		return s.View(), nil
	}
	if err := s.store.Save(next); err != nil {
		s.mu.Unlock()
		return View{}, err
	}
	s.stored = next
	s.apply()
	s.mu.Unlock()
	s.log.Info().Str("soulsync_url", next.URL).Bool("api_key_changed", keyTyped).Msg("the SoulSync settings were changed")
	return s.View(), nil
}

// Editable reports whether key can be changed from the page.
func (r Resolved) Editable(key string) bool {
	_, locked := r.Locks[key]
	return !locked
}

// TestResult is what Test connection found.
type TestResult struct {
	OK       bool   `json:"ok"`
	Message  string `json:"message"`
	Admin    bool   `json:"admin"`
	Profiles int    `json:"profiles"`
}

// Test tries an address and key without saving them. Empty means the saved one.
// A typed address with no typed key is refused rather than tried with the saved
// key, so the page cannot be used to send that key somewhere else.
func (s *Settings) Test(ctx context.Context, rawURL, key string) (TestResult, error) {
	r := s.Resolved()
	target := r.Config
	key = strings.TrimSpace(key)
	if strings.TrimSpace(rawURL) != "" {
		u, err := ValidateURL(rawURL)
		if err != nil {
			return TestResult{}, err
		}
		if u != target.URL {
			if !r.Editable(KeyURL) {
				return TestResult{}, invalid("The address is locked: " + r.Locks[KeyURL].EnvVar + " sets it.")
			}
			if key == "" {
				return TestResult{}, errRetypeKey
			}
			target.URL = u
		}
	}
	if key != "" {
		if !r.Editable(KeyAPIKey) {
			return TestResult{}, invalid("The API key is locked: " + r.Locks[KeyAPIKey].EnvVar + " sets it.")
		}
		target.APIKey = key
	}
	if target.URL == "" || target.APIKey == "" {
		return TestResult{OK: false, Message: "Enter SoulSync's address and an API key."}, nil
	}
	c := New(target.URL, target.APIKey)
	switch err := c.Check(ctx); {
	case errors.Is(err, ErrReadOnlyKey):
		return TestResult{Message: "SoulSync answered, but this is a read-only key. Create one with the admin scope (SoulSync → Settings → SoulSync API)."}, nil
	case errors.Is(err, ErrKeyRejected):
		return TestResult{Message: "SoulSync answered, but did not accept the key."}, nil
	case err != nil:
		return TestResult{Message: "SoulSync could not be reached at that address."}, nil
	}
	profiles, _ := c.Profiles(ctx)
	msg := "Connected with an admin key. " + strconv.Itoa(len(profiles)) + " profiles."
	if len(profiles) == 1 {
		msg = "Connected with an admin key. 1 profile."
	}
	return TestResult{OK: true, Admin: true, Message: msg, Profiles: len(profiles)}, nil
}
