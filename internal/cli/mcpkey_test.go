package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	toml "github.com/pelletier/go-toml/v2"

	"github.com/bronto-community/bronto-cli/internal/secrets"
)

// Tests never touch the OS keychain: MCP keys go to this map.
var fakeMCPKeys = map[string]string{}

func init() {
	mcpKeyStore = func(agent, key string) error { fakeMCPKeys[agent] = key; return nil }
	mcpKeyLoad = func(agent string) (string, error) {
		if k, ok := fakeMCPKeys[agent]; ok {
			return k, nil
		}
		return "", secrets.ErrNotFound
	}
	mcpKeyDelete = func(agent string) error { delete(fakeMCPKeys, agent); return nil }
}

// mcpKeysAPI serves /roles and /api-keys like Bronto: a created key is listed
// under its name with its 8-character id prefix, and expires as asked.
type mcpKeysAPI struct {
	mu     sync.Mutex
	keys   []map[string]any
	posted []map[string]any
}

func (a *mcpKeysAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	defer a.mu.Unlock()
	switch {
	case r.URL.Path == "/roles":
		_, _ = fmt.Fprint(w, `{"roles":[{"role_id":"IngestionApi","display_name":"Ingestion API","role_type":"API"}]}`)
	case r.URL.Path == "/api-keys" && r.Method == http.MethodGet:
		_ = json.NewEncoder(w).Encode(map[string]any{"api_keys": append([]map[string]any{}, a.keys...)})
	case r.URL.Path == "/api-keys" && r.Method == http.MethodPost:
		var body map[string]any
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &body)
		a.posted = append(a.posted, body)
		ttl, _ := body["ttl"].(float64)
		exp := time.Now().Add(time.Duration(ttl) * time.Second).Unix()
		prefix := fmt.Sprintf("key%05d", len(a.posted))
		a.keys = append(a.keys, map[string]any{"id": prefix, "name": body["name"], "api_key": prefix,
			"roles": body["roles"], "expires_at": exp})
		_, _ = fmt.Fprintf(w, `{"api_key":"%s.secret","expires_at":%d}`, prefix, exp)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func (a *mcpKeysAPI) mcpPosts() []map[string]any {
	a.mu.Lock()
	defer a.mu.Unlock()
	var out []map[string]any
	for _, p := range a.posted {
		if name, _ := p["name"].(string); strings.HasPrefix(name, "bronto-mcp-") {
			out = append(out, p)
		}
	}
	return out
}

// The entry carries the key in each agent's own header field; an OAuth entry
// for the same URL is replaced, and the same key again changes nothing.
func TestEditMCPEntryWithAKey(t *testing.T) {
	url := "https://mcp.eu.bronto.io/mcp"
	h := map[string]string{mcpKeyHeader: "id.secret"}
	for _, agent := range []string{"claude-code", "codex", "cursor"} {
		oauth, _, err := editMCP(nil, agent, "bronto-eu", url, false)
		if err != nil {
			t.Fatal(err)
		}
		keyed, c, err := editMCPEntry(oauth, agent, "bronto-eu", url, h, false)
		if err != nil || c.Action != "replace" {
			t.Fatalf("%s: %v, action %q", agent, err, c.Action)
		}
		var headers map[string]any
		if agent == "codex" {
			var doc map[string]any
			if err := toml.Unmarshal(keyed, &doc); err != nil {
				t.Fatal(err)
			}
			entry := doc["mcp_servers"].(map[string]any)["bronto-eu"].(map[string]any)
			headers, _ = entry["http_headers"].(map[string]any)
		} else {
			var doc struct {
				MCPServers map[string]map[string]any `json:"mcpServers"`
			}
			if err := json.Unmarshal(keyed, &doc); err != nil {
				t.Fatal(err)
			}
			headers, _ = doc.MCPServers["bronto-eu"]["headers"].(map[string]any)
		}
		if headers[mcpKeyHeader] != "id.secret" {
			t.Fatalf("%s: headers %v in\n%s", agent, headers, keyed)
		}
		if _, c, _ := editMCPEntry(keyed, agent, "bronto-eu", url, h, false); c.Action != "none" {
			t.Fatalf("%s: the same key again: %q", agent, c.Action)
		}
		if _, c, _ := editMCPEntry(keyed, agent, "bronto-eu", url, map[string]string{mcpKeyHeader: "other"}, false); c.Action != "replace" {
			t.Fatalf("%s: a new key: %q", agent, c.Action)
		}
	}
}

// setup --mcp-auth key creates an MCP key, writes it into the agent's entry
// (the file readable only by the user), keeps it on a rerun, replaces it near
// expiry, and remove deletes the stored copy. OAuth stays the default.
func TestSetupWithAnMCPKey(t *testing.T) {
	clear(fakeKeychain)
	clear(fakeMCPKeys)
	api := &mcpKeysAPI{}
	srv := httptest.NewServer(api)
	t.Cleanup(srv.Close)
	home := t.TempDir()
	claudeJSON := filepath.Join(home, ".claude.json")

	if _, err := runSetupCmd(t, home, srv.URL, "setup", "claude-code", "--mcp-auth", "key", "--content=false", "--yes"); err != nil {
		t.Fatal(err)
	}
	posts := api.mcpPosts()
	if len(posts) != 1 || posts[0]["name"] != "bronto-mcp-claude-code-host.local" {
		t.Fatalf("MCP keys created: %v", posts)
	}
	if roles, _ := posts[0]["roles"].([]any); len(roles) != 2 {
		t.Fatalf("roles %v", posts[0]["roles"])
	}
	secret := fakeMCPKeys["claude-code"]
	b, err := os.ReadFile(claudeJSON) // #nosec G304 -- test temp dir
	if err != nil || secret == "" || !strings.Contains(string(b), `"`+mcpKeyHeader+`": "`+secret+`"`) {
		t.Fatalf("stored %q; %v\n%s", secret, err, b)
	}
	if info, _ := os.Stat(claudeJSON); runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v", info.Mode().Perm())
	}

	// A rerun keeps a key with time to go.
	if _, err := runSetupCmd(t, home, srv.URL, "setup", "claude-code", "--mcp-auth", "key", "--content=false", "--yes"); err != nil {
		t.Fatal(err)
	}
	if n := len(api.mcpPosts()); n != 1 {
		t.Fatalf("a rerun created another key: %d", n)
	}

	// Close to expiry, a rerun replaces it under a new name.
	api.mu.Lock()
	for _, k := range api.keys {
		if strings.HasPrefix(k["name"].(string), "bronto-mcp-") {
			k["expires_at"] = time.Now().Add(24 * time.Hour).Unix()
		}
	}
	api.mu.Unlock()
	if _, err := runSetupCmd(t, home, srv.URL, "setup", "claude-code", "--mcp-auth", "key", "--content=false", "--yes"); err != nil {
		t.Fatal(err)
	}
	posts = api.mcpPosts()
	if len(posts) != 2 || posts[1]["name"] != "bronto-mcp-claude-code-host.local-1" || fakeMCPKeys["claude-code"] == secret {
		t.Fatalf("renewal: %v, stored %q", posts, fakeMCPKeys["claude-code"])
	}

	if _, err := runSetupCmd(t, home, srv.URL, "setup", "remove", "claude-code", "--yes"); err != nil {
		t.Fatal(err)
	}
	if _, ok := fakeMCPKeys["claude-code"]; ok {
		t.Fatal("remove kept the stored MCP key")
	}
	b, _ = os.ReadFile(claudeJSON) // #nosec G304 -- test temp dir
	if strings.Contains(string(b), mcpKeyHeader) {
		t.Fatalf("remove kept the header:\n%s", b)
	}
}

// Without --mcp-auth key nothing changes: an OAuth entry and no MCP key.
func TestSetupDefaultsToOAuth(t *testing.T) {
	clear(fakeKeychain)
	clear(fakeMCPKeys)
	api := &mcpKeysAPI{}
	srv := httptest.NewServer(api)
	t.Cleanup(srv.Close)
	home := t.TempDir()
	if _, err := runSetupCmd(t, home, srv.URL, "setup", "claude-code", "--content=false", "--yes"); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(filepath.Join(home, ".claude.json")) // #nosec G304 -- test temp dir
	if len(api.mcpPosts()) != 0 || strings.Contains(string(b), mcpKeyHeader) || len(fakeMCPKeys) != 0 {
		t.Fatalf("OAuth setup made an MCP key:\n%s", b)
	}
	if _, err := runSetupCmd(t, home, srv.URL, "setup", "claude-code", "--mcp-auth", "token", "--yes"); codeOf(err) != "usage_invalid_flag" {
		t.Fatalf("bad --mcp-auth: %v", err)
	}
}

// mcp add --auth key does the same for one agent, here Codex's TOML.
func TestMCPAddWithAKey(t *testing.T) {
	clear(fakeMCPKeys)
	api := &mcpKeysAPI{}
	srv := httptest.NewServer(api)
	t.Cleanup(srv.Close)
	home := t.TempDir()
	env := map[string]string{"BRONTO_BASE_URL": srv.URL, "BRONTO_API_KEY": "test", "BRONTO_CONFIG_DIR": filepath.Join(home, ".bronto-config")}
	if _, err := runMCP(t, home, env, "mcp", "add", "codex", "--auth", "key", "--yes"); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(filepath.Join(home, ".codex", "config.toml")) // #nosec G304 -- test temp dir
	if secret := fakeMCPKeys["codex"]; secret == "" || !strings.Contains(string(b), "http_headers") || !strings.Contains(string(b), secret) {
		t.Fatalf("stored %q\n%s", secret, b)
	}
	if _, err := runMCP(t, home, env, "mcp", "remove", "codex", "--yes"); err != nil {
		t.Fatal(err)
	}
	if _, ok := fakeMCPKeys["codex"]; ok {
		t.Fatal("remove kept the stored MCP key")
	}
}

// A rerun narrows a keyed config others can read even when the entry is
// unchanged, and remove deletes the stored key even when the entry is gone,
// reporting a failed delete.
func TestMCPKeyPermissionsAndCleanup(t *testing.T) {
	clear(fakeMCPKeys)
	api := &mcpKeysAPI{}
	srv := httptest.NewServer(api)
	t.Cleanup(srv.Close)
	home := t.TempDir()
	env := map[string]string{"BRONTO_BASE_URL": srv.URL, "BRONTO_API_KEY": "test-key", "BRONTO_CONFIG_DIR": filepath.Join(home, ".bronto-config")}
	if _, err := runMCP(t, home, env, "mcp", "add", "codex", "--auth", "key", "--yes"); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(home, ".codex", "config.toml")
	if runtime.GOOS != "windows" {
		if err := os.Chmod(path, 0o644); err != nil { // #nosec G302 -- the loose mode under test
			t.Fatal(err)
		}
		if _, err := runMCP(t, home, env, "mcp", "add", "codex", "--auth", "key", "--yes"); err != nil {
			t.Fatal(err)
		}
		if info, _ := os.Stat(path); info.Mode().Perm() != 0o600 {
			t.Fatalf("an unchanged keyed entry left the file at %v", info.Mode().Perm())
		}
	}
	// The entry is gone (removed by hand); the stored key isn't.
	if err := os.WriteFile(path, []byte("model = 'x'\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	old := mcpKeyDelete
	t.Cleanup(func() { mcpKeyDelete = old })
	mcpKeyDelete = func(string) error { return fmt.Errorf("credentials file is read-only") }
	if _, err := runMCP(t, home, env, "mcp", "remove", "codex", "--yes"); err == nil {
		t.Fatal("a failed key delete was reported as success")
	}
	mcpKeyDelete = old
	if _, err := runMCP(t, home, env, "mcp", "remove", "codex", "--yes"); err != nil {
		t.Fatal(err)
	}
	if _, ok := fakeMCPKeys["codex"]; ok {
		t.Fatal("remove kept the stored MCP key when the entry was already gone")
	}
}
