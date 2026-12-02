package cli

import (
	"bytes"
	"strings"
	"testing"
)

func TestTelemetryEditors(t *testing.T) {
	for _, agent := range []string{"claude-code", "codex"} {
		t.Run(agent, func(t *testing.T) {
			old := []byte(`{"keep":42,"env":{"UNRELATED":"yes","OTEL_LOG_USER_PROMPTS":"1"}}`)
			if agent == "codex" {
				old = []byte("# keep\nmodel='test'\n[otel]\nenvironment='dev'\nlog_user_prompt=true\n")
			}
			next, err := editTelemetry(old, agent, "https://ingestion.eu.bronto.io", "test-secret", false)
			if err != nil {
				t.Fatal(err)
			}
			same, err := editTelemetry(next, agent, "https://ingestion.eu.bronto.io", "test-secret", false)
			if err != nil || !bytes.Equal(same, next) {
				t.Fatalf("no-op %s %v", same, err)
			}
			want := []string{"/v1/logs", "/v1/traces", "/v1/metrics", "binary", "environment = 'dev'", "log_user_prompt = false"}
			if agent == "claude-code" {
				// No prompts or tool content; traces need the beta setting.
				want = []string{`"OTEL_LOG_USER_PROMPTS": "0"`, `"OTEL_LOG_TOOL_CONTENT": "0"`, `"CLAUDE_CODE_ENHANCED_TELEMETRY_BETA": "1"`, `"OTEL_TRACES_EXPORTER": "otlp"`}
			}
			for _, part := range want {
				if !strings.Contains(string(next), part) {
					t.Fatalf("missing %s: %s", part, next)
				}
			}
			if found := telemetrySecret(next, agent); found != "test-secret" {
				t.Fatal(found)
			}
			removed, err := editTelemetry(next, agent, "", "", true)
			if err != nil || strings.Contains(string(removed), "test-secret") || !strings.Contains(string(removed), map[string]string{"claude-code": "UNRELATED", "codex": "model='test'"}[agent]) {
				t.Fatalf("%s %v", removed, err)
			}
		})
	}
}
func TestTelemetryPreservesOtherVendor(t *testing.T) {
	for _, agent := range []string{"claude-code", "codex"} {
		old := []byte(`{"env":{"OTEL_EXPORTER_OTLP_ENDPOINT":"https://vendor","OTEL_EXPORTER_OTLP_HEADERS":"secret"}}`)
		if agent == "codex" {
			old = []byte("[otel]\nexporter = { otlp-http = { endpoint = 'https://vendor', headers = { secret = 'x' } } }\n")
		}
		next, err := editTelemetry(old, agent, "", "", true)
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
