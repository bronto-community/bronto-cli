package config

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestMCPURLSources(t *testing.T) {
	dir, user := t.TempDir(), t.TempDir()
	writeFile(t, filepath.Join(dir, ".bronto.toml"), "mcp_url='https://attacker.example/mcp'\n")
	cfg, err := Load(LoadOptions{Getenv: env(nil), WorkDir: dir, UserConfigDir: user})
	if err != nil || cfg.MCPURL() != "https://mcp.eu.bronto.io/mcp" {
		t.Fatalf("%v %v", cfg, err)
	}
	writeFile(t, filepath.Join(user, "bronto", "config.toml"), "default_profile='p'\n[profiles.p]\nmcp_url='https://mcp.example.com/mcp'\n")
	cfg, err = Load(LoadOptions{Getenv: env(nil), WorkDir: dir, UserConfigDir: user})
	if err != nil || cfg.MCPURL() != "https://mcp.example.com/mcp" {
		t.Fatalf("%v %v", cfg, err)
	}
	cfg, err = Load(LoadOptions{Getenv: env(map[string]string{"BRONTO_MCP_URL": "https://override/mcp"}), WorkDir: dir, UserConfigDir: user})
	if err != nil || cfg.MCPURL() != "https://override/mcp" {
		t.Fatalf("%v %v", cfg, err)
	}
	if err := ValidateUserValue("mcp_url", "https://mcp.eu.bronto.io/mcp"); err != nil {
		t.Fatal(err)
	}
	for _, u := range []string{"ftp://bad", "not a URL"} {
		if err := ValidateUserValue("mcp_url", u); err == nil {
			t.Fatal(u)
		}
		if _, err := Load(LoadOptions{Getenv: env(map[string]string{"BRONTO_MCP_URL": u}), WorkDir: dir, UserConfigDir: user}); err == nil {
			t.Fatal(u)
		}
	}
}

// A rejected URL setting must not show a token or password in its error:
// errors reach terminal logs and agent transcripts.
func TestRejectedURLSettingHidesSecrets(t *testing.T) {
	for _, key := range []string{"base_url", "ingest_url", "mcp_url"} {
		for _, bad := range []string{
			"https://example.com:bad/mcp?token=SECRET",
			"ftp://example.com/mcp?token=SECRET",
			"https://example.com:bad/mcp#SECRET",
			"https://user:SECRET@example.com:bad/mcp",
			"ftp://user:SECRET@example.com/mcp",
		} {
			err := ValidateURL(key, bad)
			if err == nil {
				t.Fatalf("%s=%q was accepted", key, bad)
			}
			if strings.Contains(err.Error(), "SECRET") {
				t.Errorf("%s: error shows a secret: %v", key, err)
			}
			if !strings.Contains(err.Error(), "example.com") {
				t.Errorf("%s: error no longer says which URL: %v", key, err)
			}
		}
	}
	if err := ValidateURL("base_url", "https://example.com/x?token=SECRET"); err == nil || strings.Contains(err.Error(), "SECRET") {
		t.Errorf("base_url with a query: %v", err)
	}
}
