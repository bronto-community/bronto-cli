package instrument

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func testAdd() []composeService {
	b := testBaseline(false)
	b.Shared = true
	return b.composeServices()
}

// Every line of the original survives, in order, and the new services land
// inside the services mapping, before the next top-level key and its
// comments.
func TestPatchComposeKeepsTheFile(t *testing.T) {
	src := `# top comment
name: shop   # project

services:
    # the web app
    web:
        image: "nginx:1.27"   # pinned
        ports: ["8080:80"]

    worker:
        build: ./worker
        command: >
            python worker.py
            --fast

# volumes go here
volumes:
    data: {}
`
	out, err := patchCompose([]byte(src), testAdd(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(out, strings.Split(src, "\n# volumes")[0]) {
		t.Errorf("text before the insertion changed:\n%s", out)
	}
	if !strings.HasSuffix(out, "\n# volumes go here\nvolumes:\n    data: {}\n") {
		t.Errorf("the next root key and its comment must follow the new services:\n%s", out)
	}
	if !strings.Contains(out, "\n    bronto-obi: # added by bronto setup compose\n      image: "+OBIImage+"\n") {
		t.Errorf("new services must use the file's service indentation:\n%s", out)
	}
	var doc struct {
		Name     string         `yaml:"name"`
		Services map[string]any `yaml:"services"`
		Volumes  map[string]any `yaml:"volumes"`
	}
	if err := yaml.Unmarshal([]byte(out), &doc); err != nil {
		t.Fatal(err)
	}
	if doc.Name != "shop" || len(doc.Services) != 4 || len(doc.Volumes) != 1 {
		t.Errorf("parsed = %+v", doc)
	}
	if strings.Contains(out, "abcd1234") {
		t.Error("the run id must not be written into the compose file")
	}
}

// Applying twice gives the same file as applying once, also when the
// services were edited in between.
func TestPatchComposeIdempotent(t *testing.T) {
	src := "services:\n  app:\n    image: app\n\nnetworks:\n  default: {}\n"
	once, err := patchCompose([]byte(src), testAdd(), nil)
	if err != nil {
		t.Fatal(err)
	}
	twice, err := patchCompose([]byte(once), testAdd(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if once != twice {
		t.Errorf("second apply changed the file:\n--- once ---\n%s\n--- twice ---\n%s", once, twice)
	}
	// A service after ours (the user added one) stays.
	edited := strings.Replace(once, "\nnetworks:", "  later:\n    image: later\n\nnetworks:", 1)
	again, err := patchCompose([]byte(edited), testAdd(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(again, "bronto-obi:") != 1 || strings.Count(again, "bronto-collector: #") != 1 || !strings.Contains(again, "  later:\n    image: later\n") {
		t.Errorf("re-apply with a later service:\n%s", again)
	}
}

func TestPatchComposeCRLF(t *testing.T) {
	out, err := patchCompose([]byte("services:\r\n  app:\r\n    image: app\r\n"), testAdd(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(out, "\n") != strings.Count(out, "\r\n") {
		t.Error("line endings must stay CRLF")
	}
	if strings.Contains(out, "\r\r") || !strings.HasPrefix(out, "services:\r\n  app:\r\n    image: app\r\n") {
		t.Errorf("the original CRLF lines must be kept as they were: %q", out)
	}
}

func TestPatchComposeRefuses(t *testing.T) {
	for name, src := range map[string]string{
		"no services":   "volumes:\n  data: {}\n",
		"flow services": "services: {app: {image: app}}\n",
		"flow file":     "{services: {app: {image: app}}}\n",
		"not yaml":      "services: [\n",
		"a list":        "- a\n",
	} {
		if _, err := patchCompose([]byte(src), testAdd(), nil); err == nil {
			t.Errorf("%s: want an error", name)
		}
	}
}

// The sample stack in examples/instrument/compose, as bronto setup compose
// --tier baseline leaves it: the golden files are the rendered result the
// end-to-end run used.
func TestPatchExampleComposeGolden(t *testing.T) {
	const path = "../../examples/instrument/compose/docker-compose.yml"
	d, err := ComposeDetector{}.Detect(context.Background(), Target{Kind: KindCompose, Location: path})
	if err != nil {
		t.Fatal(err)
	}
	p, err := DefaultPlanner{}.Plan(context.Background(), d, Options{Endpoint: testEndpoint, Tier: TierBaseline})
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range p.Files {
		golden(t, "compose-example/"+f.Path, f.Content)
	}
	if !strings.HasPrefix(p.Files[0].Content, string(d.Source)) {
		t.Error("the example's own lines must come first, unchanged")
	}
}

// Switching between the shared OBI and sidecars, or dropping a service,
// removes what an earlier run added and no longer applies.
func TestPatchComposeRemovesStaleServices(t *testing.T) {
	src := "services:\n  app:\n    image: app\n  worker:\n    image: worker\n"
	shared, err := patchCompose([]byte(src), testAdd(), nil)
	if err != nil {
		t.Fatal(err)
	}
	b := testBaseline(false)
	b.Sidecars = []OBISidecar{{Service: "app", Ports: []int{8000}}, {Service: "worker"}}
	two, err := patchCompose([]byte(shared), b.composeServices(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(two, "\n  bronto-obi:") || strings.Contains(two, "docker.sock") {
		t.Errorf("the shared OBI must go when sidecars replace it:\n%s", two)
	}
	for _, want := range []string{"bronto-obi-app: #", "pid: service:app", "network_mode: service:app", `OTEL_EBPF_OPEN_PORT: "8000"`, "OTEL_SERVICE_NAME: worker", "OTEL_EBPF_AUTO_TARGET_EXE: '*'", "cap_add"} {
		if !strings.Contains(two, want) {
			t.Errorf("sidecars lack %q:\n%s", want, two)
		}
	}
	b.Sidecars = b.Sidecars[:1]
	one, err := patchCompose([]byte(two), b.composeServices(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(one, "bronto-obi-worker") || !strings.Contains(one, "  worker:\n    image: worker\n") || strings.Count(one, "bronto-obi-app:") != 1 {
		t.Errorf("a stale sidecar must go, the user's services stay:\n%s", one)
	}
}

// A profile-gated service's sidecar carries the same profiles (compose
// rejects a service that depends on one that isn't active), and setup
// doesn't wait for it. A service only on custom networks reaches the
// collector because the collector joins those networks too.
func TestPlanComposeProfilesAndNetworks(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "compose.yaml")
	src := `services:
  vote:
    image: vote
    ports: ["80:80"]
    networks: [front-tier, back-tier]
  worker:
    image: worker
    networks:
      back-tier: {}
  seed:
    image: seed
    profiles: ["seed"]
    networks: [front-tier]
networks:
  front-tier: {}
  back-tier: {}
`
	if err := os.WriteFile(path, []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}
	d, err := ComposeDetector{}.Detect(context.Background(), Target{Kind: KindCompose, Location: path})
	if err != nil {
		t.Fatal(err)
	}
	p, err := DefaultPlanner{}.Plan(context.Background(), d, Options{Endpoint: testEndpoint, Tier: TierBaseline})
	if err != nil {
		t.Fatal(err)
	}
	var cf struct {
		Services map[string]struct {
			Profiles []string `yaml:"profiles"`
			Networks any      `yaml:"networks"`
		} `yaml:"services"`
	}
	if err := yaml.Unmarshal([]byte(p.Files[0].Content), &cf); err != nil {
		t.Fatal(err)
	}
	if got := cf.Services["bronto-obi-seed"].Profiles; !reflect.DeepEqual(got, []string{"seed"}) {
		t.Errorf("seed's sidecar profiles = %v, want [seed]", got)
	}
	if got := cf.Services["bronto-obi-vote"].Profiles; len(got) != 0 {
		t.Errorf("vote's sidecar has profiles %v", got)
	}
	if got := cf.Services[CollectorName].Networks; !reflect.DeepEqual(got, []any{"back-tier", "front-tier"}) {
		t.Errorf("collector networks = %v, want [back-tier front-tier]", got)
	}
	if contains(p.Verify.Services, "seed") || !contains(p.Verify.Services, "vote") || !contains(p.Verify.Services, "worker") {
		t.Errorf("verify services = %v: want vote and worker, not the profile-gated seed", p.Verify.Services)
	}
	for _, w := range p.Warnings {
		if strings.Contains(w, "default compose network") {
			t.Errorf("unexpected network warning: %s", w)
		}
	}

	// A service on the default network keeps the collector there too.
	src2 := strings.Replace(src, "  worker:\n    image: worker\n    networks:\n      back-tier: {}\n", "  worker:\n    image: worker\n", 1)
	if err := os.WriteFile(path, []byte(src2), 0o600); err != nil {
		t.Fatal(err)
	}
	d, _ = ComposeDetector{}.Detect(context.Background(), Target{Kind: KindCompose, Location: path})
	p, _ = DefaultPlanner{}.Plan(context.Background(), d, Options{Endpoint: testEndpoint, Tier: TierBaseline})
	if err := yaml.Unmarshal([]byte(p.Files[0].Content), &cf); err != nil {
		t.Fatal(err)
	}
	if got := cf.Services[CollectorName].Networks; !reflect.DeepEqual(got, []any{"back-tier", "default", "front-tier"}) {
		t.Errorf("collector networks = %v, want [back-tier default front-tier]", got)
	}
}
