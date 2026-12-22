package instrument

import (
	"context"
	"encoding/json"
	"os"
	"slices"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/bronto-community/bronto-cli/internal/instrument/canitrace"
)

// fixtureRecipes is canitrace's synthetic test fixture (invented subjects
// and packages).
func fixtureRecipes(t *testing.T) *canitrace.Catalog {
	t.Helper()
	c, err := canitrace.Open(os.DirFS("canitrace/testdata"))
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestDetectRecordsPackages(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(dir+"/requirements.txt", []byte("pydantic-ai-slim[anthropic]==1.0\npydantic_ai==1.0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	d, err := AppDetector{}.Detect(context.Background(), Target{Kind: KindApp, Location: dir})
	if err != nil {
		t.Fatal(err)
	}
	if len(d.Components) != 1 || !slices.Equal(d.Components[0].Packages, []string{"pydantic-ai-slim", "pydantic-ai"}) {
		t.Errorf("components = %+v", d.Components)
	}
	b, _ := json.Marshal(d)
	if strings.Contains(string(b), "packages") {
		t.Errorf("packages leaked into the plan JSON: %s", b)
	}
}

func TestPlanAttachesRecipe(t *testing.T) {
	d := Detection{
		Target: Target{Kind: KindApp, Location: "acme"},
		Components: []Component{
			{Name: "acme-agents", Category: "agent-framework", Language: "typescript", Evidence: "package.json", Playbook: "acme", Packages: []string{"acme-agents"}},
			{Name: "widgetchain", Category: "agent-framework", Language: "python", Evidence: "requirements.txt", Packages: []string{"not-measured", "widgetchain-core"}},
			{Name: "sidecar-only", Category: "agent-framework", Language: "javascript", Evidence: "package.json", Packages: []string{"sidecar-only-sdk"}},
			{Name: "go-thing", Category: "agent-framework", Language: "go", Evidence: "go.mod", Packages: []string{"acme-agents"}},
		},
	}
	p, err := DefaultPlanner{}.Plan(context.Background(), d, Options{Tier: TierFull, Endpoint: testEndpoint, Recipes: fixtureRecipes(t)})
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, s := range p.Steps {
		if s.Kind == StepAgentEdit {
			name := strings.Fields(s.Summary)[1] // Instrument <component> (...)
			got[name] = ""
			if s.Recipe != nil {
				got[name] = s.Recipe.Subject + "/" + s.Recipe.Role + "/" + s.Recipe.Layer
			}
		}
	}
	want := map[string]string{
		"acme-agents":  "acme-agents-node/in_process/L2",
		"widgetchain":  "widgetchain-python/recommended/L3", // the second package matched
		"sidecar-only": "",                                  // no setup in the process
		"go-thing":     "",                                  // no ecosystem canitrace covers
	}
	for k, v := range want {
		if g, ok := got[k]; !ok || g != v {
			t.Errorf("step %q: recipe %q (present %v), want %q; all: %v", k, g, ok, v, got)
		}
	}
	b, err := json.Marshal(p.Steps[0])
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"recipe":{"source":"canitrace","subject":"acme-agents-node"`, `"package":{"ecosystem":"npm","name":"acme-agents","version":"3.2.1"}`, `"rubric":"1"`, `"measured":{"from":"2030-01-02","to":"2030-01-03"}`} {
		if !strings.Contains(string(b), want) {
			t.Errorf("step JSON lacks %s: %s", want, b)
		}
	}
}

// Without canitrace data (no catalog, or one without an index) the plan
// is exactly what it was before recipes existed: the golden plans pin that.
func TestPlanWithoutRecipesUnchanged(t *testing.T) {
	d, _ := AppDetector{}.Detect(context.Background(), Target{Kind: KindApp, Location: "testdata/app-pydantic"})
	empty, err := canitrace.Open(fstest.MapFS{})
	if err != nil {
		t.Fatal(err)
	}
	for name, cat := range map[string]*canitrace.Catalog{"nil": nil, "no index": empty} {
		p, err := DefaultPlanner{}.Plan(context.Background(), d, Options{Tier: TierAuto, Endpoint: testEndpoint, Recipes: cat})
		if err != nil {
			t.Fatal(err)
		}
		for _, s := range p.Steps {
			if s.Recipe != nil {
				t.Errorf("%s: step %s has a recipe without canitrace data", name, s.ID)
			}
		}
	}
}
