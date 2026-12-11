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
	f, err := detectCodex("config", "user", []byte("[otel]\nlog_user_prompt = true\n[otel.exporter.otlp-http]\nendpoint='https://vendor'\n[otel.exporter.otlp-http.headers]\nAuthorization='secret'\n"))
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
		p := otelSources("/home/test", "/work", "", goos, "claude-code")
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
	f := inspectOTel("h", "w", "", "linux", "codex", nil, func(string) ([]byte, error) { return nil, nil }, func(addr string) bool { return addr == "127.0.0.1:4318" })
	if len(f) != 2 || f[0].Value != "not listening" || f[1].Value != "listening" {
		t.Fatalf("%+v", f)
	}
}

// An administrator's Codex telemetry is managed: setup must leave it alone and
// status must say so, not report it as the user's own settings.
func TestCodexManagedTelemetryKeepsItsScope(t *testing.T) {
	managed := []byte("[otel.exporter.otlp-http]\nendpoint='https://otel.example.com'\n")
	for _, c := range []struct{ goos, path string }{
		{"linux", "/etc/codex/requirements.toml"},
		{"linux", "/etc/codex/managed_config.toml"},
		{"darwin", "/etc/codex/requirements.toml"},
		{"windows", `C:\ProgramData\OpenAI\Codex\requirements.toml`},
	} {
		f := inspectOTel("home", "work", "", c.goos, "codex", nil, func(p string) ([]byte, error) {
			if p == c.path {
				return managed, nil
			}
			return nil, os.ErrNotExist
		}, func(string) bool { return false })
		if got := otelAddPolicy(f); got != "managed" {
			t.Fatalf("%s %s: policy %q, findings %+v", c.goos, c.path, got, f)
		}
		if state, _, _ := telemetryState("codex", f); state != "managed" {
			t.Fatalf("%s %s: state %q", c.goos, c.path, state)
		}
	}
	user := inspectOTel("home", "work", "", "linux", "codex", nil, func(p string) ([]byte, error) {
		if strings.HasSuffix(p, "/.codex/config.toml") {
			return managed, nil
		}
		return nil, os.ErrNotExist
	}, func(string) bool { return false })
	if got := otelAddPolicy(user); got != "configure" {
		t.Fatalf("user config: policy %q", got)
	}
}

// Run by Claude Code, setup sees Claude Code's own settings env in its
// environment: those aren't telemetry set elsewhere. A variable the settings
// don't set, or set to another value, still is.
func TestClaudeCodeSettingsEnvIsNotTheEnvironment(t *testing.T) {
	settings := []byte(`{"env":{"OTEL_EXPORTER_OTLP_ENDPOINT":"https://ingestion.eu.bronto.io","CLAUDE_CODE_ENABLE_TELEMETRY":"1"}}`)
	read := func(p string) ([]byte, error) {
		if strings.HasSuffix(filepath.ToSlash(p), "/.claude/settings.json") {
			return settings, nil
		}
		return nil, os.ErrNotExist
	}
	env := map[string]string{
		"OTEL_EXPORTER_OTLP_ENDPOINT":  "https://ingestion.eu.bronto.io",
		"CLAUDE_CODE_ENABLE_TELEMETRY": "1",
		"OTEL_EXPORTER_OTLP_HEADERS":   "x-other=1",
	}
	inEnv := func(f []otelFinding) []string {
		var names []string
		for _, x := range f {
			if x.Scope == "environment" {
				names = append(names, x.Name)
			}
		}
		return names
	}
	none := func(string) bool { return false }
	if got := inEnv(inspectOTel("home", "work", "", "linux", "claude-code", env, read, none)); len(got) != 3 {
		t.Fatalf("outside Claude Code: environment = %v", got)
	}
	env["CLAUDECODE"] = "1"
	if got := inEnv(inspectOTel("home", "work", "", "linux", "claude-code", env, read, none)); len(got) != 1 || got[0] != "OTEL_EXPORTER_OTLP_HEADERS" {
		t.Fatalf("inside Claude Code: environment = %v", got)
	}

	// Two different keys look the same once redacted: the environment's is
	// still reported, and the settings' own one isn't.
	settings = []byte(`{"env":{"OTEL_EXPORTER_OTLP_HEADERS":"x-bronto-api-key=settings-key"}}`)
	env = map[string]string{"CLAUDECODE": "1", "OTEL_EXPORTER_OTLP_HEADERS": "x-bronto-api-key=other-key"}
	if got := inEnv(inspectOTel("home", "work", "", "linux", "claude-code", env, read, none)); len(got) != 1 {
		t.Fatalf("another key: environment = %v", got)
	}
	env["OTEL_EXPORTER_OTLP_HEADERS"] = "x-bronto-api-key=settings-key"
	if got := inEnv(inspectOTel("home", "work", "", "linux", "claude-code", env, read, none)); len(got) != 0 {
		t.Fatalf("the settings' key: environment = %v", got)
	}

	// Project settings aren't applied by setup, so a matching project file
	// doesn't hide a variable the shell really sets.
	project := func(p string) ([]byte, error) {
		if filepath.ToSlash(p) == "work/.claude/settings.json" {
			return []byte(`{"env":{"OTEL_EXPORTER_OTLP_ENDPOINT":"https://vendor.example"}}`), nil
		}
		return nil, os.ErrNotExist
	}
	env = map[string]string{"CLAUDECODE": "1", "OTEL_EXPORTER_OTLP_ENDPOINT": "https://vendor.example"}
	if got := inEnv(inspectOTel("home", "work", "", "linux", "claude-code", env, project, none)); len(got) != 1 {
		t.Fatalf("a project file hid the shell's endpoint: environment = %v", got)
	}
}

func TestStatusReadAndParseErrorsContinue(t *testing.T) {
	f := inspectOTel("home", "work", "", "linux", "claude-code", nil, func(path string) ([]byte, error) {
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
	for _, s := range otelSources("/home/test", "/work", "/custom", "linux", "claude-code") {
		if s.Scope == "user" && s.Path != filepath.Join("/custom", "settings.json") {
			t.Fatalf("user settings read from %s", s.Path)
		}
	}
}

// status reports where the agent actually sends telemetry: the settings that
// take precedence, not whichever file mentions Bronto.
func TestTelemetryStateFollowsPrecedence(t *testing.T) {
	const bronto = "https://ingestion.eu.bronto.io"
	const vendor = "https://otel.vendor.example"
	shell := detectShell(".zshrc", []byte("export CLAUDE_CODE_ENABLE_TELEMETRY=1\nexport OTEL_EXPORTER_OTLP_ENDPOINT="+bronto+"\n"))
	claude := func(scope, endpoint string, extra ...string) []otelFinding {
		t.Helper()
		env := `"CLAUDE_CODE_ENABLE_TELEMETRY":"1","OTEL_EXPORTER_OTLP_ENDPOINT":"` + endpoint + `"`
		for _, e := range extra {
			env += "," + e
		}
		f, err := detectClaude(scope+".json", scope, []byte(`{"env":{`+env+`}}`))
		if err != nil {
			t.Fatal(err)
		}
		return f
	}
	cat := func(parts ...[]otelFinding) []otelFinding {
		var out []otelFinding
		for _, p := range parts {
			out = append(out, p...)
		}
		return out
	}
	cases := []struct {
		name, want string
		findings   []otelFinding
	}{
		{"user settings override the shell", "other", cat(shell, claude("user", vendor))},
		{"the shell alone", "bronto", shell},
		{"a project's exporter settings are ignored", "bronto", cat(claude("user", bronto), claude("project", vendor))},
		{"local overrides user", "other", cat(claude("user", bronto), claude("local", vendor))},
		{"a per-signal logs endpoint beats the general one", "other", claude("user", bronto, `"OTEL_EXPORTER_OTLP_LOGS_ENDPOINT":"`+vendor+`"`)},
		{"telemetry switched off", "off", cat(claude("user", bronto), claude("local", bronto, `"CLAUDE_CODE_ENABLE_TELEMETRY":"0"`))},
		{"every exporter none", "off", claude("user", bronto, `"OTEL_LOGS_EXPORTER":"none"`, `"OTEL_METRICS_EXPORTER":"none"`, `"OTEL_TRACES_EXPORTER":"none"`)},
	}
	for _, c := range cases {
		if got, _, _ := telemetryState("claude-code", c.findings); got != c.want {
			t.Errorf("%s: got %s, want %s", c.name, got, c.want)
		}
	}
	codex, err := detectCodex("config.toml", "user", []byte("[otel.exporter.otlp-http]\nendpoint='"+vendor+"/v1/logs'\n"))
	if err != nil {
		t.Fatal(err)
	}
	if got, _, _ := telemetryState("codex", cat(shell, codex)); got != "other" {
		t.Errorf("codex config over a Bronto shell export: got %s", got)
	}
}
