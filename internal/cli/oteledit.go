package cli

import (
	"encoding/json"
	"reflect"
	"strings"

	"github.com/bronto-community/bronto-cli/internal/clierr"
	"github.com/pelletier/go-toml/v2"
)

// contentVariables are Claude Code's content switches that --content turns
// on. OTEL_LOG_ASSISTANT_RESPONSES falls back to OTEL_LOG_USER_PROMPTS when
// unset, so it is always written explicitly.
var contentVariables = []string{"OTEL_LOG_USER_PROMPTS", "OTEL_LOG_ASSISTANT_RESPONSES", "OTEL_LOG_TOOL_DETAILS", "OTEL_LOG_TOOL_CONTENT"}

// Raw API bodies carry the whole conversation on every request: always off,
// even with --content. Written empty, not 0 (only 1 and file:<dir> are
// documented): empty is off however it's read, and as a settings value it
// overrides one inherited from the shell. file:<dir> is overridden too: it
// still exports api_request_body/api_response_body events.
const rawBodiesVariable = "OTEL_LOG_RAW_API_BODIES"

// repositoryVariable makes Claude Code tag metrics and events with the session's
// repository: vcs.repository.url.full, vcs.owner.name, vcs.repository.name and
// vcs.provider.name, derived from the git origin remote.
const repositoryVariable = "OTEL_METRICS_INCLUDE_REPOSITORY"

var otelExporters = []string{"exporter", "trace_exporter", "metrics_exporter"}
var otelSignals = []string{"LOGS", "TRACES", "METRICS"}

// otelEdit is one telemetry edit. helper: the agent reads its key through
// bronto setup headers (always for Claude Code; Codex 0.170+), so the key
// isn't written to the file.
// keepContent: content settings already there stay as they are (a rerun
// without --content); otherwise they are set to content's defaults. config:
// --config settings, written last.
type otelEdit struct {
	agent, endpoint, key                 string
	remove, content, keepContent, helper bool
	config                               []configSetting
}

// ours is whether an exporter endpoint is one setup writes: a Bronto
// ingestion host, or the configured ingestion endpoint (a custom ingest_url)
// and its per-signal paths.
func (e otelEdit) ours(raw string) bool {
	if classifyEndpoint(raw) == "bronto" {
		return true
	}
	base := strings.TrimRight(e.endpoint, "/")
	raw = strings.TrimRight(raw, "/")
	return base != "" && (raw == base || strings.HasPrefix(raw, base+"/"))
}

// editTelemetry sends all signals, and prompts, responses and tool content
// only with content. It never writes files, and keeps unrelated JSON fields /
// TOML tables and unknown OTel settings.
func editTelemetry(old []byte, e otelEdit) ([]byte, error) {
	if e.agent == "codex" {
		return editCodexTelemetry(old, e)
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
	if e.remove {
		owned := e.ours(env["OTEL_EXPORTER_OTLP_ENDPOINT"])
		other := false
		for _, signal := range otelSignals {
			k := "OTEL_EXPORTER_OTLP_" + signal + "_ENDPOINT"
			if v := env[k]; v != "" {
				if e.ours(v) {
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
				for _, k := range append([]string{rawBodiesVariable, "CLAUDE_CODE_ENHANCED_TELEMETRY_BETA"}, contentVariables...) {
					if env[k] == "1" || env[k] == "0" || k == rawBodiesVariable && env[k] == "" {
						delete(env, k)
					}
				}
				if env[repositoryVariable] == "true" {
					delete(env, repositoryVariable)
				}
				setClaudeNamespace(env, false)
			}
		}
		// Ours sends Bronto's key: never leave it for another endpoint.
		var h string
		if json.Unmarshal(doc["otelHeadersHelper"], &h) == nil && isOurHeadersHelper(h, e.agent) {
			delete(doc, "otelHeadersHelper")
		}
	} else {
		env["CLAUDE_CODE_ENABLE_TELEMETRY"] = "1"
		// Bronto puts OTLP logs in the collection named by service.namespace.
		setClaudeNamespace(env, true)
		base := strings.TrimRight(e.endpoint, "/")
		env["OTEL_EXPORTER_OTLP_PROTOCOL"] = "http/protobuf"
		env["OTEL_EXPORTER_OTLP_ENDPOINT"] = base
		// Per-signal values too: one exported in the shell would otherwise
		// send that signal, with Bronto's key, somewhere else. Settings win
		// over the shell for the same variable.
		for _, s := range otelSignals {
			env["OTEL_"+s+"_EXPORTER"] = "otlp"
			env["OTEL_EXPORTER_OTLP_"+s+"_ENDPOINT"] = base + "/v1/" + strings.ToLower(s)
			env["OTEL_EXPORTER_OTLP_"+s+"_PROTOCOL"] = "http/protobuf"
			delete(env, "OTEL_EXPORTER_OTLP_"+s+"_HEADERS")
		}
		for _, k := range contentVariables {
			if _, ok := env[k]; !ok || !e.keepContent {
				env[k] = map[bool]string{false: "0", true: "1"}[e.content]
			}
		}
		// Claude Code sends traces only with this on; a "0" set by hand is kept.
		if env["CLAUDE_CODE_ENHANCED_TELEMETRY_BETA"] != "0" {
			env["CLAUDE_CODE_ENHANCED_TELEMETRY_BETA"] = "1"
		}
		applyClaudeConfig(env, e.config)
		env[rawBodiesVariable] = ""
		setClaudeNamespace(env, true) // --config may have set the attributes
		// The repository (vcs.* from its origin remote) on metrics and events, for
		// per-repo views. Identity, not content; a "false" set by hand is kept.
		if env[repositoryVariable] != "false" {
			env[repositoryVariable] = "true"
		}
		// Headers, key included, come from the helper; none in the file.
		delete(env, "OTEL_EXPORTER_OTLP_HEADERS")
		helper, err := headersHelperCommand(e.agent)
		if err != nil {
			return nil, err
		}
		doc["otelHeadersHelper"], _ = json.Marshal(helper)
	}
	if e.remove && len(env) == 0 {
		delete(doc, "env")
	} else {
		doc["env"], _ = json.Marshal(env)
	}
	b, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return nil, err
	}
	if sameJSONBytes(old, b) || e.remove && old == nil {
		return old, nil
	}
	return append(b, '\n'), nil
}

func editCodexTelemetry(old []byte, e otelEdit) ([]byte, error) {
	doc := map[string]any{}
	if toml.Unmarshal(old, &doc) != nil {
		return nil, clierr.New("config_parse_error", "invalid Codex TOML")
	}
	ot, ok := doc["otel"].(map[string]any)
	if doc["otel"] != nil && !ok {
		return nil, clierr.New("config_parse_error", "otel must be a table")
	}
	if ot == nil {
		ot = map[string]any{}
	}
	ourHelper := func() bool { s, _ := ot["headers_helper"].(string); return isOurHeadersHelper(s, "codex") }
	if e.remove {
		removed := false
		for _, k := range otelExporters {
			if e.ours(exporterEndpoint(ot[k])) {
				delete(ot, k)
				removed = true
			}
		}
		if ourHelper() {
			delete(ot, "headers_helper") // it sends Bronto's key
		}
		// Only what setup wrote: a tool_result size of the user's own stays.
		if removed && (ot["exporter"] == nil || ot["exporter"] == "none") && (ot["trace_exporter"] == nil || ot["trace_exporter"] == "none") && (ot["metrics_exporter"] == nil || ot["metrics_exporter"] == "none") {
			delete(ot, "log_user_prompt")
			delete(ot, "log_agent_responses")
			if isNoToolOutput(ot["tool_result"]) {
				delete(ot, "tool_result")
			}
			for _, k := range otelExporters {
				delete(ot, k)
			}
		}
	} else {
		// Codex logs the first max_bytes (default 2 KiB) of every tool's output;
		// 0 sends none. Off is off: without content, none, whatever was set.
		// Guardian rationales are content too (off by default; opt-in).
		for _, k := range []string{"log_user_prompt", "log_agent_responses"} {
			if _, ok := ot[k]; !ok || !e.keepContent {
				ot[k] = e.content
			}
		}
		switch {
		case e.keepContent:
			if !e.content && ot["tool_result"] == nil {
				ot["tool_result"] = map[string]any{"max_bytes": int64(0)}
			}
		case e.content:
			delete(ot, "tool_result")
		default:
			ot["tool_result"] = map[string]any{"max_bytes": int64(0)}
			delete(ot, "log_guardian_assessments")
		}
		applyCodexConfig(ot, e.config)
		headers := map[string]any{"x-bronto-api-key": e.key, "x-bronto-collection": "codex"}
		if e.helper {
			helper, err := headersHelperCommand("codex")
			if err != nil {
				return nil, err
			}
			ot["headers_helper"] = helper
			headers = nil // the helper supplies them, key included
		} else {
			// Any helper's headers would override the key written below, ours
			// or another vendor's.
			delete(ot, "headers_helper")
		}
		for i, k := range otelExporters {
			exp := map[string]any{"endpoint": strings.TrimRight(e.endpoint, "/") + "/v1/" + strings.ToLower(otelSignals[i]), "protocol": "binary"}
			if headers != nil {
				exp["headers"] = headers
			}
			ot[k] = map[string]any{"otlp-http": exp}
		}
	}
	return setCodexOTelTable(old, doc, ot)
}

// setCodexOTelTable sets doc's [otel] table to ot (none when empty) and writes
// it into old in place of the [otel] tables there, keeping everything else
// as written. It refuses a layout it can't edit exactly.
func setCodexOTelTable(old []byte, doc, ot map[string]any) ([]byte, error) {
	var orig map[string]any
	_ = toml.Unmarshal(old, &orig)
	before, _ := toml.Marshal(orig)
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

// telemetrySecret is the key the agent sends now: from the keychain when its
// settings run our helper, else from the file (an earlier setup, an older
// Codex, or set by hand), which a rerun reuses and moves to the keychain.
func telemetrySecret(b []byte, agent string) (key string) {
	if agent == "codex" {
		var doc map[string]any
		if toml.Unmarshal(b, &doc) != nil {
			return ""
		}
		ot, _ := doc["otel"].(map[string]any)
		if s, _ := ot["headers_helper"].(string); isOurHeadersHelper(s, agent) {
			key, _ = otelKeyLoad(agent)
			return key
		}
		m, _ := ot["exporter"].(map[string]any)
		e, _ := m["otlp-http"].(map[string]any)
		h, _ := e["headers"].(map[string]any)
		key, _ = h["x-bronto-api-key"].(string)
		return key
	}
	var doc struct {
		Env    map[string]string `json:"env"`
		Helper string            `json:"otelHeadersHelper"`
	}
	if json.Unmarshal(b, &doc) != nil {
		return ""
	}
	if isOurHeadersHelper(doc.Helper, agent) {
		key, _ = otelKeyLoad(agent)
		return key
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

// setClaudeNamespace sets service.namespace=claude-code in OTEL_RESOURCE_ATTRIBUTES, or (set
// false) removes it when it has that value, keeping the other attributes.
func setClaudeNamespace(env map[string]string, set bool) {
	const value = "claude-code"
	const key = "service.namespace"
	var kept []string
	for _, pair := range strings.Split(env["OTEL_RESOURCE_ATTRIBUTES"], ",") {
		if k, _, _ := strings.Cut(pair, "="); strings.TrimSpace(pair) != "" && strings.TrimSpace(k) != key {
			kept = append(kept, strings.TrimSpace(pair))
		} else if !set && strings.TrimSpace(k) == key && strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(pair), key+"=")) != value {
			kept = append(kept, strings.TrimSpace(pair)) // someone else's namespace: keep it
		}
	}
	if set {
		kept = append(kept, key+"="+value)
	}
	if len(kept) == 0 {
		delete(env, "OTEL_RESOURCE_ATTRIBUTES")
		return
	}
	env["OTEL_RESOURCE_ATTRIBUTES"] = strings.Join(kept, ",")
}

// isNoToolOutput reports whether v is Codex's tool_result = { max_bytes = 0 },
// which setup writes when content is off.
func isNoToolOutput(v any) bool {
	m, _ := v.(map[string]any)
	return len(m) == 1 && m["max_bytes"] == int64(0)
}
