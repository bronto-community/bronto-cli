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
	"github.com/bronto-community/bronto-cli/internal/instrument/ghfake"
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
	if p.SchemaVersion != instrument.SchemaVersion || p.Target.Kind != instrument.KindCompose || p.RunID != "run-t" || len(p.Files) != 4 {
		t.Fatalf("plan = %+v", p)
	}
	// The key: created on apply, never expiring, stored in .env (whose
	// content the plan never shows).
	if p.Key == nil || p.Key.Source != instrument.KeyCreate || p.Key.Name != "bronto-ingest-compose-compose" || p.Key.TTLSeconds != 0 || p.Key.Store != ".env" {
		t.Errorf("key = %+v", p.Key)
	}
	if env := p.Files[3]; env.Path != ".env" || env.Content != "" {
		t.Errorf(".env = %+v", env)
	}
	if p.Export.Endpoint != "https://ingestion.eu.bronto.io" {
		t.Errorf("endpoint = %s", p.Export.Endpoint)
	}
	if p.Verify.Command != "bronto setup verify --run run-t --service agent,api,redis --genai-service agent,api" {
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
	if err := json.Unmarshal([]byte(out), &p); err != nil || p.Verify.Command != "bronto setup verify --service agent,api,redis --genai-service agent,api" {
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
	out, err := runInstrumentCmd(t, "http://127.0.0.1:1", "setup", "cluster", "kind-dev", "-n", "shop", "--dry-run", "-o", "json", "--jq", ".files[].path")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if out != "\"bronto/obi-values.yaml\"\n\"bronto/collector-values.yaml\"\n" {
		t.Errorf("files = %q", out)
	}
	// Workloads, API groups and nodes (managed platforms), then the
	// OpenTelemetry Operator's CRDs: reads only.
	if len(calls) != 4 || strings.Join(calls[3], " ") != "--context kind-dev get crd -o name" {
		t.Errorf("kubectl calls = %v", calls)
	}
	for _, c := range calls {
		if c[0] != "--context" || c[1] != "kind-dev" || c[2] != "get" && c[2] != "api-versions" {
			t.Errorf("kubectl call %v isn't a read", c)
		}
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
	out, err := runInstrumentCmd(t, "http://127.0.0.1:1", "setup", "compose", compose, "--yes", "--tier", "baseline", "--run-id", "run-t", "--key-from-env", "-o", "json", "--jq", ".files[].action")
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
	if out, err := runInstrumentCmd(t, "http://127.0.0.1:1", "setup", "compose", compose, "--yes", "--tier", "baseline", "--shared-obi", "--key-from-env", "--existing", "amend", "-o", "json", "--jq", ".warnings[0]"); err != nil || !strings.Contains(out, "Docker socket") {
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
	// The fixture runs a collector already: --yes alone stops.
	if _, err := runInstrumentCmd(t, "http://127.0.0.1:1", "setup", "cluster", "kind-dev", "-n", "shop", "--out", out, "--apply", "--yes", "--key-from-env"); codeOf(err) != "usage_existing_setup" {
		t.Fatalf("err = %v", err)
	}
	if _, err := runInstrumentCmd(t, "http://127.0.0.1:1", "setup", "cluster", "kind-dev", "-n", "shop", "--out", out, "--apply", "--yes", "--key-from-env", "--existing", "add"); codeOf(err) != "usage_missing_ingest_key" {
		t.Fatalf("err = %v", err)
	}
	t.Setenv(instrument.IngestKeyEnv, "k")
	if o, err := runInstrumentCmd(t, "http://127.0.0.1:1", "setup", "cluster", "kind-dev", "-n", "shop", "--out", out, "--apply", "--yes", "--run-id", "run-t", "--key-from-env", "--existing", "add"); err != nil {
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
	t.Run("needs attention exits 7", func(t *testing.T) {
		srv, _ := fakeSpanSearch(t, []map[string]any{genAIRow("api", "chat"), genAIRow("api", "chat")}, []string{"api"})
		out, err := runInstrumentCmd(t, srv.URL, "setup", "verify", "--service", "api", "--expect", "genai")
		var st *StatusExit
		if !errors.As(err, &st) || st.Code != 7 || !strings.Contains(out, `"status": "needs_attention"`) {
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

// fakeClusterKube answers detection's kubectl calls: the fixture's
// workloads, the given API groups and nodes, and the kubeconfig contexts.
func fakeClusterKube(apiVersions, nodes string) instrument.Kubectl {
	return func(_ context.Context, args ...string) ([]byte, error) {
		switch {
		case slices.Contains(args, "api-versions"):
			return []byte(apiVersions), nil
		case slices.Contains(args, "nodes"):
			return []byte(nodes), nil
		case slices.Contains(args, "get-contexts"):
			return []byte("kind-dev\n"), nil
		}
		return os.ReadFile(instrumentFixtures + "/cluster.json")
	}
}

// On a platform that blocks OBI's privileged DaemonSet, setup cluster
// stops before planning, and says what to do instead.
func TestSetupClusterStopsOnManagedPlatforms(t *testing.T) {
	old := instrumentKubectl
	t.Cleanup(func() { instrumentKubectl = old })
	for name, kube := range map[string]instrument.Kubectl{
		"autopilot": fakeClusterKube("v1\n", `{"items":[{"metadata":{"name":"gk3-prod-pool-1-a"}}]}`),
		"fargate":   fakeClusterKube("v1\n", `{"items":[{"metadata":{"name":"fargate-ip-1","labels":{"eks.amazonaws.com/compute-type":"fargate"}}}]}`),
		"openshift": fakeClusterKube("security.openshift.io/v1\nv1\n", `{"items":[]}`),
	} {
		instrumentKubectl = kube
		_, err := runInstrumentCmd(t, "http://127.0.0.1:1", "setup", "cluster", "kind-dev", "--dry-run")
		if codeOf(err) != "instrument_cluster_unsupported" {
			t.Errorf("%s: err = %v", name, err)
		}
	}
}

// --pr: the repository comes from the origin of the clone --out is in, the
// commit and the pull request are made through the GitHub API, and a rerun
// updates the same pull request.
func TestSetupClusterPR(t *testing.T) {
	oldK, oldE := instrumentKubectl, instrumentExec
	t.Cleanup(func() { instrumentKubectl, instrumentExec = oldK, oldE })
	instrumentKubectl = fakeClusterKube("v1\n", `{"items":[{"metadata":{"name":"kind-dev-control-plane"}}]}`)
	gitConfig := filepath.Join(t.TempDir(), "gitconfig")
	if err := os.WriteFile(gitConfig, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_CONFIG_GLOBAL", gitConfig)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	for _, k := range []string{"GIT_AUTHOR_NAME", "GIT_COMMITTER_NAME"} {
		t.Setenv(k, "t")
	}
	for _, k := range []string{"GIT_AUTHOR_EMAIL", "GIT_COMMITTER_EMAIL"} {
		t.Setenv(k, "t@example.com")
	}
	var ghCalls int
	instrumentExec = func(ctx context.Context, c instrument.Cmd) ([]byte, error) {
		if c.Argv[0] == "gh" {
			ghCalls++
			return nil, errors.New("gh isn't on PATH")
		}
		if c.Argv[0] != "git" {
			t.Errorf("unexpected command %v", c.Argv)
			return nil, errors.New("unexpected")
		}
		return runCmd(ctx, c)
	}
	// A clone of a bare repository, whose origin then points at GitHub.
	dir := t.TempDir()
	bare, clone := filepath.Join(dir, "gitops.git"), filepath.Join(dir, "gitops")
	git := func(args ...string) {
		t.Helper()
		if _, err := runCmd(context.Background(), instrument.Cmd{Argv: append([]string{"git"}, args...)}); err != nil {
			t.Fatalf("git %v: %v", args, err)
		}
	}
	git("init", "-q", "--bare", "-b", "main", bare)
	git("clone", "-q", bare, clone)
	git("-C", clone, "remote", "set-url", "origin", "git@github.com:acme/gitops.git")
	out := filepath.Join(clone, "clusters", "dev")
	if err := os.MkdirAll(out, 0o750); err != nil {
		t.Fatal(err)
	}

	fake := ghfake.New(t, "acme/gitops")
	t.Setenv("GITHUB_API_URL", fake.URL)
	t.Setenv("GH_TOKEN", "")
	t.Setenv("GITHUB_TOKEN", "")

	// The plan names the repository, branch, files and title.
	text, err := runInstrumentCmd(t, "http://127.0.0.1:1", "setup", "cluster", "kind-dev", "-n", "shop", "--out", out, "--pr", "--dry-run", "-o", "json", "--jq", ".pull_request")
	if err != nil {
		t.Fatalf("%v\n%s", err, text)
	}
	var pr instrument.PullRequestPlan
	if err := json.Unmarshal([]byte(text), &pr); err != nil || pr.Repo != "acme/gitops" || pr.Branch != "bronto/instrument-cluster-kind-dev" ||
		strings.Join(pr.Files, ",") != "clusters/dev/bronto/obi-values.yaml,clusters/dev/bronto/collector-values.yaml" || pr.Title == "" {
		t.Fatalf("pull_request = %s (%v)", text, err)
	}

	text, err = runInstrumentCmd(t, "http://127.0.0.1:1", "setup", "cluster", "kind-dev", "-n", "shop", "--out", out, "--pr", "--dry-run", "-o", "table")
	if err != nil || !strings.Contains(text, `Pull request on acme/gitops, branch bronto/instrument-cluster-kind-dev → the default branch: "Send cluster telemetry`) ||
		!strings.Contains(text, "clusters/dev/bronto/obi-values.yaml") || !strings.Contains(text, "OBI DaemonSet (namespace shop)") {
		t.Errorf("plan text: %v\n%s", err, text)
	}

	// No token anywhere: a usage error before anything changes.
	if _, err := runInstrumentCmd(t, "http://127.0.0.1:1", "setup", "cluster", "kind-dev", "-n", "shop", "--out", out, "--pr", "--yes", "--no-wait", "--existing", "amend"); codeOf(err) != "usage_missing_github_token" {
		t.Fatalf("err = %v", err)
	}
	if ghCalls == 0 || len(fake.Calls) != 0 {
		t.Errorf("gh auth token tried %d times; GitHub calls %v", ghCalls, fake.Calls)
	}

	t.Setenv("GH_TOKEN", fake.Token)
	for i := 0; i < 2; i++ {
		if o, err := runInstrumentCmd(t, "http://127.0.0.1:1", "setup", "cluster", "kind-dev", "-n", "shop", "--out", out, "--pr", "--yes", "--no-wait", "--existing", "amend"); err != nil {
			t.Fatalf("run %d: %v\n%s", i, err, o)
		}
	}
	if len(fake.Pulls) != 1 || fake.Pulls[0].Head != "bronto/instrument-cluster-kind-dev" {
		t.Fatalf("a rerun must update the one pull request: %+v", fake.Pulls)
	}
	if got := strings.Join(fake.Files(fake.Pulls[0].Head), ","); got != "README.md,clusters/dev/bronto/collector-values.yaml,clusters/dev/bronto/obi-values.yaml" {
		t.Errorf("branch files = %s", got)
	}
	if entries, _ := os.ReadDir(out); len(entries) != 0 {
		t.Error("--pr writes nothing locally")
	}

	// --pr=owner/repo needs no clone; "--pr owner/repo" would make it the context.
	if _, err := runInstrumentCmd(t, "http://127.0.0.1:1", "setup", "cluster", "--pr", "acme/gitops", "--dry-run"); codeOf(err) != "usage_invalid_args" {
		t.Errorf("--pr owner/repo: %v", err)
	}
	text, err = runInstrumentCmd(t, "http://127.0.0.1:1", "setup", "cluster", "kind-dev", "-n", "shop", "--out", t.TempDir(), "--pr=acme/other", "--dry-run", "-o", "json", "--jq", ".pull_request.files[0]")
	if err != nil || text != "\"bronto/obi-values.yaml\"\n" {
		t.Errorf("--pr=owner/repo outside a clone: %q %v", text, err)
	}
	if _, err := runInstrumentCmd(t, "http://127.0.0.1:1", "setup", "cluster", "kind-dev", "-n", "shop", "--out", t.TempDir(), "--pr", "--dry-run"); codeOf(err) != "usage_invalid_flags" {
		t.Errorf("--pr outside a clone: %v", err)
	}
}

// setup compose runs docker compose with the files the user's own
// docker compose up would use: the default file and its override,
// COMPOSE_FILE from the environment or the directory's .env.
func TestComposeFilesRespectsTheUsersFiles(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"docker-compose.yml", "docker-compose.override.yml", "docker-compose.tls.yml", "deploy.yml"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("services: {}\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	t.Chdir(dir)
	t.Setenv("COMPOSE_FILE", "")
	t.Setenv("COMPOSE_PATH_SEPARATOR", "")
	// COMPOSE_FILE separates files with the OS path-list separator (; on Windows).
	sep := string(os.PathListSeparator)
	main := filepath.Join(dir, "docker-compose.yml")
	up := func(file string) (string, string) {
		files, warn := composeFiles(file)
		return instrument.ShellJoin(instrument.ComposeUpArgs(files)), warn
	}
	for _, c := range []struct {
		name, env, dotenv, file, want string
		warn                          bool
	}{
		{name: "default file: implicit, so the override applies", file: main, want: "docker compose up -d"},
		{name: "another file", file: filepath.Join(dir, "deploy.yml"), want: "docker compose -f deploy.yml up -d"},
		{name: "COMPOSE_FILE", env: "docker-compose.yml" + sep + "docker-compose.tls.yml", file: main, want: "docker compose -f docker-compose.yml -f docker-compose.tls.yml up -d"},
		{name: "COMPOSE_FILE, absolute", env: main + sep + filepath.Join(dir, "docker-compose.tls.yml"), file: main, want: "docker compose -f docker-compose.yml -f docker-compose.tls.yml up -d"},
		{name: "COMPOSE_FILE, the file relative", env: "docker-compose.yml" + sep + "docker-compose.tls.yml", file: "docker-compose.yml", want: "docker compose -f docker-compose.yml -f docker-compose.tls.yml up -d"},
		{name: "COMPOSE_FILE without the file", env: "deploy.yml", file: main, want: "docker compose -f docker-compose.yml up -d", warn: true},
		{name: ".env COMPOSE_FILE: docker compose reads it", dotenv: "COMPOSE_FILE=docker-compose.yml" + sep + "docker-compose.tls.yml\n", file: main, want: "docker compose up -d"},
		{name: ".env COMPOSE_FILE without the file", dotenv: "COMPOSE_FILE=deploy.yml\n", file: main, want: "docker compose -f docker-compose.yml up -d", warn: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv("COMPOSE_FILE", c.env)
			_ = os.Remove(filepath.Join(dir, ".env"))
			if c.dotenv != "" {
				if err := os.WriteFile(filepath.Join(dir, ".env"), []byte(c.dotenv), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			got, warn := up(c.file)
			if got != c.want || (warn != "") != c.warn {
				t.Errorf("%s (warning %q), want %s", got, warn, c.want)
			}
		})
	}
	_ = os.Remove(filepath.Join(dir, ".env"))
	// Without a file argument, COMPOSE_FILE's first file is the target.
	t.Setenv("COMPOSE_FILE", "deploy.yml"+sep+"docker-compose.tls.yml")
	if tg, err := composeTarget(""); err != nil || tg.Location != "deploy.yml" {
		t.Errorf("target = %+v, %v", tg, err)
	}
}
