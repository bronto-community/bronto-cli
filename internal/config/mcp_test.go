package config

import (
	"path/filepath"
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
