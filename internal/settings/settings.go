// Package settings implements the env-var override convention reaparr uses:
// every field is pinned by exactly one env var, SOULSEERR_SETTING_<KEY> (see
// EnvVar), derived from the field's key, for example "ntfy.url" ->
// SOULSEERR_SETTING_NTFY_URL. If that env var is set and not empty it wins over
// the persisted store and the field is reported as managed, so the UI can
// render it read-only with the env var's name. Otherwise the persisted value
// applies and can be edited from the settings page.
//
// SOULSEERR_SETTINGS_READONLY=true locks every field, for a deployment whose port
// anyone can reach.
package settings

import (
	"errors"
	"os"
	"strconv"
	"strings"
)

const (
	envPrefix   = "SOULSEERR_SETTING_"
	readOnlyEnv = "SOULSEERR_SETTINGS_READONLY"
)

// EnvVar returns the env var that pins the field with the given key.
func EnvVar(key string) string {
	return envPrefix + strings.ToUpper(strings.ReplaceAll(key, ".", "_"))
}

// ReadOnly reports whether the whole settings page is locked by the operator.
func ReadOnly() bool {
	v, err := strconv.ParseBool(os.Getenv(readOnlyEnv))
	return err == nil && v
}

// Why a field cannot be edited.
const (
	LockEnv      = "env"      // pinned by its own env var
	LockPaired   = "paired"   // a secret is locked together with the address it is sent to
	LockReadOnly = "readonly" // the whole page is locked
)

// Lock says why a field is locked and which env var is responsible.
type Lock struct {
	Reason string `json:"reason"`
	EnvVar string `json:"env_var"`
}

// ErrReadOnly is returned for any change while the whole page is locked.
var ErrReadOnly = errors.New("settings are read-only")

// ValidationError is a refusal whose message is safe to show to the user.
type ValidationError struct{ Message string }

func (e *ValidationError) Error() string { return e.Message }

// MaskSecret stands in for a secret in anything sent to a browser. It reveals
// nothing, not even the last characters or the length, so whoever can reach
// the page learns nothing about it.
func MaskSecret(value string) string {
	if value == "" {
		return ""
	}
	return "••••••••"
}
