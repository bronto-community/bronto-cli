package cli

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

// fakeKeysAPI serves /roles and /api-keys. keys is what GET /api-keys lists;
// posts counts created keys.
func fakeKeysAPI(t *testing.T, keys *[]map[string]any, posts *int) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/roles":
			_, _ = fmt.Fprint(w, `{"roles":[{"role_id":"IngestionApi","display_name":"Ingestion API","role_type":"API"}]}`)
		case r.URL.Path == "/api-keys" && r.Method == http.MethodGet:
			_ = json.NewEncoder(w).Encode(map[string]any{"api_keys": append([]map[string]any{}, *keys...)})
		case r.URL.Path == "/api-keys" && r.Method == http.MethodPost:
			*posts++
			exp := time.Now().Add(30 * 24 * time.Hour).Unix()
			*keys = append(*keys, map[string]any{"id": "k1", "name": "bronto-otel-codex-host", "api_key": "abcdefgh", "roles": []string{"IngestionApi"}, "expires_at": exp})
			_, _ = fmt.Fprintf(w, `{"api_key":"abcdefgh.secret","expires_at":%d}`, exp)
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// runSetupCmd runs bronto with a fake API, no agent CLIs, and telemetry
// findings read from the agent's own settings file only.
func runSetupCmd(t *testing.T, home, baseURL string, args ...string) (string, error) {
	t.Helper()
	oldInspect, oldHost := otelInspect, otelHostname
	t.Cleanup(func() { otelInspect, otelHostname = oldInspect, oldHost })
	otelHostname = func() (string, error) { return "host.local", nil }
	otelInspect = func(agent string) ([]otelFinding, error) {
		path, err := telemetryPath(agent)
		if err != nil {
			return nil, err
		}
		b, _ := os.ReadFile(path) // #nosec G304 -- test temp dir
		if agent == "codex" {
			return detectCodex(path, b)
		}
		return detectClaude(path, "user", b)
	}
	return runMCP(t, home, map[string]string{"BRONTO_BASE_URL": baseURL, "BRONTO_API_KEY": "test", "BRONTO_INGEST_URL": "", "BRONTO_CONFIG_DIR": t.TempDir()}, args...)
}

func TestSetupAddRerunRemove(t *testing.T) {
	var keys []map[string]any
	posts := 0
	srv := fakeKeysAPI(t, &keys, &posts)
	home := t.TempDir()
	codexConfig := home + "/.codex/config.toml"
	if err := os.MkdirAll(home+"/.codex", 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(codexConfig, []byte("model = 'gpt'\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// The plan only: both changes and the key, nothing written or created.
	out, err := runSetupCmd(t, home, srv.URL, "setup", "codex", "--dry-run")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"bronto-eu", "logs, metrics and traces", "Bronto API key", "bronto-otel-codex-host"} {
		if !strings.Contains(out, want) {
			t.Fatalf("plan lacks %q:\n%s", want, out)
		}
	}
	if b, _ := os.ReadFile(codexConfig); string(b) != "model = 'gpt'\n" || posts != 0 {
		t.Fatalf("dry run changed something: %s posts=%d", b, posts)
	}

	// Without a terminal and without --yes it stops before changing anything.
	if _, err := runSetupCmd(t, home, srv.URL, "setup", "codex"); codeOf(err) != "usage_confirmation_required" {
		t.Fatalf("want usage_confirmation_required, got %v", err)
	}

	if _, err := runSetupCmd(t, home, srv.URL, "setup", "codex", "--yes"); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(codexConfig)
	for _, want := range []string{"model = 'gpt'", `[mcp_servers."bronto-eu"]`, "abcdefgh.secret", "/v1/traces", "log_user_prompt = false"} {
		if !strings.Contains(string(b), want) {
			t.Fatalf("config lacks %q:\n%s", want, b)
		}
	}
	if strings.Contains(string(b), "<key after confirmation>") || posts != 1 {
		t.Fatalf("key not filled in once: posts=%d\n%s", posts, b)
	}

	// Again: the key is still valid, so nothing changes and no key is made.
	if _, err := runSetupCmd(t, home, srv.URL, "setup", "codex", "--yes"); err != nil || posts != 1 {
		t.Fatalf("rerun: posts=%d err=%v", posts, err)
	}
	if again, _ := os.ReadFile(codexConfig); string(again) != string(b) {
		t.Fatalf("rerun changed the file:\n%s", again)
	}

	out, err = runSetupCmd(t, home, srv.URL, "setup", "status", "codex", "-o", "json")
	if err != nil || !strings.Contains(out, `"mcp": "connected"`) || !strings.Contains(out, `"telemetry": "bronto"`) {
		t.Fatalf("status: %s %v", out, err)
	}

	if _, err := runSetupCmd(t, home, srv.URL, "setup", "remove", "codex", "--yes"); err != nil {
		t.Fatal(err)
	}
	b, _ = os.ReadFile(codexConfig)
	if strings.Contains(string(b), "bronto") || !strings.Contains(string(b), "model = 'gpt'") {
		t.Fatalf("remove left Bronto settings or lost others:\n%s", b)
	}
}

// An expired key in the settings is replaced with a new one.
func TestSetupReplacesExpiredKey(t *testing.T) {
	keys := []map[string]any{{"id": "old", "name": "bronto-otel-claude-code-host", "api_key": "oldoldol", "roles": []string{"IngestionApi"}, "expires_at": time.Now().Add(-time.Hour).Unix()}}
	posts := 0
	srv := fakeKeysAPI(t, &keys, &posts)
	home := t.TempDir()
	settings := home + "/.claude/settings.json"
	old, err := editTelemetry([]byte(`{"theme":"dark"}`), "claude-code", "https://ingestion.eu.bronto.io", "oldoldol.secret", false)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(home+"/.claude", 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(settings, old, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := runSetupCmd(t, home, srv.URL, "setup", "claude-code", "--yes"); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(settings)
	if posts != 1 || strings.Contains(string(b), "oldoldol") || !strings.Contains(string(b), "abcdefgh.secret") || !strings.Contains(string(b), `"theme": "dark"`) {
		t.Fatalf("posts=%d\n%s", posts, b)
	}
}

// Cursor has no local telemetry: setup adds MCP only and needs no key.
func TestSetupCursorIsMCPOnly(t *testing.T) {
	var keys []map[string]any
	posts := 0
	srv := fakeKeysAPI(t, &keys, &posts)
	home := t.TempDir()
	if _, err := runSetupCmd(t, home, srv.URL, "setup", "cursor", "--yes"); err != nil || posts != 0 {
		t.Fatalf("posts=%d err=%v", posts, err)
	}
	if b, _ := os.ReadFile(home + "/.cursor/mcp.json"); !strings.Contains(string(b), "mcp.eu.bronto.io") {
		t.Fatalf("no MCP entry: %s", b)
	}
}
