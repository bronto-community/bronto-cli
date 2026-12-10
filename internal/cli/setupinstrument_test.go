package cli

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bronto-community/bronto-cli/internal/instrument"
)

const instrumentFixtures = "../instrument/testdata"

func runInstrumentCmd(t *testing.T, baseURL string, args ...string) (string, error) {
	t.Helper()
	home := t.TempDir()
	return runMCP(t, home, map[string]string{
		"BRONTO_BASE_URL": baseURL, "BRONTO_API_KEY": "test", "BRONTO_REGION": "eu",
		"BRONTO_INGEST_URL": "", "BRONTO_CONFIG_DIR": filepath.Join(home, ".bronto-config"),
	}, args...)
}

func TestSetupComposePlanJSON(t *testing.T) {
	out, err := runInstrumentCmd(t, "http://127.0.0.1:1", "setup", "compose", instrumentFixtures+"/compose/docker-compose.yml", "--dry-run", "--json", "--run-id", "run-t")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	var p instrument.Plan
	if err := json.Unmarshal([]byte(out), &p); err != nil {
		t.Fatalf("plan is not JSON: %v\n%s", err, out)
	}
	if p.SchemaVersion != instrument.SchemaVersion || p.Target.Kind != instrument.KindCompose || p.RunID != "run-t" || len(p.Files) != 3 {
		t.Fatalf("plan = %+v", p)
	}
	if p.Export.Endpoint != "https://ingestion.eu.bronto.io" {
		t.Errorf("endpoint = %s", p.Export.Endpoint)
	}
	if p.Verify.Command != "bronto setup verify --run run-t --service agent,api --expect genai" {
		t.Errorf("verify = %q", p.Verify.Command)
	}
	// Without the hidden --run-id, nothing in the plan mentions run ids.
	out, err = runInstrumentCmd(t, "http://127.0.0.1:1", "setup", "compose", instrumentFixtures+"/compose/docker-compose.yml", "--dry-run", "--json", "--tier", "baseline")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if strings.Contains(out, "run_id") || strings.Contains(out, "RUN_ID") || strings.Contains(out, "--run") {
		t.Errorf("run-id plumbing in a plan without --run-id:\n%s", out)
	}
	if err := json.Unmarshal([]byte(out), &p); err != nil || p.Verify.Command != "bronto setup verify --service agent,api --expect genai" {
		t.Errorf("verify = %q (%v)", p.Verify.Command, err)
	}
}

func TestSetupAppPlanText(t *testing.T) {
	out, err := runInstrumentCmd(t, "http://127.0.0.1:1", "setup", "app", instrumentFixtures+"/app-pydantic", "--dry-run", "-o", "table", "--tier", "full", "--capture-content")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	for _, want := range []string{"Plan: instrument app-pydantic in code (pydantic-ai, anthropic) → Bronto (eu)", "Message content on · full tier", "playbook pydantic-ai", "OTEL_EXPORTER_OTLP_PROTOCOL=http/protobuf", "! Message content"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in\n%s", want, out)
		}
	}
}

func TestSetupInstrumentErrors(t *testing.T) {
	cases := []struct {
		args []string
		code string
	}{
		{[]string{"setup", "compose", instrumentFixtures + "/compose/docker-compose.yml"}, "usage_confirmation_required"},
		{[]string{"setup", "compose", instrumentFixtures + "/compose/docker-compose.yml", "--dry-run", "--wait", "1m", "--no-wait"}, "usage_conflicting_flags"},
		{[]string{"setup", "app", "acme/agent", "--dry-run"}, "usage_invalid_args"},
		{[]string{"setup", "app", instrumentFixtures + "/cluster.json", "--dry-run"}, "usage_invalid_args"},
		{[]string{"setup", "app", "--tier", "deep", "--dry-run"}, "usage_invalid_flags"},
		{[]string{"setup", "compose", instrumentFixtures + "/nope.yml", "--dry-run"}, "usage_invalid_args"},
		{[]string{"setup", "compose", instrumentFixtures + "/app-pydantic/pyproject.toml", "--dry-run"}, "instrument_detect_failed"},
	}
	for _, c := range cases {
		out, err := runInstrumentCmd(t, "http://127.0.0.1:1", c.args...)
		if codeOf(err) != c.code {
			t.Errorf("%v: got %v (%s), want %s\n%s", c.args, err, codeOf(err), c.code, out)
		}
	}
}

func TestSetupClusterUsesKubectlReadOnly(t *testing.T) {
	old := instrumentKubectl
	t.Cleanup(func() { instrumentKubectl = old })
	var calls [][]string
	instrumentKubectl = func(_ context.Context, args ...string) ([]byte, error) {
		calls = append(calls, args)
		return os.ReadFile(instrumentFixtures + "/cluster.json")
	}
	out, err := runInstrumentCmd(t, "http://127.0.0.1:1", "setup", "cluster", "kind-dev", "--dry-run", "-o", "json", "--jq", ".files[].path")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if out != "\"bronto/obi-values.yaml\"\n\"bronto/collector-values.yaml\"\n" {
		t.Errorf("files = %q", out)
	}
	if len(calls) != 1 || calls[0][0] != "--context" || calls[0][2] != "get" {
		t.Errorf("kubectl calls = %v", calls)
	}
	instrumentKubectl = func(context.Context, ...string) ([]byte, error) { return nil, errors.New("no cluster") }
	if _, err := runInstrumentCmd(t, "http://127.0.0.1:1", "setup", "cluster", "--dry-run"); codeOf(err) != "instrument_detect_failed" {
		t.Errorf("err = %v", err)
	}
}

func TestSetupComposeApplyPatchesTheFile(t *testing.T) {
	dir := t.TempDir()
	src, err := os.ReadFile(instrumentFixtures + "/compose/docker-compose.yml")
	if err != nil {
		t.Fatal(err)
	}
	compose := filepath.Join(dir, "docker-compose.yml")
	if err := os.WriteFile(compose, src, 0o600); err != nil {
		t.Fatal(err)
	}
	ups := fakeDocker(t)
	t.Setenv(instrument.IngestKeyEnv, "k")
	out, err := runInstrumentCmd(t, "http://127.0.0.1:1", "setup", "compose", compose, "--yes", "--tier", "baseline", "--run-id", "run-t", "-o", "json", "--jq", ".files[].action")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	got, _ := os.ReadFile(compose)
	if !strings.HasPrefix(string(got), string(src)) || !strings.Contains(string(got), "bronto-obi-agent: # added by bronto setup compose") || strings.Contains(string(got), "docker.sock") {
		t.Errorf("compose file:\n%s", got)
	}
	for _, f := range []string{"bronto/obi.yaml", "bronto/collector.yaml"} {
		if _, err := os.Stat(filepath.Join(dir, f)); err != nil {
			t.Error(err)
		}
	}
	if strings.Contains(string(got), "run-t") {
		t.Error("the run id must stay out of the compose file")
	}
	// --yes starts the stack, with the run id for the collector.
	if len(*ups) != 1 || strings.Join((*ups)[0].Argv, " ") != "docker compose up -d" || (*ups)[0].Dir != dir || !slices.Contains((*ups)[0].Env, "BRONTO_INSTRUMENT_RUN_ID=run-t") {
		t.Errorf("docker runs = %+v", *ups)
	}
	// --shared-obi swaps the sidecars for one OBI with the Docker socket.
	if out, err := runInstrumentCmd(t, "http://127.0.0.1:1", "setup", "compose", compose, "--yes", "--tier", "baseline", "--shared-obi", "-o", "json", "--jq", ".warnings[0]"); err != nil || !strings.Contains(out, "Docker socket") {
		t.Fatalf("%v\n%s", err, out)
	}
	got, _ = os.ReadFile(compose)
	if !strings.Contains(string(got), "\n  bronto-obi: # added by bronto setup compose") || strings.Contains(string(got), "bronto-obi-agent") || !strings.Contains(string(got), "docker.sock") {
		t.Errorf("shared compose file:\n%s", got)
	}
}

func TestSetupClusterApply(t *testing.T) {
	oldK, oldE := instrumentKubectl, instrumentExec
	t.Cleanup(func() { instrumentKubectl, instrumentExec = oldK, oldE })
	instrumentKubectl = func(context.Context, ...string) ([]byte, error) {
		return os.ReadFile(instrumentFixtures + "/cluster.json")
	}
	var ran []string
	instrumentExec = func(_ context.Context, c instrument.Cmd) ([]byte, error) {
		if c.Argv[0] == "git" {
			return nil, errors.New("not a git repository")
		}
		ran = append(ran, strings.Join(c.Argv[:3], " "))
		return nil, nil
	}
	out := t.TempDir()
	t.Setenv(instrument.IngestKeyEnv, "")
	if _, err := runInstrumentCmd(t, "http://127.0.0.1:1", "setup", "cluster", "kind-dev", "--out", out, "--apply", "--yes"); codeOf(err) != "usage_missing_ingest_key" {
		t.Fatalf("err = %v", err)
	}
	t.Setenv(instrument.IngestKeyEnv, "k")
	if o, err := runInstrumentCmd(t, "http://127.0.0.1:1", "setup", "cluster", "kind-dev", "--out", out, "--apply", "--yes", "--run-id", "run-t"); err != nil {
		t.Fatalf("%v\n%s", err, o)
	}
	if _, err := os.Stat(filepath.Join(out, instrument.HelmOBIValues)); err != nil {
		t.Error(err)
	}
	want := "kubectl --context kind-dev|helm upgrade --install|helm upgrade --install|kubectl --context kind-dev|kubectl --context kind-dev"
	if strings.Join(ran, "|") != want {
		t.Errorf("ran %v", ran)
	}
	if _, err := runInstrumentCmd(t, "http://127.0.0.1:1", "setup", "cluster", "--dry-run", "--run-id", "bad id"); codeOf(err) != "usage_invalid_flags" {
		t.Errorf("bad run id: %v", err)
	}
}

// fakeSpanSearch answers span reads with rows (filtered by the service in
// the where clause), counts log records, and lists one log dataset per
// service. It records the span searches.
func fakeSpanSearch(t *testing.T, rows []map[string]any, services []string) (*httptest.Server, *[]string) {
	t.Helper()
	var wheres []string
	srv := httptest.NewServer(spanSearchHandler(t, &rows, services, &wheres))
	t.Cleanup(srv.Close)
	return srv, &wheres
}

func spanSearchHandler(t *testing.T, rows *[]map[string]any, services []string, wheres *[]string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/logs":
			logs := []map[string]string{}
			for _, s := range services {
				logs = append(logs, map[string]string{"log": s, "collection": ".traces", "log_id": "t-" + s}, map[string]string{"log": s, "collection": "default", "log_id": "l-" + s})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"logs": logs})
		case "/search":
			var body struct {
				Where    string   `json:"where"`
				Select   []string `json:"select"`
				From     []string `json:"from"`
				FromExpr string   `json:"from_expr"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			if strings.Contains(body.Where, "attributes.") || strings.Contains(body.Where, `"`) {
				t.Errorf("where uses a form Bronto search doesn't match: %s", body.Where)
			}
			if body.FromExpr == "" { // logs
				if len(body.From) > 0 && strings.HasPrefix(body.From[0], "t-") {
					t.Errorf("logs counted from the .traces dataset: %v", body.From)
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"result": []map[string]any{{"count(*)": "3.0"}}})
				return
			}
			*wheres = append(*wheres, body.Where)
			out := []map[string]any{}
			for _, row := range *rows {
				svc, _ := row["Resource:service.name"].(string)
				if strings.Contains(body.Where, "Resource:service.name = ") && !strings.Contains(body.Where, "'"+svc+"'") {
					continue
				}
				proj := map[string]any{"@time": "2026-12-10 09:57:13.425 UTC"}
				for _, f := range body.Select {
					v, ok := row[f]
					if !ok {
						v = ""
					}
					proj[f] = v
				}
				out = append(out, proj)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"result": out})
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL)
		}
	})
}

func genAIRow(svc, op string, attrs ...string) map[string]any {
	row := map[string]any{"Resource:service.name": svc, "Span:gen_ai.operation.name": op, "Span:name": op}
	for _, a := range attrs {
		row["Span:"+a] = "x"
	}
	return row
}

func TestSetupVerifyCheckMode(t *testing.T) {
	old := verifyPoll
	verifyPoll = 10 * time.Millisecond
	t.Cleanup(func() { verifyPoll = old })

	t.Run("no data exits 6", func(t *testing.T) {
		srv, wheres := fakeSpanSearch(t, nil, nil)
		out, err := runInstrumentCmd(t, srv.URL, "setup", "verify", "--run", "run-1", "-o", "json")
		var st *StatusExit
		if !errors.As(err, &st) || st.Code != 6 {
			t.Fatalf("err = %v\n%s", err, out)
		}
		var rep instrument.Report
		if err := json.Unmarshal([]byte(out), &rep); err != nil || rep.Status != instrument.NoData || rep.Checks[0].Fix == "" {
			t.Fatalf("%v: %s", err, out)
		}
		if len(*wheres) != 1 {
			t.Errorf("span searches = %q", *wheres)
		}
	})
	t.Run("healthy genai in one span search", func(t *testing.T) {
		rows := []map[string]any{
			genAIRow("cli-test-svc", "invoke_agent"),
			genAIRow("cli-test-svc", "chat", "gen_ai.request.model", "gen_ai.usage.input_tokens", "gen_ai.usage.output_tokens"),
			genAIRow("cli-test-svc", "chat", "gen_ai.request.model", "gen_ai.usage.input_tokens", "gen_ai.usage.output_tokens"),
			genAIRow("cli-test-svc", "execute_tool", "gen_ai.tool.name"),
			{"Resource:service.name": "other", "Span:name": "GET /"},
		}
		srv, wheres := fakeSpanSearch(t, rows, []string{"cli-test-svc"})
		out, err := runInstrumentCmd(t, srv.URL, "setup", "verify", "--service", "cli-test-svc", "--run", "r", "--expect", "genai", "-o", "table")
		if err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		if !strings.HasPrefix(out, "healthy: service cli-test-svc, run r") || !strings.Contains(out, "✓ genai:chat: 2 spans match") || !strings.Contains(out, "✓ logs:cli-test-svc") {
			t.Errorf("report:\n%s", out)
		}
		if len(*wheres) != 1 || (*wheres)[0] != "Resource:service.name = 'cli-test-svc' AND Resource:bronto.instrument.run_id = 'r'" {
			t.Errorf("span searches = %q", *wheres)
		}
	})
	t.Run("needs attention exits 1", func(t *testing.T) {
		srv, _ := fakeSpanSearch(t, []map[string]any{genAIRow("api", "chat"), genAIRow("api", "chat")}, []string{"api"})
		out, err := runInstrumentCmd(t, srv.URL, "setup", "verify", "--service", "api", "--expect", "genai")
		var st *StatusExit
		if !errors.As(err, &st) || st.Code != 1 || !strings.Contains(out, `"status": "needs_attention"`) {
			t.Fatalf("err = %v\n%s", err, out)
		}
	})
	t.Run("wait polls until data arrives", func(t *testing.T) {
		var rows []map[string]any
		var wheres []string
		calls := 0
		h := spanSearchHandler(t, &rows, []string{"x"}, &wheres)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls++
			if calls > 2 {
				rows = []map[string]any{{"Resource:service.name": "x", "Span:name": "GET /"}}
			}
			h.ServeHTTP(w, r)
		}))
		t.Cleanup(srv.Close)
		if out, err := runInstrumentCmd(t, srv.URL, "setup", "verify", "--run", "r", "--wait", "2s"); err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		if len(wheres) != 3 {
			t.Errorf("each poll is one span search: %q", wheres)
		}
	})
	t.Run("usage", func(t *testing.T) {
		for _, args := range [][]string{
			{"setup", "verify", "codex", "--service", "x"},
			{"setup", "verify"},
			{"setup", "verify", "codex", "--expect", "genai"},
			{"setup", "verify", "--service", "x", "--expect", "everything"},
		} {
			if _, err := runInstrumentCmd(t, "http://127.0.0.1:1", args...); !strings.HasPrefix(codeOf(err), "usage_") {
				t.Errorf("%v: %v", args, err)
			}
		}
	})
}

// The export rules in internal/instrument must match what the agent setup
// writes: setup headers prints the key under instrument.HeaderAPIKey.
func TestExportRulesMatchAgentSetup(t *testing.T) {
	old := otelKeyLoad
	t.Cleanup(func() { otelKeyLoad = old })
	otelKeyLoad = func(string) (string, error) { return "k", nil }
	out, err := runInstrumentCmd(t, "http://127.0.0.1:1", "setup", "headers", "codex")
	if err != nil {
		t.Fatal(err)
	}
	var h map[string]string
	if err := json.Unmarshal([]byte(out), &h); err != nil {
		t.Fatal(err)
	}
	want := instrument.Headers("k", "codex")
	if len(h) != len(want) || h[instrument.HeaderAPIKey] != "k" || h[instrument.HeaderCollection] != "codex" {
		t.Errorf("setup headers = %v, instrument.Headers = %v", h, want)
	}
	if instrument.IngestionEndpoint("eu") != "https://ingestion.eu.bronto.io" {
		t.Error("region endpoint")
	}
}
