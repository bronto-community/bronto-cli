package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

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
		"You can't run the smoke command `./smoke.sh`",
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
	args := ClaudeArgs(ClaudeOptions{Dir: "/private/tmp/app", ReadDirs: []string{"/private/tmp", "/cache/skills/otel-python"}, MaxTurns: 30, MaxBudgetUSD: 2.5, Model: "sonnet"})
	joined := strings.Join(args, " ")
	for _, want := range []string{
		"-p --output-format stream-json --verbose",
		"--permission-mode dontAsk",
		"--setting-sources  ",
		"--strict-mcp-config",
		"--tools Bash,Edit,Read",
		"--allowedTools Read(//private/tmp/app/**)",
		"--allowedTools Read(//private/tmp/**)",
		"--allowedTools Read(//cache/skills/otel-python/**)",
		"--allowedTools Edit(//private/tmp/app/**)",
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
	// No unrestricted Read or Bash, and never the smoke command: the
	// agent could edit the script, then run it.
	if slices.Contains(args, "Bash") || slices.Contains(args, "Read") || strings.Contains(joined, "Bash(") {
		t.Errorf("unrestricted Read, or a command allowed: %s", joined)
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
		args := ClaudeArgs(ClaudeOptions{Dir: "/d", Commands: []string{"go mod tidy"}, Bare: bare})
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
	got := AgentEnv([]string{"PATH=/bin", "BRONTO_API_KEY=k", "BRONTO_INGEST_KEY=i", "BRONTO_IT_MGMT_KEY=m", "OTEL_EXPORTER_OTLP_ENDPOINT=x", "ANTHROPIC_API_KEY=a", "HOME=/h", "PYTHONDONTWRITEBYTECODE="})
	if want := []string{"PATH=/bin", "ANTHROPIC_API_KEY=a", "HOME=/h", "PYTHONDONTWRITEBYTECODE=1"}; !slices.Equal(got, want) {
		t.Errorf("AgentEnv = %v, want %v", got, want)
	}
}

// Bytecode a run wrote into the tree goes; a __pycache__ that was there
// before stays, and so do the ones in a virtualenv.
func TestRemoveNewPyCacheDirs(t *testing.T) {
	dir := t.TempDir()
	write := func(rel string) {
		t.Helper()
		p := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("old/__pycache__/a.cpython-313.pyc")
	before, err := PyCacheDirs(dir)
	if err != nil {
		t.Fatal(err)
	}
	write("app/__pycache__/telemetry.cpython-313.pyc")
	write("__pycache__/main.cpython-313.pyc")
	write(".venv/lib/__pycache__/x.pyc")
	write("old/__pycache__/b.cpython-313.pyc")
	removed, err := RemoveNewPyCacheDirs(dir, before)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"__pycache__", "app/__pycache__"}; !slices.Equal(removed, want) {
		t.Errorf("removed %v, want %v", removed, want)
	}
	for rel, want := range map[string]bool{"app/__pycache__": false, "__pycache__": false, "old/__pycache__/b.cpython-313.pyc": true, ".venv/lib/__pycache__/x.pyc": true, "app": true} {
		if _, err := os.Stat(filepath.Join(dir, filepath.FromSlash(rel))); (err == nil) != want {
			t.Errorf("%s exists = %v, want %v", rel, err == nil, want)
		}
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
	tools := AllowedTools(dir)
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

func TestParseStreamEvents(t *testing.T) {
	stream := `{"type":"assistant","message":{"content":[{"type":"tool_use","id":"1","name":"Read","input":{"file_path":"/w/agent.py"}}]}}
{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"1","content":"..."}]}}
{"type":"assistant","message":{"content":[{"type":"tool_use","id":"2","name":"Edit","input":{"file_path":"/w/telemetry.py","old_string":"","new_string":"a\nb\nc\n"}}]}}
{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"2","content":"ok"}]}}
{"type":"assistant","message":{"content":[{"type":"tool_use","id":"3","name":"Edit","input":{"file_path":"/w/agent.py","old_string":"import x\nrun()\n","new_string":"import x\nimport telemetry\nsetup()\nrun()\n"}}]}}
{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"3","content":"ok"}]}}
{"type":"assistant","message":{"content":[{"type":"tool_use","id":"4","name":"Edit","input":{"file_path":"/etc/x","old_string":"a","new_string":"b"}}]}}
{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"4","is_error":true,"content":"permission denied"}]}}
{"type":"result","subtype":"success"}
`
	var got []Event
	var progress bytes.Buffer
	if _, err := parseStream(strings.NewReader(stream), &progress, func(e Event) { got = append(got, e) }); err != nil {
		t.Fatal(err)
	}
	want := []Event{
		{Kind: EventTool, Tool: "Read", Detail: "/w/agent.py"},
		{Kind: EventToolDone, Tool: "Read", Detail: "/w/agent.py"},
		{Kind: EventTool, Tool: "Edit", Detail: "/w/telemetry.py"},
		{Kind: EventEdit, Tool: "Edit", Detail: "/w/telemetry.py", Path: "/w/telemetry.py", Created: true, Added: 3},
		{Kind: EventToolDone, Tool: "Edit", Detail: "/w/telemetry.py"},
		{Kind: EventTool, Tool: "Edit", Detail: "/w/agent.py"},
		{Kind: EventEdit, Tool: "Edit", Detail: "/w/agent.py", Path: "/w/agent.py", Added: 2},
		{Kind: EventToolDone, Tool: "Edit", Detail: "/w/agent.py"},
		{Kind: EventTool, Tool: "Edit", Detail: "/etc/x"},
		{Kind: EventToolDone, Tool: "Edit", Detail: "/etc/x", Failed: true},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("events:\n%+v\nwant:\n%+v", got, want)
	}
	// The progress lines stay as they were.
	if !strings.HasPrefix(progress.String(), "  agent: tries Read /w/agent.py\n  agent: tries Edit /w/telemetry.py\n") {
		t.Errorf("progress = %q", progress.String())
	}
}

func TestLineDelta(t *testing.T) {
	for _, tc := range []struct {
		old, new     string
		added, remov int
	}{
		{"", "a\nb\n", 2, 0},
		{"a\nb\nc", "a\nB\nc", 1, 1},
		{"a\nb", "a\nb\nc\nd", 2, 0},
		{"x", "", 0, 1},
	} {
		if a, r := lineDelta(tc.old, tc.new); a != tc.added || r != tc.remov {
			t.Errorf("lineDelta(%q, %q) = +%d −%d", tc.old, tc.new, a, r)
		}
	}
}

func TestRunClaudeDoesNotWaitForLeftoverProcesses(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "claude")
	script := "#!/bin/sh\nsleep 30 &\necho '{\"type\":\"result\",\"subtype\":\"success\",\"num_turns\":1}'\n"
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil { // #nosec G306 -- a test executable
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	start := time.Now()
	res, err := RunClaude(context.Background(), ClaudeOptions{Binary: "claude", Dir: dir}, "go", nil, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if res.Subtype != "success" {
		t.Errorf("result not parsed: %+v", res)
	}
	if d := time.Since(start); d > 10*time.Second {
		t.Errorf("RunClaude took %s with a background process left running", d)
	}
}

func TestParseStreamWriteOverExistingFileIsAModification(t *testing.T) {
	dir := t.TempDir()
	old := filepath.Join(dir, "old.py")
	if err := os.WriteFile(old, []byte("x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	fresh := filepath.Join(dir, "new.py")
	stream := `{"type":"assistant","message":{"content":[{"type":"tool_use","id":"1","name":"Write","input":{"file_path":"` + old + `","content":"a\nb\n"}}]}}
{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"1","content":"ok"}]}}
{"type":"assistant","message":{"content":[{"type":"tool_use","id":"2","name":"Write","input":{"file_path":"` + fresh + `","content":"a\nb\n"}}]}}
{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"2","content":"ok"}]}}
{"type":"result","subtype":"success"}
`
	created := map[string]bool{}
	if _, err := parseStream(strings.NewReader(stream), nil, func(e Event) {
		if e.Kind == EventEdit {
			created[filepath.Base(e.Path)] = e.Created
		}
	}); err != nil {
		t.Fatal(err)
	}
	if created["old.py"] || !created["new.py"] {
		t.Errorf("Created = %v, want old.py false and new.py true", created)
	}
}

// An agent following an OpenTelemetry skill may fetch from the allowlist
// only, and run the check's build commands exactly; --bare offers no
// WebFetch, so it gets none.
func TestClaudeArgsWebAndCommands(t *testing.T) {
	args := ClaudeArgs(ClaudeOptions{Dir: "/d", Commands: []string{"go mod tidy", "go build -o /dev/null ./..."}, WebDomains: WebDomains, WebFetchGuard: "'/usr/bin/bronto' setup webfetch-guard"})
	joined := strings.Join(args, " ")
	for _, want := range []string{
		"--tools Bash,Edit,Read,WebFetch",
		"--allowedTools Bash(go mod tidy)",
		"--allowedTools Bash(go build -o /dev/null ./...)",
		"--allowedTools WebFetch(domain:pypi.org)",
		"--allowedTools WebFetch(domain:raw.githubusercontent.com)",
		"--disallowedTools WebSearch",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("args lack %q: %s", want, joined)
		}
	}
	if strings.Contains(joined, "--disallowedTools WebFetch") || slices.Contains(args, "WebFetch") || strings.Contains(joined, "Bash(go mod tidy:*)") {
		t.Errorf("WebFetch unrestricted, denied, or a command widened: %s", joined)
	}
	for i, a := range args {
		if i > 0 && args[i-1] == "--allowedTools" && strings.HasPrefix(a, "WebFetch(") {
			d := strings.TrimSuffix(strings.TrimPrefix(a, "WebFetch(domain:"), ")")
			if !slices.Contains(WebDomains, d) {
				t.Errorf("rule %q isn't on the allowlist", a)
			}
		}
	}
	// Claude Code's pre-approved documentation hosts pass the allow rules
	// by: the guard hook refuses every host but the allowlist.
	i := slices.Index(args, "--settings")
	if i < 0 {
		t.Fatalf("no --settings with the WebFetch guard: %s", joined)
	}
	var settings struct {
		Hooks struct {
			PreToolUse []struct {
				Matcher string `json:"matcher"`
				Hooks   []struct{ Type, Command string }
			}
		}
	}
	if err := json.Unmarshal([]byte(args[i+1]), &settings); err != nil {
		t.Fatal(err)
	}
	if h := settings.Hooks.PreToolUse; len(h) != 1 || h[0].Matcher != "WebFetch" || len(h[0].Hooks) != 1 ||
		h[0].Hooks[0].Command != "'/usr/bin/bronto' setup webfetch-guard "+strings.Join(WebDomains, " ") {
		t.Errorf("guard hook = %+v", h)
	}
	for name, o := range map[string]ClaudeOptions{
		"bare":     {Dir: "/d", Bare: true, WebDomains: WebDomains, WebFetchGuard: "g"},
		"no guard": {Dir: "/d", WebDomains: WebDomains},
	} {
		got := strings.Join(ClaudeArgs(o), " ")
		if strings.Contains(got, "WebFetch(") || !strings.Contains(got, "--tools Bash,Edit,Read ") || !strings.Contains(got, "--disallowedTools WebFetch") || strings.Contains(got, "--settings") {
			t.Errorf("%s: %s", name, got)
		}
	}
}

// The agent may run the smoke command only as its pinned copy, outside
// the directory its edit rules cover: never the script it can edit.
func TestClaudeArgsPinnedSmoke(t *testing.T) {
	args := ClaudeArgs(ClaudeOptions{Dir: "/work/app", Smoke: "/tmp/bronto-smoke-1/app/smoke.sh"})
	var bash []string
	for i, a := range args {
		if i > 0 && args[i-1] == "--allowedTools" && strings.HasPrefix(a, "Bash(") {
			bash = append(bash, a)
		}
	}
	if !slices.Equal(bash, []string{"Bash(/tmp/bronto-smoke-1/app/smoke.sh)"}) {
		t.Errorf("Bash rules = %v", bash)
	}
	if strings.HasPrefix("/tmp/bronto-smoke-1/app/smoke.sh", "/work/app/") {
		t.Error("the pinned copy is under the editable directory")
	}
}

func TestWebFetchAllowed(t *testing.T) {
	hosts := []string{"pypi.org", "github.com"}
	for in, want := range map[string]bool{
		`{"tool_name":"WebFetch","tool_input":{"url":"https://pypi.org/pypi/flask/json"}}`:  true,
		`{"tool_name":"WebFetch","tool_input":{"url":"https://PyPI.org./simple"}}`:          true,
		`{"tool_name":"WebFetch","tool_input":{"url":"https://docs.python.org/3/"}}`:        false,
		`{"tool_name":"WebFetch","tool_input":{"url":"https://evil.pypi.org.example/"}}`:    false,
		`{"tool_name":"WebFetch","tool_input":{"url":"https://github.com@evil.example/x"}}`: false,
		`{"tool_name":"WebFetch","tool_input":{"url":"not a url"}}`:                         false,
		`not json`: false,
	} {
		if got, why := WebFetchAllowed(strings.NewReader(in), hosts); got != want {
			t.Errorf("%s: allowed = %v (%s), want %v", in, got, why, want)
		}
	}
}

// The prompt for a base-only plan: the skill to read first, no GenAI
// content rule, and the commands it may run.
func TestBuildSkillPrompt(t *testing.T) {
	sk := &instrument.SkillRef{Name: "otel-java", Language: "java"}
	in := PromptInput{Plan: testPlan(instrument.Step{Kind: instrument.StepAgentEdit, Skill: sk, Summary: "Set up OpenTelemetry"}), Dir: "/d"}
	got, err := BuildPrompt(in)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"sends traces, metrics and logs to Bronto", "`otel-java` (java): not downloaded", "You can't run commands", "You can't fetch anything from the web", "## Playbook: _common.md"} {
		if !strings.Contains(got, want) {
			t.Errorf("prompt lacks %q", want)
		}
	}
	for _, bad := range []string{"Message content capture", "one agent run arrives", "examples/instrument/"} {
		if strings.Contains(got, bad) {
			t.Errorf("base-only prompt has %q", bad)
		}
	}
	if GenAISteps(in.Plan) || len(Skills(in.Plan)) != 1 || len(Playbooks(in.Plan)) != 0 {
		t.Errorf("GenAISteps %v, Skills %v", GenAISteps(in.Plan), Skills(in.Plan))
	}
}
