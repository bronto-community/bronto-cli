package cli

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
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
			_, _ = fmt.Fprintf(w, `{"api_key":"abcdefgh.secret%d","expires_at":%d}`, *posts, exp)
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
	return runSetupCmdWith(t, home, baseURL, "", nil, args...)
}

// runSetupCmdWith is runSetupCmd with an ingest_url (empty: the region's)
// and findings from other settings files added to the agent's own.
func runSetupCmdWith(t *testing.T, home, baseURL, ingestURL string, extra []otelFinding, args ...string) (string, error) {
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
		var f []otelFinding
		if agent == "codex" {
			f, err = detectCodex(path, "user", b)
		} else {
			f, err = detectClaude(path, "user", b)
		}
		return append(f, extra...), err
	}
	// One config dir per home: setup writes it into the headers helper, so a
	// rerun against the same home must see the same one.
	return runMCP(t, home, map[string]string{"BRONTO_BASE_URL": baseURL, "BRONTO_API_KEY": "test", "BRONTO_INGEST_URL": ingestURL, "BRONTO_APP_URL": "", "BRONTO_CONFIG_DIR": filepath.Join(home, ".bronto-config")}, args...)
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
	if err := os.WriteFile(codexConfig, []byte("model = 'gpt'\n"), 0o644); err != nil {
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
	if fi, _ := os.Stat(codexConfig); runtime.GOOS != "windows" && fi.Mode().Perm() != 0o600 {
		t.Fatalf("config.toml holds a key but is %v", fi.Mode().Perm())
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

	// Rotating creates a new key even though the current one is valid.
	if _, err := runSetupCmd(t, home, srv.URL, "setup", "codex", "--rotate-key", "--yes"); err != nil || posts != 2 {
		t.Fatalf("rotate: posts=%d err=%v", posts, err)
	}
	if b, _ = os.ReadFile(codexConfig); !strings.Contains(string(b), "abcdefgh.secret2") || strings.Contains(string(b), "abcdefgh.secret1") {
		t.Fatalf("rotate didn't swap the key:\n%s", b)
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

// writeLegacyClaude writes Claude Code settings with the key in the file, as
// an earlier setup or a hand-made config has it.
func writeLegacyClaude(t *testing.T, home, key string) string {
	t.Helper()
	settings := home + "/.claude/settings.json"
	if err := os.MkdirAll(home+"/.claude", 0o700); err != nil {
		t.Fatal(err)
	}
	b := `{"theme":"dark","env":{"CLAUDE_CODE_ENABLE_TELEMETRY":"1","OTEL_EXPORTER_OTLP_ENDPOINT":"https://ingestion.eu.bronto.io","OTEL_EXPORTER_OTLP_HEADERS":"x-bronto-api-key=` + key + `,x-bronto-collection=claude-code"}}`
	if err := os.WriteFile(settings, []byte(b), 0o600); err != nil {
		t.Fatal(err)
	}
	return settings
}

// An expired key in the settings is replaced; the new one goes to the
// keychain and the file gets otelHeadersHelper instead of a key.
func TestSetupReplacesExpiredKey(t *testing.T) {
	// The API documents expires_at in seconds; some environments return milliseconds.
	expired := time.Now().Add(-time.Hour)
	for unit, exp := range map[string]int64{"seconds": expired.Unix(), "milliseconds": expired.UnixMilli()} {
		t.Run(unit, func(t *testing.T) {
			clear(fakeKeychain)
			keys := []map[string]any{{"id": "old", "name": "bronto-otel-claude-code-host", "api_key": "oldoldol", "roles": []string{"IngestionApi"}, "expires_at": exp}}
			posts := 0
			srv := fakeKeysAPI(t, &keys, &posts)
			home := t.TempDir()
			settings := writeLegacyClaude(t, home, "oldoldol.secret")
			if _, err := runSetupCmd(t, home, srv.URL, "setup", "claude-code", "--yes"); err != nil {
				t.Fatal(err)
			}
			b, _ := os.ReadFile(settings)
			if posts != 1 || strings.Contains(string(b), "secret") || !strings.Contains(string(b), headersHelperArgs("claude-code")) || !strings.Contains(string(b), `"theme": "dark"`) {
				t.Fatalf("posts=%d\n%s", posts, b)
			}
			if fakeKeychain["claude-code"] != "abcdefgh.secret1" {
				t.Fatalf("keychain: %q", fakeKeychain["claude-code"])
			}
		})
	}
}

func TestEpochSeconds(t *testing.T) {
	if epochSeconds(1799000000000) != 1799000000 || epochSeconds(1799000000) != 1799000000 || epochSeconds(0) != 0 {
		t.Fatal("epochSeconds")
	}
}

// Claude Code: a valid key in the file moves to the keychain; rotating
// changes only the keychain; the helper prints the headers; remove clears both.
func TestSetupClaudeKeychain(t *testing.T) {
	clear(fakeKeychain)
	keys := []map[string]any{{"id": "cur", "name": "bronto-otel-claude-code-host", "api_key": "curcurcu", "roles": []string{"IngestionApi"}, "expires_at": time.Now().Add(time.Hour * 24).Unix()}}
	posts := 0
	srv := fakeKeysAPI(t, &keys, &posts)
	home := t.TempDir()
	settings := writeLegacyClaude(t, home, "curcurcu.secret")

	if _, err := runSetupCmd(t, home, srv.URL, "setup", "claude-code", "--yes"); err != nil {
		t.Fatal(err)
	}
	moved, _ := os.ReadFile(settings)
	if posts != 0 || fakeKeychain["claude-code"] != "curcurcu.secret" || strings.Contains(string(moved), "curcurcu") {
		t.Fatalf("migrate: posts=%d keychain=%q\n%s", posts, fakeKeychain["claude-code"], moved)
	}

	// --content changes the settings and keeps the key.
	if _, err := runSetupCmd(t, home, srv.URL, "setup", "claude-code", "--content", "--yes"); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(settings); posts != 0 || !strings.Contains(string(b), `"OTEL_LOG_USER_PROMPTS": "1"`) {
		t.Fatalf("content: posts=%d\n%s", posts, b)
	}
	// A rerun keeps content on; --content=false turns it off.
	if _, err := runSetupCmd(t, home, srv.URL, "setup", "claude-code", "--yes"); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(settings); !strings.Contains(string(b), `"OTEL_LOG_USER_PROMPTS": "1"`) {
		t.Fatalf("rerun turned content off:\n%s", b)
	}
	if _, err := runSetupCmd(t, home, srv.URL, "setup", "claude-code", "--content=false", "--yes"); err != nil {
		t.Fatal(err)
	}

	if _, err := runSetupCmd(t, home, srv.URL, "setup", "claude-code", "--rotate-key", "--yes"); err != nil {
		t.Fatal(err)
	}
	if after, _ := os.ReadFile(settings); posts != 1 || fakeKeychain["claude-code"] != "abcdefgh.secret1" || string(after) != string(moved) {
		t.Fatalf("rotate: posts=%d keychain=%q\n%s", posts, fakeKeychain["claude-code"], after)
	}

	if out, err := runSetupCmd(t, home, srv.URL, "setup", "status", "claude-code", "-o", "json"); err != nil || !strings.Contains(out, `"telemetry": "bronto"`) {
		t.Fatalf("status: %s %v", out, err)
	}

	out, err := runSetupCmd(t, home, srv.URL, "setup", "headers", "claude-code")
	if err != nil || strings.TrimSpace(out) != `{"x-bronto-api-key":"abcdefgh.secret1","x-bronto-collection":"claude-code"}` {
		t.Fatalf("headers: %s %v", out, err)
	}

	if _, err := runSetupCmd(t, home, srv.URL, "setup", "remove", "claude-code", "--yes"); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(settings); strings.Contains(string(b), "otelHeadersHelper") || strings.Contains(string(b), "OTEL_") || fakeKeychain["claude-code"] != "" {
		t.Fatalf("remove: keychain=%q\n%s", fakeKeychain["claude-code"], b)
	}
	if _, err := runSetupCmd(t, home, srv.URL, "setup", "headers", "claude-code"); codeOf(err) != "auth_key_unavailable" {
		t.Fatalf("headers after remove: %v", err)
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

// Codex 0.170+: the key goes to the keychain and config.toml gets
// [otel].headers_helper; remove takes out both.
func TestSetupCodexHeadersHelper(t *testing.T) {
	clear(fakeKeychain)
	old := codexHasHeadersHelper
	codexHasHeadersHelper = func() bool { return true }
	t.Cleanup(func() { codexHasHeadersHelper = old })
	var keys []map[string]any
	posts := 0
	srv := fakeKeysAPI(t, &keys, &posts)
	home := t.TempDir()
	if _, err := runSetupCmd(t, home, srv.URL, "setup", "codex", "--yes", "--content=false"); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(home + "/.codex/config.toml")
	if posts != 1 || fakeKeychain["codex"] != "abcdefgh.secret1" || strings.Contains(string(b), "abcdefgh") || !strings.Contains(string(b), headersHelperArgs("codex")) {
		t.Fatalf("posts=%d keychain=%q\n%s", posts, fakeKeychain["codex"], b)
	}
	// A rerun finds the key through the keychain and changes nothing.
	if _, err := runSetupCmd(t, home, srv.URL, "setup", "codex", "--yes"); err != nil || posts != 1 {
		t.Fatalf("rerun: posts=%d err=%v", posts, err)
	}
	if _, err := runSetupCmd(t, home, srv.URL, "setup", "remove", "codex", "--yes"); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(home + "/.codex/config.toml"); strings.Contains(string(b), "otel") || fakeKeychain["codex"] != "" {
		t.Fatalf("remove: keychain=%q\n%s", fakeKeychain["codex"], b)
	}
}

// An older Codex keeps the key in config.toml: written owner-only, and a
// rerun narrows a file someone made readable again.
func TestSetupCodexStaticKeyOwnerOnly(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no Unix modes")
	}
	clear(fakeKeychain)
	var keys []map[string]any
	posts := 0
	srv := fakeKeysAPI(t, &keys, &posts)
	home := t.TempDir()
	path := home + "/.codex/config.toml"
	if err := os.MkdirAll(home+"/.codex", 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("model = 'test'\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := runSetupCmd(t, home, srv.URL, "setup", "codex", "--yes", "--content=false"); err != nil {
		t.Fatal(err)
	}
	if info, _ := os.Stat(path); info.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v", info.Mode())
	}
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	out, err := runSetupCmd(t, home, srv.URL, "setup", "codex", "--dry-run")
	if err != nil || !strings.Contains(out, "readable only by you") {
		t.Fatalf("%v\n%s", err, out)
	}
	if _, err := runSetupCmd(t, home, srv.URL, "setup", "codex", "--yes"); err != nil || posts != 1 {
		t.Fatalf("posts=%d err=%v", posts, err)
	}
	if info, _ := os.Stat(path); info.Mode().Perm() != 0o600 {
		t.Fatalf("rerun left mode %v", info.Mode())
	}
}

// A dry run shows what a real run does, --content=false included.
func TestSetupDryRunShowsContentOff(t *testing.T) {
	clear(fakeKeychain)
	var keys []map[string]any
	posts := 0
	srv := fakeKeysAPI(t, &keys, &posts)
	home := t.TempDir()
	if _, err := runSetupCmd(t, home, srv.URL, "setup", "claude-code", "--yes", "--content"); err != nil {
		t.Fatal(err)
	}
	same, err := runSetupCmd(t, home, srv.URL, "setup", "claude-code", "--dry-run")
	if err != nil || !strings.Contains(same, "telemetry unchanged") {
		t.Fatalf("%v\n%s", err, same)
	}
	off, err := runSetupCmd(t, home, srv.URL, "setup", "claude-code", "--dry-run", "--content=false")
	if err != nil || strings.Contains(off, "telemetry unchanged") || !strings.Contains(off, "no prompts") {
		t.Fatalf("%v\n%s", err, off)
	}
}

func TestSetupRemoveCursor(t *testing.T) {
	var keys []map[string]any
	posts := 0
	srv := fakeKeysAPI(t, &keys, &posts)
	if _, err := runSetupCmd(t, t.TempDir(), srv.URL, "setup", "remove", "cursor", "--yes"); err != nil {
		t.Fatal(err)
	}
}

// --content=false replaces a size set earlier; --config sets one, and the
// plan says what it sends.
func TestSetupCodexPlanShowsToolResultSize(t *testing.T) {
	var keys []map[string]any
	posts := 0
	srv := fakeKeysAPI(t, &keys, &posts)
	home := t.TempDir()
	if err := os.MkdirAll(home+"/.codex", 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(home+"/.codex/config.toml", []byte("[otel]\ntool_result = { max_bytes = 4096 }\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := runSetupCmd(t, home, srv.URL, "setup", "codex", "--dry-run", "--content=false")
	if err != nil || !strings.Contains(out, "no prompts, responses or tool output") {
		t.Fatalf("%v\n%s", err, out)
	}
	out, err = runSetupCmd(t, home, srv.URL, "setup", "codex", "--dry-run", "--content=false", "--config", "tool_result.max_bytes=4096")
	if err != nil || !strings.Contains(out, "with up to 4096 bytes of each tool's output; no prompts or responses; --config: tool_result.max_bytes=4096") {
		t.Fatalf("%v\n%s", err, out)
	}
}

// A shell OTEL_RESOURCE_ATTRIBUTES is replaced by the settings value: the plan says so.
func TestSetupWarnsShellResourceAttributes(t *testing.T) {
	var keys []map[string]any
	posts := 0
	srv := fakeKeysAPI(t, &keys, &posts)
	home := t.TempDir()
	out, err := runSetupCmd(t, home, srv.URL, "setup", "claude-code", "--dry-run", "--content=false")
	if err != nil || strings.Contains(out, "sets OTEL_RESOURCE_ATTRIBUTES") {
		t.Fatalf("%v\n%s", err, out)
	}
	old := otelInspect
	t.Cleanup(func() { otelInspect = old })
	otelInspect = func(string) ([]otelFinding, error) {
		return []otelFinding{{Source: "~/.zshrc", Scope: "shell", Name: "OTEL_RESOURCE_ATTRIBUTES", Value: "team=payments", Class: "none"}}, nil
	}
	if out, err = runMCP(t, home, map[string]string{"BRONTO_BASE_URL": srv.URL, "BRONTO_API_KEY": "test", "BRONTO_INGEST_URL": "", "BRONTO_CONFIG_DIR": t.TempDir()}, "setup", "claude-code", "--dry-run", "--content=false"); err != nil || !strings.Contains(out, "~/.zshrc sets OTEL_RESOURCE_ATTRIBUTES") {
		t.Fatalf("%v\n%s", err, out)
	}
}

// Setup never stops another vendor's telemetry by the way: without a
// terminal it refuses unless --force, and leaves the settings and the key
// alone; replacing Bronto's own earlier settings needs no flag.
func TestSetupReplacingAnotherVendorNeedsForce(t *testing.T) {
	clear(fakeKeychain)
	var keys []map[string]any
	posts := 0
	srv := fakeKeysAPI(t, &keys, &posts)
	write := func(home, endpoint string) string {
		t.Helper()
		settings := filepath.Join(home, ".claude", "settings.json")
		if err := os.MkdirAll(filepath.Dir(settings), 0o700); err != nil {
			t.Fatal(err)
		}
		body := `{"env":{"CLAUDE_CODE_ENABLE_TELEMETRY":"1","OTEL_EXPORTER_OTLP_ENDPOINT":"` + endpoint + `"}}`
		if err := os.WriteFile(settings, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return settings
	}

	home := t.TempDir()
	settings := write(home, "https://otel.vendor.example")
	before, _ := os.ReadFile(settings)
	out, err := runSetupCmd(t, home, srv.URL, "setup", "claude-code", "--yes")
	if codeOf(err) != "usage_confirmation_required" || !strings.Contains(err.Error()+out, "otel.vendor.example") {
		t.Fatalf("%v\n%s", err, out)
	}
	if after, _ := os.ReadFile(settings); string(after) != string(before) || posts != 0 {
		t.Fatalf("refused, yet changed something: posts=%d\n%s", posts, after)
	}

	if _, err := runSetupCmd(t, home, srv.URL, "setup", "claude-code", "--yes", "--force"); err != nil {
		t.Fatal(err)
	}
	if after, _ := os.ReadFile(settings); strings.Contains(string(after), "otel.vendor.example") || posts != 1 {
		t.Fatalf("--force didn't replace it: posts=%d\n%s", posts, after)
	}

	// An earlier Bronto setup (another region) is ours to replace.
	ours := t.TempDir()
	write(ours, "https://ingestion.us.bronto.io")
	if _, err := runSetupCmd(t, ours, srv.URL, "setup", "claude-code", "--yes"); err != nil {
		t.Fatal(err)
	}
}

// In a terminal the replacement is its own question, and only "y" agrees.
func TestConfirmReplaceAsksInATerminal(t *testing.T) {
	oldIn := stdinIsTTY
	t.Cleanup(func() { stdinIsTTY = oldIn })
	stdinIsTTY = func() bool { return true }
	for answer, want := range map[string]bool{"y\n": true, "Y\n": true, "\n": false, "n\n": false, "": false} {
		var stderr strings.Builder
		cmd := newSetupCmd()
		cmd.SetIn(strings.NewReader(answer))
		app := &App{StdoutIsTTY: true, Stderr: &stderr}
		ok, err := confirmReplace(cmd, app, "claude-code", "https://otel.vendor.example", false, false)
		if err != nil || ok != want || !strings.Contains(stderr.String(), "Replace it with Bronto? [y/N]") {
			t.Fatalf("answer %q: ok=%v err=%v\n%s", answer, ok, err, stderr.String())
		}
	}
	// --yes, a script or an agent can't answer, so they need --force.
	if _, err := confirmReplace(newSetupCmd(), &App{StdoutIsTTY: true}, "claude-code", "https://otel.vendor.example", true, false); codeOf(err) != "usage_confirmation_required" {
		t.Fatal(err)
	}
	if ok, err := confirmReplace(newSetupCmd(), &App{}, "claude-code", "https://otel.vendor.example", true, true); !ok || err != nil {
		t.Fatalf("--force: %v %v", ok, err)
	}
}
