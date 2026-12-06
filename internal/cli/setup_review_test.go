package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/pelletier/go-toml/v2"
)

// A trials file that can't be read must not hand out the key: the trial may
// have ended.
func TestHeadersFailClosedOnUnreadableTrials(t *testing.T) {
	clear(fakeKeychain)
	freezeClock(t)
	var ttls []int64
	srv := trialKeysAPI(t, &ttls)
	home := t.TempDir()
	if _, err := runSetupCmd(t, home, srv.URL, "setup", "claude-code", "--trial=5m", "--yes"); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(home, ".bronto-config", "bronto", "trials.json"), "{not json")
	out, err := runSetupCmd(t, home, srv.URL, "setup", "headers", "claude-code")
	if err == nil || strings.Contains(out, "x-bronto-api-key") {
		t.Fatalf("key handed out: %v\n%s", err, out)
	}
}

// .claude/settings.local.json wins over the user settings setup writes: a
// destination there would get Bronto's key from the helper, so setup refuses,
// even with --force, before creating a key.
func TestSetupRefusesOverridingLocalDestination(t *testing.T) {
	clear(fakeKeychain)
	var ttls []int64
	srv := trialKeysAPI(t, &ttls)
	local := finding("/work/.claude/settings.local.json", "local", "OTEL_EXPORTER_OTLP_METRICS_ENDPOINT", "https://otel.vendor.example/v1/metrics")
	_, err := runSetupCmdWith(t, t.TempDir(), srv.URL, "", []otelFinding{local}, "setup", "claude-code", "--yes", "--force")
	if codeOf(err) != "config_conflict" || len(ttls) != 0 || fakeKeychain["claude-code"] != "" {
		t.Fatalf("%v, keys %v", err, ttls)
	}
	// Our own endpoint there is fine.
	ours := finding("/work/.claude/settings.local.json", "local", "OTEL_EXPORTER_OTLP_ENDPOINT", "https://ingestion.eu.bronto.io")
	if _, err := runSetupCmdWith(t, t.TempDir(), srv.URL, "", []otelFinding{ours}, "setup", "claude-code", "--yes"); err != nil {
		t.Fatal(err)
	}
}

// With a custom ingest_url, a rerun recognizes setup's own settings: it
// isn't asked to replace them (a new key makes the rerun a change), and
// keeps the content choice.
func TestSetupRerunWithCustomIngestURL(t *testing.T) {
	old := codexHasHeadersHelper
	t.Cleanup(func() { codexHasHeadersHelper = old })
	codexHasHeadersHelper = func() bool { return true }
	const ingest = "https://ingest.example.test"
	for _, agent := range []string{"claude-code", "codex"} {
		t.Run(agent, func(t *testing.T) {
			clear(fakeKeychain)
			var ttls []int64
			srv := trialKeysAPI(t, &ttls)
			home := t.TempDir()
			for _, args := range [][]string{{"--content"}, {"--rotate-key"}} {
				out, err := runSetupCmdWith(t, home, srv.URL, ingest, nil, append([]string{"setup", agent, "--yes"}, args...)...)
				if err != nil {
					t.Fatalf("%v %v\n%s", args, err, out)
				}
			}
			on := len(ttls) == 2
			if agent == "codex" {
				on = on && strings.Contains(codexOTelOf(t, filepath.Join(home, ".codex", "config.toml")), `"log_user_prompt":true`)
			} else {
				on = on && readJSONEnv(t, filepath.Join(home, ".claude", "settings.json"))["OTEL_LOG_USER_PROMPTS"] == "1"
			}
			if !on {
				t.Fatalf("content turned off on the rerun, or no new key (ttls %v)", ttls)
			}
		})
	}
}

// A Bronto endpoint for logs and another vendor's for metrics: setup replaces
// both, so the vendor's still needs --force.
func TestSetupGatesEveryForeignDestination(t *testing.T) {
	clear(fakeKeychain)
	var ttls []int64
	srv := trialKeysAPI(t, &ttls)
	home := t.TempDir()
	writeFile(t, filepath.Join(home, ".claude", "settings.json"), `{"env":{"CLAUDE_CODE_ENABLE_TELEMETRY":"1","OTEL_EXPORTER_OTLP_ENDPOINT":"https://ingestion.eu.bronto.io","OTEL_EXPORTER_OTLP_METRICS_ENDPOINT":"https://otel.vendor.example/v1/metrics"}}`)
	_, err := runSetupCmd(t, home, srv.URL, "setup", "claude-code", "--yes")
	if codeOf(err) != "usage_confirmation_required" || !strings.Contains(err.Error(), "otel.vendor.example") || len(ttls) != 0 {
		t.Fatalf("%v, keys %v", err, ttls)
	}
	if _, err := runSetupCmd(t, home, srv.URL, "setup", "claude-code", "--yes", "--force"); err != nil {
		t.Fatal(err)
	}
}

// The settings are gone but the key is still stored: remove still forgets it.
func TestRemoveForgetsAStoredKeyWithoutSettings(t *testing.T) {
	clear(fakeKeychain)
	fakeKeychain["claude-code"] = "abcdefgh.left"
	var ttls []int64
	srv := trialKeysAPI(t, &ttls)
	out, err := runSetupCmd(t, t.TempDir(), srv.URL, "setup", "remove", "claude-code", "--yes")
	if err != nil || fakeKeychain["claude-code"] != "" {
		t.Fatalf("%v, key %q\n%s", err, fakeKeychain["claude-code"], out)
	}
}

// A trial over a setup that reads its key through the helper would leave it
// keyless when it ends, so it is refused.
func TestTrialRefusedOverHelperSetup(t *testing.T) {
	clear(fakeKeychain)
	var ttls []int64
	srv := trialKeysAPI(t, &ttls)
	home := t.TempDir()
	if _, err := runSetupCmd(t, home, srv.URL, "setup", "claude-code", "--yes"); err != nil {
		t.Fatal(err)
	}
	_, err := runSetupCmd(t, home, srv.URL, "setup", "claude-code", "--trial", "--yes")
	if codeOf(err) != "usage_invalid_flags" || len(trialsFile(home)) != 0 || fakeKeychain["claude-code"] == "" {
		t.Fatalf("%v, trials %+v", err, trialsFile(home))
	}
}

// Ending a trial puts back only settings that still have the trial's value:
// one changed by hand during it is kept.
func TestTrialKeepsFieldsChangedDuringIt(t *testing.T) {
	old := codexHasHeadersHelper
	t.Cleanup(func() { codexHasHeadersHelper = old })
	codexHasHeadersHelper = func() bool { return true }
	t.Run("claude-code", func(t *testing.T) {
		clear(fakeKeychain)
		advance := freezeClock(t)
		var ttls []int64
		srv := trialKeysAPI(t, &ttls)
		home := t.TempDir()
		path := filepath.Join(home, ".claude", "settings.json")
		writeFile(t, path, `{"env":{"CLAUDE_CODE_ENABLE_TELEMETRY":"1","OTEL_EXPORTER_OTLP_ENDPOINT":"https://otel.vendor.example","OTEL_RESOURCE_ATTRIBUTES":"team=a"}}`)
		if _, err := runSetupCmd(t, home, srv.URL, "setup", "claude-code", "--trial=1h", "--force", "--yes"); err != nil {
			t.Fatal(err)
		}
		editJSONEnv(t, path, "OTEL_RESOURCE_ATTRIBUTES", "team=b,service.namespace=claude-code")
		advance(2 * time.Hour)
		if _, err := runSetupCmd(t, home, srv.URL, "setup", "headers", "claude-code"); err != nil {
			t.Fatal(err)
		}
		env := readJSONEnv(t, path)
		if env["OTEL_RESOURCE_ATTRIBUTES"] != "team=b,service.namespace=claude-code" || env["OTEL_EXPORTER_OTLP_ENDPOINT"] != "https://otel.vendor.example" || env["OTEL_EXPORTER_OTLP_LOGS_ENDPOINT"] != "" {
			t.Fatalf("%v", env)
		}
	})
	t.Run("codex", func(t *testing.T) {
		clear(fakeKeychain)
		advance := freezeClock(t)
		var ttls []int64
		srv := trialKeysAPI(t, &ttls)
		home := t.TempDir()
		path := filepath.Join(home, ".codex", "config.toml")
		writeFile(t, path, "[otel.exporter.otlp-http]\nendpoint = 'https://otel.vendor.example/v1/logs'\nprotocol = 'json'\n")
		if _, err := runSetupCmd(t, home, srv.URL, "setup", "codex", "--trial=1h", "--force", "--yes"); err != nil {
			t.Fatal(err)
		}
		var doc map[string]any
		b, _ := os.ReadFile(path) // #nosec G304 -- test temp dir
		if err := toml.Unmarshal(b, &doc); err != nil {
			t.Fatal(err)
		}
		doc["otel"].(map[string]any)["tool_result"] = map[string]any{"max_bytes": int64(100)}
		b, _ = toml.Marshal(doc)
		writeFile(t, path, string(b))
		advance(2 * time.Hour)
		if _, err := runSetupCmd(t, home, srv.URL, "setup", "headers", "codex"); err != nil {
			t.Fatal(err)
		}
		got := codexOTelOf(t, path)
		if !strings.Contains(got, `"tool_result":{"max_bytes":100}`) || !strings.Contains(got, "otel.vendor.example") || strings.Contains(got, "headers_helper") {
			t.Fatalf("%s", got)
		}
	})
}

// A --config setting outlives a rerun that doesn't choose content; --content
// puts the content settings back to their defaults.
func TestSetupConfigKeptOnRerun(t *testing.T) {
	clear(fakeKeychain)
	var ttls []int64
	srv := trialKeysAPI(t, &ttls)
	home := t.TempDir()
	path := filepath.Join(home, ".claude", "settings.json")
	if _, err := runSetupCmd(t, home, srv.URL, "setup", "claude-code", "--yes", "--content", "--config", "OTEL_LOG_TOOL_CONTENT=0", "--config", "CLAUDE_CODE_OTEL_CONTENT_MAX_LENGTH=1000"); err != nil {
		t.Fatal(err)
	}
	if _, err := runSetupCmd(t, home, srv.URL, "setup", "claude-code", "--yes", "--rotate-key"); err != nil {
		t.Fatal(err)
	}
	env := readJSONEnv(t, path)
	if env["OTEL_LOG_TOOL_CONTENT"] != "0" || env["OTEL_LOG_USER_PROMPTS"] != "1" || env["CLAUDE_CODE_OTEL_CONTENT_MAX_LENGTH"] != "1000" {
		t.Fatalf("rerun lost settings: %v", env)
	}
	if _, err := runSetupCmd(t, home, srv.URL, "setup", "claude-code", "--yes", "--content"); err != nil {
		t.Fatal(err)
	}
	if env = readJSONEnv(t, path); env["OTEL_LOG_TOOL_CONTENT"] != "1" || env["CLAUDE_CODE_OTEL_CONTENT_MAX_LENGTH"] != "1000" {
		t.Fatalf("--content didn't reset content, or dropped a non-content setting: %v", env)
	}
}

func readJSONEnv(t *testing.T, path string) map[string]string {
	t.Helper()
	b, _ := os.ReadFile(path) // #nosec G304 -- test temp dir
	var doc struct {
		Env map[string]string `json:"env"`
	}
	if err := json.Unmarshal(b, &doc); err != nil {
		t.Fatal(err)
	}
	return doc.Env
}

func editJSONEnv(t *testing.T, path, k, v string) {
	t.Helper()
	b, _ := os.ReadFile(path) // #nosec G304 -- test temp dir
	var doc map[string]any
	if err := json.Unmarshal(b, &doc); err != nil {
		t.Fatal(err)
	}
	doc["env"].(map[string]any)[k] = v
	b, _ = json.Marshal(doc)
	writeFile(t, path, string(b))
}
