package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/bronto-community/bronto-cli/internal/clierr"
	"github.com/pelletier/go-toml/v2"
)

type otelFinding struct {
	Source string `json:"source"`
	Scope  string `json:"scope"`
	Name   string `json:"name"`
	Value  string `json:"value"`
	Class  string `json:"class"`
}
type otelSource struct{ Path, Scope, Format string }

const codexLogsWarning = "Codex always logs each tool call with its full arguments, so commands, file paths and patches are sent even without --content."

func classifyEndpoint(raw string) string {
	if raw == "" {
		return "none"
	}
	if !strings.Contains(raw, "://") {
		raw = "http://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "vendor"
	}
	host := strings.ToLower(u.Hostname())
	if host == "localhost" || host == "127.0.0.1" || host == "::1" || host == "host.docker.internal" || u.Port() == "4317" || u.Port() == "4318" {
		return "collector"
	}
	if strings.HasPrefix(host, "ingestion.") && strings.HasSuffix(host, ".bronto.io") && len(host) > len("ingestion..bronto.io") {
		return "bronto"
	}
	return "vendor"
}
func safeEndpoint(raw string) string {
	if !strings.Contains(raw, "://") {
		raw = "http://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "(invalid endpoint)"
	}
	u.User = nil
	u.RawQuery = ""
	u.Fragment = ""
	return u.String()
}
func otelVariable(k string) bool {
	return strings.HasPrefix(k, "OTEL_") || k == "CLAUDE_CODE_ENABLE_TELEMETRY" || k == "CLAUDE_CODE_ENHANCED_TELEMETRY_BETA"
}
func finding(source, scope, name, value string) otelFinding {
	c := "none"
	upper := strings.ToUpper(name)
	switch {
	case strings.Contains(upper, "HEADER"), strings.Contains(upper, "KEY"), strings.Contains(upper, "TOKEN"), strings.Contains(upper, "SECRET"), strings.Contains(upper, "PASSWORD"):
		if strings.Contains(strings.ToLower(value), "x-bronto-api-key") {
			value = "x-bronto-api-key=…"
		} else {
			value = "(redacted)"
		}
	case strings.Contains(upper, "ENDPOINT"):
		c = classifyEndpoint(value)
		value = safeEndpoint(value)
	default:
		// Arbitrary OTel attributes can contain credentials. Only bounded switches
		// and exporter/protocol choices are displayed verbatim.
		switch value {
		case "0", "1", "true", "false", "otlp", "none", "console", "http/protobuf", "http/json", "grpc", "binary":
		default:
			value = "(set)"
		}
	}
	return otelFinding{Source: source, Scope: scope, Name: name, Value: value, Class: c}
}
func detectOTelEnv(source, scope string, env map[string]string) []otelFinding {
	var keys []string
	for k := range env {
		if otelVariable(k) {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	out := make([]otelFinding, 0, len(keys))
	for _, k := range keys {
		out = append(out, finding(source, scope, k, env[k]))
	}
	return out
}

var shellOTelRE = regexp.MustCompile(`(?i)^\s*(?:export\s+|\$env:|set\s+-(?:gx|xg|x)\s+)?((?:OTEL_[A-Z0-9_]+)|CLAUDE_CODE_ENABLE_TELEMETRY|CLAUDE_CODE_ENHANCED_TELEMETRY_BETA)\s*(?:=\s*|\s+)(.*)$`)

func detectShell(path string, b []byte) []otelFinding {
	var out []otelFinding
	seen := map[string]bool{}
	for i, line := range strings.Split(string(b), "\n") {
		m := shellOTelRE.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		v := strings.TrimSpace(m[2])
		if len(v) > 0 && (v[0] == '\'' || v[0] == '"') {
			if j := strings.IndexByte(v[1:], v[0]); j >= 0 {
				v = v[1 : j+1]
			}
		} else {
			v = strings.TrimSpace(strings.SplitN(v, "#", 2)[0])
		}
		name := strings.ToUpper(m[1])
		source := fmt.Sprintf("%s:%d", path, i+1)
		out = append(out, finding(source, "shell", name, v))
		if seen[name] {
			out = append(out, otelFinding{source, "shell", name, "variable set more than once in this profile", "warning"})
		}
		seen[name] = true
		if name == "OTEL_EXPORTER_OTLP_HEADERS" {
			out = append(out, otelFinding{source, "shell", name, "global export sends the key to every OTel program", "warning"})
		}
	}
	return out
}
func detectClaude(path, scope string, b []byte) ([]otelFinding, error) {
	doc, env, err := claudeSettings(path, b)
	if err != nil {
		return nil, err
	}
	out := detectOTelEnv(path, scope, env)
	if _, ok := doc["otelHeadersHelper"]; ok {
		out = append(out, otelFinding{path, scope, "otelHeadersHelper", "(configured; command redacted)", "none"})
	}
	return out, nil
}
func detectCodex(path, scope string, b []byte) ([]otelFinding, error) {
	var doc map[string]any
	if err := toml.Unmarshal(b, &doc); err != nil {
		return nil, clierr.New("config_parse_error", path+": invalid TOML")
	}
	var out []otelFinding
	var walk func(string, any)
	walk = func(name string, v any) {
		if m, ok := v.(map[string]any); ok {
			if strings.Contains(name, "headers") {
				out = append(out, finding(path, scope, name, "redacted"))
				return
			}
			var keys []string
			for k := range m {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, k := range keys {
				walk(name+"."+k, m[k])
			}
			return
		}
		out = append(out, finding(path, scope, name, fmt.Sprint(v)))
	}
	if v, ok := doc["otel"]; ok {
		walk("otel", v)
		if ot, ok := v.(map[string]any); ok && ot["exporter"] != nil && ot["exporter"] != "none" {
			out = append(out, otelFinding{path, scope, "tool-details", codexLogsWarning, "warning"})
		}
	}
	return out, nil
}

// claudeSettings is a Claude Code settings file and the "env" in it.
func claudeSettings(path string, b []byte) (map[string]json.RawMessage, map[string]string, error) {
	doc, err := jsonObject(b)
	if err != nil {
		return nil, nil, err
	}
	env := map[string]string{}
	if raw, ok := doc["env"]; ok {
		if err := json.Unmarshal(raw, &env); err != nil || env == nil {
			return nil, nil, clierr.New("config_parse_error", path+": env must be an object of strings")
		}
	}
	return doc, env, nil
}

// Managed paths verified against https://code.claude.com/docs/en/managed-settings.
func managedSettingsPath(goos string) string {
	switch goos {
	case "darwin":
		return "/Library/Application Support/ClaudeCode/managed-settings.json"
	case "windows":
		return `C:\Program Files\ClaudeCode\managed-settings.json`
	default:
		return "/etc/claude-code/managed-settings.json"
	}
}
func otelSources(home, work, override, goos, agent string) []otelSource {
	var out []otelSource
	for _, p := range []string{".zshrc", ".zprofile", ".bashrc", ".bash_profile", ".profile", ".config/fish/config.fish"} {
		out = append(out, otelSource{filepath.Join(home, filepath.FromSlash(p)), "shell", "shell"})
	}
	if goos == "windows" {
		for _, dir := range []string{filepath.Join(home, "Documents", "PowerShell"), filepath.Join(home, "Documents", "WindowsPowerShell")} {
			if dir != "" {
				for _, p := range []string{"profile.ps1", "Microsoft.PowerShell_profile.ps1"} {
					out = append(out, otelSource{filepath.Join(dir, p), "shell", "shell"})
				}
			}
		}
	} else {
		out = append(out, otelSource{filepath.Join(home, ".config", "powershell", "Microsoft.PowerShell_profile.ps1"), "shell", "shell"})
	}
	if agent == "claude-code" {
		out = append(out, otelSource{claudeSettingsPath(home, override), "user", "json"}, otelSource{filepath.Join(work, ".claude", "settings.json"), "project", "json"}, otelSource{filepath.Join(work, ".claude", "settings.local.json"), "local", "json"}, otelSource{managedSettingsPath(goos), "managed", "json"})
	} else {
		out = append(out, otelSource{agentConfigPath(home, override, agent), "user", "toml"})
		// An administrator's requirements.toml (and the legacy
		// managed_config.toml) override the user's config.
		if goos == "windows" {
			out = append(out, otelSource{`C:\ProgramData\OpenAI\Codex\requirements.toml`, "managed", "toml"})
		} else {
			out = append(out, otelSource{"/etc/codex/requirements.toml", "managed", "toml"}, otelSource{"/etc/codex/managed_config.toml", "managed", "toml"})
		}
	}
	return out
}
func inspectOTel(home, work, override, goos, agent string, env map[string]string, read func(string) ([]byte, error), probe func(string) bool) []otelFinding {
	out := detectOTelEnv("environment", "environment", env)
	sources := otelSources(home, work, override, goos, agent)
	if goos == "windows" {
		sources = append(sources, windowsProfileSources(env)...)
	}
	settingsEnv := map[string]bool{} // name=value of each Claude Code settings env entry
	for _, s := range sources {
		b, err := read(s.Path)
		if errors.Is(err, os.ErrNotExist) || b == nil && err == nil {
			continue
		}
		if err != nil {
			out = append(out, otelFinding{s.Path, s.Scope, "read error", err.Error(), "error"})
			continue
		}
		var f []otelFinding
		switch s.Format {
		case "shell":
			f = detectShell(s.Path, b)
		case "json":
			f, err = detectClaude(s.Path, s.Scope, b)
			// Project settings are ignored by effectiveSettings, so they
			// mustn't hide a variable the environment really sets.
			if err == nil && s.Scope != "project" {
				_, senv, _ := claudeSettings(s.Path, b)
				for k, v := range senv {
					settingsEnv[k+"="+v] = true
				}
			}
		case "toml":
			f, err = detectCodex(s.Path, s.Scope, b)
		}
		if err != nil {
			out = append(out, otelFinding{s.Path, s.Scope, "parse error", err.Error(), "error"})
			continue
		}
		out = append(out, f...)
	}
	for _, addr := range []string{"127.0.0.1:4317", "127.0.0.1:4318"} {
		v := "not listening"
		c := "none"
		if probe(addr) {
			v = "listening"
			c = "collector"
		}
		out = append(out, otelFinding{addr, "listener", "local collector", v, c})
	}
	if env["CLAUDECODE"] == "1" {
		out = dropClaudeCodeEnv(out, env, settingsEnv)
	}
	return out
}

// dropClaudeCodeEnv leaves out what Claude Code puts in the environment of
// the commands it runs: the "env" of its settings files. Run there, setup
// would otherwise report its own settings as also set in the environment.
// It compares the values themselves, not the findings' redacted ones, which
// look the same for two different keys.
func dropClaudeCodeEnv(in []otelFinding, env map[string]string, settings map[string]bool) []otelFinding {
	out := in[:0:0]
	for _, f := range in {
		if f.Scope == "environment" && settings[f.Name+"="+env[f.Name]] {
			continue
		}
		out = append(out, f)
	}
	return out
}

var collectorListening = func(addr string) bool {
	c, err := net.DialTimeout("tcp", addr, 150*time.Millisecond)
	if err != nil {
		return false
	}
	_ = c.Close()
	return true
}

func currentOTel(agent string) ([]otelFinding, error) {
	home, err := agentHomeDir()
	if err != nil {
		return nil, err
	}
	work, err := os.Getwd()
	if err != nil {
		return nil, err
	}
	env := map[string]string{}
	for _, e := range os.Environ() {
		k, v, _ := strings.Cut(e, "=")
		env[k] = v
	}
	out := inspectOTel(home, work, agentHomeOverride(agent), runtime.GOOS, agent, env, os.ReadFile, collectorListening)
	return append(out, persistedOTelEnv()...), nil
}

func windowsProfileSources(env map[string]string) []otelSource {
	var out []otelSource
	for _, dir := range []string{joinEnvPath(env, "OneDrive", "Documents", "PowerShell"), joinEnvPath(env, "OneDrive", "Documents", "WindowsPowerShell"), joinEnvPath(env, "ProgramFiles", "PowerShell", "7"), joinEnvPath(env, "WINDIR", "System32", "WindowsPowerShell", "v1.0")} {
		if dir == "" {
			continue
		}
		for _, name := range []string{"profile.ps1", "Microsoft.PowerShell_profile.ps1"} {
			out = append(out, otelSource{filepath.Join(dir, name), "shell", "shell"})
		}
	}
	return out
}
func joinEnvPath(env map[string]string, key string, parts ...string) string {
	value := ""
	for k, v := range env {
		if strings.EqualFold(k, key) {
			value = v
			break
		}
	}
	if value == "" {
		return ""
	}
	return filepath.Join(append([]string{value}, parts...)...)
}
func otelStatusSummary(agent string, f []otelFinding) string {
	lines := []string{agent + ": telemetry summary"}
	endpoints := map[string]bool{}
	settings := map[string]bool{}
	for _, v := range f {
		if v.Class == "warning" {
			lines = append(lines, "  Warning: "+v.Value)
		}
		if v.Class == "bronto" || v.Class == "vendor" || v.Class == "collector" {
			item := v.Value + " from " + v.Source
			if !endpoints[item] {
				lines = append(lines, "  Sends to "+item+" ("+v.Class+")")
				endpoints[item] = true
			}
		} else if v.Scope != "listener" {
			settings[v.Name] = true
		}
	}
	if len(endpoints) == 0 {
		lines = append(lines, "  No configured destination found.")
	}
	names := make([]string, 0, len(settings))
	for k := range settings {
		names = append(names, k)
	}
	sort.Strings(names)
	if len(names) > 0 {
		lines = append(lines, "  Also set: "+strings.Join(names, ", "))
	}
	return strings.Join(lines, "\n")
}

// claudeSettingsPath is Claude Code's user settings file; override is
// $CLAUDE_CONFIG_DIR.
func claudeSettingsPath(home, override string) string {
	if override == "" {
		override = filepath.Join(home, ".claude")
	}
	return filepath.Join(override, "settings.json")
}
