package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"strings"
	"testing"
	"time"

	collogs "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	"google.golang.org/protobuf/proto"
)

// fakeIngestSearch accepts OTLP logs with key "good", lists one dataset
// (collection/name) and finds a received record when searched for.
func fakeIngestSearch(t *testing.T, collection, name string, searchable bool) (*httptest.Server, *map[string]string) {
	return fakeIngestSearchWith(t, collection, name, searchable, "good", nil)
}

// fakeIngestSearchWith accepts key and passes paths it doesn't serve to other.
func fakeIngestSearchWith(t *testing.T, collection, name string, searchable bool, key string, other http.Handler) (*httptest.Server, *map[string]string) {
	t.Helper()
	got := map[string]string{} // record body -> service.name
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/logs":
			if r.Header.Get("x-bronto-api-key") != key {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			b, _ := io.ReadAll(r.Body)
			var req collogs.ExportLogsServiceRequest
			if err := proto.Unmarshal(b, &req); err != nil {
				t.Errorf("not OTLP protobuf: %v", err)
			}
			rl := req.ResourceLogs[0]
			service := ""
			for _, a := range rl.Resource.Attributes {
				if a.Key == "service.name" {
					service = a.Value.GetStringValue()
				}
			}
			got[rl.ScopeLogs[0].LogRecords[0].Body.GetStringValue()] = service
		case "/logs":
			_, _ = fmt.Fprintf(w, `{"logs":[{"log":%q,"collection":%q,"log_id":"ds1"}]}`, name, collection)
		case "/search":
			var body struct {
				Where string `json:"where"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			events := []map[string]any{}
			for rec := range got {
				if searchable && strings.Contains(body.Where, strings.SplitN(rec, ":", 2)[0]) {
					events = append(events, map[string]any{"@raw": rec})
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"events": events})
		default:
			if other == nil {
				t.Errorf("unexpected %s %s", r.Method, r.URL)
				return
			}
			other.ServeHTTP(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &got
}

func writeCodexOTel(t *testing.T, home, url, key string) {
	t.Helper()
	if err := os.MkdirAll(home+"/.codex", 0o700); err != nil {
		t.Fatal(err)
	}
	cfg := fmt.Sprintf("[otel.exporter.otlp-http]\nendpoint = %q\nprotocol = 'binary'\nheaders = { x-bronto-api-key = %q, x-bronto-collection = 'codex' }\n", url+"/v1/logs", key)
	if err := os.WriteFile(home+"/.codex/config.toml", []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestSetupVerify(t *testing.T) {
	old := verifyPoll
	verifyPoll = 10 * time.Millisecond
	t.Cleanup(func() { verifyPoll = old })

	t.Run("found", func(t *testing.T) {
		srv, got := fakeIngestSearch(t, "codex", "codex_cli_rs", true)
		home := t.TempDir()
		writeCodexOTel(t, home, srv.URL, "good")
		out, err := runSetupCmd(t, home, srv.URL, "setup", "verify", "codex")
		if err != nil || !strings.Contains(out, "codex/codex_cli_rs") || len(*got) != 1 {
			t.Fatalf("%v\n%s", err, out)
		}
		for _, service := range *got {
			if service != "codex_cli_rs" {
				t.Fatalf("service.name %q", service)
			}
		}
	})
	t.Run("dry run sends nothing", func(t *testing.T) {
		srv, got := fakeIngestSearch(t, "codex", "codex_cli_rs", true)
		home := t.TempDir()
		writeCodexOTel(t, home, srv.URL, "good")
		if out, err := runSetupCmd(t, home, srv.URL, "setup", "verify", "codex", "--dry-run"); codeOf(err) != "usage_invalid_flags" || len(*got) != 0 {
			t.Fatalf("%v, %d records sent\n%s", err, len(*got), out)
		}
	})
	t.Run("misrouted", func(t *testing.T) {
		srv, _ := fakeIngestSearch(t, "default", "codex_cli_rs", true)
		home := t.TempDir()
		writeCodexOTel(t, home, srv.URL, "good")
		if out, err := runSetupCmd(t, home, srv.URL, "setup", "verify", "codex"); codeOf(err) != "telemetry_misrouted" || !strings.Contains(out, "default/codex_cli_rs") {
			t.Fatalf("%v\n%s", err, out)
		}
	})
	t.Run("rejected key", func(t *testing.T) {
		srv, _ := fakeIngestSearch(t, "codex", "codex_cli_rs", true)
		home := t.TempDir()
		writeCodexOTel(t, home, srv.URL, "expired")
		if _, err := runSetupCmd(t, home, srv.URL, "setup", "verify", "codex"); codeOf(err) != "auth_invalid_key" {
			t.Fatal(err)
		}
	})
	t.Run("never searchable", func(t *testing.T) {
		srv, _ := fakeIngestSearch(t, "codex", "codex_cli_rs", false)
		home := t.TempDir()
		writeCodexOTel(t, home, srv.URL, "good")
		if _, err := runSetupCmd(t, home, srv.URL, "setup", "verify", "codex", "--wait", "100ms"); codeOf(err) != "telemetry_not_received" {
			t.Fatal(err)
		}
	})
	t.Run("not set up", func(t *testing.T) {
		srv, _ := fakeIngestSearch(t, "codex", "codex_cli_rs", true)
		if _, err := runSetupCmd(t, t.TempDir(), srv.URL, "setup", "verify", "codex"); codeOf(err) != "telemetry_not_configured" {
			t.Fatal(err)
		}
	})
	t.Run("claude-code helper", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("the helper below is a POSIX shell command")
		}
		srv, _ := fakeIngestSearch(t, "claude-code", "claude-code", true)
		home := t.TempDir()
		if err := os.MkdirAll(home+"/.claude", 0o700); err != nil {
			t.Fatal(err)
		}
		settings := fmt.Sprintf(`{"otelHeadersHelper":"printf '{\"x-bronto-api-key\":\"good\"}'","env":{"OTEL_EXPORTER_OTLP_ENDPOINT":%q,"OTEL_RESOURCE_ATTRIBUTES":"service.namespace=claude-code"}}`, srv.URL)
		if err := os.WriteFile(home+"/.claude/settings.json", []byte(settings), 0o600); err != nil {
			t.Fatal(err)
		}
		out, err := runSetupCmd(t, home, srv.URL, "setup", "verify", "claude-code", "-o", "json")
		if err != nil || !strings.Contains(out, `"dataset": "claude-code/claude-code"`) || !strings.Contains(out, "otelHeadersHelper") {
			t.Fatalf("%v\n%s", err, out)
		}
	})
}

// setup creates the key and writes the settings without sending anything;
// setup verify then checks them with the stored key.
func TestSetupThenVerify(t *testing.T) {
	old := verifyPoll
	verifyPoll = 10 * time.Millisecond
	t.Cleanup(func() { verifyPoll = old })
	var keys []map[string]any
	posts := 0
	keysAPI := fakeKeysAPI(t, &keys, &posts)
	proxy := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		resp, err := http.DefaultClient.Do(mustProxy(t, r, keysAPI.URL))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		w.WriteHeader(resp.StatusCode)
		_, _ = io.Copy(w, resp.Body)
	})
	srv, got := fakeIngestSearchWith(t, "codex", "codex_cli_rs", true, "abcdefgh.secret1", proxy)
	home := t.TempDir()
	env := map[string]string{"BRONTO_BASE_URL": srv.URL, "BRONTO_API_KEY": "test", "BRONTO_INGEST_URL": srv.URL, "BRONTO_CONFIG_DIR": t.TempDir()}
	out, err := runMCP(t, home, env, "setup", "codex", "--yes", "--content=false")
	if err != nil || posts != 1 || len(*got) != 0 {
		t.Fatalf("setup: posts=%d records=%d err=%v\n%s", posts, len(*got), err, out)
	}
	out, err = runMCP(t, home, env, "setup", "verify", "codex")
	if err != nil || len(*got) != 1 || !strings.Contains(out, "codex/codex_cli_rs") {
		t.Fatalf("verify: records=%d err=%v\n%s", len(*got), err, out)
	}
	if _, err := runMCP(t, home, env, "setup", "codex", "--verify"); err == nil {
		t.Fatal("setup accepted --verify; the check is only `bronto setup verify <agent>`")
	}
}

func mustProxy(t *testing.T, r *http.Request, base string) *http.Request {
	t.Helper()
	req, err := http.NewRequestWithContext(r.Context(), r.Method, base+r.URL.RequestURI(), r.Body)
	if err != nil {
		t.Fatal(err)
	}
	req.Header = r.Header.Clone()
	return req
}

func writeClaudeEnv(t *testing.T, home, env string) {
	t.Helper()
	if err := os.MkdirAll(home+"/.claude", 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(home+"/.claude/settings.json", []byte(`{"env":`+env+`}`), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestVerifyReadsAgentSettings(t *testing.T) {
	t.Run("logs headers", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("CLAUDE_CONFIG_DIR", home+"/.claude")
		writeClaudeEnv(t, home, `{"OTEL_EXPORTER_OTLP_ENDPOINT":"https://x","OTEL_EXPORTER_OTLP_HEADERS":"x-bronto-api-key=generic","OTEL_EXPORTER_OTLP_LOGS_HEADERS":"x-bronto-api-key=logs"}`)
		e, err := agentExport(t.Context(), "claude-code")
		if err != nil || e.headers["x-bronto-api-key"] != "logs" {
			t.Fatalf("%v %v", e.headers, err)
		}
	})
	t.Run("collection header wins", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("CLAUDE_CONFIG_DIR", home+"/.claude")
		writeClaudeEnv(t, home, `{"OTEL_EXPORTER_OTLP_ENDPOINT":"https://x","OTEL_EXPORTER_OTLP_HEADERS":"x-bronto-api-key=k,x-bronto-collection=from-header","OTEL_RESOURCE_ATTRIBUTES":"service.namespace=from-resource"}`)
		e, err := agentExport(t.Context(), "claude-code")
		if err != nil || e.collection != "from-header" {
			t.Fatalf("%v %v", e.collection, err)
		}
	})
	t.Run("helper output stays private", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("POSIX shell command")
		}
		_, err := runHeadersHelper(t.Context(), "printf PRIVATE-MARKER >&2; exit 1", "")
		if codeOf(err) != "telemetry_helper_failed" || strings.Contains(err.Error(), "PRIVATE-MARKER") {
			t.Fatal(err)
		}
	})
}

func TestVerifyEnvHeaderConflict(t *testing.T) {
	env := map[string]string{"OTEL_EXPORTER_OTLP_HEADERS": "x-bronto-api-key=old,x-bronto-collection=elsewhere"}
	if codeOf(envHeaderConflict(func(k string) string { return env[k] })) != "telemetry_env_conflict" {
		t.Fatal("Bronto headers in the environment not caught")
	}
	env = map[string]string{"OTEL_EXPORTER_OTLP_HEADERS": "authorization=Bearer x"}
	if err := envHeaderConflict(func(k string) string { return env[k] }); err != nil {
		t.Fatal(err)
	}
}

// The telemetry key is a custom header, which net/http keeps when it follows a
// redirect to another host: verify must not carry it there.
func TestVerifyRecordRefusesCrossHostRedirect(t *testing.T) {
	leaked := false
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("x-bronto-api-key") != "" {
			leaked = true
		}
	}))
	defer other.Close()
	ingest := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+"/v1/logs", http.StatusTemporaryRedirect)
	}))
	defer ingest.Close()
	_, err := sendVerifyRecord(t.Context(), agentExportSettings{
		url:     ingest.URL + "/v1/logs",
		headers: map[string]string{"x-bronto-api-key": "secret"},
	}, "id")
	if err == nil || leaked {
		t.Fatalf("err %v, key sent to the other host: %v", err, leaked)
	}
}
