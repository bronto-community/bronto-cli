package instrument

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

var update = flag.Bool("update", false, "rewrite the golden files")

func golden(t *testing.T, name, got string) {
	t.Helper()
	path := filepath.Join("testdata", "golden", name)
	if *update {
		if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(got), 0o600); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(path) // #nosec G304 -- test fixture
	if err != nil {
		t.Fatalf("%v (run go test ./internal/instrument -update)", err)
	}
	if string(want) != got {
		t.Errorf("%s differs from the golden file; rerun with -update if intended.\n--- got ---\n%s", name, got)
	}
}

const testEndpoint = "https://ingestion.eu.bronto.io"

func TestSDKEnvFollowsExportRules(t *testing.T) {
	e := NewExport(testEndpoint+"/", "support-agent", "shop", "run-1", false)
	got := map[string]string{}
	for _, v := range e.Env {
		got[v.Name] = v.Value
	}
	want := map[string]string{
		"OTEL_EXPORTER_OTLP_ENDPOINT":                       testEndpoint,
		"OTEL_EXPORTER_OTLP_PROTOCOL":                       "http/protobuf",
		"OTEL_EXPORTER_OTLP_HEADERS":                        "x-bronto-api-key=${BRONTO_INGEST_KEY}",
		"OTEL_EXPORTER_OTLP_METRICS_TEMPORALITY_PREFERENCE": "delta",
		"OTEL_SEMCONV_STABILITY_OPT_IN":                     "gen_ai_latest_experimental",
		"OTEL_SERVICE_NAME":                                 "support-agent",
		"OTEL_RESOURCE_ATTRIBUTES":                          "service.namespace=shop",
		ContentCaptureEnv:                                   "false",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("env = %v\nwant %v", got, want)
	}
	if on := NewExport(testEndpoint, "", "", "", true).Env; on[len(on)-1] != (EnvVar{ContentCaptureEnv, "true"}) {
		t.Error("capture content on should set the content variable to true")
	}
	if e.SmokeResourceAttributes() != "bronto.instrument.run_id=run-1,service.namespace=shop" {
		t.Errorf("smoke attributes = %q", e.SmokeResourceAttributes())
	}
	if IngestionEndpoint("us") != "https://ingestion.us.bronto.io" || SignalEndpoint(testEndpoint+"/", "traces") != testEndpoint+"/v1/traces" {
		t.Error("endpoint helpers")
	}
	if h := Headers("k", ""); len(h) != 1 || h[HeaderAPIKey] != "k" {
		t.Errorf("Headers without collection = %v", h)
	}
}

func testBaseline(content bool) Baseline {
	e := NewExport(testEndpoint, "", "shop", "", content)
	return NewBaseline(e, []int{8080, 8000, 8080}, ComposeCollectorEndpoint())
}

func TestRenderComposeGolden(t *testing.T) {
	src, err := os.ReadFile("testdata/compose/docker-compose.yml")
	if err != nil {
		t.Fatal(err)
	}
	for dir, shared := range map[string]bool{"compose": false, "compose-shared": true} {
		b := testBaseline(false)
		b.OBI.OpenPorts = nil
		if shared {
			b.Shared = true
			b.OBI.Containers = []string{ComposeContainerGlob("agent"), ComposeContainerGlob("api")}
		} else {
			b.Sidecars = []OBISidecar{{Service: "agent", Ports: []int{8000}}, {Service: "api", Ports: []int{9000}}}
		}
		files, err := b.RenderCompose("docker-compose.yml", src)
		if err != nil {
			t.Fatal(err)
		}
		if len(files) != 3 || files[0].Path != "docker-compose.yml" {
			t.Fatalf("files = %v", files)
		}
		for _, f := range files {
			var v any
			if err := yaml.Unmarshal([]byte(f.Content), &v); err != nil {
				t.Fatalf("%s is not valid YAML: %v", f.Path, err)
			}
			golden(t, dir+"/"+f.Path, f.Content)
		}
		if got := strings.Contains(files[0].Content, "docker.sock"); got != shared {
			t.Errorf("%s: mounts the Docker socket = %v, want %v", dir, got, shared)
		}
	}
}

func TestRenderOBIContentOnGolden(t *testing.T) {
	out, err := testBaseline(true).OBI.Render()
	if err != nil {
		t.Fatal(err)
	}
	golden(t, "obi-content-on.yaml", out)
	if !strings.Contains(out, "gen_ai.input.messages") {
		t.Error("content on should select the message attributes")
	}
	off, _ := testBaseline(false).OBI.Render()
	if strings.Contains(off, "gen_ai.input.messages") {
		t.Error("content off must not select the message attributes")
	}
}

func TestRenderHelmGolden(t *testing.T) {
	b := testBaseline(false)
	b.OBI.OpenPorts = nil
	b.OBI.CollectorEndpoint = HelmCollectorEndpoint()
	b.OBI.Kube, b.OBI.KubeNamespaces = true, []string{"agents", "shop"}
	files, err := b.RenderHelm()
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		var v map[string]any
		if err := yaml.Unmarshal([]byte(f.Content), &v); err != nil {
			t.Fatalf("%s is not valid YAML: %v", f.Path, err)
		}
		golden(t, "helm/"+f.Path, f.Content)
	}
	// --all-namespaces: every namespace but the system ones and bronto's
	// own.
	b.OBI.KubeNamespaces = nil
	files, err = b.RenderHelm()
	if err != nil {
		t.Fatal(err)
	}
	golden(t, "helm/obi-values-all-namespaces.yaml", files[0].Content)
}

// The collector config must never carry a literal key and must export
// metrics as delta.
func TestCollectorConfigRules(t *testing.T) {
	out, err := testBaseline(false).Collector.Render()
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Exporters map[string]struct {
			Endpoint string            `yaml:"endpoint"`
			Headers  map[string]string `yaml:"headers"`
		} `yaml:"exporters"`
		Service struct {
			Pipelines map[string]struct {
				Processors []string `yaml:"processors"`
			} `yaml:"pipelines"`
		} `yaml:"service"`
	}
	if err := yaml.Unmarshal([]byte(out), &doc); err != nil {
		t.Fatal(err)
	}
	ex := doc.Exporters["otlp_http/bronto"]
	if ex.Endpoint != testEndpoint || ex.Headers["x-bronto-api-key"] != "${env:BRONTO_INGEST_KEY}" {
		t.Errorf("exporter = %+v", ex)
	}
	if procs := doc.Service.Pipelines["metrics"].Processors; !reflect.DeepEqual(procs, []string{"resource/bronto", "cumulative_to_delta", "batch"}) {
		t.Errorf("metrics processors = %v", procs)
	}
	if len(doc.Service.Pipelines) != 3 {
		t.Errorf("pipelines = %v", doc.Service.Pipelines)
	}
	// Without a run id (every user's setup) nothing mentions run ids.
	if strings.Contains(out, "run_id") || strings.Contains(out, RunIDEnv) {
		t.Errorf("no run-id plumbing without a run id:\n%s", out)
	}
}

// With the hidden --run-id (CI), the collector tags telemetry, env-gated:
// the run id itself is never baked into a file.
func TestRunIDPlumbingOnlyWithRunID(t *testing.T) {
	src, err := os.ReadFile("testdata/compose/docker-compose.yml")
	if err != nil {
		t.Fatal(err)
	}
	for _, runID := range []string{"", "run-ci-1"} {
		b := NewBaseline(NewExport(testEndpoint, "", "", runID, false), nil, ComposeCollectorEndpoint())
		b.Sidecars = []OBISidecar{{Service: "agent", Ports: []int{8000}}}
		files, err := b.RenderCompose("docker-compose.yml", src)
		if err != nil {
			t.Fatal(err)
		}
		helm, err := b.RenderHelm()
		if err != nil {
			t.Fatal(err)
		}
		all := ""
		for _, f := range append(files, helm...) {
			all += f.Content
		}
		if strings.Contains(all, "run-ci-1") {
			t.Errorf("run id %q baked into a file", runID)
		}
		tagged := strings.Contains(all, `"${env:BRONTO_INSTRUMENT_RUN_ID:-}" != ""`) && strings.Contains(all, "BRONTO_INSTRUMENT_RUN_ID: ${BRONTO_INSTRUMENT_RUN_ID:-}")
		if tagged != (runID != "") || runID == "" && strings.Contains(all, "run_id") {
			t.Errorf("run id %q: tagged = %v\n%s", runID, tagged, all)
		}
	}
}

func TestDetectApp(t *testing.T) {
	d, err := AppDetector{}.Detect(context.Background(), Target{Kind: KindApp, Location: "testdata/app-pydantic"})
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, c := range d.Components {
		names = append(names, c.Category+":"+c.Name+":"+c.Playbook)
	}
	want := []string{"agent-framework:pydantic-ai:pydantic-ai", "llm-client:anthropic:"} // no anthropic-python playbook (yet)
	if !reflect.DeepEqual(names, want) {
		t.Errorf("components = %v, want %v", names, want)
	}
	if !reflect.DeepEqual(d.Languages, []string{"python"}) {
		t.Errorf("languages = %v", d.Languages)
	}
	if len(d.Related) != 1 || d.Related[0] != (Target{Kind: KindCompose, Location: "docker-compose.yml"}) {
		t.Errorf("related = %v", d.Related)
	}
}

func TestDetectAppDeps(t *testing.T) {
	dir := t.TempDir()
	write := func(name, s string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("package.json", `{"dependencies":{"ai":"^5","@anthropic-ai/sdk":"^0.60"},"devDependencies":{"typescript":"^5"}}`)
	write("tsconfig.json", `{}`)
	write("go.mod", "module x\n\nrequire (\n\tgithub.com/openai/openai-go v1.2.0\n\tgo.opentelemetry.io/otel/sdk v1.38.0\n)\n")
	write("otel.go", "package main\n\nimport sdktrace \"go.opentelemetry.io/otel/sdk/trace\"\n")
	d, err := AppDetector{}.Detect(context.Background(), Target{Kind: KindApp, Location: dir})
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, c := range d.Components {
		got = append(got, c.Name+"/"+c.Language)
	}
	want := []string{"vercel-ai-sdk/typescript", "anthropic/typescript", "openai/go", "opentelemetry-sdk/go"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("components = %v, want %v", got, want)
	}
	if !reflect.DeepEqual(d.Languages, []string{"go", "typescript"}) {
		t.Errorf("languages = %v", d.Languages)
	}
}

// An OpenTelemetry package in a manifest isn't "already set up": that
// needs code that imports it (or a launcher that loads it).
func TestDetectAppOTelNeedsCode(t *testing.T) {
	otel := func(d Detection) []string {
		var out []string
		for _, c := range d.Components {
			if c.Category == "otel" {
				out = append(out, c.Name+"@"+c.Evidence)
			}
		}
		return out
	}
	for _, tc := range []struct {
		name  string
		files map[string]string
		want  []string
	}{
		{"python manifest only", map[string]string{
			"requirements.txt": "langgraph==1.3.1\nopentelemetry-sdk==1.46.1\n",
			"app/main.py":      "import langgraph\n# opentelemetry comes later\n",
		}, nil},
		{"python import", map[string]string{
			"requirements.txt": "langgraph==1.3.1\nopentelemetry-sdk==1.46.1\n",
			"app/telemetry.py": "from opentelemetry import trace\n",
		}, []string{"opentelemetry-sdk@app/telemetry.py"}},
		{"python launcher", map[string]string{
			"requirements.txt": "opentelemetry-distro\nopenai\n",
			"Dockerfile":       "CMD [\"opentelemetry-instrument\", \"python\", \"main.py\"]\n",
		}, []string{"opentelemetry-sdk@Dockerfile"}},
		{"node manifest only", map[string]string{
			"package.json": `{"dependencies":{"ai":"^5","@opentelemetry/api":"^1"}}`,
			"index.js":     "import { generateText } from 'ai'\n",
		}, nil},
		{"node import", map[string]string{
			"package.json":      `{"dependencies":{"ai":"^5","@opentelemetry/sdk-node":"^0.300"}}`,
			"tsconfig.json":     `{}`,
			"src/instrument.ts": "import { NodeSDK } from '@opentelemetry/sdk-node'\n",
		}, []string{"opentelemetry-sdk@src/instrument.ts"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			for name, s := range tc.files {
				p := filepath.Join(dir, filepath.FromSlash(name))
				if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(p, []byte(s), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			d, err := AppDetector{}.Detect(context.Background(), Target{Kind: KindApp, Location: dir})
			if err != nil {
				t.Fatal(err)
			}
			if got := otel(d); !reflect.DeepEqual(got, tc.want) {
				t.Errorf("otel components = %v, want %v", got, tc.want)
			}
			if tc.want == nil && !strings.Contains(strings.Join(d.Notes, "\n"), "no code sets OpenTelemetry up") {
				t.Errorf("notes = %v, want one about the unused package", d.Notes)
			}
			p, err := DefaultPlanner{}.Plan(context.Background(), d, Options{Tier: TierAuto, RunID: "r", Endpoint: "https://ingestion.eu.bronto.io"})
			if err != nil {
				t.Fatal(err)
			}
			already := strings.Contains(strings.Join(p.Warnings, "\n"), "already set up")
			if already != (tc.want != nil) {
				t.Errorf("already-set-up warning = %v, want %v (warnings %v)", already, tc.want != nil, p.Warnings)
			}
		})
	}
}

func TestDetectCompose(t *testing.T) {
	d, err := ComposeDetector{}.Detect(context.Background(), Target{Kind: KindCompose, Location: "testdata/compose/docker-compose.yml"})
	if err != nil {
		t.Fatal(err)
	}
	if len(d.Services) != 3 {
		t.Fatalf("services = %+v", d.Services)
	}
	agent, api, redis := d.Services[0], d.Services[1], d.Services[2]
	if agent.Build != "./agent" || !reflect.DeepEqual(agent.Ports, []int{8000}) {
		t.Errorf("agent = %+v", agent)
	}
	var comps []string
	for _, c := range agent.Components {
		comps = append(comps, c.Name)
	}
	if !reflect.DeepEqual(comps, []string{"langgraph", "anthropic", "openai"}) {
		t.Errorf("agent components = %v", comps)
	}
	if !reflect.DeepEqual(api.Ports, []int{9000}) || len(api.Components) != 1 || api.Components[0].Name != "openai" {
		t.Errorf("api = %+v", api)
	}
	if !reflect.DeepEqual(redis.Ports, []int{6379}) {
		t.Errorf("redis = %+v", redis)
	}
}

func TestDetectComposeErrors(t *testing.T) {
	dir := t.TempDir()
	bad := filepath.Join(dir, "compose.yaml")
	_ = os.WriteFile(bad, []byte("services: {}\n"), 0o600)
	if _, err := (ComposeDetector{}).Detect(context.Background(), Target{Kind: KindCompose, Location: bad}); err == nil {
		t.Error("a compose file without services should fail")
	}
}

func fakeKubectl(t *testing.T) Kubectl {
	return fakeKube(t, kindNodes, "apps/v1\nv1\n")
}

const kindNodes = `{"items":[{"metadata":{"name":"kind-dev-control-plane","labels":{"kubernetes.io/os":"linux"}}}]}`

// fakeKube answers the detector's read-only kubectl calls: workloads from
// testdata/cluster.json, then nodes and API versions as given.
func fakeKube(t *testing.T, nodes, apiVersions string) Kubectl {
	return func(_ context.Context, args ...string) ([]byte, error) {
		if !reflect.DeepEqual(args[:2], []string{"--context", "kind-dev"}) {
			t.Errorf("kubectl args = %v", args)
		}
		switch strings.Join(args[2:], " ") {
		case "get deployments,statefulsets,daemonsets --all-namespaces -o json":
			return os.ReadFile("testdata/cluster.json")
		case "get nodes -o json":
			if nodes == "" {
				return nil, errors.New("nodes is forbidden")
			}
			return []byte(nodes), nil
		case "api-versions":
			return []byte(apiVersions), nil
		}
		t.Errorf("unexpected kubectl call %v", args)
		return nil, errors.New("unexpected")
	}
}

func TestDetectManagedPlatforms(t *testing.T) {
	node := func(name, labels string) string {
		return `{"metadata":{"name":"` + name + `","labels":{` + labels + `}}}`
	}
	fargate := `"eks.amazonaws.com/compute-type":"fargate"`
	cases := []struct {
		name, nodes, apis string
		want              string // platform name, "" for none
		blocks            bool
		note              string
	}{
		{"kind", kindNodes, "apps/v1\nv1\n", "", false, ""},
		{"autopilot", `{"items":[` + node("gk3-prod-pool-1-a", `"cloud.google.com/gke-nodepool":"pool-1"`) + `,` + node("gk3-prod-pool-2-b", "") + `]}`, "auto.gke.io/v1\nv1\n", PlatformGKEAutopilot, true, ""},
		{"standard GKE with some Autopilot nodes", `{"items":[` + node("gke-prod-default-1", "") + `,` + node("gk3-prod-pool-2-b", "") + `]}`, "v1\n", PlatformGKEAutopilot, false, "Autopilot-managed nodes"},
		{"fargate only", `{"items":[` + node("fargate-ip-10-0-1-2.ec2.internal", fargate) + `]}`, "v1\n", PlatformEKSFargate, true, ""},
		{"EKS mixed", `{"items":[` + node("ip-10-0-1-3.ec2.internal", "") + `,` + node("fargate-ip-10-0-1-2.ec2.internal", fargate) + `]}`, "v1\n", PlatformEKSFargate, false, "Fargate"},
		{"openshift", kindNodes, "apps/v1\nsecurity.openshift.io/v1\nv1\n", PlatformOpenShift, true, ""},
		{"nodes forbidden", "", "v1\n", "", false, "Couldn't list the nodes"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			d, err := ClusterDetector{Kubectl: fakeKube(t, c.nodes, c.apis)}.Detect(context.Background(), Target{Kind: KindCluster, Location: "kind-dev"})
			if err != nil {
				t.Fatal(err)
			}
			switch {
			case c.want == "" && d.Platform != nil:
				t.Fatalf("platform = %+v", d.Platform)
			case c.want != "" && (d.Platform == nil || d.Platform.Name != c.want || d.Platform.Blocks != c.blocks):
				t.Fatalf("platform = %+v, want %s blocks=%v", d.Platform, c.want, c.blocks)
			}
			if c.note != "" && !strings.Contains(strings.Join(d.Notes, "\n"), c.note) {
				t.Errorf("notes = %v", d.Notes)
			}
			if d.Platform != nil && d.Platform.Blocks {
				msg, hint := d.Platform.Stop()
				if msg == "" || !strings.Contains(hint, "bronto setup app") {
					t.Errorf("stop = %q / %q", msg, hint)
				}
				if c.want == PlatformGKEAutopilot && !strings.Contains(hint, AutopilotAllowlistIssue) {
					t.Errorf("Autopilot hint must link the allowlisting issue: %q", hint)
				}
			}
		})
	}
}

func TestDetectCluster(t *testing.T) {
	d, err := ClusterDetector{Kubectl: fakeKubectl(t)}.Detect(context.Background(), Target{Kind: KindCluster, Location: "kind-dev"})
	if err != nil {
		t.Fatal(err)
	}
	if len(d.Services) != 2 || d.Services[0].Name != "otel" || d.Services[1].Name != "chat-api" {
		t.Fatalf("services = %+v", d.Services)
	}
	if d.Services[0].Components[0].Category != "otel-collector" || d.Services[1].Components[0].Name != "openai" {
		t.Errorf("components: %+v", d.Services)
	}
}

func planGolden(t *testing.T, name string, d Detection, o Options) Plan {
	t.Helper()
	o.Endpoint = testEndpoint
	p, err := DefaultPlanner{}.Plan(context.Background(), d, o)
	if err != nil {
		t.Fatal(err)
	}
	b, err := json.MarshalIndent(p, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	golden(t, "plan/"+name+".json", string(b)+"\n")
	return p
}

func TestPlanApp(t *testing.T) {
	d, _ := AppDetector{}.Detect(context.Background(), Target{Kind: KindApp, Location: "testdata/app-pydantic"})
	p := planGolden(t, "app-auto", d, Options{Tier: TierAuto})
	if p.Tier != TierFull || p.SchemaVersion != SchemaVersion {
		t.Errorf("tier = %s", p.Tier)
	}
	var playbooks []string
	for _, s := range p.Steps {
		if s.Kind == StepAgentEdit && s.Skill != nil {
			playbooks = append(playbooks, "skill:"+s.Skill.Name)
		} else if s.Kind == StepAgentEdit {
			playbooks = append(playbooks, s.Playbook)
		}
	}
	// The base layer (the language's OpenTelemetry skill) first; the
	// anthropic client is covered by the framework's playbook.
	if !reflect.DeepEqual(playbooks, []string{"skill:otel-python", "pydantic-ai"}) {
		t.Errorf("agent steps = %v", playbooks)
	}
	if p.Verify.Command != "bronto setup verify --service app-pydantic --expect genai" {
		t.Errorf("verify command = %q", p.Verify.Command)
	}
	if last := p.Steps[len(p.Steps)-1]; last.Kind != StepVerify || last.ID != "05-verify" {
		t.Errorf("last step = %+v", last)
	}
	b := planGolden(t, "app-baseline", d, Options{Tier: TierBaseline})
	if b.Tier != TierBaseline || b.Steps[0].Command != "bronto setup compose testdata/app-pydantic/docker-compose.yml" {
		t.Errorf("baseline steps = %+v", b.Steps)
	}
}

func TestPlanCompose(t *testing.T) {
	d, _ := ComposeDetector{}.Detect(context.Background(), Target{Kind: KindCompose, Location: "testdata/compose/docker-compose.yml"})
	// Auto is the baseline: a sidecar for every service, redis included;
	// GenAI spans are expected only from agent and api (redis has no LLM
	// client).
	a := planGolden(t, "compose-auto", d, Options{Tier: TierAuto})
	if a.Tier != TierBaseline || !reflect.DeepEqual(a.Verify.Services, []string{"agent", "api", "redis"}) ||
		!strings.Contains(a.Files[0].Content, "bronto-obi-agent:") || !strings.Contains(a.Files[0].Content, "bronto-obi-redis:") {
		t.Errorf("auto: tier %s, services %v", a.Tier, a.Verify.Services)
	}
	if !reflect.DeepEqual(a.Verify.GenAIServices, []string{"agent", "api"}) || !reflect.DeepEqual(a.Verify.Expect, []string{"traces", "genai"}) {
		t.Errorf("auto: genai services %v, expect %v", a.Verify.GenAIServices, a.Verify.Expect)
	}
	if a.Verify.Command != "bronto setup verify --service agent,api,redis --genai-service agent,api" {
		t.Errorf("auto: verify command %q", a.Verify.Command)
	}
	p := planGolden(t, "compose-full", d, Options{Tier: TierFull})
	if p.Tier != TierFull || len(p.Files) != 3 {
		t.Fatalf("tier %s, %d files", p.Tier, len(p.Files))
	}
	// Full: agent moves to code changes (no sidecar), api and redis get
	// one; setup waits for all three.
	if c := p.Files[0].Content; p.Files[0].Action != FileModify || !strings.Contains(c, "bronto-obi-api: # added by bronto setup compose") ||
		strings.Contains(c, "bronto-obi-agent") || !strings.Contains(c, "bronto-obi-redis:") || strings.Contains(c, "docker.sock") || strings.Contains(c, "\n  bronto-obi:") {
		t.Errorf("compose file change = %+v", p.Files[0])
	}
	if !reflect.DeepEqual(p.Verify.Services, []string{"api", "redis", "agent"}) || !reflect.DeepEqual(p.Verify.GenAIServices, []string{"agent", "api"}) {
		t.Errorf("full: services %v, genai %v", p.Verify.Services, p.Verify.GenAIServices)
	}
	if strings.Contains(p.Files[1].Content, "discovery") {
		t.Errorf("sidecars discover by their own environment, not the shared file:\n%s", p.Files[1].Content)
	}
	b := planGolden(t, "compose-baseline-content", d, Options{Tier: TierBaseline, CaptureContent: true})
	if c := b.Files[0].Content; !strings.Contains(c, "bronto-obi-agent:") || !strings.Contains(c, "bronto-obi-api:") || !strings.Contains(c, "bronto-obi-redis:") {
		t.Errorf("baseline sidecars:\n%s", c)
	}
	for _, s := range b.Steps {
		if s.Kind == StepAgentEdit {
			t.Errorf("baseline must not plan code edits: %+v", s)
		}
	}
	if len(b.Verify.NoFields) != 0 || len(b.Warnings) != 2 {
		t.Errorf("content on: no_fields %v, warnings %v", b.Verify.NoFields, b.Warnings)
	}
}

func TestPlanComposeSharedOBI(t *testing.T) {
	d, _ := ComposeDetector{}.Detect(context.Background(), Target{Kind: KindCompose, Location: "testdata/compose/docker-compose.yml"})
	p := planGolden(t, "compose-shared", d, Options{Tier: TierBaseline, SharedOBI: true})
	if !strings.Contains(p.Files[0].Content, "\n  bronto-obi: # added by bronto setup compose") || !strings.Contains(p.Files[0].Summary, "Docker socket") {
		t.Errorf("compose file change = %+v", p.Files[0])
	}
	if !strings.Contains(p.Files[1].Content, `container_name: '*-agent-[0-9]*'`) || strings.Contains(p.Files[1].Content, "open_ports") {
		t.Errorf("OBI discovery:\n%s", p.Files[1].Content)
	}
	if len(p.Warnings) == 0 || !strings.Contains(p.Warnings[0], "Docker socket") {
		t.Errorf("the plan must say it mounts the Docker socket: %v", p.Warnings)
	}
}

// Services that share a build context get only what their Dockerfile
// copies: the example's apps each see their own sample, and the mock LLM
// (no AI SDK) sees nothing: it gets OBI like every service, but no GenAI
// checks.
func TestComposeDetectionFollowsDockerfile(t *testing.T) {
	d, err := ComposeDetector{}.Detect(context.Background(), Target{Kind: KindCompose, Location: "../../examples/instrument/compose/docker-compose.yml"})
	if err != nil {
		t.Fatal(err)
	}
	got := map[string][]string{}
	for _, s := range d.Services {
		got[s.Name] = []string{}
		for _, c := range s.Components {
			got[s.Name] = append(got[s.Name], c.Name)
		}
	}
	want := map[string][]string{
		"cli-test-instrument-mock-llm":      {},
		"cli-test-instrument-traffic":       {},
		"cli-test-instrument-langgraph":     {"langchain", "langgraph", "openai"},
		"cli-test-instrument-pydantic-ai":   {"pydantic-ai", "anthropic"},
		"cli-test-instrument-vercel-ai-sdk": {"vercel-ai-sdk"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("components = %v\nwant %v", got, want)
	}
	sidecars := composeSidecars(d, nil)
	var names []string
	for _, sc := range sidecars {
		names = append(names, sc.Service)
	}
	if len(sidecars) != 5 || !contains(names, "cli-test-instrument-mock-llm") {
		t.Errorf("sidecars = %v", names)
	}
	if got := genAIServices(d, names); !reflect.DeepEqual(got, []string{"cli-test-instrument-langgraph", "cli-test-instrument-pydantic-ai", "cli-test-instrument-vercel-ai-sdk"}) {
		t.Errorf("genai services = %v", got)
	}
}

func TestDockerfileSources(t *testing.T) {
	dir := t.TempDir()
	write := func(name, body string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, name)), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("svc/a.py", "")
	write("svc/b.py", "")
	write("Dockerfile", "FROM python AS build\nARG SAMPLE\nARG OTHER=lib\nCOPY ${SAMPLE}/requirements.txt \\\n  /tmp/\nCOPY --from=build /x /y\nCOPY [\"$OTHER/\", \"/lib/\"]\nADD https://example.com/f /f\nCOPY svc/*.py /app/\n")
	got := dockerfileSources(dir, "Dockerfile", map[string]string{"SAMPLE": "app"})
	if want := []string{"app/requirements.txt", "lib", "svc/a.py", "svc/b.py"}; !reflect.DeepEqual(got, want) {
		t.Errorf("sources = %v, want %v", got, want)
	}
	for name, body := range map[string]string{
		"whole context":  "FROM x\nCOPY . /app\n",
		"unresolved arg": "FROM x\nARG SAMPLE\nCOPY $SAMPLE /app\n",
		"no copy":        "FROM x\nRUN true\n",
	} {
		write("D", body)
		if got := dockerfileSources(dir, "D", nil); got != nil {
			t.Errorf("%s: sources = %v, want the whole context (nil)", name, got)
		}
	}
	if dockerfileSources(dir, "missing", nil) != nil {
		t.Error("no Dockerfile means the whole context")
	}
}

func TestPlanCluster(t *testing.T) {
	d, _ := ClusterDetector{Kubectl: fakeKubectl(t)}.Detect(context.Background(), Target{Kind: KindCluster, Location: "kind-dev"})
	p := planGolden(t, "cluster", d, Options{Tier: TierFull, Namespaces: []string{"shop"}})
	if p.Tier != TierBaseline || len(p.Files) != 2 {
		t.Errorf("tier %s, files %d", p.Tier, len(p.Files))
	}
	if !strings.Contains(p.Steps[2].Command, "--kube-context kind-dev") || !strings.Contains(p.Steps[1].Command, "kubectl --context kind-dev create secret") {
		t.Errorf("steps = %+v", p.Steps)
	}
	if strings.Contains(p.Steps[1].Command, "--from-literal") {
		t.Error("the key must not go on the command line")
	}
	last := p.Steps[len(p.Steps)-1]
	if last.Kind != StepVerify || last.Command != "bronto setup verify --service chat-api --expect genai" {
		t.Errorf("last step must wait for the AI workloads: %+v", last)
	}
	for _, s := range p.Steps {
		if strings.Contains(s.Command, RunIDEnv) {
			t.Errorf("no run-id step without a run id: %+v", s)
		}
	}
	o := Options{Tier: TierBaseline, Endpoint: testEndpoint, RunID: "run-ci", Namespaces: []string{"shop"}}
	if r, _ := (DefaultPlanner{}).Plan(context.Background(), d, o); r.Steps[len(r.Steps)-1].Command != "kubectl --context kind-dev -n bronto set env deployment/bronto-collector BRONTO_INSTRUMENT_RUN_ID-" {
		t.Errorf("with a run id the last step stops the tagging: %+v", r.Steps[len(r.Steps)-1])
	}
	for _, s := range p.Steps[1:4] {
		if s.Automated {
			t.Errorf("without --apply the install steps are the user's: %+v", s)
		}
	}
	if !clusterPlan(t, true).Steps[2].Automated {
		t.Error("with Install the install steps are automated")
	}
	if p.PullRequest != nil {
		t.Error("no pull request without --pr")
	}
}

// OBI covers the namespaces the user chose (-n), every workload in them,
// or with --all-namespaces every namespace but the system ones. GenAI
// spans are expected only from the workloads with an LLM client.
func TestPlanClusterScopesOBI(t *testing.T) {
	ai := []Component{{Name: "openai", Category: "llm-client", Evidence: "env OPENAI_API_KEY"}}
	d := Detection{Target: Target{Kind: KindCluster, Location: "kind-dev"}, Services: []Service{
		{Name: "research", Namespace: "agents", Kind: "Deployment", Components: ai},
		{Name: "worker", Namespace: "batch", Kind: "Deployment"},
		{Name: "otel", Namespace: "observability", Kind: "Deployment", Components: []Component{{Name: "opentelemetry-collector", Category: "otel-collector"}}},
		{Name: "chat-api", Namespace: "shop", Kind: "Deployment", Components: ai},
		{Name: "web", Namespace: "shop", Kind: "Deployment"},
	}}
	plan := func(o Options) Plan {
		t.Helper()
		o.Endpoint = testEndpoint
		p, err := DefaultPlanner{}.Plan(context.Background(), d, o)
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	if _, err := (DefaultPlanner{}).Plan(context.Background(), d, Options{Endpoint: testEndpoint}); !errors.Is(err, ErrNoNamespace) {
		t.Errorf("no namespace chosen: err = %v", err)
	}
	shop := plan(Options{Namespaces: []string{"shop"}})
	if c := shop.Files[0].Content; !strings.Contains(c, "- k8s_namespace: shop\n") || strings.Contains(c, "agents") || strings.Contains(c, "k8s_namespace: '*'") {
		t.Errorf("OBI must be scoped to shop:\n%s", c)
	}
	if !reflect.DeepEqual(shop.Verify.Services, []string{"chat-api", "web"}) || !reflect.DeepEqual(shop.Verify.GenAIServices, []string{"chat-api"}) {
		t.Errorf("-n shop: services %v, genai %v", shop.Verify.Services, shop.Verify.GenAIServices)
	}
	if shop.Verify.Command != "bronto setup verify --service chat-api,web --genai-service chat-api" || strings.Contains(strings.Join(shop.Warnings, " "), "namespace") {
		t.Errorf("-n shop: command %q, warnings %v", shop.Verify.Command, shop.Warnings)
	}
	two := plan(Options{Namespaces: []string{"shop", "batch", "shop"}})
	if c := two.Files[0].Content; !strings.Contains(c, "- k8s_namespace: batch\n") || !strings.Contains(c, "- k8s_namespace: shop\n") || strings.Count(c, "k8s_namespace: shop") != 1 {
		t.Errorf("-n shop -n batch:\n%s", c)
	}
	if !reflect.DeepEqual(two.Verify.Services, []string{"worker", "chat-api", "web"}) {
		t.Errorf("-n shop -n batch: services %v", two.Verify.Services)
	}
	// No LLM client in the chosen namespace: traces only.
	batch := plan(Options{Namespaces: []string{"batch"}})
	if !reflect.DeepEqual(batch.Verify.Expect, []string{"traces"}) || len(batch.Verify.GenAIServices) != 0 || len(batch.Verify.Spans) != 0 ||
		batch.Verify.Command != "bronto setup verify --service worker" {
		t.Errorf("-n batch: verify %+v", batch.Verify)
	}
	all := plan(Options{AllNamespaces: true})
	if c := all.Files[0].Content; !strings.Contains(c, "k8s_namespace: '*'") || !strings.Contains(c, "kube-system") {
		t.Errorf("--all-namespaces:\n%s", c)
	}
	if !reflect.DeepEqual(all.Verify.Services, []string{"research", "worker", "chat-api", "web"}) || !reflect.DeepEqual(all.Verify.GenAIServices, []string{"chat-api", "research"}) {
		t.Errorf("--all-namespaces: services %v, genai %v", all.Verify.Services, all.Verify.GenAIServices)
	}
	// A namespace the scan found nothing in (a GitOps pull request may
	// deploy there) is planned with a warning, and nothing waits for it.
	later := plan(Options{Namespaces: []string{"shop", "staging"}})
	if c := later.Files[0].Content; !strings.Contains(c, "- k8s_namespace: staging\n") ||
		!reflect.DeepEqual(later.Verify.Services, []string{"chat-api", "web"}) ||
		!slices.ContainsFunc(later.Warnings, func(w string) bool { return strings.Contains(w, "no workloads in namespace staging") }) {
		t.Errorf("-n shop,staging: services %v, warnings %q", later.Verify.Services, later.Warnings)
	}
	// All namespaces, but nothing to instrument in any: an error, never a
	// wait for any span in the org.
	empty := Detection{Target: d.Target, Services: d.Services[2:3]}
	if _, err := (DefaultPlanner{}).Plan(context.Background(), empty, Options{Endpoint: testEndpoint, AllNamespaces: true}); !errors.Is(err, ErrNoWorkloads) {
		t.Errorf("--all-namespaces without workloads: err = %v", err)
	}
	want := []ClusterNamespace{{Name: "agents", Workloads: 1, AI: true}, {Name: "batch", Workloads: 1}, {Name: "shop", Workloads: 2, AI: true}}
	if got := ClusterNamespaces(d); !reflect.DeepEqual(got, want) {
		t.Errorf("namespaces = %+v, want %+v (observability holds only a collector)", got, want)
	}
}

// A stack without an LLM client is instrumented all the same: a sidecar
// per service, verify expects traces only, and no advice to remove any.
func TestPlanComposeWithoutAI(t *testing.T) {
	file := filepath.Join(t.TempDir(), "compose.yaml")
	if err := os.WriteFile(file, []byte("services:\n  web:\n    image: nginx:1\n    ports:\n      - \"8080:80\"\n  db:\n    image: postgres:17\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	d, err := ComposeDetector{}.Detect(context.Background(), Target{Kind: KindCompose, Location: file})
	if err != nil {
		t.Fatal(err)
	}
	p, err := DefaultPlanner{}.Plan(context.Background(), d, Options{Endpoint: testEndpoint})
	if err != nil {
		t.Fatal(err)
	}
	if c := p.Files[0].Content; !strings.Contains(c, "bronto-obi-web:") || !strings.Contains(c, "bronto-obi-db:") {
		t.Errorf("every service gets a sidecar:\n%s", c)
	}
	v := p.Verify
	if !reflect.DeepEqual(v.Services, []string{"db", "web"}) || !reflect.DeepEqual(v.Expect, []string{"traces"}) || len(v.GenAIServices) != 0 || len(v.Spans) != 0 {
		t.Errorf("verify = %+v", v)
	}
	if v.Command != "bronto setup verify --service db,web" {
		t.Errorf("verify command = %q", v.Command)
	}
	for _, w := range p.Warnings {
		if strings.Contains(w, "sidecar") || strings.Contains(w, "LLM") {
			t.Errorf("no warning about LLMs or sidecars: %q", w)
		}
	}
	for _, s := range p.Steps {
		if strings.Contains(s.Summary, "LLM") || strings.Contains(s.Summary, "GenAI spans") {
			t.Errorf("no GenAI wording without an LLM client: %+v", s)
		}
	}
}

// A service another one waits for to complete (a migration, a seed job)
// runs once: no sidecar, and nothing waits for it. Waiting for it only to
// start doesn't count.
func TestPlanComposeOneShot(t *testing.T) {
	file := filepath.Join(t.TempDir(), "compose.yaml")
	src := `services:
  migrate:
    image: flyway/flyway:10
  seed:
    image: busybox:1
  web:
    image: nginx:1
    depends_on:
      migrate:
        condition: service_completed_successfully
      seed:
        condition: service_started
  worker:
    image: busybox:1
    depends_on: [seed]
`
	if err := os.WriteFile(file, []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}
	d, err := ComposeDetector{}.Detect(context.Background(), Target{Kind: KindCompose, Location: file})
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range d.Services {
		if s.OneShot != (s.Name == "migrate") {
			t.Errorf("%s: one_shot = %v", s.Name, s.OneShot)
		}
	}
	if !slices.ContainsFunc(d.Notes, func(n string) bool { return strings.Contains(n, "migrate runs once") }) {
		t.Errorf("notes = %q", d.Notes)
	}
	p, err := DefaultPlanner{}.Plan(context.Background(), d, Options{Endpoint: testEndpoint})
	if err != nil {
		t.Fatal(err)
	}
	if c := p.Files[0].Content; strings.Contains(c, "bronto-obi-migrate") || !strings.Contains(c, "bronto-obi-seed:") {
		t.Errorf("sidecars:\n%s", c)
	}
	if !reflect.DeepEqual(p.Verify.Services, []string{"seed", "web", "worker"}) {
		t.Errorf("verify services = %v", p.Verify.Services)
	}
}

func TestPlanClusterPR(t *testing.T) {
	d, _ := ClusterDetector{Kubectl: fakeKubectl(t)}.Detect(context.Background(), Target{Kind: KindCluster, Location: "kind-dev"})
	p := planGolden(t, "cluster-pr", d, Options{PR: true, PRRepo: "acme/gitops", PRPrefix: "clusters/dev", Namespaces: []string{"shop"}})
	pr := p.PullRequest
	if pr == nil || pr.Repo != "acme/gitops" || pr.Branch != "bronto/instrument-cluster-kind-dev" || pr.Title != PRTitle {
		t.Fatalf("pull request = %+v", pr)
	}
	if strings.Join(pr.Files, ",") != "clusters/dev/bronto/obi-values.yaml,clusters/dev/bronto/collector-values.yaml" {
		t.Errorf("files = %v", pr.Files)
	}
	if !strings.Contains(p.Steps[0].Summary, "acme/gitops") {
		t.Errorf("write step = %+v", p.Steps[0])
	}
}

func TestParseTier(t *testing.T) {
	for _, s := range []string{"auto", "baseline", "full"} {
		if _, err := ParseTier(s); err != nil {
			t.Errorf("%s: %v", s, err)
		}
	}
	if _, err := ParseTier("deep"); err == nil {
		t.Error("deep should be refused")
	}
}

func TestNotImplementedApplier(t *testing.T) {
	if _, err := (NotImplementedApplier{}).Apply(context.Background(), Plan{}); !errors.Is(err, ErrNotImplemented) {
		t.Errorf("err = %v", err)
	}
}

// --existing on a cluster: amend keeps the cluster's own OBI (no second
// OBI release, a step to point it at Bronto's collector); replace and add
// install Bronto's OBI next to it, and the CLI never removes the other.
func TestPlanClusterExisting(t *testing.T) {
	d, _ := ClusterDetector{Kubectl: fakeKubectl(t)}.Detect(context.Background(), Target{Kind: KindCluster, Location: "kind-dev"})
	d.Services = append(d.Services, Service{Name: "beyla", Namespace: "observability", Kind: "DaemonSet",
		Components: []Component{{Name: "obi", Category: "obi", Evidence: "image grafana/beyla:2"}}})
	found := FindExisting(d)
	plan := func(mode ExistingMode) Plan {
		p, err := DefaultPlanner{}.Plan(context.Background(), d, Options{Tier: TierBaseline, Endpoint: testEndpoint, Install: true, Existing: found, ExistingMode: mode, Namespaces: []string{"shop"}})
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	text := func(p Plan) string {
		var b strings.Builder
		for _, s := range p.Steps {
			b.WriteString(s.Summary + " | " + s.Command + "\n")
		}
		return b.String() + strings.Join(p.Warnings, "\n")
	}
	amend := plan(ExistingAmend)
	if len(amend.Files) != 1 || amend.Files[0].Path != HelmCollectorValues || len(PlanReleases(amend)) != 1 || PlanReleases(amend)[0].Name != CollectorName {
		t.Errorf("amend installs only the collector: files %d, releases %v", len(amend.Files), PlanReleases(amend))
	}
	if s := text(amend); !strings.Contains(s, "Turn on GenAI capture in the existing OBI observability/beyla") || !strings.Contains(s, HelmCollectorEndpoint()) || strings.Contains(s, OBIChart) {
		t.Errorf("amend steps:\n%s", s)
	}
	replace := plan(ExistingReplace)
	if len(PlanReleases(replace)) != 2 {
		t.Errorf("replace installs Bronto's OBI: %v", PlanReleases(replace))
	}
	if s := text(replace); !strings.Contains(s, "Remove the existing obi observability/beyla once Bronto's setup sends data") || !strings.Contains(s, "doubles every span") {
		t.Errorf("replace steps:\n%s", s)
	}
	add := plan(ExistingAdd)
	if s := text(add); len(PlanReleases(add)) != 2 || strings.Contains(s, "Remove the existing") || !strings.Contains(s, "doubles every span") {
		t.Errorf("add:\n%s", s)
	}
}

// boto3 is the AWS SDK: an LLM client only where the code calls Bedrock.
// An app with only an LLM client (no agent framework) needs chat spans,
// not invoke_agent ones.
func TestDetectBoto3AndLLMClientOnlyPlan(t *testing.T) {
	write := func(dir, name, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	s3 := t.TempDir()
	write(s3, "requirements.txt", "flask\nboto3\n")
	write(s3, "app.py", "import boto3\nprint(boto3.client('s3').list_buckets())\n")
	d, err := AppDetector{}.Detect(context.Background(), Target{Kind: KindApp, Location: s3})
	if err != nil {
		t.Fatal(err)
	}
	if d.HasCategory("llm-client") {
		t.Errorf("boto3 for S3 detected as an LLM client: %+v", d.Components)
	}
	p, err := DefaultPlanner{}.Plan(context.Background(), d, Options{Endpoint: testEndpoint})
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Verify.GenAIServices) > 0 {
		t.Errorf("an S3 app expects GenAI spans: %+v", p.Verify)
	}

	br := t.TempDir()
	write(br, "requirements.txt", "boto3\n")
	write(br, "app.py", "import boto3\nc = boto3.client(\"bedrock-runtime\")\nc.converse(modelId='m', messages=[])\n")
	d, err = AppDetector{}.Detect(context.Background(), Target{Kind: KindApp, Location: br})
	if err != nil {
		t.Fatal(err)
	}
	if !d.HasCategory("llm-client") {
		t.Fatalf("boto3 calling Bedrock isn't an LLM client: %+v", d.Components)
	}
	p, err = DefaultPlanner{}.Plan(context.Background(), d, Options{Endpoint: testEndpoint})
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range p.Verify.Spans {
		if s.Operation == "invoke_agent" && s.Required {
			t.Errorf("an LLM-client-only app requires invoke_agent spans: %+v", p.Verify.Spans)
		}
		if s.Operation == "chat" && !s.Required {
			t.Errorf("chat spans must stay required: %+v", p.Verify.Spans)
		}
	}
}

// bronto setup app and bronto setup app . name the service after the
// current directory, as --service-name's help says.
func TestAppServiceNameForDot(t *testing.T) {
	for _, loc := range []string{".", "", "./"} {
		if got := appServiceName(Detection{Target: Target{Kind: KindApp, Location: loc}}); got != "instrument" {
			t.Errorf("appServiceName(%q) = %q, want instrument (this package's directory)", loc, got)
		}
	}
}
