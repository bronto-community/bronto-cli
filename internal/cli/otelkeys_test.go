package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/bronto-community/bronto-cli/internal/api"
	"github.com/bronto-community/bronto-cli/internal/config"
	"github.com/bronto-community/bronto-cli/internal/secrets"
)

// Tests never touch the OS keychain: telemetry keys go to this map, or to
// fakeKeyFile for a test that has no keychain.
var fakeKeychain = map[string]string{}
var fakeKeyFile = map[string]string{}

func init() {
	// The keychain is there unless a test says otherwise: the result must not
	// depend on where the tests run (an agent's sandbox has none).
	otelKeychain = func() bool { return true }
	otelKeyLoadFile = func(agent string) (string, error) {
		if k, ok := fakeKeyFile[agent]; ok {
			return k, nil
		}
		return "", secrets.ErrNotFound
	}
	otelKeyStore = func(agent, key string) (bool, error) { fakeKeychain[agent] = key; return false, nil }
	otelKeyLoad = func(agent string) (string, error) {
		if k, ok := fakeKeychain[agent]; ok {
			return k, nil
		}
		return "", secrets.ErrNotFound
	}
	otelKeyDelete = func(agent string) error { delete(fakeKeychain, agent); return nil }
	// Never depends on the codex installed here; tests that need it set it.
	codexHasHeadersHelper = func() bool { return false }
}

func TestOTelKeyLifecycle(t *testing.T) {
	for _, tc := range []struct {
		name                                  string
		existing, expired, missing, wrongRole bool
		wantCreate                            bool
		wantCode                              string
	}{
		{name: "new", wantCreate: true}, {name: "reuse", existing: true}, {name: "expired", existing: true, expired: true, wantCreate: true}, {name: "missing secret", existing: true, missing: true, wantCreate: true}, {name: "wrong role", existing: true, wrongRole: true, wantCode: "auth_key_unavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			posts := 0
			expiry := time.Now().Add(24 * time.Hour).Unix()
			if tc.expired {
				expiry = time.Now().Add(-time.Hour).Unix()
			}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/organizations":
					_, _ = fmt.Fprint(w, `{"organisations":[{"id":"org","active":true}]}`)
				case "/roles":
					_, _ = fmt.Fprint(w, `{"roles":[{"role_id":"ingestion-id","display_name":"Ingestion API","role_type":"API"}]}`)
				case "/api-keys":
					if r.Method == http.MethodPost {
						posts++
						var body struct {
							Name  string
							Roles []string
							TTL   int
						}
						if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
							t.Error(err)
						}
						if body.TTL != 2592000 || len(body.Roles) != 1 || body.Roles[0] != "ingestion-id" || body.Name != expectedKeyName(tc.missing) {
							t.Errorf("%+v", body)
						}
						_, _ = fmt.Fprintf(w, `{"api_key":"12345678.newsecret","expires_at":%d}`, time.Now().Add(30*24*time.Hour).Unix())
						return
					}
					if !tc.existing {
						_, _ = fmt.Fprint(w, `{"api_keys":[]}`)
						return
					}
					role := "ingestion-id"
					if tc.wrongRole {
						role = "AdminApi"
					}
					_, _ = fmt.Fprintf(w, `{"api_keys":[{"id":"keyid","name":"bronto-otel-codex-host","api_key":"12345678","roles":[%q],"expires_at":%d}]}`, role, expiry)
				default:
					t.Errorf("unexpected %s", r.URL)
					w.WriteHeader(404)
				}
			}))
			defer srv.Close()
			cfg, err := config.Load(config.LoadOptions{Flags: map[string]string{"base_url": srv.URL, "api_key": "test"}, Getenv: func(string) string { return "" }, WorkDir: t.TempDir(), UserConfigDir: t.TempDir()})
			if err != nil {
				t.Fatal(err)
			}
			app := &App{Config: cfg, HTTPClient: api.NewHTTPClient("test", "test")}
			local := "12345678.secret"
			if tc.missing {
				local = ""
			}
			p, err := resolveOTelKey(context.Background(), app, "codex", "host", local)
			if codeOf(err) != tc.wantCode {
				t.Fatalf("%v", err)
			}
			if err != nil {
				if posts != 0 {
					t.Fatal("created before consent")
				}
				return
			}
			if posts != 0 || p.Create != tc.wantCreate {
				t.Fatalf("%+v posts=%d", p, posts)
			}
			p, err = createOTelKey(context.Background(), app, p)
			if err != nil {
				t.Fatal(err)
			}
			want := 0
			if tc.wantCreate {
				want = 1
			}
			if posts != want || p.Secret == "" {
				t.Fatalf("posts=%d", posts)
			}
		})
	}
}

func expectedKeyName(missing bool) string {
	if missing {
		return "bronto-otel-codex-host-replacement-1"
	}
	return "bronto-otel-codex-host"
}

func TestOTelKeyAccountFollowsClaudeConfigDir(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	if got := otelKeyAccount("claude-code"); got != "otel:claude-code" {
		t.Fatal(got)
	}
	dir := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", dir+"/")
	if got := otelKeyAccount("claude-code"); got != "otel:claude-code:"+filepath.Clean(dir) {
		t.Fatal(got)
	}
	t.Setenv("CODEX_HOME", "")
	if got := otelKeyAccount("codex"); got != "otel:codex" {
		t.Fatal(got)
	}
	t.Setenv("CODEX_HOME", dir)
	if got := otelKeyAccount("codex"); got != "otel:codex:"+filepath.Clean(dir) {
		t.Fatal(got)
	}
}

// A helper with --key-store file reads the credentials file only: setup
// reading the agent's key back must too, not an older key in the keychain.
func TestTelemetrySecretFollowsTheHelpersKeyStore(t *testing.T) {
	fakeKeychain["claude-code"], fakeKeyFile["claude-code"] = "older-keychain-key", "file-key"
	fakeKeychain["codex"], fakeKeyFile["codex"] = "older-keychain-key", "file-key"
	t.Cleanup(func() {
		delete(fakeKeychain, "claude-code")
		delete(fakeKeyFile, "claude-code")
		delete(fakeKeychain, "codex")
		delete(fakeKeyFile, "codex")
	})
	for _, tc := range []struct{ store, want string }{{keyStoreFileFlag, "file-key"}, {"", "older-keychain-key"}} {
		helper := "'/bin/bronto'" + headersHelperArgs("claude-code") + tc.store
		b, _ := json.Marshal(map[string]string{"otelHeadersHelper": helper})
		if got := telemetrySecret(b, "claude-code"); got != tc.want {
			t.Errorf("claude-code helper %q: key %q, want %q", helper, got, tc.want)
		}
		helper = "'/bin/bronto'" + headersHelperArgs("codex") + tc.store + configDirFlag + "'/cfg'"
		toml := fmt.Sprintf("[otel]\nheaders_helper = %q\n", helper)
		if got := telemetrySecret([]byte(toml), "codex"); got != tc.want {
			t.Errorf("codex helper %q: key %q, want %q", helper, got, tc.want)
		}
	}
}
