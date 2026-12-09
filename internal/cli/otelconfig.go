package cli

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"

	"github.com/bronto-community/bronto-cli/internal/clierr"
	"github.com/pelletier/go-toml/v2"
)

// configSetting is one --config key=value: a telemetry setting written after
// setup's defaults. An empty value removes the key, so the default applies.
type configSetting struct {
	Key   string
	Value any // a string for Claude Code; a TOML value for Codex; nil removes
}

// Claude Code: its OpenTelemetry environment variables.
var claudeConfigKeyRE = regexp.MustCompile(`^(OTEL|CLAUDE_CODE_OTEL)_[A-Z0-9_]+$|^CLAUDE_CODE_ENHANCED_TELEMETRY_BETA$`)

// Codex: a key in its [otel] table, dotted for a nested one.
var codexConfigKeyRE = regexp.MustCompile(`^[a-z][a-z0-9_]*(\.[a-z][a-z0-9_-]*)*$`)

// parseConfigSettings checks --config values. Where telemetry goes and the key
// it sends with stay setup's, so a setting can't send Bronto's key elsewhere;
// raw API bodies stay off.
func parseConfigSettings(agent string, raw []string) ([]configSetting, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	if agent != "claude-code" && agent != "codex" {
		return nil, clierr.New("usage_invalid_flags", "--config sets telemetry settings, and "+agent+" has none")
	}
	var out []configSetting
	for _, r := range raw {
		k, v, ok := strings.Cut(r, "=")
		k = strings.TrimSpace(k)
		if !ok || k == "" {
			return nil, clierr.New("usage_invalid_flags", "--config takes key=value, not "+r).
				WithHint("For example --config " + map[string]string{"claude-code": "CLAUDE_CODE_OTEL_CONTENT_MAX_LENGTH=200000", "codex": "tool_result.max_bytes=8192"}[agent] + "; key= puts back the default.")
		}
		if why := deniedConfigKey(agent, k); why != "" {
			return nil, clierr.New("usage_invalid_flags", "--config can't set "+k+": "+why)
		}
		s := configSetting{Key: k}
		switch {
		case v == "":
		case agent == "codex":
			s.Value = codexConfigValue(v)
		default:
			s.Value = v
		}
		// The last one for a key wins.
		out = slicesDeleteKey(out, k)
		out = append(out, s)
	}
	return out, nil
}

func deniedConfigKey(agent, k string) string {
	if agent == "codex" {
		if !codexConfigKeyRE.MatchString(k) {
			return "not a key in Codex's [otel] table (lowercase, dotted for a nested key)"
		}
		switch strings.SplitN(k, ".", 2)[0] {
		case "exporter", "trace_exporter", "metrics_exporter", "headers_helper":
			return "setup sets where telemetry goes and the key it sends with"
		}
		return ""
	}
	switch {
	case !claudeConfigKeyRE.MatchString(k):
		return "not one of Claude Code's OpenTelemetry variables (OTEL_*, CLAUDE_CODE_OTEL_*)"
	case strings.HasPrefix(k, "OTEL_EXPORTER_OTLP_") || strings.HasSuffix(k, "_EXPORTER"):
		return "setup sets where telemetry goes and the key it sends with"
	case k == rawBodiesVariable:
		return "raw API bodies carry the whole conversation and stay off"
	}
	return ""
}

// codexConfigValue reads v as a TOML value (true, 8192, "text"); anything
// else is a string.
func codexConfigValue(v string) any {
	var doc map[string]any
	if toml.Unmarshal([]byte("v = "+v), &doc) == nil {
		return doc["v"]
	}
	return v
}

func slicesDeleteKey(s []configSetting, k string) []configSetting {
	out := s[:0]
	for _, v := range s {
		if v.Key != k {
			out = append(out, v)
		}
	}
	return out
}

// applyClaudeConfig writes the settings into env.
func applyClaudeConfig(env map[string]string, config []configSetting) {
	for _, s := range config {
		if s.Value == nil {
			delete(env, s.Key)
		} else {
			env[s.Key] = s.Value.(string)
		}
	}
}

// applyCodexConfig writes the settings into the [otel] table, making nested
// tables as needed.
func applyCodexConfig(ot map[string]any, config []configSetting) {
	for _, s := range config {
		path := strings.Split(s.Key, ".")
		m := ot
		for _, p := range path[:len(path)-1] {
			next, ok := m[p].(map[string]any)
			if !ok {
				if s.Value == nil {
					m = nil
					break
				}
				next = map[string]any{}
				m[p] = next
			}
			m = next
		}
		if m == nil {
			continue
		}
		if s.Value == nil {
			delete(m, path[len(path)-1])
		} else {
			m[path[len(path)-1]] = s.Value
		}
	}
}

// describeContent says what content the updated settings send, read from the
// settings themselves so hand-set and --config values show too.
func describeContent(agent string, updated []byte) string {
	var sent, not []string
	add := func(on bool, what string) {
		if on {
			sent = append(sent, what)
		} else {
			not = append(not, what)
		}
	}
	if agent == "codex" {
		var doc map[string]any
		_ = toml.Unmarshal(updated, &doc)
		ot, _ := doc["otel"].(map[string]any)
		add(ot["log_user_prompt"] == true, "prompts")
		add(ot["log_agent_responses"] == true, "responses")
		m, _ := ot["tool_result"].(map[string]any)
		n, set := m["max_bytes"].(int64)
		switch {
		case !set:
			sent = append(sent, "up to 2 KiB of each tool's output")
		case n > 0:
			sent = append(sent, fmt.Sprintf("up to %d bytes of each tool's output", n))
		default:
			not = append(not, "tool output")
		}
	} else {
		var doc struct {
			Env map[string]string `json:"env"`
		}
		_ = json.Unmarshal(updated, &doc)
		env := doc.Env
		prompts := env["OTEL_LOG_USER_PROMPTS"] == "1"
		add(prompts, "prompts")
		add(env["OTEL_LOG_ASSISTANT_RESPONSES"] == "1" || prompts && env["OTEL_LOG_ASSISTANT_RESPONSES"] == "", "responses")
		add(env["OTEL_LOG_TOOL_DETAILS"] == "1", "tool details")
		add(env["OTEL_LOG_TOOL_CONTENT"] == "1", "tool output")
	}
	switch {
	case len(sent) == 0 && agent == "codex":
		return "; no prompts, responses or tool output"
	case len(sent) == 0:
		return "; repository names; no prompts, responses or tool content"
	case len(not) == 0 && agent == "claude-code":
		return ", with prompts, responses, tool details and tool output (not raw API bodies)"
	case len(not) == 0:
		return ", with " + joinLast(sent, " and ")
	}
	return ", with " + joinLast(sent, " and ") + "; no " + joinLast(not, " or ")
}

func joinLast(s []string, last string) string {
	if len(s) < 2 {
		return strings.Join(s, "")
	}
	return strings.Join(s[:len(s)-1], ", ") + last + s[len(s)-1]
}

// configSummary lists the settings for the plan.
func configSummary(config []configSetting) string {
	var parts []string
	for _, s := range config {
		if s.Value == nil {
			parts = append(parts, s.Key+" back to its default")
			continue
		}
		v, _ := toml.Marshal(map[string]any{"v": s.Value})
		val := strings.TrimSpace(strings.TrimPrefix(string(v), "v = "))
		if str, ok := s.Value.(string); ok {
			val = str
		}
		parts = append(parts, s.Key+"="+val)
	}
	return strings.Join(parts, ", ")
}
