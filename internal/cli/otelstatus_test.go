package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestEndpointClassification(t *testing.T) {
	for input, want := range map[string]string{"": "none", "https://ingestion.eu.bronto.io": "bronto", "https://ingestion.us.bronto.io/v1/logs": "bronto", "https://ingestion.eu.bronto.io.evil": "vendor", "http://localhost:9000": "collector", "http://127.0.0.1": "collector", "http://[::1]:4318": "collector", "http://host.docker.internal": "collector", "https://remote:4317": "collector", "https://other.example": "vendor"} {
		if got := classifyEndpoint(input); got != want {
			t.Errorf("%q: %s", input, got)
		}
	}
}
func TestOTelDetectors(t *testing.T) {
	env := map[string]string{"OTEL_EXPORTER_OTLP_ENDPOINT": "http://localhost:4318", "OTEL_EXPORTER_OTLP_HEADERS": "x-bronto-api-key=secret,Authorization=secret", "OTHER": "ignored"}
	f := detectOTelEnv("environment", "environment", env)
	if len(f) != 2 {
		t.Fatal(f)
	}
	b, _ := json.Marshal(f)
	if strings.Contains(string(b), "secret") {
		t.Fatal(string(b))
	}
	for _, shell := range []string{`export OTEL_EXPORTER_OTLP_ENDPOINT="https://ingestion.eu.bronto.io"`, `$env:OTEL_EXPORTER_OTLP_ENDPOINT = 'https://ingestion.eu.bronto.io'`, `set -gx OTEL_EXPORTER_OTLP_ENDPOINT https://ingestion.eu.bronto.io`} {
		f := detectShell("profile", []byte(shell))
		if len(f) != 1 || f[0].Class != "bronto" {
			t.Fatalf("%s: %+v", shell, f)
		}
	}
	for _, scope := range []string{"user", "project", "local", "managed"} {
		f, err := detectClaude("settings", scope, []byte(`{"env":{"CLAUDE_CODE_ENABLE_TELEMETRY":"1","OTEL_EXPORTER_OTLP_ENDPOINT":"https://vendor","OTEL_EXPORTER_OTLP_HEADERS":"secret"},"otelHeadersHelper":"echo secret"}`))
		if err != nil || len(f) != 4 {
			t.Fatalf("%+v", f)
		}
		b, _ := json.Marshal(f)
		if strings.Contains(string(b), "secret") {
			t.Fatal(string(b))
		}
	}
	f, err := detectCodex("config", []byte("[otel]\nlog_user_prompt = true\n[otel.exporter.otlp-http]\nendpoint='https://vendor'\n[otel.exporter.otlp-http.headers]\nAuthorization='secret'\n"))
	if err != nil || len(f) != 4 || f[3].Value != codexLogsWarning {
		t.Fatalf("%+v", f)
	}
	b, _ = json.Marshal(f)
	if strings.Contains(string(b), "secret") {
		t.Fatal(string(b))
	}
}
func TestOTelPaths(t *testing.T) {
	for _, goos := range []string{"darwin", "linux", "windows"} {
		p := otelSources("/home/test", "/work", "", "", goos, "claude-code")
		managed := false
		shell := 0
		for _, s := range p {
			if s.Scope == "managed" {
				managed = true
			}
			if s.Scope == "shell" {
				shell++
			}
		}
		if !managed || shell < 7 {
			t.Fatalf("%s: %+v", goos, p)
		}
	}
}
func TestOTelReadAndProbe(t *testing.T) {
	f := inspectOTel("h", "w", "", "", "linux", "codex", nil, func(string) ([]byte, error) { return nil, nil }, func(addr string) bool { return addr == "127.0.0.1:4318" })
	if len(f) != 2 || f[0].Value != "not listening" || f[1].Value != "listening" {
		t.Fatalf("%+v", f)
	}
}

func TestStatusReadAndParseErrorsContinue(t *testing.T) {
	f := inspectOTel("home", "work", "", "", "linux", "claude-code", nil, func(path string) ([]byte, error) {
		if strings.HasSuffix(path, ".zshrc") {
			return nil, os.ErrPermission
		}
		if strings.HasSuffix(path, "settings.json") {
			return []byte("{bad"), nil
		}
		return nil, os.ErrNotExist
	}, func(string) bool { return false })
	n := 0
	for _, v := range f {
		if v.Class == "error" {
			n++
		}
	}
	if n < 2 {
		t.Fatal(f)
	}
}
func TestStatusShellProfileFixture(t *testing.T) {
	block := "export OTEL_EXPORTER_OTLP_ENDPOINT=https://ingestion.us.bronto.io\r\nexport OTEL_EXPORTER_OTLP_HEADERS='x-bronto-api-key=secret'\r\n"
	f := detectShell(".zshrc", []byte(strings.Repeat(block, 4)))
	warnings := 0
	for _, v := range f {
		if strings.Contains(v.Value, "secret") {
			t.Fatal(v)
		}
		if v.Class == "warning" {
			warnings++
		}
	}
	if warnings != 10 {
		t.Fatal(warnings)
	}
	summary := otelStatusSummary("claude-code", f)
	if !strings.Contains(summary, "ingestion.us.bronto.io") || !strings.Contains(summary, ".zshrc") {
		t.Fatal(summary)
	}
	if classifyEndpoint("localhost:4317") != "collector" {
		t.Fatal("scheme-less collector")
	}
}
func TestWindowsAdditionalProfiles(t *testing.T) {
	f := windowsProfileSources(map[string]string{"OneDrive": "cloud", "ProgramFiles": "programs", "WINDIR": "windows"})
	if len(f) != 8 {
		t.Fatal(f)
	}
	for _, part := range []string{"PowerShell", "WindowsPowerShell", "System32"} {
		found := false
		for _, v := range f {
			found = found || strings.Contains(v.Path, part)
		}
		if !found {
			t.Fatal(part)
		}
	}
}

// Detection reads the settings file setup writes, $CLAUDE_CONFIG_DIR included.
func TestOTelSourcesFollowClaudeConfigDir(t *testing.T) {
	for _, s := range otelSources("/home/test", "/work", "/custom", "", "linux", "claude-code") {
		if s.Scope == "user" && s.Path != filepath.Join("/custom", "settings.json") {
			t.Fatalf("user settings read from %s", s.Path)
		}
	}
}
