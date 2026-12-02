package cli

import (
	"encoding/json"
	"reflect"
	"strings"

	"github.com/bronto-community/bronto-cli/internal/clierr"
	"github.com/pelletier/go-toml/v2"
)

var contentVariables = []string{"CLAUDE_CODE_ENHANCED_TELEMETRY_BETA", "OTEL_LOG_USER_PROMPTS", "OTEL_LOG_TOOL_DETAILS", "OTEL_LOG_TOOL_CONTENT", "OTEL_LOG_RAW_API_BODIES"}
var otelExporters = []string{"exporter", "trace_exporter", "metrics_exporter"}

// editTelemetry sends all signals and no prompts, responses or tool content.
// It never writes files, and
// keeps unrelated JSON fields / TOML tables and unknown OTel settings.
func editTelemetry(old []byte, agent, endpoint, key string, remove bool) ([]byte, error) {
	if agent == "codex" {
		return editCodexTelemetry(old, endpoint, key, remove)
	}
	doc, err := jsonObject(old)
	if err != nil {
		return nil, err
	}
	env := map[string]string{}
	if raw, ok := doc["env"]; ok {
		if json.Unmarshal(raw, &env) != nil || env == nil {
			return nil, clierr.New("config_parse_error", "env must be an object of strings")
		}
	}
	if remove {
		owned := classifyEndpoint(env["OTEL_EXPORTER_OTLP_ENDPOINT"]) == "bronto"
		other := false
		for _, signal := range []string{"LOGS", "TRACES", "METRICS"} {
			k := "OTEL_EXPORTER_OTLP_" + signal + "_ENDPOINT"
			if v := env[k]; v != "" {
				if classifyEndpoint(v) == "bronto" {
					delete(env, k)
					delete(env, "OTEL_EXPORTER_OTLP_"+signal+"_HEADERS")
					delete(env, "OTEL_EXPORTER_OTLP_"+signal+"_PROTOCOL")
				} else {
					other = true
				}
			}
		}
		if owned {
			delete(env, "OTEL_EXPORTER_OTLP_ENDPOINT")
			if !other {
				for _, k := range []string{"OTEL_LOGS_EXPORTER", "OTEL_TRACES_EXPORTER", "OTEL_METRICS_EXPORTER"} {
					if env[k] == "otlp" {
						delete(env, k)
					}
				}
				if env["OTEL_EXPORTER_OTLP_PROTOCOL"] == "http/protobuf" {
					delete(env, "OTEL_EXPORTER_OTLP_PROTOCOL")
				}
				if strings.Contains(env["OTEL_EXPORTER_OTLP_HEADERS"], "x-bronto-api-key=") {
					delete(env, "OTEL_EXPORTER_OTLP_HEADERS")
				}
				if env["CLAUDE_CODE_ENABLE_TELEMETRY"] == "1" {
					delete(env, "CLAUDE_CODE_ENABLE_TELEMETRY")
				}
				for _, k := range contentVariables {
					if env[k] == "1" || env[k] == "0" {
						delete(env, k)
					}
				}
			}
		}
	} else {
		env["CLAUDE_CODE_ENABLE_TELEMETRY"] = "1"
		for _, s := range []string{"LOGS", "TRACES", "METRICS"} {
			env["OTEL_"+s+"_EXPORTER"] = "otlp"
			for _, suffix := range []string{"ENDPOINT", "HEADERS", "PROTOCOL"} {
				delete(env, "OTEL_EXPORTER_OTLP_"+s+"_"+suffix)
			}
		}
		env["OTEL_EXPORTER_OTLP_PROTOCOL"] = "http/protobuf"
		env["OTEL_EXPORTER_OTLP_ENDPOINT"] = strings.TrimRight(endpoint, "/")
		for _, k := range contentVariables {
			env[k] = "0"
		}
		// Claude Code sends traces only with this on.
		env["CLAUDE_CODE_ENHANCED_TELEMETRY_BETA"] = "1"
		env["OTEL_EXPORTER_OTLP_HEADERS"] = "x-bronto-api-key=" + key + ",x-bronto-collection=claude-code"
	}
	if remove && len(env) == 0 {
		delete(doc, "env")
	} else {
		doc["env"], _ = json.Marshal(env)
	}
	b, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return nil, err
	}
	if sameJSONBytes(old, b) || remove && old == nil {
		return old, nil
	}
	return append(b, '\n'), nil
}
func editCodexTelemetry(old []byte, endpoint, key string, remove bool) ([]byte, error) {
	doc := map[string]any{}
	if toml.Unmarshal(old, &doc) != nil {
		return nil, clierr.New("config_parse_error", "invalid Codex TOML")
	}
	before, _ := toml.Marshal(doc)
	ot, ok := doc["otel"].(map[string]any)
	if doc["otel"] != nil && !ok {
		return nil, clierr.New("config_parse_error", "otel must be a table")
	}
	if ot == nil {
		ot = map[string]any{}
	}
	if remove {
		removed := false
		for _, k := range otelExporters {
			if classifyEndpoint(exporterEndpoint(ot[k])) == "bronto" {
				delete(ot, k)
				removed = true
			}
		}
		if removed && (ot["exporter"] == nil || ot["exporter"] == "none") && (ot["trace_exporter"] == nil || ot["trace_exporter"] == "none") && (ot["metrics_exporter"] == nil || ot["metrics_exporter"] == "none") {
			delete(ot, "log_user_prompt")
			delete(ot, "log_agent_responses")
			delete(ot, "tool_result")
			for _, k := range otelExporters {
				delete(ot, k)
			}
		}
	} else {
		ot["log_user_prompt"] = false
		for i, k := range otelExporters {
			signal := []string{"logs", "traces", "metrics"}[i]
			ot[k] = map[string]any{"otlp-http": map[string]any{"endpoint": strings.TrimRight(endpoint, "/") + "/v1/" + signal, "protocol": "binary", "headers": map[string]any{"x-bronto-api-key": key, "x-bronto-collection": "codex"}}}
		}
	}
	if len(ot) == 0 {
		delete(doc, "otel")
	} else {
		doc["otel"] = ot
	}
	after, _ := toml.Marshal(doc)
	if string(before) == string(after) {
		return old, nil
	}
	block := ""
	if len(ot) > 0 {
		b, err := toml.Marshal(map[string]any{"otel": ot})
		if err != nil {
			return nil, err
		}
		block = string(b)
	}
	out := []byte(replaceTOMLTables(string(old), func(path []string) bool { return len(path) > 0 && path[0] == "otel" }, block))
	var got map[string]any
	if toml.Unmarshal(out, &got) != nil || !reflect.DeepEqual(got, doc) {
		return nil, clierr.New("config_parse_error", "cannot safely edit this TOML layout; use an explicit otel table")
	}
	return out, nil
}
func exporterEndpoint(v any) string {
	m, _ := v.(map[string]any)
	for _, kind := range []string{"otlp-http", "otlp-grpc"} {
		if exporter, ok := m[kind].(map[string]any); ok {
			s, _ := exporter["endpoint"].(string)
			return s
		}
	}
	return ""
}
func telemetrySecret(b []byte, agent string) (key string) {
	if agent == "codex" {
		var doc map[string]any
		if toml.Unmarshal(b, &doc) != nil {
			return ""
		}
		ot, _ := doc["otel"].(map[string]any)
		m, _ := ot["exporter"].(map[string]any)
		e, _ := m["otlp-http"].(map[string]any)
		h, _ := e["headers"].(map[string]any)
		key, _ = h["x-bronto-api-key"].(string)
		return key
	}
	var doc struct {
		Env map[string]string `json:"env"`
	}
	if json.Unmarshal(b, &doc) != nil {
		return ""
	}
	for _, pair := range strings.Split(doc.Env["OTEL_EXPORTER_OTLP_HEADERS"], ",") {
		k, v, _ := strings.Cut(pair, "=")
		if strings.TrimSpace(k) == "x-bronto-api-key" {
			key = v
		}
	}
	return key
}
func otelAddPolicy(f []otelFinding) string {
	for _, v := range f {
		if v.Scope == "managed" {
			return "managed"
		}
	}
	for _, v := range f {
		if v.Class == "collector" {
			return "collector"
		}
	}
	return "configure"
}
