// Package agent is the full-tier runner of bronto setup app: it turns a
// plan and the embedded playbooks into a prompt and hands it to a headless
// coding agent (Claude Code) with a narrow set of tools.
package agent

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/bronto-community/bronto-cli/internal/instrument"
	"github.com/bronto-community/bronto-cli/internal/instrument/canitrace"
	"github.com/bronto-community/bronto-cli/internal/instrument/ollygarden"
	"github.com/bronto-community/bronto-cli/internal/instrument/playbooks"
)

// PromptInput is what a prompt is built from.
type PromptInput struct {
	Plan instrument.Plan
	// Dir is the absolute target directory the agent works in.
	Dir string
	// Smoke is the command bronto runs once after the agent, in a copy of
	// the app (against a mock LLM for an AI app).
	Smoke string
	// SmokePinned is the copy of the smoke command the agent may run
	// itself: the script pinned outside the directory before the agent
	// started, so its edits can't change what runs. Empty: it can't run it.
	SmokePinned string
	// Files are the target's files, relative to Dir. The agent has no
	// search tools, so the prompt lists them.
	Files []string
	// Recipes resolves the canitrace recipes the plan's steps name. Steps
	// with a recipe need it; without any, the prompt has no recipe section.
	Recipes *canitrace.Catalog
	// Skills are the downloaded OpenTelemetry skills the plan's base steps
	// name, by skill name. A skill missing here is named without files.
	Skills map[string]ollygarden.Skill
	// Commands are the commands the agent may run (Go's go mod tidy and
	// build), each exactly.
	Commands []string
	// WebDomains are the hosts the agent may fetch from with WebFetch.
	WebDomains []string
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

// Skills returns the OpenTelemetry skills a plan's base agent_edit steps
// name, in step order, without duplicates.
func Skills(p instrument.Plan) []instrument.SkillRef {
	seen := map[string]bool{}
	var out []instrument.SkillRef
	for _, s := range p.Steps {
		if s.Kind != instrument.StepAgentEdit || s.Skill == nil || seen[s.Skill.Name] {
			continue
		}
		seen[s.Skill.Name] = true
		out = append(out, *s.Skill)
	}
	return out
}

// SkillNames are the names of Skills(p).
func SkillNames(p instrument.Plan) []string {
	skills := Skills(p)
	out := make([]string, 0, len(skills))
	for _, s := range skills {
		out = append(out, s.Name)
	}
	return out
}

// GenAISteps reports whether the plan has agent_edit steps for GenAI code
// (any but the base layer's).
func GenAISteps(p instrument.Plan) bool {
	for _, s := range p.Steps {
		if s.Kind == instrument.StepAgentEdit && s.Skill == nil {
			return true
		}
	}
	return false
}

// ErrNoPlaybook means the plan has no full-tier step a playbook or an
// OpenTelemetry skill covers.
var ErrNoPlaybook = errors.New("the plan has no full-tier step with a playbook")

// BuildPrompt is the prompt for the coding agent: rules, the plan as JSON,
// the steps it owns, then _common.md and each framework playbook. A plan
// with base steps (an OpenTelemetry skill for the app's language) gets the
// base layer first, with the skills' files to read; GenAI goes on top.
func BuildPrompt(in PromptInput) (string, error) {
	names := Playbooks(in.Plan)
	skills := Skills(in.Plan)
	if len(names) == 0 && len(skills) == 0 {
		return "", ErrNoPlaybook
	}
	if len(skills) > 0 {
		return buildSkillPrompt(in, names, skills)
	}
	recipes, err := stepRecipes(in.Plan, in.Recipes)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	fmt.Fprintf(&b, "You are instrumenting the application in %s (your current directory) with OpenTelemetry so that one agent run arrives in Bronto as one trace: the agent loop, each LLM call and each tool call, with GenAI semantic-convention attributes, plus logs linked to spans.\n\n", in.Dir)
	b.WriteString("## Rules\n\n")
	b.WriteString("- Follow the playbooks below. `_common.md` holds the Bronto export rules; the framework playbook says what to change.\n")
	if len(recipes) > 0 {
		b.WriteString(recipeRule)
	}
	b.WriteString("- Edit only files inside your current directory. Keep the diff to telemetry setup, pinned dependencies in the project's own manifest, and env documentation. Don't change what the application does.\n")
	b.WriteString(keyRule)
	writeContentRule(&b, in.Plan.CaptureContent)
	writeRunRules(&b, in, true)
	writeToolsRule(&b, in, nil)
	b.WriteString("- Don't run bronto, git or package managers, and don't search Bronto. After you finish, bronto runs the app once with Bronto export and a run id and checks the telemetry itself.\n")
	b.WriteString(examplesRule)
	b.WriteString("- When you're done, reply with a short summary: files changed, packages added, and anything the person should know (caveats from the playbook such as duplicate client spans).\n\n")
	writeFileList(&b, in.Files)
	b.WriteString("## Your steps\n\n")
	for _, s := range in.Plan.Steps {
		if s.Kind == instrument.StepAgentEdit {
			writeGenAIStep(&b, s)
		}
	}
	if err := writeTail(&b, in, recipes, names); err != nil {
		return "", err
	}
	return b.String(), nil
}

// The rules both kinds of prompt share.
const (
	recipeRule   = "- A canitrace recipe below gives measured package versions and set-up code for the framework or SDK. Where its versions differ from the playbook's, use the recipe's. The playbook still governs the Bronto export wiring and the agent-tree checks (agent and tool-call spans), which the recipe doesn't cover.\n"
	keyRule      = "- Never write an API key into any file. Refer to the ingestion key only as `" + instrument.KeyPlaceholderShell + "`.\n"
	examplesRule = "- The playbooks point at reference files under `examples/instrument/`. Those aren't available here; the playbook text is enough.\n"
)

func writeContentRule(b *strings.Builder, capture bool) {
	fmt.Fprintf(b, "- Message content capture is %s.\n", map[bool]string{true: "ON: the person agreed to send prompts and completions", false: "OFF: don't capture prompts, completions or tool arguments"}[capture])
}

// runnable are the commands the agent may run: Commands and the pinned
// smoke command.
func runnable(in PromptInput) []string {
	cmds := append([]string{}, in.Commands...)
	if in.SmokePinned != "" {
		cmds = append(cmds, in.SmokePinned)
	}
	return cmds
}

// writeRunRules says what the agent may run (Commands, the pinned smoke
// command) and what bronto runs after it: the smoke command, or the check
// run.
func writeRunRules(b *strings.Builder, in PromptInput, genai bool) {
	if cmds := runnable(in); len(cmds) > 0 {
		fmt.Fprintf(b, "- The only commands you may run are %s, each exactly as written. Run them after your change and fix what they report. Telemetry export isn't configured in your runs, so export errors in their output are expected and fine. Any other shell command is denied, and a denial doesn't stop these from working: look at files with the Read tool and change them with the Edit tool, never the shell.\n", codeList(cmds))
	} else {
		b.WriteString("- You can't run commands.\n")
	}
	mock := ""
	if genai {
		mock = " against a local mock LLM (no model tokens)"
	}
	switch {
	case in.Smoke != "" && in.SmokePinned != "":
		fmt.Fprintf(b, "- `%s` is the app's smoke command `%s`, copied before you started to a place you can't edit, so it runs as it was: it installs the manifest's dependencies and runs the app once%s. Run it after your change to check the app still starts and finishes. Changing the original smoke script doesn't change what it runs. After you finish, bronto runs `%s` once, in a temporary copy of the app, with Bronto export and a run id, and the setup fails when it fails.\n", in.SmokePinned, in.Smoke, mock, in.Smoke)
	case in.Smoke != "":
		if mock != "" {
			mock = "," + mock + ","
		}
		fmt.Fprintf(b, "- You can't run the smoke command `%s`. After you finish, bronto runs it once, in a temporary copy of the app%s, with Bronto export and a run id, and the setup fails when it fails. It installs the manifest's dependencies and runs the app, so pin versions that resolve together and keep the app starting and finishing as before.\n", in.Smoke, mock)
	case len(in.Commands) > 0:
		b.WriteString("- After you finish, bronto runs the same check in a temporary copy of the app, and the setup fails when it fails.\n")
	default:
		b.WriteString("- After you finish, bronto checks that the app still builds or starts where it can (installing the dependencies first, in a temporary copy), so pin versions that resolve together.\n")
	}
	if locks := lockfiles(in.Files); len(locks) > 0 {
		fmt.Fprintf(b, "- Add dependencies to the manifest only, never by hand to %s: after you finish, bronto updates the lock file for the manifests you changed.\n", codeList(locks))
	}
}

// LockFiles are the lock files bronto updates after the agent, by the
// manifest they lock: the agent can't run the package manager that
// writes them.
var LockFiles = map[string]string{"package.json": "package-lock.json", "Gemfile": "Gemfile.lock"}

// lockfiles are the lock files among files (base names, sorted, once).
func lockfiles(files []string) []string {
	var out []string
	for _, f := range files {
		base := path.Base(filepath.ToSlash(f))
		for _, lock := range LockFiles {
			if base == lock && !slices.Contains(out, lock) {
				out = append(out, lock)
			}
		}
	}
	sort.Strings(out)
	return out
}

// writeToolsRule lists the agent's tools.
func writeToolsRule(b *strings.Builder, in PromptInput, web []string) {
	tools := []string{"Read", "Edit"}
	if len(runnable(in)) > 0 {
		tools = append(tools, "Bash (for the commands above)")
	}
	if len(web) > 0 {
		tools = append(tools, "WebFetch (for the hosts above)")
	}
	fmt.Fprintf(b, "- Your tools are %s. There is no Write tool: create a new file with Edit and an empty `old_string`. There are no search tools: the files are listed below.\n", andList(tools))
}

// writeFileList lists the target's files: the agent has no search tools.
func writeFileList(b *strings.Builder, files []string) {
	if len(files) == 0 {
		return
	}
	b.WriteString("## Files in your directory\n\n")
	for i, f := range files {
		if i == maxListedFiles {
			fmt.Fprintf(b, "- … and %d more\n", len(files)-maxListedFiles)
			break
		}
		fmt.Fprintf(b, "- %s\n", f)
	}
	b.WriteString("\n")
}

// writeGenAIStep is a GenAI agent_edit step in the step list.
func writeGenAIStep(b *strings.Builder, s instrument.Step) {
	recipe := ""
	if s.Recipe != nil {
		recipe = ", canitrace recipe `" + s.Recipe.Subject + "`"
	}
	if hasPlaybook(s.Playbook) {
		fmt.Fprintf(b, "- %s (playbook `%s`%s, evidence: %s)\n", s.Summary, s.Playbook, recipe, strings.Join(s.Files, ", "))
	} else {
		fmt.Fprintf(b, "- %s (no Bronto playbook for `%s` yet: when another playbook below covers it, as LangGraph's covers LangChain, follow that one; otherwise follow `_common.md`%s. Evidence: %s)\n", s.Summary, s.Playbook, recipe, strings.Join(s.Files, ", "))
	}
}

// writeTail is the end of a prompt: the Bronto environment, the recipes,
// the plan, _common.md and the framework playbooks.
func writeTail(b *strings.Builder, in PromptInput, recipes []stepRecipe, names []string) error {
	common, err := playbooks.Get(playbooks.CommonName)
	if err != nil {
		return err
	}
	var planJSON bytes.Buffer
	enc := json.NewEncoder(&planJSON)
	enc.SetEscapeHTML(false) // version ranges hold < and >
	enc.SetIndent("", "  ")
	if err := enc.Encode(in.Plan); err != nil {
		return err
	}
	b.WriteString("\nWhere the service runs, it needs this environment (put it in `.env.example` or the app's existing config, never real values for the key):\n\n```\n")
	b.WriteString(instrument.EnvLines(in.Plan.Export.Env))
	b.WriteString("```\n\n")
	for _, r := range recipes {
		writeRecipe(b, r, in.Plan.CaptureContent)
	}
	b.WriteString("## Plan (bronto setup app, JSON)\n\n```json\n")
	b.Write(bytes.TrimRight(planJSON.Bytes(), "\n"))
	b.WriteString("\n```\n\n")
	b.WriteString("## Playbook: _common.md\n\n")
	b.WriteString(strings.TrimSpace(common))
	b.WriteString("\n")
	for _, n := range names {
		pb, err := playbooks.Get(n)
		if err != nil {
			return err
		}
		fmt.Fprintf(b, "\n## Playbook: %s.md\n\n%s\n", n, strings.TrimSpace(pb))
	}
	return nil
}

// stepRecipe is a recipe an agent_edit step follows, resolved.
type stepRecipe struct {
	ref    canitrace.Ref
	doc    *canitrace.Document
	recipe *canitrace.Recipe
}

// stepRecipes resolves the recipes of the plan's agent_edit steps, in step
// order, without duplicates.
func stepRecipes(p instrument.Plan, cat *canitrace.Catalog) ([]stepRecipe, error) {
	seen := map[canitrace.Ref]bool{}
	var out []stepRecipe
	for _, s := range p.Steps {
		if s.Kind != instrument.StepAgentEdit || s.Recipe == nil || seen[*s.Recipe] {
			continue
		}
		seen[*s.Recipe] = true
		doc, r, err := cat.Resolve(*s.Recipe)
		if err != nil {
			return nil, err
		}
		out = append(out, stepRecipe{ref: *s.Recipe, doc: doc, recipe: r})
	}
	return out, nil
}

// writeRecipe is a step's canitrace recipe as a prompt section.
func writeRecipe(b *strings.Builder, sr stepRecipe, capture bool) {
	ref, r := sr.ref, sr.recipe
	fmt.Fprintf(b, "## canitrace recipe: %s (`%s`)\n\n", sr.doc.Subject.Title, ref.Subject)
	fmt.Fprintf(b, "canitrace, a vendor-neutral project, measured this setup for `%s` %s (taken to fit %s; if the project's version is outside that, say so in your summary)", ref.Package.Name, ref.Package.Version, ref.Range)
	if ref.Hint != "" {
		fmt.Fprintf(b, ", measured as: %s", strings.TrimSuffix(ref.Hint, "."))
	}
	fmt.Fprintf(b, ". Layer %s (%s), runs in the process, %d%% of the scored checks; rubric %s, measured %s.", r.Layer, r.Title, r.Standing.Percent, ref.Rubric, r.Measured)
	if canitrace.RubricSingleCallOnly(ref.Rubric) {
		b.WriteString(" It measures single LLM calls only, not agent loops or tool calls: the framework playbook's agent-tree checks still apply.\n\n")
	} else {
		b.WriteString("\n\n")
	}
	if r.Expect.Summary != "" {
		fmt.Fprintf(b, "Measured result: %s\n\n", r.Expect.Summary)
	}

	var pins, app []string
	for _, p := range r.Install.Packages {
		pin := "`" + p.Pin(r.Install.Ecosystem) + "`"
		if p.PreRelease {
			pin += " (pre-release)"
		}
		if p.Transitive {
			pin += " (a dependency of the others; pin it anyway, the measurement used this version)"
		}
		if p.Role == canitrace.PackageApp {
			app = append(app, pin)
		} else {
			pins = append(pins, pin)
		}
	}
	if len(pins) > 0 {
		b.WriteString("Pin these exact versions in the project's manifest (don't run an install command; the smoke command installs the manifest):\n\n")
		for _, p := range pins {
			fmt.Fprintf(b, "- %s\n", p)
		}
		b.WriteString("\n")
		if r.Install.Command != "" {
			fmt.Fprintf(b, "The measured install command, for reference: `%s`\n\n", r.Install.Command)
		}
	}
	if len(app) > 0 {
		fmt.Fprintf(b, "The measured application also had %s. Don't add these; they show what the measurement used.\n\n", strings.Join(app, ", "))
	}

	var env []string
	for _, e := range r.Env {
		if e.Origin == "wiring" || e.Value == nil {
			continue // the export endpoint and service name: the Bronto environment above has them
		}
		line := "`" + e.Name + "=" + *e.Value + "`"
		if e.Substitute {
			line = "`" + e.Name + "` (the project's own value; measured with `" + *e.Value + "`)"
		}
		if e.Note != "" {
			line += ": " + e.Note
		}
		env = append(env, line)
	}
	if len(env) > 0 {
		b.WriteString("Environment the recipe sets, next to the Bronto environment above (which wins for the export endpoint, headers and service name):\n\n")
		for _, l := range env {
			fmt.Fprintf(b, "- %s\n", l)
		}
		b.WriteString("\n")
	}

	bs := r.Bootstrap
	switch {
	case bs.Needed:
		fmt.Fprintf(b, "Set-up file `%s` (%s). %s As measured:\n\n````%s\n%s\n````\n\n", bs.File, bs.Language, strings.TrimSpace(bs.Place), bs.Language, strings.TrimRight(bs.Content, "\n"))
		b.WriteString("Adapt it to the playbook's Bronto export rules (OTLP/HTTP, the key from the environment, logs bridged with trace context, shutdown on exit) and to the project's existing entry point and file layout.\n\n")
	case bs.Reason != "":
		fmt.Fprintf(b, "No set-up file: %s\n\n", strings.TrimSpace(bs.Reason))
	}
	if r.Start.Kind == "command" && r.Start.Command != "" && r.Start.Command != r.Start.Replaces {
		fmt.Fprintf(b, "Measured start command: `%s` in place of `%s`. bronto runs the app with its existing start command (the smoke command), so the setup must take effect from there: if the recipe's start command wraps the entry point, load the same setup from the entry point instead, and tell the person how the start command could change.\n\n", r.Start.Command, r.Start.Replaces)
	}

	c := r.Expect.Content
	switch {
	case c.Captured != nil && *c.Captured && capture:
		fmt.Fprintf(b, "Message content: capture is ON in this plan, so keep the recipe's `%s`.\n\n", c.Setting)
	case c.Captured != nil && *c.Captured:
		fmt.Fprintf(b, "Message content: capture is OFF in this plan. The recipe records content (`%s`); apply `%s` in its place, also in the set-up file above.\n\n", c.Setting, c.Off)
		if len(c.OffEnv) > 0 {
			b.WriteString("Also set these environment variables for content off, as configuration or documentation next to the Bronto environment (never secrets):\n\n")
			for _, e := range c.OffEnv {
				fmt.Fprintf(b, "- `%s=%s`\n", e.Name, e.Value)
			}
			b.WriteString("\n")
		}
		if len(c.OffLoses) > 0 {
			lost := make([]string, 0, len(c.OffLoses))
			for _, l := range c.OffLoses {
				if l.Title != "" {
					lost = append(lost, fmt.Sprintf("`%s` (%s)", l.Check, l.Title))
				} else {
					lost = append(lost, "`"+l.Check+"`")
				}
			}
			fmt.Fprintf(b, "With content off, these measured checks are expected to fail: %s. Pass that on to the person as a caveat (for example, token counts may be lost).\n\n", strings.Join(lost, ", "))
		}
	case c.Captured != nil && capture:
		fmt.Fprintf(b, "Message content: the recipe records none%s, but capture is ON in this plan: turn it on with the framework playbook's switch.\n\n", codeParen(c.Setting))
	case c.Captured != nil:
		fmt.Fprintf(b, "Message content: the recipe records none%s; keep it that way.\n\n", codeParen(c.Setting))
	default:
		b.WriteString("Message content: the recipe has no content setting; follow the framework playbook's switch.\n\n")
	}

	if len(r.Caveats) > 0 {
		b.WriteString("Caveats from the measurement (pass the relevant ones on to the person):\n\n")
		for _, cv := range r.Caveats {
			fmt.Fprintf(b, "- %s: %s\n", cv.Kind, cv.Text)
		}
		b.WriteString("\n")
	}
}

// codeParen is " (`s`)", or "" for an empty s.
func codeParen(s string) string {
	if s == "" {
		return ""
	}
	return " (`" + s + "`)"
}

// HasRecipes is whether a canitrace recipe covers one of the plan's GenAI
// steps.
func HasRecipes(p instrument.Plan, cat *canitrace.Catalog) bool {
	rs, err := stepRecipes(p, cat)
	return err == nil && len(rs) > 0
}

// WithoutSkills is the plan without its base steps (the OpenTelemetry
// skills): the GenAI layer alone, when the skills can't be had.
func WithoutSkills(p instrument.Plan) instrument.Plan {
	steps := make([]instrument.Step, 0, len(p.Steps))
	for _, s := range p.Steps {
		if s.Skill == nil {
			steps = append(steps, s)
		}
	}
	p.Steps = steps
	return p
}
