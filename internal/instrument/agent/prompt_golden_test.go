package agent

import (
	"flag"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/bronto-community/bronto-cli/internal/instrument"
)

// update rewrites the golden prompts: go test ./internal/instrument/agent/ -update.
var update = flag.Bool("update", false, "rewrite the golden prompts")

// goldenPrompts are the prompts pinned byte for byte, one per playbook.
var goldenPrompts = map[string]PromptInput{
	"pydantic-ai": {
		Plan: testPlan(instrument.Step{Kind: instrument.StepAgentEdit, Tier: instrument.TierFull, Service: "svc", Playbook: "pydantic-ai",
			Summary: "Instrument pydantic-ai (python) with GenAI semantic conventions; message content off", Files: []string{"requirements.txt"}}),
		Dir: "/work/app", Smoke: "./smoke.sh", Files: []string{"main.py", "requirements.txt", "smoke.sh"},
	},
	"langgraph": {
		Plan: testPlan(
			instrument.Step{Kind: instrument.StepAgentEdit, Tier: instrument.TierFull, Service: "svc", Playbook: "langchain",
				Summary: "Instrument langchain (python) with GenAI semantic conventions; message content off", Files: []string{"requirements.txt"}},
			instrument.Step{Kind: instrument.StepAgentEdit, Tier: instrument.TierFull, Service: "svc", Playbook: "langgraph",
				Summary: "Instrument langgraph (python) with GenAI semantic conventions; message content off", Files: []string{"requirements.txt"}}),
		Dir: "/work/app", Smoke: "./smoke.sh", Files: []string{"agent.py", "requirements.txt"},
	},
	"vercel-ai-sdk": {
		Plan: testPlan(instrument.Step{Kind: instrument.StepAgentEdit, Tier: instrument.TierFull, Service: "svc", Playbook: "vercel-ai-sdk",
			Summary: "Instrument vercel-ai-sdk (typescript) with GenAI semantic conventions; message content off", Files: []string{"package.json"}}),
		Dir: "/work/app", Files: []string{"index.ts", "package.json"},
	},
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
