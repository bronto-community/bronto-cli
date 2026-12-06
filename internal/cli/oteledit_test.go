package cli

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

const testEndpoint = "https://ingestion.eu.bronto.io"

// addEdit is setup's edit for agent: Claude Code always reads its key
// through the helper; Codex here keeps it in the file (before 0.170).
func addEdit(agent, key string, content bool) otelEdit {
	return otelEdit{agent: agent, endpoint: testEndpoint, key: key, content: content, helper: agent == "claude-code"}
}

func TestTelemetryEditors(t *testing.T) {
	clear(fakeKeychain)
	fakeKeychain["claude-code"] = "test-secret"
	for _, agent := range []string{"claude-code", "codex"} {
		t.Run(agent, func(t *testing.T) {
			old := []byte(`{"keep":42,"env":{"UNRELATED":"yes","OTEL_LOG_USER_PROMPTS":"1","OTEL_LOG_RAW_API_BODIES":"file:/tmp/bodies"}}`)
			if agent == "codex" {
				old = []byte("# keep\nmodel='test'\n[otel]\nenvironment='dev'\nlog_user_prompt=true\ntool_result = { max_bytes = 100 }\n")
			}
			next, err := editTelemetry(old, addEdit(agent, "test-secret", false))
			if err != nil {
				t.Fatal(err)
			}
			same, err := editTelemetry(next, addEdit(agent, "test-secret", false))
			if err != nil || !bytes.Equal(same, next) {
				t.Fatalf("no-op %s %v", same, err)
			}
			want := []string{"/v1/logs", "/v1/traces", "/v1/metrics", "binary", "environment = 'dev'", "log_user_prompt = false", "log_agent_responses = false"}
			if agent == "claude-code" {
				// No content; traces need the beta setting; per-signal
				// endpoints so a shell one can't divert a signal.
				want = []string{`"otelHeadersHelper"`, `"OTEL_RESOURCE_ATTRIBUTES": "service.namespace=claude-code"`,
					`"OTEL_EXPORTER_OTLP_LOGS_ENDPOINT": "https://ingestion.eu.bronto.io/v1/logs"`, `"OTEL_EXPORTER_OTLP_TRACES_PROTOCOL": "http/protobuf"`,
					`"OTEL_LOG_USER_PROMPTS": "0"`, `"OTEL_LOG_ASSISTANT_RESPONSES": "0"`, `"OTEL_LOG_TOOL_CONTENT": "0"`,
					`"CLAUDE_CODE_ENHANCED_TELEMETRY_BETA": "1"`, `"OTEL_TRACES_EXPORTER": "otlp"`, `"OTEL_METRICS_INCLUDE_REPOSITORY": "true"`}
			}
			for _, part := range want {
				if !strings.Contains(string(next), part) {
					t.Fatalf("missing %s: %s", part, next)
				}
			}
			if agent == "claude-code" && (strings.Contains(string(next), "test-secret") || !strings.Contains(string(next), `"OTEL_LOG_RAW_API_BODIES": ""`)) {
				t.Fatalf("key in Claude Code settings, or raw bodies not off: %s", next)
			}
			if found := telemetrySecret(next, agent); found != "test-secret" {
				t.Fatal(found)
			}
			removed, err := editTelemetry(next, otelEdit{agent: agent, remove: true})
			if err != nil || strings.Contains(string(removed), "test-secret") || !strings.Contains(string(removed), map[string]string{"claude-code": "UNRELATED", "codex": "model='test'"}[agent]) {
				t.Fatalf("%s %v", removed, err)
			}
			if agent == "claude-code" && (strings.Contains(string(removed), "OTEL_") || strings.Contains(string(removed), "otelHeadersHelper")) {
				t.Fatalf("remove left Bronto settings: %s", removed)
			}
			// Off is off: the size is set to none, and remove takes that out.
			if agent == "codex" && (!strings.Contains(string(next), "max_bytes = 0") || strings.Contains(string(removed), "tool_result")) {
				t.Fatalf("tool output not off, or left after remove: %s\n%s", next, removed)
			}
		})
	}
}

// Codex 0.170+ reads the key through [otel].headers_helper: no key in the
// file, and remove takes the helper out too.
func TestCodexHeadersHelper(t *testing.T) {
	clear(fakeKeychain)
	fakeKeychain["codex"] = "test-secret"
	e := addEdit("codex", "test-secret", false)
	e.helper = true
	next, err := editTelemetry([]byte("model = 'test'\n"), e)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(next), "test-secret") || strings.Contains(string(next), "x-bronto-api-key") || !strings.Contains(string(next), "headers_helper = ") || !strings.Contains(string(next), headersHelperArgs("codex")) {
		t.Fatalf("%s", next)
	}
	if found := telemetrySecret(next, "codex"); found != "test-secret" {
		t.Fatal(found)
	}
	// An older Codex again: the key goes back in the file and our helper goes.
	back, err := editTelemetry(next, addEdit("codex", "test-secret", false))
	if err != nil || strings.Contains(string(back), "headers_helper") || !strings.Contains(string(back), "test-secret") {
		t.Fatalf("%s %v", back, err)
	}
	removed, err := editTelemetry(next, otelEdit{agent: "codex", remove: true})
	if err != nil || strings.Contains(string(removed), "headers_helper") || strings.Contains(string(removed), "otel") {
		t.Fatalf("%s %v", removed, err)
	}
}

// Setup pointed at a custom ingest_url writes exporters for that host, which
// isn't a Bronto hostname: remove must still take them out (an older Codex
// would otherwise keep exporting with the key in the file), and only them.
func TestRemoveTakesOutCustomEndpointExporters(t *testing.T) {
	clear(fakeKeychain)
	fakeKeychain["claude-code"] = "test-secret"
	const custom = "https://otel.internal.example/ingest"
	for _, agent := range []string{"claude-code", "codex"} {
		add := addEdit(agent, "test-secret", false)
		add.endpoint = custom
		next, err := editTelemetry(nil, add)
		if err != nil || !strings.Contains(string(next), custom) {
			t.Fatalf("%s: %s %v", agent, next, err)
		}
		removed, err := editTelemetry(next, otelEdit{agent: agent, endpoint: custom, remove: true})
		if err != nil || strings.Contains(string(removed), custom) || strings.Contains(string(removed), "test-secret") {
			t.Fatalf("%s: %s %v", agent, removed, err)
		}
		// A lookalike host is someone else's.
		other := addEdit(agent, "test-secret", false)
		other.endpoint = custom + "-other"
		kept, _ := editTelemetry(nil, other)
		if again, _ := editTelemetry(kept, otelEdit{agent: agent, endpoint: custom, remove: true}); !strings.Contains(string(again), custom+"-other") {
			t.Fatalf("%s removed another endpoint: %s", agent, again)
		}
	}
}

// With the key in the file, any headers helper left in place would override
// it (Codex runs the helper when it supports one), so another vendor's goes too.
func TestCodexStaticHeadersDropAnotherHelper(t *testing.T) {
	old := []byte("[otel]\nheaders_helper = '/opt/vendor/print-headers'\n")
	next, err := editTelemetry(old, addEdit("codex", "test-secret", false))
	if err != nil || strings.Contains(string(next), "headers_helper") || !strings.Contains(string(next), "test-secret") {
		t.Fatalf("%s %v", next, err)
	}
}

func TestTelemetryPreservesOtherVendor(t *testing.T) {
	for _, agent := range []string{"claude-code", "codex"} {
		old := []byte(`{"env":{"OTEL_EXPORTER_OTLP_ENDPOINT":"https://vendor","OTEL_EXPORTER_OTLP_HEADERS":"secret"}}`)
		if agent == "codex" {
			old = []byte("[otel]\nexporter = { otlp-http = { endpoint = 'https://vendor', headers = { secret = 'x' } } }\n")
		}
		next, err := editTelemetry(old, otelEdit{agent: agent, remove: true})
		if err != nil || !bytes.Equal(old, next) {
			t.Fatalf("%s %v", next, err)
		}
	}
}
func TestOTelAddPolicy(t *testing.T) {
	for _, tc := range []struct{ name, scope, class, want string }{
		{"empty", "", "none", "configure"}, {"managed", "managed", "vendor", "managed"}, {"collector", "user", "collector", "collector"}, {"listening", "listener", "collector", "collector"}, {"vendor", "user", "vendor", "configure"}, {"bronto", "user", "bronto", "configure"}, {"shell", "shell", "vendor", "configure"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := otelAddPolicy([]otelFinding{{Scope: tc.scope, Class: tc.class}}); got != tc.want {
				t.Fatal(got)
			}
		})
	}
}

func TestTelemetryContent(t *testing.T) {
	for agent, want := range map[string][]string{
		"claude-code": {`"OTEL_LOG_USER_PROMPTS": "1"`, `"OTEL_LOG_ASSISTANT_RESPONSES": "1"`, `"OTEL_LOG_TOOL_CONTENT": "1"`, `"OTEL_LOG_TOOL_DETAILS": "1"`},
		"codex":       {"log_user_prompt = true", "log_agent_responses = true"},
	} {
		on, err := editTelemetry(nil, addEdit(agent, "k", true))
		if err != nil {
			t.Fatal(err)
		}
		for _, w := range want {
			if !strings.Contains(string(on), w) {
				t.Fatalf("%s lacks %s:\n%s", agent, w, on)
			}
		}
		if agent == "claude-code" && !strings.Contains(string(on), `"OTEL_LOG_RAW_API_BODIES": ""`) {
			t.Fatalf("raw API bodies not forced off under --content:\n%s", on)
		}
		// Rerunning without content turns it off again.
		if off, _ := editTelemetry(on, addEdit(agent, "k", false)); strings.Contains(string(off), want[0]) {
			t.Fatalf("%s kept content:\n%s", agent, off)
		}
	}
}

func TestParseVersion(t *testing.T) {
	for in, want := range map[string]bool{"codex-cli 0.170.0\n": true, "codex-cli 0.173.2": true, "codex-cli 0.169.9": false, "codex-cli 1.0.0-alpha.1": true, "codex-cli dev": false} {
		v, ok := parseVersion(in)
		if got := ok && !versionLess(v, codexHeadersHelperSince); got != want {
			t.Errorf("%q: got %v", in, got)
		}
	}
}

func TestChooseContent(t *testing.T) {
	yes := func() (bool, error) { return true, nil }
	for _, tc := range []struct {
		name                                            string
		flagSet, flag, configured, current, interactive bool
		want                                            bool
	}{
		{"flag on", true, true, false, false, false, true},
		{"flag off beats current", true, false, true, true, true, false},
		{"rerun keeps on", false, false, true, true, true, true},
		{"rerun keeps off, no question", false, false, true, false, true, false},
		{"new in a terminal asks", false, false, false, false, true, true},
		{"new without a terminal is off", false, false, false, false, false, false},
	} {
		if got, _ := chooseContent(tc.flagSet, tc.flag, tc.configured, tc.current, tc.interactive, yes); got != tc.want {
			t.Errorf("%s: got %v", tc.name, got)
		}
	}
}

func TestSetClaudeNamespace(t *testing.T) {
	env := map[string]string{"OTEL_RESOURCE_ATTRIBUTES": "team=core,service.namespace=old"}
	setClaudeNamespace(env, true)
	if env["OTEL_RESOURCE_ATTRIBUTES"] != "team=core,service.namespace=claude-code" {
		t.Fatal(env)
	}
	setClaudeNamespace(env, false)
	if env["OTEL_RESOURCE_ATTRIBUTES"] != "team=core" {
		t.Fatal(env)
	}
	env = map[string]string{"OTEL_RESOURCE_ATTRIBUTES": "service.namespace=mine"}
	if setClaudeNamespace(env, false); env["OTEL_RESOURCE_ATTRIBUTES"] != "service.namespace=mine" {
		t.Fatal(env)
	}
}

// Without content Codex sends no tool output and no guardian rationales;
// with it, Codex's default preview is back. Choosing replaces a size set
// earlier; a rerun that doesn't choose keeps it.
func TestCodexContentSwitches(t *testing.T) {
	off, err := editTelemetry([]byte("[otel]\nlog_guardian_assessments = true\n"), addEdit("codex", "k", false))
	if err != nil || !strings.Contains(string(off), "max_bytes = 0") || strings.Contains(string(off), "log_guardian_assessments") {
		t.Fatalf("%s %v", off, err)
	}
	on, err := editTelemetry(off, addEdit("codex", "k", true))
	if err != nil || strings.Contains(string(on), "tool_result") || strings.Contains(string(on), "max_bytes") {
		t.Fatalf("%s %v", on, err)
	}
	removed, err := editTelemetry(off, otelEdit{agent: "codex", remove: true})
	if err != nil || strings.Contains(string(removed), "otel") {
		t.Fatalf("%s %v", removed, err)
	}
	own := []byte("[otel]\nlog_user_prompt = true\nlog_agent_responses = false\ntool_result = { max_bytes = 100 }\n")
	if got, _ := editTelemetry(own, addEdit("codex", "k", false)); !strings.Contains(string(got), "max_bytes = 0") || strings.Contains(string(got), "= true") {
		t.Fatalf("off isn't off: %s", got)
	}
	if got, _ := editTelemetry(own, addEdit("codex", "k", true)); strings.Contains(string(got), "tool_result") || strings.Contains(string(got), "= false") {
		t.Fatalf("on isn't the defaults: %s", got)
	}
	keep := addEdit("codex", "k", true)
	keep.keepContent = true
	if got, _ := editTelemetry(own, keep); !strings.Contains(string(got), "max_bytes = 100") || !strings.Contains(string(got), "log_agent_responses = false") {
		t.Fatalf("rerun changed content settings: %s", got)
	}
}

// --config settings are written after the defaults, and kept by a rerun that
// doesn't choose content; key= puts back the default.
func TestConfigSettings(t *testing.T) {
	cfg, err := parseConfigSettings("codex", []string{"tool_result.max_bytes=8192", "log_agent_responses=false", "environment=dev"})
	if err != nil {
		t.Fatal(err)
	}
	e := addEdit("codex", "k", true)
	e.config = cfg
	got, err := editTelemetry(nil, e)
	if err != nil || !strings.Contains(string(got), "max_bytes = 8192") || !strings.Contains(string(got), "log_agent_responses = false") || !strings.Contains(string(got), "environment = 'dev'") {
		t.Fatalf("%s %v", got, err)
	}
	keep := addEdit("codex", "k", true)
	keep.keepContent = true
	if again, _ := editTelemetry(got, keep); !bytes.Equal(again, got) {
		t.Fatalf("rerun lost settings: %s", again)
	}
	if d := describeContent("codex", got); d != ", with prompts and up to 8192 bytes of each tool's output; no responses" {
		t.Fatal(d)
	}

	cfg, err = parseConfigSettings("claude-code", []string{"CLAUDE_CODE_OTEL_CONTENT_MAX_LENGTH=200000", "OTEL_LOG_TOOL_CONTENT=0", "OTEL_RESOURCE_ATTRIBUTES=team=a"})
	if err != nil {
		t.Fatal(err)
	}
	c := addEdit("claude-code", "k", true)
	c.config = cfg
	got, err = editTelemetry(nil, c)
	env := readEnvBytes(t, got)
	if err != nil || env["CLAUDE_CODE_OTEL_CONTENT_MAX_LENGTH"] != "200000" || env["OTEL_LOG_TOOL_CONTENT"] != "0" || env["OTEL_RESOURCE_ATTRIBUTES"] != "team=a,service.namespace=claude-code" {
		t.Fatalf("%v %v", env, err)
	}
	if d := describeContent("claude-code", got); d != ", with prompts, responses and tool details; no tool output" {
		t.Fatal(d)
	}
	cfg, _ = parseConfigSettings("claude-code", []string{"OTEL_LOG_TOOL_CONTENT="})
	c.config, c.keepContent = cfg, true
	if got, _ = editTelemetry(got, c); readEnvBytes(t, got)["OTEL_LOG_TOOL_CONTENT"] != "" {
		t.Fatalf("key= didn't remove it: %s", got)
	}

	// Never where it goes, the key, or raw bodies.
	for agent, keys := range map[string][]string{
		"claude-code": {"OTEL_EXPORTER_OTLP_ENDPOINT=x", "OTEL_EXPORTER_OTLP_HEADERS=x", "OTEL_LOGS_EXPORTER=none", "OTEL_LOG_RAW_API_BODIES=1", "ANTHROPIC_BASE_URL=x", "nokey"},
		"codex":       {"exporter.otlp-http.endpoint=x", "headers_helper=x", "trace_exporter=none", "Bad.Key=1", "=1"},
		"cursor":      {"x=1"},
	} {
		for _, k := range keys {
			if _, err := parseConfigSettings(agent, []string{k}); codeOf(err) != "usage_invalid_flags" {
				t.Errorf("%s %s: %v", agent, k, err)
			}
		}
	}
}

func readEnvBytes(t *testing.T, b []byte) map[string]string {
	t.Helper()
	var doc struct {
		Env map[string]string `json:"env"`
	}
	if err := json.Unmarshal(b, &doc); err != nil {
		t.Fatal(err)
	}
	return doc.Env
}

func TestCodexManagedConfigIsASource(t *testing.T) {
	for _, s := range otelSources("/home/u", "/work", "", "linux", "codex") {
		if s.Scope == "managed" && s.Path == "/etc/codex/requirements.toml" {
			return
		}
	}
	t.Fatal("no managed Codex source")
}

// Repository attribution is on by default, a "false" set by hand is kept, and remove takes out
// only setup's "true".
func TestClaudeRepositoryAttribution(t *testing.T) {
	on, err := editTelemetry([]byte(`{"env":{}}`), addEdit("claude-code", "k", false))
	if err != nil || !strings.Contains(string(on), `"OTEL_METRICS_INCLUDE_REPOSITORY": "true"`) {
		t.Fatalf("%s %v", on, err)
	}
	kept, _ := editTelemetry([]byte(`{"env":{"OTEL_METRICS_INCLUDE_REPOSITORY":"false"}}`), addEdit("claude-code", "k", false))
	if !strings.Contains(string(kept), `"OTEL_METRICS_INCLUDE_REPOSITORY": "false"`) {
		t.Fatalf("user's false replaced: %s", kept)
	}
	removed, _ := editTelemetry(on, otelEdit{agent: "claude-code", remove: true})
	if strings.Contains(string(removed), "INCLUDE_REPOSITORY") {
		t.Fatalf("remove left it: %s", removed)
	}
	userOff, _ := editTelemetry(kept, otelEdit{agent: "claude-code", remove: true})
	if !strings.Contains(string(userOff), `"OTEL_METRICS_INCLUDE_REPOSITORY": "false"`) {
		t.Fatalf("remove took the user's own false: %s", userOff)
	}
}
