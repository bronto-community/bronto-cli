// Package agent is the full-tier runner of bronto setup app: it turns a
// plan and the embedded playbooks into a prompt and hands it to a headless
// coding agent (Claude Code) with a narrow set of tools.
package agent

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/bronto-community/bronto-cli/internal/instrument"
	"github.com/bronto-community/bronto-cli/internal/instrument/playbooks"
)

// PromptInput is what a prompt is built from.
type PromptInput struct {
	Plan instrument.Plan
	// Dir is the absolute target directory the agent works in.
	Dir string
	// Smoke is the one command the agent may run: it runs the app once
	// against a mock LLM. Empty: the agent can't run anything.
	Smoke string
	// Files are the target's files, relative to Dir. The agent has no
	// search tools, so the prompt lists them.
	Files []string
}

// maxListedFiles caps the file list in the prompt.
const maxListedFiles = 200

// Playbooks returns the embedded playbooks a plan's agent_edit steps name,
// in step order, without duplicates. Steps naming a playbook that doesn't
// exist yet (detection knows more frameworks than there are playbooks,
// and a LangGraph app also lists langchain) are left out.
func Playbooks(p instrument.Plan) []string {
	seen := map[string]bool{}
	var out []string
	for _, s := range p.Steps {
		if s.Kind != instrument.StepAgentEdit || s.Playbook == "" || seen[s.Playbook] || !hasPlaybook(s.Playbook) {
			continue
		}
		seen[s.Playbook] = true
		out = append(out, s.Playbook)
	}
	return out
}

func hasPlaybook(name string) bool {
	_, err := playbooks.Get(name)
	return err == nil
}

// ErrNoPlaybook means the plan has no full-tier step a playbook covers.
var ErrNoPlaybook = errors.New("the plan has no full-tier step with a playbook")

// BuildPrompt is the prompt for the coding agent: rules, the plan as JSON,
// the steps it owns, then _common.md and each framework playbook.
func BuildPrompt(in PromptInput) (string, error) {
	names := Playbooks(in.Plan)
	if len(names) == 0 {
		return "", ErrNoPlaybook
	}
	common, err := playbooks.Get(playbooks.CommonName)
	if err != nil {
		return "", err
	}
	plan, err := json.MarshalIndent(in.Plan, "", "  ")
	if err != nil {
		return "", err
	}
	var b strings.Builder
	fmt.Fprintf(&b, "You are instrumenting the application in %s (your current directory) with OpenTelemetry so that one agent run arrives in Bronto as one trace: the agent loop, each LLM call and each tool call, with GenAI semantic-convention attributes, plus logs linked to spans.\n\n", in.Dir)
	b.WriteString("## Rules\n\n")
	b.WriteString("- Follow the playbooks below. `_common.md` holds the Bronto export rules; the framework playbook says what to change.\n")
	b.WriteString("- Edit only files inside your current directory. Keep the diff to telemetry setup, pinned dependencies in the project's own manifest, and env documentation. Don't change what the application does.\n")
	b.WriteString("- Never write an API key into any file. Refer to the ingestion key only as `" + instrument.KeyPlaceholderShell + "`.\n")
	fmt.Fprintf(&b, "- Message content capture is %s.\n", map[bool]string{true: "ON: the person agreed to send prompts and completions", false: "OFF: don't capture prompts, completions or tool arguments"}[in.Plan.CaptureContent])
	if in.Smoke != "" {
		fmt.Fprintf(&b, "- The only command you may run is `%s`. It installs the manifest's dependencies and runs the app once against a local mock LLM (no model tokens). Run it after your change to check the app still starts and finishes. Telemetry export isn't configured in your runs, so export errors in its output are expected and fine. Any other shell command is denied, and a denial doesn't stop this one from working: look at files with the Read tool and change them with the Edit tool, never the shell.\n", in.Smoke)
	} else {
		b.WriteString("- You can't run commands. Use only the Read and Edit tools.\n")
	}
	b.WriteString("- Your tools are Read, Edit and Bash (for the command above). There is no Write tool: create a new file with Edit and an empty `old_string`. There are no search tools: the files are listed below.\n")
	b.WriteString("- Don't run bronto, git or package managers, and don't search Bronto. After you finish, bronto runs the app once with Bronto export and a run id and checks the telemetry itself.\n")
	b.WriteString("- The playbooks point at reference files under `examples/instrument/`. Those aren't available here; the playbook text is enough.\n")
	b.WriteString("- When you're done, reply with a short summary: files changed, packages added, and anything the person should know (caveats from the playbook such as duplicate client spans).\n\n")
	if len(in.Files) > 0 {
		b.WriteString("## Files in your directory\n\n")
		for i, f := range in.Files {
			if i == maxListedFiles {
				fmt.Fprintf(&b, "- … and %d more\n", len(in.Files)-maxListedFiles)
				break
			}
			fmt.Fprintf(&b, "- %s\n", f)
		}
		b.WriteString("\n")
	}
	b.WriteString("## Your steps\n\n")
	for _, s := range in.Plan.Steps {
		if s.Kind != instrument.StepAgentEdit {
			continue
		}
		if hasPlaybook(s.Playbook) {
			fmt.Fprintf(&b, "- %s (playbook `%s`, evidence: %s)\n", s.Summary, s.Playbook, strings.Join(s.Files, ", "))
		} else {
			fmt.Fprintf(&b, "- %s (no Bronto playbook for `%s` yet: when another playbook below covers it, as LangGraph's covers LangChain, follow that one; otherwise follow `_common.md`. Evidence: %s)\n", s.Summary, s.Playbook, strings.Join(s.Files, ", "))
		}
	}
	b.WriteString("\nWhere the service runs, it needs this environment (put it in `.env.example` or the app's existing config, never real values for the key):\n\n```\n")
	b.WriteString(instrument.EnvLines(in.Plan.Export.Env))
	b.WriteString("```\n\n")
	b.WriteString("## Plan (bronto setup app, JSON)\n\n```json\n")
	b.Write(plan)
	b.WriteString("\n```\n\n")
	b.WriteString("## Playbook: _common.md\n\n")
	b.WriteString(strings.TrimSpace(common))
	b.WriteString("\n")
	for _, n := range names {
		pb, err := playbooks.Get(n)
		if err != nil {
			return "", err
		}
		fmt.Fprintf(&b, "\n## Playbook: %s.md\n\n%s\n", n, strings.TrimSpace(pb))
	}
	return b.String(), nil
}
