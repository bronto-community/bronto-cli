package instrument

import (
	"context"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func testAdd() []composeService {
	return testBaseline(false).composeServices()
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
	out, err := patchCompose([]byte(src), testAdd())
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
	once, err := patchCompose([]byte(src), testAdd())
	if err != nil {
		t.Fatal(err)
	}
	twice, err := patchCompose([]byte(once), testAdd())
	if err != nil {
		t.Fatal(err)
	}
	if once != twice {
		t.Errorf("second apply changed the file:\n--- once ---\n%s\n--- twice ---\n%s", once, twice)
	}
	// A service after ours (the user added one) stays.
	edited := strings.Replace(once, "\nnetworks:", "  later:\n    image: later\n\nnetworks:", 1)
	again, err := patchCompose([]byte(edited), testAdd())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(again, "bronto-obi:") != 1 || strings.Count(again, "bronto-collector: #") != 1 || !strings.Contains(again, "  later:\n    image: later\n") {
		t.Errorf("re-apply with a later service:\n%s", again)
	}
}

func TestPatchComposeCRLF(t *testing.T) {
	out, err := patchCompose([]byte("services:\r\n  app:\r\n    image: app\r\n"), testAdd())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(out, "\n") != strings.Count(out, "\r\n") {
		t.Error("line endings must stay CRLF")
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
		if _, err := patchCompose([]byte(src), testAdd()); err == nil {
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
	p, err := DefaultPlanner{}.Plan(context.Background(), d, Options{Endpoint: testEndpoint, RunID: "run-example", Tier: TierBaseline})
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
