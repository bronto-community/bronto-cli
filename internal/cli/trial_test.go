package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/pelletier/go-toml/v2"
)

// trialKeysAPI is fakeKeysAPI that also records the ttl of each key created.
func trialKeysAPI(t *testing.T, ttls *[]int64) *httptest.Server {
	t.Helper()
	keys := []map[string]any{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/roles":
			_, _ = fmt.Fprint(w, `{"roles":[{"role_id":"IngestionApi","display_name":"Ingestion API","role_type":"API"}]}`)
		case r.URL.Path == "/api-keys" && r.Method == http.MethodGet:
			_ = json.NewEncoder(w).Encode(map[string]any{"api_keys": keys})
		case r.URL.Path == "/api-keys" && r.Method == http.MethodPost:
			var body struct {
				Name string `json:"name"`
				TTL  int64  `json:"ttl"`
			}
			b, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(b, &body)
			*ttls = append(*ttls, body.TTL)
			// The CLI's clock, which the tests freeze: the real one makes
			// expiry checks depend on the day the tests run.
			exp := timeNow().Add(time.Duration(body.TTL) * time.Second).Unix()
			keys = append(keys, map[string]any{"id": "k1", "name": body.Name, "api_key": "abcdefgh", "roles": []string{"IngestionApi"}, "expires_at": exp})
			_, _ = fmt.Fprintf(w, `{"api_key":"abcdefgh.secret%d","expires_at":%d}`, len(*ttls), exp)
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// freezeClock sets the CLI's clock; advance moves it on.
func freezeClock(t *testing.T) (advance func(time.Duration)) {
	t.Helper()
	old := timeNow
	now := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)
	timeNow = func() time.Time { return now }
	t.Cleanup(func() { timeNow = old })
	return func(d time.Duration) { now = now.Add(d) }
}

func trialsFile(home string) map[string]trialState {
	b, err := os.ReadFile(filepath.Join(home, ".bronto-config", "bronto", "trials.json")) // #nosec G304 -- test temp dir
	if err != nil {
		return nil
	}
	m := map[string]trialState{}
	_ = json.Unmarshal(b, &m)
	return m
}

func writeFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

// claudeTelemetryOf is what the trial must give back: the env and the helper.
func claudeTelemetryOf(t *testing.T, path string) string {
	t.Helper()
	b, _ := os.ReadFile(path) // #nosec G304 -- test temp dir
	var doc struct {
		Env    map[string]string `json:"env"`
		Helper *string           `json:"otelHeadersHelper"`
		Model  string            `json:"model"`
	}
	if err := json.Unmarshal(b, &doc); err != nil {
		t.Fatalf("%v\n%s", err, b)
	}
	out, _ := json.Marshal(doc)
	return string(out)
}

func codexOTelOf(t *testing.T, path string) string {
	t.Helper()
	b, _ := os.ReadFile(path) // #nosec G304 -- test temp dir
	var doc map[string]any
	if err := toml.Unmarshal(b, &doc); err != nil {
		t.Fatalf("%v\n%s", err, b)
	}
	out, _ := json.Marshal(map[string]any{"otel": doc["otel"], "model": doc["model"]})
	return string(out)
}

// A trial sends to Bronto until it ends, and the first helper run after the
// end puts the earlier settings back, forgets the key and sends nothing.
func TestTrialEndsByItself(t *testing.T) {
	old := codexHasHeadersHelper
	t.Cleanup(func() { codexHasHeadersHelper = old })
	codexHasHeadersHelper = func() bool { return true }
	for _, agent := range []string{"claude-code", "codex"} {
		t.Run(agent, func(t *testing.T) {
			clear(fakeKeychain)
			advance := freezeClock(t)
			var ttls []int64
			srv := trialKeysAPI(t, &ttls)
			home := t.TempDir()
			path := filepath.Join(home, ".claude", "settings.json")
			snapshot := func() string { return claudeTelemetryOf(t, path) }
			if agent == "codex" {
				path = filepath.Join(home, ".codex", "config.toml")
				writeFile(t, path, "model = 'gpt'\n[otel]\nlog_user_prompt = true\n[otel.exporter.otlp-http]\nendpoint = 'https://otel.vendor.example/v1/logs'\nprotocol = 'json'\n")
				snapshot = func() string { return codexOTelOf(t, path) }
			} else {
				writeFile(t, path, `{"model":"opus","otelHeadersHelper":"/opt/vendor/headers","env":{"CLAUDE_CODE_ENABLE_TELEMETRY":"1","OTEL_EXPORTER_OTLP_ENDPOINT":"https://otel.vendor.example","OTEL_RESOURCE_ATTRIBUTES":"team=a","OTHER":"kept"}}`)
			}
			before := snapshot()

			if out, err := runSetupCmd(t, home, srv.URL, "setup", agent, "--trial", "--force", "--yes"); err != nil {
				t.Fatalf("%v\n%s", err, out)
			}
			if during := snapshot(); during == before || strings.Contains(during, "otel.vendor.example") {
				t.Fatalf("not switched to Bronto:\n%s", during)
			}
			trials := trialsFile(home)
			if len(trials) != 1 || len(ttls) != 1 || ttls[0] != int64(defaultTrial/time.Second) {
				t.Fatalf("trials %+v, key ttls %v", trials, ttls)
			}

			// Before the end the helper hands out the key.
			advance(defaultTrial - time.Minute)
			if out, err := runSetupCmd(t, home, srv.URL, "setup", "headers", agent); err != nil || !strings.Contains(out, "x-bronto-api-key") {
				t.Fatalf("%v\n%s", err, out)
			}
			// After it, the settings come back and nothing is sent.
			advance(2 * time.Minute)
			out, err := runSetupCmd(t, home, srv.URL, "setup", "headers", agent)
			if err != nil || strings.TrimSpace(out) != "{}" {
				t.Fatalf("%v\n%s", err, out)
			}
			if after := snapshot(); after != before {
				t.Fatalf("settings not put back:\nbefore %s\nafter  %s", before, after)
			}
			if len(trialsFile(home)) != 0 || fakeKeychain[agent] != "" {
				t.Fatalf("trial or key left: %+v %q", trialsFile(home), fakeKeychain[agent])
			}
		})
	}
}

// remove is the switch: it ends a trial at once and puts the earlier
// settings back; --trial again switches it on.
func TestTrialSwitchOffAndOn(t *testing.T) {
	clear(fakeKeychain)
	freezeClock(t)
	var ttls []int64
	srv := trialKeysAPI(t, &ttls)
	home := t.TempDir()
	path := filepath.Join(home, ".claude", "settings.json")
	writeFile(t, path, `{"env":{"OTHER":"kept"}}`)
	before := claudeTelemetryOf(t, path)
	for round := 0; round < 2; round++ {
		if _, err := runSetupCmd(t, home, srv.URL, "setup", "claude-code", "--trial=5m", "--yes"); err != nil {
			t.Fatal(err)
		}
		if len(trialsFile(home)) != 1 {
			t.Fatalf("round %d: no trial", round)
		}
		out, err := runSetupCmd(t, home, srv.URL, "setup", "remove", "claude-code", "--yes")
		if err != nil || !strings.Contains(out, "from before the trial") {
			t.Fatalf("%v\n%s", err, out)
		}
		if after := claudeTelemetryOf(t, path); after != before || len(trialsFile(home)) != 0 {
			t.Fatalf("round %d: %s, trials %+v", round, after, trialsFile(home))
		}
	}
	// A short trial still gets a key that lasts an hour.
	if ttls[0] != int64(minTrialKeyTTL/time.Second) {
		t.Fatalf("key ttls %v", ttls)
	}
}

// Rerunning with --trial extends it and keeps what it first replaced; without
// --trial the settings become permanent and nothing is put back.
func TestTrialExtendAndKeep(t *testing.T) {
	clear(fakeKeychain)
	advance := freezeClock(t)
	var ttls []int64
	srv := trialKeysAPI(t, &ttls)
	home := t.TempDir()
	path := filepath.Join(home, ".claude", "settings.json")
	writeFile(t, path, `{"env":{"CLAUDE_CODE_ENABLE_TELEMETRY":"1","OTEL_EXPORTER_OTLP_ENDPOINT":"https://otel.vendor.example"}}`)
	before := claudeTelemetryOf(t, path)
	for _, args := range [][]string{{"--trial=1h", "--force"}, {"--trial=2d"}} {
		if _, err := runSetupCmd(t, home, srv.URL, append([]string{"setup", "claude-code", "--yes"}, args...)...); err != nil {
			t.Fatal(err)
		}
	}
	if s := trialsFile(home)[otelKeyAccount("claude-code")]; time.Unix(s.EndsAt, 0).Sub(timeNow()) != 48*time.Hour {
		t.Fatalf("not extended: %+v", s)
	}
	// The 1-hour key would stop before the 2-day trial ends: a new one.
	if len(ttls) != 2 || ttls[1] != int64(48*time.Hour/time.Second) {
		t.Fatalf("key ttls %v", ttls)
	}
	advance(49 * time.Hour)
	if _, err := runSetupCmd(t, home, srv.URL, "setup", "headers", "claude-code"); err != nil {
		t.Fatal(err)
	}
	if after := claudeTelemetryOf(t, path); after != before {
		t.Fatalf("extended trial put back its own settings, not the vendor's:\n%s", after)
	}

	// Keeping it: a rerun without --trial forgets the trial.
	if _, err := runSetupCmd(t, home, srv.URL, "setup", "claude-code", "--trial", "--force", "--yes"); err != nil {
		t.Fatal(err)
	}
	if _, err := runSetupCmd(t, home, srv.URL, "setup", "claude-code", "--yes"); err != nil {
		t.Fatal(err)
	}
	if len(trialsFile(home)) != 0 {
		t.Fatalf("trial left after a permanent setup: %+v", trialsFile(home))
	}
}

// Settings someone changed during the trial are theirs: ending it leaves them.
func TestTrialLeavesSettingsChangedSince(t *testing.T) {
	clear(fakeKeychain)
	advance := freezeClock(t)
	var ttls []int64
	srv := trialKeysAPI(t, &ttls)
	home := t.TempDir()
	path := filepath.Join(home, ".claude", "settings.json")
	if _, err := runSetupCmd(t, home, srv.URL, "setup", "claude-code", "--trial", "--yes"); err != nil {
		t.Fatal(err)
	}
	changed := `{"env":{"CLAUDE_CODE_ENABLE_TELEMETRY":"1","OTEL_EXPORTER_OTLP_ENDPOINT":"https://otel.elsewhere.example"}}`
	writeFile(t, path, changed)
	advance(defaultTrial + time.Hour)
	if _, err := runSetupCmd(t, home, srv.URL, "setup", "headers", "claude-code"); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(path); string(b) != changed || len(trialsFile(home)) != 0 { // #nosec G304 -- test temp dir
		t.Fatalf("%s\n%+v", b, trialsFile(home))
	}
}

// status shows a running trial and when it ends.
func TestTrialStatus(t *testing.T) {
	clear(fakeKeychain)
	freezeClock(t)
	var ttls []int64
	srv := trialKeysAPI(t, &ttls)
	home := t.TempDir()
	if _, err := runSetupCmd(t, home, srv.URL, "setup", "claude-code", "--trial=12h", "--yes"); err != nil {
		t.Fatal(err)
	}
	out, err := runSetupCmd(t, home, srv.URL, "setup", "status", "claude-code", "-o", "json")
	if err != nil || !strings.Contains(out, `"trial_ends": "2026-12-04T22:00:00Z"`) {
		t.Fatalf("%v\n%s", err, out)
	}
}

// Without a helper (Codex before 0.170) a trial could never end by itself.
func TestTrialNeedsTheHeadersHelper(t *testing.T) {
	old := codexHasHeadersHelper
	t.Cleanup(func() { codexHasHeadersHelper = old })
	codexHasHeadersHelper = func() bool { return false }
	var ttls []int64
	srv := trialKeysAPI(t, &ttls)
	if _, err := runSetupCmd(t, t.TempDir(), srv.URL, "setup", "codex", "--trial", "--yes"); codeOf(err) != "usage_invalid_flags" || len(ttls) != 0 {
		t.Fatalf("%v, keys %v", err, ttls)
	}
}

func TestParseTrial(t *testing.T) {
	for in, want := range map[string]time.Duration{"30d": 30 * 24 * time.Hour, "12h": 12 * time.Hour, "5m": 5 * time.Minute, "90d": maxTrial} {
		if got, err := parseTrial(in); err != nil || got != want {
			t.Errorf("%s: %v %v", in, got, err)
		}
	}
	for _, in := range []string{"", "30", "0d", "30s", "91d", "-1d", "xd"} {
		if _, err := parseTrial(in); codeOf(err) != "usage_invalid_flags" {
			t.Errorf("%q accepted", in)
		}
	}
}

// "--trial 5m" is the natural way to type it; say how to write it instead of
// "accepts 1 arg(s)".
func TestTrialLengthNeedsEquals(t *testing.T) {
	var ttls []int64
	srv := trialKeysAPI(t, &ttls)
	_, err := runSetupCmd(t, t.TempDir(), srv.URL, "setup", "claude-code", "--trial", "5m", "--yes")
	if codeOf(err) != "usage_invalid_args" || !strings.Contains(err.Error()+fmt.Sprint(err), "equals") {
		t.Fatalf("%v", err)
	}
}
