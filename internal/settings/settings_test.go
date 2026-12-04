package settings

import (
	"strings"
	"testing"
)

func TestEnvVarNames(t *testing.T) {
	for key, want := range map[string]string{
		"ntfy.url":   "SOULSEERR_SETTING_NTFY_URL",
		"ntfy.topic": "SOULSEERR_SETTING_NTFY_TOPIC",
	} {
		if got := EnvVar(key); got != want {
			t.Errorf("EnvVar(%q) = %q, want %q", key, got, want)
		}
	}
}

func TestReadOnlyOnlyForClearlyTrueValues(t *testing.T) {
	for v, want := range map[string]bool{"true": true, "1": true, "TRUE": true, "false": false, "0": false, "": false, "yes please": false, "maybe": false} {
		t.Setenv(readOnlyEnv, v)
		if got := ReadOnly(); got != want {
			t.Errorf("SOULSEERR_SETTINGS_READONLY=%q -> %v, want %v", v, got, want)
		}
	}
}

func TestMaskSecretRevealsNothing(t *testing.T) {
	if MaskSecret("") != "" {
		t.Error("an empty secret stays empty so the UI can tell 'not set' from 'set'")
	}
	a, b := MaskSecret("short"), MaskSecret("a-very-long-api-key-0123456789abcdef")
	if a != b {
		t.Errorf("the mask must not leak the length: %q vs %q", a, b)
	}
	for _, secret := range []string{"abcdef123456", "k"} {
		m := MaskSecret(secret)
		for _, r := range secret {
			if strings.ContainsRune(m, r) {
				t.Errorf("the mask of %q contains %q", secret, string(r))
			}
		}
	}
}
