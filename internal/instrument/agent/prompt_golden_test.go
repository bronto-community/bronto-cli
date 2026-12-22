package agent

import (
	"flag"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/bronto-community/bronto-cli/internal/instrument"
	"github.com/bronto-community/bronto-cli/internal/instrument/ollygarden"
)

// update rewrites the golden prompts: go test ./internal/instrument/agent/ -update.
var update = flag.Bool("update", false, "rewrite the golden prompts")

// goldenPrompts are the prompts pinned byte for byte. An AI app gets the
// base layer (its language's OpenTelemetry skill) first, then the GenAI
// playbooks.
var goldenPrompts = map[string]PromptInput{
	"pydantic-ai": {
		Plan: testPlan(pySkillStep, instrument.Step{Kind: instrument.StepAgentEdit, Tier: instrument.TierFull, Service: "svc", Playbook: "pydantic-ai",
			Summary: "Instrument pydantic-ai (python) with GenAI semantic conventions; message content off", Files: []string{"requirements.txt"}}),
		Dir: "/work/app", Smoke: "./smoke.sh", SmokePinned: "/tmp/bronto-smoke-1/app/smoke.sh", Files: []string{"main.py", "requirements.txt", "smoke.sh"},
		Skills: map[string]ollygarden.Skill{"otel-python": testSkill("otel-python", "api.md")}, WebDomains: WebDomains,
	},
	"langgraph": {
		Plan: testPlan(pySkillStep,
			instrument.Step{Kind: instrument.StepAgentEdit, Tier: instrument.TierFull, Service: "svc", Playbook: "langchain",
				Summary: "Instrument langchain (python) with GenAI semantic conventions; message content off", Files: []string{"requirements.txt"}},
			instrument.Step{Kind: instrument.StepAgentEdit, Tier: instrument.TierFull, Service: "svc", Playbook: "langgraph",
				Summary: "Instrument langgraph (python) with GenAI semantic conventions; message content off", Files: []string{"requirements.txt"}}),
		Dir: "/work/app", Smoke: "./smoke.sh", SmokePinned: "/tmp/bronto-smoke-1/app/smoke.sh", Files: []string{"agent.py", "requirements.txt"},
		Skills: map[string]ollygarden.Skill{"otel-python": testSkill("otel-python", "api.md")}, WebDomains: WebDomains,
	},
	"vercel-ai-sdk": {
		Plan: testPlan(jsSkillStep, instrument.Step{Kind: instrument.StepAgentEdit, Tier: instrument.TierFull, Service: "svc", Playbook: "vercel-ai-sdk",
			Summary: "Instrument vercel-ai-sdk (typescript) with GenAI semantic conventions; message content off", Files: []string{"package.json"}}),
		Dir: "/work/app", Smoke: "./smoke.sh", SmokePinned: "/tmp/bronto-smoke-1/app/smoke.sh", Files: []string{"index.ts", "package.json", "smoke.sh"},
		Skills: map[string]ollygarden.Skill{"otel-js": testSkill("otel-js", "api.md")}, WebDomains: WebDomains,
	},
	// The skill couldn't be downloaded and a recipe covers the framework:
	// the GenAI layer alone.
	"pydantic-ai-genai-only": {
		Plan: testPlan(instrument.Step{Kind: instrument.StepAgentEdit, Tier: instrument.TierFull, Service: "svc", Playbook: "pydantic-ai",
			Summary: "Instrument pydantic-ai (python) with GenAI semantic conventions; message content off", Files: []string{"requirements.txt"}}),
		Dir: "/work/app", Smoke: "./smoke.sh", Files: []string{"main.py", "requirements.txt", "smoke.sh"},
	},
	// An app without GenAI code: the base layer only, with Go's commands
	// and the web allowlist.
	"go-base": {
		Plan: testPlan(goSkillStep),
		Dir:  "/work/app", Files: []string{"go.mod", "main.go"},
		Skills:   map[string]ollygarden.Skill{"otel-go": testSkill("otel-go", "api.md", "performance.md")},
		Commands: []string{"go mod tidy", "go build -o /dev/null ./..."}, WebDomains: WebDomains,
	},
	// An app without GenAI code run with a smoke command: no mock LLM.
	"python-base-smoke": {
		Plan: testPlan(pySkillStep),
		Dir:  "/work/app", Smoke: "./smoke.sh", SmokePinned: "/tmp/bronto-smoke-1/app/smoke.sh", Files: []string{"app.py", "requirements.txt", "smoke.sh"},
		Skills: map[string]ollygarden.Skill{"otel-python": testSkill("otel-python", "api.md")}, WebDomains: WebDomains,
	},
}

var (
	goSkillStep = instrument.Step{Kind: instrument.StepAgentEdit, Tier: instrument.TierFull, Service: "svc",
		Skill:   &instrument.SkillRef{Name: "otel-go", Language: "go", Repo: ollygarden.Repo, Version: ollygarden.Version, Commit: ollygarden.Commit},
		Summary: "Set up OpenTelemetry in the go code: traces, metrics and logs over OTLP/HTTP, and instrumentation for the libraries it uses"}
	jsSkillStep = instrument.Step{Kind: instrument.StepAgentEdit, Tier: instrument.TierFull, Service: "svc",
		Skill:   &instrument.SkillRef{Name: "otel-js", Language: "typescript", Repo: ollygarden.Repo, Version: ollygarden.Version, Commit: ollygarden.Commit},
		Summary: "Set up OpenTelemetry in the typescript code: traces, metrics and logs over OTLP/HTTP, and instrumentation for the libraries it uses"}
	pySkillStep = instrument.Step{Kind: instrument.StepAgentEdit, Tier: instrument.TierFull, Service: "svc",
		Skill:   &instrument.SkillRef{Name: "otel-python", Language: "python", Repo: ollygarden.Repo, Version: ollygarden.Version, Commit: ollygarden.Commit},
		Summary: "Set up OpenTelemetry in the python code: traces, metrics and logs over OTLP/HTTP, and instrumentation for the libraries it uses"}
)

// testSkill is a downloaded skill under /cache, with references.
func testSkill(name string, refs ...string) ollygarden.Skill {
	dir := "/cache/ollygarden/" + ollygarden.Commit + "/skills/" + name
	s := ollygarden.Skill{Name: name, Dir: dir, Entry: dir + "/SKILL.md", Files: []string{dir + "/SKILL.md"}}
	for _, r := range refs {
		s.Files = append(s.Files, dir+"/references/"+r)
	}
	return s
}

// TestPromptGolden pins the prompt without canitrace recipes: with no
// snapshot it must stay what it was before recipes existed.
func TestPromptGolden(t *testing.T) {
	for name, in := range goldenPrompts {
		t.Run(name, func(t *testing.T) {
			got, err := BuildPrompt(in)
			if err != nil {
				t.Fatal(err)
			}
			path := filepath.Join("testdata", "prompt-"+name+".golden")
			if *update {
				if err := os.MkdirAll("testdata", 0o750); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte(got), 0o600); err != nil {
					t.Fatal(err)
				}
				return
			}
			want, err := fs.ReadFile(os.DirFS("testdata"), "prompt-"+name+".golden")
			if err != nil {
				t.Fatalf("%v (run: go test ./internal/instrument/agent/ -update)", err)
			}
			if got != string(want) {
				t.Errorf("prompt differs from %s (run with -update and review the diff)", path)
			}
		})
	}
}
