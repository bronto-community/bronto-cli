package config

import (
	"errors"
	"strings"
	"testing"

	"github.com/bronto-community/bronto-cli/internal/clierr"
)

func TestLoadRefusesCleartextHTTPToRemoteHost(t *testing.T) {
	for _, key := range []string{"base_url", "ingest_url"} {
		for _, bad := range []string{"http://api.example.com", "http://10.0.0.5:8080", "http://localhost.evil.com", "http://127.0.0.1.evil.com", "http://u:secretpw@example.com"} {
			_, err := Load(LoadOptions{Flags: map[string]string{key: bad}, Getenv: noEnv,
				WorkDir: t.TempDir(), UserConfigDir: t.TempDir()})
			var ce *clierr.Error
			if !errors.As(err, &ce) || ce.Code != "config_insecure_url" || clierr.ExitCode(err) != 2 ||
				!strings.Contains(err.Error(), key) || strings.Contains(err.Error(), "secretpw") {
				t.Fatalf("%s=%q: want config_insecure_url (exit 2) naming the key, got %v", key, bad, err)
			}
		}
		for _, ok := range []string{"http://localhost:8080", "http://127.0.0.1:1", "http://127.9.9.9", "http://[::1]:8080", "http://LOCALHOST", "https://example.com"} {
			if _, err := Load(LoadOptions{Flags: map[string]string{key: ok}, Getenv: noEnv,
				WorkDir: t.TempDir(), UserConfigDir: t.TempDir()}); err != nil {
				t.Fatalf("%s=%q rejected: %v", key, ok, err)
			}
		}
	}
}

func TestLoadAllowsCleartextHTTPWithOptIn(t *testing.T) {
	getenv := func(k string) string {
		if k == "BRONTO_ALLOW_INSECURE_HTTP" {
			return "1"
		}
		return ""
	}
	if _, err := Load(LoadOptions{Flags: map[string]string{"base_url": "http://api.example.com"}, Getenv: getenv,
		WorkDir: t.TempDir(), UserConfigDir: t.TempDir()}); err != nil {
		t.Fatalf("opt-in should allow http: %v", err)
	}
	// Lenient (bronto config) still loads so the value can be repaired.
	if _, err := Load(LoadOptions{Flags: map[string]string{"base_url": "http://api.example.com"}, Getenv: noEnv,
		WorkDir: t.TempDir(), UserConfigDir: t.TempDir(), Lenient: true}); err != nil {
		t.Fatal(err)
	}
}
