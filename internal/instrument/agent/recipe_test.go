package agent

import (
	"io/fs"
	"os"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/bronto-community/bronto-cli/internal/instrument"
	"github.com/bronto-community/bronto-cli/internal/instrument/canitrace"
)

// recipeInput is a plan whose agent_edit step has a recipe from
// canitrace's synthetic fixture (invented subjects and packages).
func recipeInput(t *testing.T, eco, pkg string, capture bool) PromptInput {
	t.Helper()
	cat, err := canitrace.Open(os.DirFS("../canitrace/testdata"))
	if err != nil {
		t.Fatal(err)
	}
	ref, err := cat.Lookup(eco, pkg)
	if err != nil || ref == nil {
		t.Fatalf("Lookup(%s, %s) = %v, %v", eco, pkg, ref, err)
	}
	p := testPlan(
		instrument.Step{Kind: instrument.StepAgentEdit, Playbook: "vercel-ai-sdk", Summary: "Instrument " + pkg, Files: []string{"package.json"}, Recipe: ref},
		instrument.Step{Kind: instrument.StepAgentEdit, Playbook: "vercel-ai-sdk", Summary: "again", Recipe: ref},
	)
	p.CaptureContent = capture
	return PromptInput{Plan: p, Dir: "/d", Smoke: "./smoke.sh", Recipes: cat}
}

func TestPromptRecipeSection(t *testing.T) {
	got, err := BuildPrompt(recipeInput(t, "npm", "acme-agents", false))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"Where its versions differ from the playbook's, use the recipe's. The playbook still governs the Bronto export wiring and the agent-tree checks",
		"- Instrument acme-agents (playbook `vercel-ai-sdk`, canitrace recipe `acme-agents-node`, evidence: package.json)",
		"## canitrace recipe: Acme Agents on Node.js (`acme-agents-node`)",
		"measured this setup for `acme-agents` 3.2.1 (taken to fit >=3.2.1 <4.0.0;",
		`"range": ">=3.2.1 <4.0.0"`,
		"Layer L2 (Vendor layer (synthetic)), runs in the process, 92% of the scored checks; rubric 1, measured 2030-01-02 to 2030-01-03.",
		"not agent loops or tool calls",
		"- `@example/otel-pipeline@1.2.3`\n",
		"- `@acme/agents-otel@3.2.0`\n",
		"The measured install command, for reference: `npm install --save-exact",
		"The measured application also had `@acme/provider-fake@1.0.0`. Don't add these",
		"Set-up file `otel-setup.mjs` (javascript). Beside the entry file; the start command loads it (synthetic). As measured:\n\n````javascript\n// Synthetic bootstrap for the fixture.\n",
		"Measured start command: `node --import ./otel-setup.mjs {entrypoint}` in place of `node {entrypoint}`",
		"capture is OFF in this plan. The recipe records content (`acmeTelemetry({ recordContent: true })`); apply `acmeTelemetry({ recordContent: false })` in its place",
		"- duplicate-spans: Acme's own client spans",
		"- `ACME_OTEL_CONTENT=none`\n",
		"- `ACME_OTEL_REDACT=1`\n",
		"these measured checks are expected to fail: `usage.input_tokens` (Input token count), `usage.output_tokens` (Output token count). Pass that on to the person",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("prompt lacks %q", want)
		}
	}
	if n := strings.Count(got, "## canitrace recipe:"); n != 1 {
		t.Errorf("recipe section appears %d times, want once", n)
	}
	// The recipe sits before the plan and the playbooks it defers to.
	if r, p := strings.Index(got, "## canitrace recipe:"), strings.Index(got, "## Plan (bronto setup app, JSON)"); r < 0 || r > p {
		t.Error("the recipe section must come before the plan")
	}
	// The plan JSON carries only the reference, not the recipe's content.
	if strings.Count(got, "Synthetic bootstrap for the fixture") != 1 {
		t.Error("the set-up file must appear once, in the recipe section")
	}

	on, err := BuildPrompt(recipeInput(t, "npm", "acme-agents", true))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(on, "capture is ON in this plan, so keep the recipe's `acmeTelemetry({ recordContent: true })`") {
		t.Error("with capture on, the prompt must keep the recipe's content setting")
	}
	if strings.Contains(on, "ACME_OTEL_CONTENT") || strings.Contains(on, "expected to fail") {
		t.Error("off_env and off_loses apply only with content off")
	}
}

// Rubric 2 and later measure tool and agent scenarios, so the recipe's
// single-call limit is dropped; rubric 1 keeps it.
func TestPromptRecipeRubricWording(t *testing.T) {
	const limit = "not agent loops or tool calls"
	one, err := BuildPrompt(recipeInput(t, "npm", "acme-agents", false))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(one, limit) {
		t.Error("rubric 1 must keep the single-call limit")
	}
	in := recipeInput(t, "npm", "acme-agents", false)
	fix := os.DirFS("../canitrace/testdata")
	idx, err := fs.ReadFile(fix, canitrace.IndexPath)
	if err != nil {
		t.Fatal(err)
	}
	m := fstest.MapFS{canitrace.IndexPath: {Data: []byte(strings.Replace(string(idx), `"rubric": "1"`, `"rubric": "2"`, 1))}}
	subs, _ := fs.Glob(fix, "api/v1/subjects/*.json")
	for _, s := range subs {
		b, _ := fs.ReadFile(fix, s)
		m[s] = &fstest.MapFile{Data: b}
	}
	cat, err := canitrace.Open(m)
	if err != nil {
		t.Fatal(err)
	}
	ref, err := cat.Lookup("npm", "acme-agents")
	if err != nil || ref == nil || ref.Rubric != "2" {
		t.Fatalf("Lookup = %+v, %v", ref, err)
	}
	in.Plan.Steps[0].Recipe, in.Plan.Steps[1].Recipe, in.Recipes = ref, ref, cat
	two, err := BuildPrompt(in)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(two, limit) || !strings.Contains(two, "rubric 2, measured") {
		t.Error("rubric 2 must drop the single-call limit")
	}
}

func TestPromptRecipeWithoutSetupFile(t *testing.T) {
	got, err := BuildPrompt(recipeInput(t, "pypi", "widgetchain", false))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"Layer L3 (Contrib layer (synthetic)), runs in the process, 100%",
		"- `example-otel-instrumentation-widgetchain[genai]==0.1b2` (pre-release)\n",
		"- `example-otel-util-genai==1.3b0` (pre-release) (a dependency of the others; pin it anyway, the measurement used this version)\n",
		"The measured application also had `widgetchain-fake-provider==2.0.0`",
		"- `WIDGET_OTEL_CONTENT=none`: Content switch",
		"No set-up file: The launcher sets everything up",
		"Measured start command: `example-otel-launch python {entrypoint}`",
		"Message content: the recipe records none (`WIDGET_OTEL_CONTENT=none`); keep it that way.",
		"- pre-release: Pre-release package",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("prompt lacks %q", want)
		}
	}
	if strings.Contains(got, "Set-up file") {
		t.Error("a recipe without a set-up file must not show one")
	}
	if strings.Contains(got, "`OTEL_EXPORTER_OTLP_ENDPOINT`") || strings.Contains(got, "`OTEL_SERVICE_NAME`") {
		t.Error("the recipe's wiring variables must be left to the Bronto environment")
	}
	in := recipeInput(t, "pypi", "widgetchain", true)
	on, err := BuildPrompt(in)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(on, "capture is ON in this plan: turn it on with the framework playbook's switch") {
		t.Error("capture on with a recipe that records none: the prompt must say to turn it on")
	}
}

// A step that names a recipe the catalog can't resolve is an error, not a
// prompt that silently drops it.
func TestPromptRecipeUnresolved(t *testing.T) {
	in := recipeInput(t, "npm", "acme-agents", false)
	in.Recipes = nil
	if _, err := BuildPrompt(in); err == nil {
		t.Error("a recipe without a catalog must fail")
	}
}

// Without canitrace data the prompt is the golden one, whether there is no
// catalog or the repository's empty embedded snapshot.
func TestPromptEmptySnapshotUnchanged(t *testing.T) {
	empty, err := canitrace.Embedded()
	if err != nil {
		t.Fatal(err)
	}
	for name, in := range goldenPrompts {
		without, err := BuildPrompt(in)
		if err != nil {
			t.Fatal(err)
		}
		in.Recipes = empty
		with, err := BuildPrompt(in)
		if err != nil {
			t.Fatal(err)
		}
		if with != without || strings.Contains(with, "## canitrace recipe") {
			t.Errorf("%s: the empty snapshot changes the prompt", name)
		}
	}
}
