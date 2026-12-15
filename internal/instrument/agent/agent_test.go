package agent

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/bronto-community/bronto-cli/internal/instrument"
)

func testPlan(steps ...instrument.Step) instrument.Plan {
	return instrument.Plan{
		SchemaVersion: instrument.SchemaVersion, RunID: "run-1", Tier: instrument.TierFull,
		Target: instrument.Target{Kind: instrument.KindApp, Location: "app"},
		Export: instrument.NewExport("https://ingestion.eu.bronto.io", "svc", "", "run-1", false),
		Steps:  steps,
	}
}

func TestBuildPrompt(t *testing.T) {
	p := testPlan(
		instrument.Step{Kind: instrument.StepAgentEdit, Playbook: "pydantic-ai", Summary: "Instrument pydantic-ai", Files: []string{"requirements.txt"}},
		instrument.Step{Kind: instrument.StepAgentEdit, Playbook: "pydantic-ai", Summary: "again"},
		instrument.Step{Kind: instrument.StepSetEnv},
	)
	got, err := BuildPrompt(PromptInput{Plan: p, Dir: "/work/app", Smoke: "./smoke.sh"})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"/work/app (your current directory)",
		"The only command you may run is `./smoke.sh`",
		"Message content capture is OFF",
		"`${BRONTO_INGEST_KEY}`",
		"OTEL_SERVICE_NAME=svc",
		`"schema_version": "bronto.instrument.plan/v1alpha1"`,
		"## Playbook: _common.md",
		"## Playbook: pydantic-ai.md",
		"Instrument pydantic-ai (playbook `pydantic-ai`, evidence: requirements.txt)",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("prompt lacks %q", want)
		}
	}
	if n := strings.Count(got, "## Playbook: pydantic-ai.md"); n != 1 {
		t.Errorf("pydantic-ai playbook included %d times, want once", n)
	}
	if strings.Contains(got, "## Playbook: langgraph.md") {
		t.Error("prompt includes a playbook the plan doesn't name")
	}
}

func TestBuildPromptNoSmoke(t *testing.T) {
	got, err := BuildPrompt(PromptInput{Plan: testPlan(instrument.Step{Kind: instrument.StepAgentEdit, Playbook: "langgraph"}), Dir: "/d"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got, "You can't run commands") || strings.Contains(got, "The only command") {
		t.Error("without a smoke command the prompt must say the agent can't run commands")
	}
}

func TestBuildPromptErrors(t *testing.T) {
	if _, err := BuildPrompt(PromptInput{Plan: testPlan(instrument.Step{Kind: instrument.StepSetEnv})}); !errors.Is(err, ErrNoPlaybook) {
		t.Errorf("no agent_edit step: err = %v, want ErrNoPlaybook", err)
	}
	if _, err := BuildPrompt(PromptInput{Plan: testPlan(instrument.Step{Kind: instrument.StepAgentEdit, Playbook: "nope"})}); !errors.Is(err, ErrNoPlaybook) {
		t.Errorf("only an unknown playbook: err = %v, want ErrNoPlaybook", err)
	}
}

// A LangGraph app lists langchain too, which has no playbook of its own:
// the prompt uses the langgraph one and says so, instead of failing.
func TestBuildPromptSkipsMissingPlaybook(t *testing.T) {
	p := testPlan(
		instrument.Step{Kind: instrument.StepAgentEdit, Playbook: "langchain", Summary: "Instrument langchain", Files: []string{"requirements.txt"}},
		instrument.Step{Kind: instrument.StepAgentEdit, Playbook: "langgraph", Summary: "Instrument langgraph", Files: []string{"requirements.txt"}},
	)
	if got := Playbooks(p); !slices.Equal(got, []string{"langgraph"}) {
		t.Errorf("Playbooks = %v, want [langgraph]", got)
	}
	got, err := BuildPrompt(PromptInput{Plan: p, Dir: "/d"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got, "## Playbook: langgraph.md") || strings.Contains(got, "## Playbook: langchain.md") {
		t.Error("prompt must include langgraph.md and no langchain.md")
	}
	if !strings.Contains(got, "no Bronto playbook for `langchain` yet") {
		t.Error("prompt must say langchain has no playbook")
	}
}

func TestClaudeArgs(t *testing.T) {
	args := ClaudeArgs(ClaudeOptions{Dir: "/private/tmp/app", Smoke: "./smoke.sh", MaxTurns: 30, MaxBudgetUSD: 2.5, Model: "sonnet"})
	joined := strings.Join(args, " ")
	for _, want := range []string{
		"-p --output-format stream-json --verbose",
		"--permission-mode dontAsk",
		"--setting-sources  ",
		"--strict-mcp-config",
		"--tools Bash,Edit,Read",
		"--allowedTools Edit(//private/tmp/app/**)",
		"--allowedTools Bash(./smoke.sh)",
		"--allowedTools Bash(./smoke.sh:*)",
		"--disallowedTools WebFetch",
		"--max-turns 30",
		"--max-budget-usd 2.5",
		"--model sonnet",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("args lack %q: %s", want, joined)
		}
	}
	if slices.Contains(args, "--bare") {
		t.Error("--bare without Bare")
	}
	if slices.Contains(args, "Bash") || strings.Contains(joined, "Bash(*") {
		t.Error("unrestricted Bash allowed")
	}

	if strings.Contains(joined, "Write") || strings.Contains(joined, "Glob") || strings.Contains(joined, "Grep") {
		t.Errorf("args name a tool --bare Claude Code doesn't have: %s", joined)
	}

	bare := ClaudeArgs(ClaudeOptions{Bare: true})
	if !slices.Contains(bare, "--bare") {
		t.Error("Bare: want --bare")
	}
	for _, a := range bare {
		if strings.HasPrefix(a, "Bash(") || a == "--max-turns" || a == "--max-budget-usd" || a == "--model" {
			t.Errorf("zero options: unexpected %q", a)
		}
	}
}

// With --bare (an API key) Claude Code offers only Bash, Edit and Read;
// both modes get that set through --tools, and the rules and the prompt
// name nothing else.
func TestToolsMatchEveryMode(t *testing.T) {
	for _, bare := range []bool{false, true} {
		args := ClaudeArgs(ClaudeOptions{Dir: "/d", Smoke: "./smoke.sh", Bare: bare})
		i := slices.Index(args, "--tools")
		if i < 0 || args[i+1] != "Bash,Edit,Read" {
			t.Errorf("bare=%v: --tools = %v, want Bash,Edit,Read", bare, args)
		}
		for j, a := range args {
			if j == 0 || args[j-1] != "--allowedTools" {
				continue
			}
			name, _, _ := strings.Cut(a, "(")
			if !slices.Contains(Tools, name) {
				t.Errorf("bare=%v: rule %q names a tool outside %v", bare, a, Tools)
			}
		}
	}
	for _, smoke := range []string{"./smoke.sh", ""} {
		got, err := BuildPrompt(PromptInput{Plan: testPlan(instrument.Step{Kind: instrument.StepAgentEdit, Playbook: "pydantic-ai"}), Dir: "/d", Smoke: smoke})
		if err != nil {
			t.Fatal(err)
		}
		for _, tool := range []string{"Write", "Glob", "Grep"} {
			if strings.Contains(got, "the "+tool+" tool") || strings.Contains(got, tool+" tools") || strings.Contains(got, ", "+tool) {
				t.Errorf("smoke=%q: prompt offers %s", smoke, tool)
			}
		}
		if !strings.Contains(got, "create a new file with Edit and an empty `old_string`") {
			t.Errorf("smoke=%q: prompt doesn't say how to create files", smoke)
		}
	}
}

func TestBuildPromptListsFiles(t *testing.T) {
	files := []string{"app/main.py", "requirements.txt"}
	for i := 0; i < maxListedFiles; i++ {
		files = append(files, "z/"+strings.Repeat("x", 3)+string(rune('a'+i%26))+".txt")
	}
	got, err := BuildPrompt(PromptInput{Plan: testPlan(instrument.Step{Kind: instrument.StepAgentEdit, Playbook: "pydantic-ai"}), Dir: "/d", Files: files})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"## Files in your directory", "- app/main.py\n", "- requirements.txt\n", "- … and 2 more\n"} {
		if !strings.Contains(got, want) {
			t.Errorf("prompt lacks %q", want)
		}
	}
	if none, _ := BuildPrompt(PromptInput{Plan: testPlan(instrument.Step{Kind: instrument.StepAgentEdit, Playbook: "pydantic-ai"}), Dir: "/d"}); strings.Contains(none, "## Files in your directory") {
		t.Error("an empty file list still gets a section")
	}
}

func TestParseStream(t *testing.T) {
	stream := `{"type":"system","subtype":"init"}
not json
{"type":"assistant","message":{"content":[{"type":"text","text":"hi"},{"type":"tool_use","name":"Edit","input":{"file_path":"/w/main.py"}}]}}
{"type":"assistant","message":{"content":[{"type":"tool_use","name":"Bash","input":{"command":"./smoke.sh"}}]}}
{"type":"result","subtype":"success","is_error":false,"num_turns":7,"total_cost_usd":0.42,"result":"done","permission_denials":[{"tool_name":"WebFetch"}],"usage":{"input_tokens":10,"output_tokens":20,"cache_read_input_tokens":30,"cache_creation_input_tokens":40}}
`
	var progress bytes.Buffer
	res, err := ParseStream(strings.NewReader(stream), &progress)
	if err != nil {
		t.Fatal(err)
	}
	want := Result{Subtype: "success", Turns: 7, CostUSD: 0.42, InputTokens: 10, OutputTokens: 20, CacheReadTokens: 30, CacheCreateTokens: 40, PermissionDenials: 1, Summary: "done", ToolCalls: 2}
	if !reflect.DeepEqual(res, want) {
		t.Errorf("result = %+v, want %+v", res, want)
	}
	if got := progress.String(); got != "  agent: tries Edit /w/main.py\n  agent: tries Bash ./smoke.sh\n" {
		t.Errorf("progress = %q", got)
	}
	if _, err := ParseStream(strings.NewReader(`{"type":"system"}`), nil); err == nil {
		t.Error("no result event: want an error")
	}
}

func TestAgentEnv(t *testing.T) {
	got := AgentEnv([]string{"PATH=/bin", "BRONTO_API_KEY=k", "BRONTO_INGEST_KEY=i", "BRONTO_IT_MGMT_KEY=m", "OTEL_EXPORTER_OTLP_ENDPOINT=x", "ANTHROPIC_API_KEY=a", "HOME=/h"})
	if want := []string{"PATH=/bin", "ANTHROPIC_API_KEY=a", "HOME=/h"}; !slices.Equal(got, want) {
		t.Errorf("AgentEnv = %v, want %v", got, want)
	}
}

func TestEditRulesUseResolvedPath(t *testing.T) {
	root := t.TempDir()
	real := filepath.Join(root, "real")
	if err := os.Mkdir(real, 0o750); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "link")
	if err := os.Symlink(real, link); err != nil {
		t.Skip("symlinks unavailable:", err)
	}
	dir, err := ResolveDir(link)
	if err != nil {
		t.Fatal(err)
	}
	want, _ := filepath.EvalSymlinks(real)
	if dir != want {
		t.Fatalf("ResolveDir = %q, want %q", dir, want)
	}
	tools := AllowedTools(dir, "./smoke.sh")
	w := "Edit(/" + want + "/**)"
	if !slices.Contains(tools, w) {
		t.Errorf("tools lack %q: %v", w, tools)
	}
	if !strings.HasPrefix(w, "Edit(//") {
		t.Errorf("rule %q lacks the // anchor", w)
	}
	for _, bad := range tools {
		if strings.Contains(bad, "./**") || strings.Contains(bad, root+"/link") {
			t.Errorf("rule %q is relative or unresolved", bad)
		}
	}
}

func TestParseStreamDenials(t *testing.T) {
	stream := `{"type":"assistant","message":{"content":[{"type":"tool_use","id":"t1","name":"Write","input":{"file_path":"/private/tmp/app/otel.py"}}]}}
{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"t1","is_error":true,"content":"Claude requested permissions to write to /private/tmp/app/otel.py, but you haven't granted it yet."}]}}
{"type":"assistant","message":{"content":[{"type":"tool_use","id":"t2","name":"Edit","input":{"file_path":"/private/tmp/app/main.py"}}]}}
{"type":"result","subtype":"success","is_error":false,"num_turns":3,"result":"I could not write files.","permission_denials":[{"tool_name":"Write","tool_use_id":"t1","tool_input":{"file_path":"/private/tmp/app/otel.py"}},{"tool_name":"Edit","tool_use_id":"t2","tool_input":{"file_path":"/private/tmp/app/main.py"}},{"tool_name":"WebFetch","tool_use_id":"t3","tool_input":{}}]}
`
	res, err := ParseStream(strings.NewReader(stream), nil)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"Edit /private/tmp/app/main.py", "Write /private/tmp/app/otel.py"}
	if !reflect.DeepEqual(res.DeniedEdits, want) {
		t.Errorf("DeniedEdits = %v, want %v", res.DeniedEdits, want)
	}
	if res.PermissionDenials != 3 {
		t.Errorf("PermissionDenials = %d, want 3", res.PermissionDenials)
	}
}

func TestSnapshotChangedFiles(t *testing.T) {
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
	write("main.py", "a")
	write("keep.py", "k")
	write(".git/HEAD", "x")
	before, err := Snapshot(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got := ChangedFiles(before, before); len(got) != 0 {
		t.Errorf("no change: got %v", got)
	}
	write("main.py", "b")
	write("otel.py", "n")
	write(".git/HEAD", "y")
	after, _ := Snapshot(dir)
	if got, want := ChangedFiles(before, after), []string{"main.py", "otel.py"}; !reflect.DeepEqual(got, want) {
		t.Errorf("ChangedFiles = %v, want %v", got, want)
	}
}
