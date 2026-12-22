package cli

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bronto-community/bronto-cli/internal/instrument"
	"github.com/bronto-community/bronto-cli/internal/instrument/agent"
	"github.com/bronto-community/bronto-cli/internal/instrument/canitrace"
	"github.com/bronto-community/bronto-cli/internal/instrument/ollygarden"
)

func goApp(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "shop")
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{
		"go.mod":  "module example.com/shop\n\ngo 1.22\n",
		"main.go": "package main\n\nfunc main() {}\n",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// fakeAgentWrites stands in for Claude Code: it writes main.go and
// records the options and prompt it got.
func fakeAgentWrites(t *testing.T, mainGo string) (*agent.ClaudeOptions, *string) {
	t.Helper()
	old := runAgent
	t.Cleanup(func() { runAgent = old })
	var got agent.ClaudeOptions
	var prompt string
	runAgent = func(_ context.Context, o agent.ClaudeOptions, p string, _, _ io.Writer) (agent.Result, error) {
		got, prompt = o, p
		if err := os.WriteFile(filepath.Join(o.Dir, "main.go"), []byte(mainGo), 0o600); err != nil {
			return agent.Result{}, err
		}
		return agent.Result{Subtype: "success", Turns: 3, Summary: "Set up the SDK in main.go."}, nil
	}
	return &got, &prompt
}

// An app without GenAI code: the agent follows the language's
// OpenTelemetry skill, may run the build, and the check run builds it.
// Telemetry isn't a pass criterion.
func TestSetupAppAgentBaseGo(t *testing.T) {
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("go isn't on PATH")
	}
	fakeDocker(t)
	t.Setenv(instrument.IngestKeyEnv, "")
	t.Setenv("ANTHROPIC_API_KEY", "")
	t.Setenv(animationOptOutEnv, "1")
	o, prompt := fakeAgentWrites(t, "package main\n\n// telemetry set up here\nfunc main() {}\n")
	dir := goApp(t)
	out, notes, err := setupRun(t, "http://127.0.0.1:1", "", true, "setup", "app", dir, "--agent", "claude", "--yes")
	if err != nil {
		t.Fatalf("%v\n%s\n%s", err, out, notes)
	}
	build := "go build -o " + os.DevNull + " ./..."
	if !slices.Equal(o.Commands, []string{"go mod tidy", build}) || !slices.Equal(o.WebDomains, agent.WebDomains) || !strings.HasSuffix(o.WebFetchGuard, " setup webfetch-guard") {
		t.Errorf("agent options: commands %v, web %v, guard %q", o.Commands, o.WebDomains, o.WebFetchGuard)
	}
	if skill := filepath.Join(string(filepath.Separator)+"skills", "otel-go"); !slices.Contains(o.ReadDirs, skill) {
		t.Errorf("the agent may not read the skill: %v", o.ReadDirs)
	}
	for _, want := range []string{filepath.Join(string(filepath.Separator)+"skills", "otel-go", "SKILL.md"), "`go mod tidy` and `" + build + "`", "WebFetch"} {
		if !strings.Contains(*prompt, want) {
			t.Errorf("prompt lacks %q", want)
		}
	}
	for _, want := range []string{"Check run:\n✓ " + build + ": succeeded", "Telemetry (information only; bronto setup verify checks that it arrives): the check run didn't start the app",
		"Next: run the app where it runs", "bronto setup verify --service shop"} {
		if !strings.Contains(out, want) {
			t.Errorf("stdout lacks %q:\n%s", want, out)
		}
	}
	if !strings.Contains(notes, "OpenTelemetry skill otel-go") {
		t.Errorf("the plan doesn't name the skill:\n%s", notes)
	}
}

// Bytecode the agent's runs wrote into the tree (the pinned smoke script
// reaches the app through symlinks) is removed before the summary and the
// commit; the agent runs with PYTHONDONTWRITEBYTECODE=1.
func TestSetupAppAgentRemovesNewPyCache(t *testing.T) {
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("go isn't on PATH")
	}
	fakeDocker(t)
	t.Setenv(instrument.IngestKeyEnv, "")
	t.Setenv(animationOptOutEnv, "1")
	dir := goApp(t)
	kept := filepath.Join(dir, "tools", "__pycache__", "old.pyc")
	if err := os.MkdirAll(filepath.Dir(kept), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(kept, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	old := runAgent
	t.Cleanup(func() { runAgent = old })
	runAgent = func(_ context.Context, o agent.ClaudeOptions, _ string, _, _ io.Writer) (agent.Result, error) {
		if err := os.WriteFile(filepath.Join(o.Dir, "main.go"), []byte("package main\n\n// telemetry\nfunc main() {}\n"), 0o600); err != nil {
			return agent.Result{}, err
		}
		pyc := filepath.Join(o.Dir, "app", "__pycache__", "telemetry.cpython-313.pyc")
		if err := os.MkdirAll(filepath.Dir(pyc), 0o750); err != nil {
			return agent.Result{}, err
		}
		return agent.Result{Subtype: "success", Turns: 1}, os.WriteFile(pyc, []byte("bytecode"), 0o600)
	}
	if out, notes, err := setupRun(t, "http://127.0.0.1:1", "", true, "setup", "app", dir, "--agent", "claude", "--yes"); err != nil {
		t.Fatalf("%v\n%s\n%s", err, out, notes)
	}
	if _, err := os.Stat(filepath.Join(dir, "app", "__pycache__")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the agent's __pycache__ is still in the tree (stat: %v)", err)
	}
	if _, err := os.Stat(kept); err != nil {
		t.Errorf("a __pycache__ from before the agent went: %v", err)
	}
}

// A build that fails after the agent's edits fails setup (exit 1,
// check_failed); the JSON summary says which check.
func TestSetupAppAgentBaseCheckFails(t *testing.T) {
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("go isn't on PATH")
	}
	fakeDocker(t)
	t.Setenv(instrument.IngestKeyEnv, "")
	fakeAgentWrites(t, "package main\n\nfunc main() { undefined() }\n")
	out, notes, err := setupRun(t, "http://127.0.0.1:1", "", false, "setup", "app", goApp(t), "--agent", "claude", "--yes", "-o", "json")
	var se *StatusExit
	if !errors.As(err, &se) || se.Code != 1 || se.Status != "check_failed" {
		t.Fatalf("err = %v, want check_failed\n%s\n%s", err, out, notes)
	}
	var sum appAgentSummary
	if err := json.Unmarshal([]byte(out), &sum); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if len(sum.Checks) != 1 || sum.Checks[0].Status != checkFailed || sum.Checks[0].Kind != "build" || !slices.Equal(sum.Skills, []string{"otel-go"}) {
		t.Errorf("summary = %+v", sum)
	}
}

// With an ingestion key, a check run that starts the app looks for its
// telemetry, but finding none doesn't fail setup.
func TestSetupAppAgentBaseTelemetryInformational(t *testing.T) {
	fakeDocker(t)
	t.Setenv(instrument.IngestKeyEnv, "k")
	t.Setenv(animationOptOutEnv, "1")
	fakeAgentWrites(t, "package main\n\n// telemetry\nfunc main() {}\n")
	srv, _ := fakeSpanSearch(t, nil, nil)
	out, notes, err := setupRun(t, srv.URL, "", true, "setup", "app", goApp(t), "--agent", "claude", "--yes", "--smoke", "true", "--wait", "50ms")
	if err != nil {
		t.Fatalf("%v\n%s\n%s", err, out, notes)
	}
	for _, want := range []string{"✓ true: exited 0", "Telemetry (information only; bronto setup verify checks that it arrives): \nno data: service shop, since the check run"} {
		if !strings.Contains(out, want) {
			t.Errorf("stdout lacks %q:\n%s", want, out)
		}
	}
}

func TestAppChecks(t *testing.T) {
	old := checkLookPath
	t.Cleanup(func() { checkLookPath = old })
	missing := map[string]bool{}
	checkLookPath = func(name string) (string, error) {
		if missing[name] {
			return "", exec.ErrNotFound
		}
		return "/usr/bin/" + name, nil
	}
	app := func(files map[string]string) string {
		dir := t.TempDir()
		for n, c := range files {
			p := filepath.Join(dir, filepath.FromSlash(n))
			_ = os.MkdirAll(filepath.Dir(p), 0o750)
			if err := os.WriteFile(p, []byte(c), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		return dir
	}
	one := func(dir, lang, start string) appCheck {
		var starts []string
		if start != "" {
			starts = []string{start}
		}
		cs, err := appChecks(dir, []instrument.SkillRef{{Name: "x", Language: lang}}, "", starts, time.Minute)
		if err != nil || len(cs) != 1 {
			t.Fatalf("%s: %d checks, %v", lang, len(cs), err)
		}
		return cs[0]
	}
	agentCmds := func(c appCheck) []string {
		if c.notChecked != "" {
			return nil
		}
		return c.agentCommands
	}
	for _, tc := range []struct {
		name, lang, start string
		files             map[string]string
		command, not      string
		agent             []string
	}{
		{"python main", "python", "", map[string]string{"main.py": "", "requirements.txt": ""}, "in a new virtualenv: pip install -r requirements.txt && python main.py", "", nil},
		{"python procfile", "python", "", map[string]string{"Procfile": "web: gunicorn app:app\n", "pyproject.toml": ""}, "in a new virtualenv: uv pip install -r pyproject.toml && gunicorn app:app", "", nil},
		{"python django", "python", "", map[string]string{"manage.py": ""}, "in a new virtualenv: python manage.py runserver --noreload", "", nil},
		{"python --start", "python", "uvicorn api:app", map[string]string{"setup.py": ""}, "in a new virtualenv: pip install . && uvicorn api:app", "", nil},
		{"python unknown", "python", "", map[string]string{"lib.py": ""}, "", "couldn't tell how to start the app: pass --start python='<command>'", nil},
		{"node start", "typescript", "", map[string]string{"package.json": `{"scripts":{"start":"tsx src/index.ts"}}`}, "npm install --no-package-lock --no-audit --no-fund && npm start", "", nil},
		{"node main", "javascript", "", map[string]string{"package.json": `{"main":"server.js"}`, "server.js": ""}, "npm install --no-package-lock --no-audit --no-fund && node server.js", "", nil},
		{"node none", "typescript", "", map[string]string{"package.json": `{}`}, "", "couldn't tell how to start the app (no start script): pass --start node='<command>'", nil},
		{"go", "go", "", map[string]string{"go.mod": ""}, "go build -o " + os.DevNull + " ./...", "", []string{"go mod tidy", "go build -o " + os.DevNull + " ./..."}},
		{"go nested", "go", "", map[string]string{"svc/go.mod": ""}, "", "no go.mod at the top of the directory", nil},
		{"maven wrapper", "java", "", map[string]string{"pom.xml": "", "mvnw": ""}, "./mvnw -q compile", "", nil},
		{"gradle", "java", "", map[string]string{"build.gradle.kts": ""}, "gradle compileJava", "", nil},
		{"dotnet", "dotnet", "", map[string]string{"Api.csproj": ""}, "dotnet build", "", nil},
		{"dotnet sln", "dotnet", "", map[string]string{"Shop.sln": "", "Api.csproj": ""}, "dotnet build Shop.sln", "", nil},
		{"ruby", "ruby", "", map[string]string{"Gemfile": ""}, "bundle install (into the copy)", "", nil},
	} {
		c := one(app(tc.files), tc.lang, tc.start)
		if c.command != tc.command || c.notChecked != tc.not {
			t.Errorf("%s: command %q, not checked %q; want %q, %q", tc.name, c.command, c.notChecked, tc.command, tc.not)
		}
		if got := agentCmds(c); !slices.Equal(got, tc.agent) {
			t.Errorf("%s: agent commands %v, want %v", tc.name, got, tc.agent)
		}
	}

	// A missing toolchain: not checked, and nothing for the agent to run.
	missing["go"], missing["mvn"], missing["dotnet"], missing["bundle"] = true, true, true, true
	for lang, files := range map[string]map[string]string{"go": {"go.mod": ""}, "java": {"pom.xml": ""}, "dotnet": {"A.csproj": ""}, "ruby": {"Gemfile": ""}} {
		c := one(app(files), lang, "")
		if !strings.HasSuffix(c.notChecked, "isn't on PATH") || len(agentCmds(c)) > 0 {
			t.Errorf("%s: %+v", lang, c)
		}
	}

	// A smoke command replaces the language checks.
	cs, err := appChecks(app(map[string]string{"go.mod": ""}), []instrument.SkillRef{{Language: "go"}, {Language: "python"}}, "./smoke.sh", nil, time.Minute)
	if err != nil || len(cs) != 1 || cs[0].kind != "smoke" || cs[0].command != "./smoke.sh" || len(cs[0].agentCommands) > 0 {
		t.Errorf("smoke: %+v, %v", cs, err)
	}
}

// --start: a plain command only when one language is started; lang=cmd
// otherwise; never with a smoke command.
func TestAppStarts(t *testing.T) {
	py, node, gosk := instrument.SkillRef{Language: "python"}, instrument.SkillRef{Language: "typescript"}, instrument.SkillRef{Language: "go"}
	for _, tc := range []struct {
		name   string
		skills []instrument.SkillRef
		starts []string
		want   map[string]string
		err    string
	}{
		{"one language", []instrument.SkillRef{py, gosk}, []string{"gunicorn app:app"}, map[string]string{"python": "gunicorn app:app"}, ""},
		{"an env assignment isn't a language", []instrument.SkillRef{node}, []string{"PORT=3000 npm run serve"}, map[string]string{"node": "PORT=3000 npm run serve"}, ""},
		{"two languages, plain", []instrument.SkillRef{py, node}, []string{"npm run serve"}, nil, "say which"},
		{"two languages, scoped", []instrument.SkillRef{py, node}, []string{"python=gunicorn app:app", "javascript=npm run serve"}, map[string]string{"python": "gunicorn app:app", "node": "npm run serve"}, ""},
		{"nothing to start", []instrument.SkillRef{gosk}, []string{"./server"}, nil, "starts no app"},
		{"wrong language", []instrument.SkillRef{py}, []string{"node=npm start"}, nil, "starts no node app"},
		{"twice", []instrument.SkillRef{py}, []string{"a", "python=b"}, nil, "more than one"},
	} {
		got, err := appStarts(tc.skills, tc.starts)
		if tc.err != "" {
			if codeOf(err) != "usage_invalid_flags" || !strings.Contains(err.Error(), tc.err) {
				t.Errorf("%s: err = %v, want %q", tc.name, err, tc.err)
			}
			continue
		}
		if err != nil || !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: %v, %v; want %v", tc.name, got, err, tc.want)
		}
	}
	if _, err := appChecks(t.TempDir(), []instrument.SkillRef{py}, "./smoke.sh", []string{"python app.py"}, time.Minute); codeOf(err) != "usage_invalid_flags" {
		t.Errorf("--start with a smoke command: %v", err)
	}
}

// A check that fails runs again on the code from before the agent: failing
// there too, it's not checked; passing there, the agent broke it.
func TestCheckRerunsBeforeAgent(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses sh")
	}
	ui := &plainUI{app: &App{Stderr: io.Discard}}
	after, before := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(after, "state"), []byte("after"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, beforeState, want string }{
		{"broken by the agent", "ok", checkFailed},
		{"broken before", "broken", checkNotChecked},
	} {
		if err := os.WriteFile(filepath.Join(before, "state"), []byte(tc.beforeState), 0o600); err != nil {
			t.Fatal(err)
		}
		rs := runAppChecks(context.Background(), ui, after, before, []appCheck{smokeCheck(`test "$(cat state)" = ok`, time.Minute)}, nil, nil)
		if len(rs) != 1 || rs[0].Status != tc.want {
			t.Errorf("%s: %+v", tc.name, rs)
		}
		if tc.want == checkNotChecked && !strings.HasPrefix(rs[0].Detail, "failed before instrumentation too: ") {
			t.Errorf("%s: detail %q", tc.name, rs[0].Detail)
		}
	}
	// Without a copy from before, a failure is a failure.
	if rs := runAppChecks(context.Background(), ui, after, "", []appCheck{smokeCheck("false", time.Minute)}, nil, nil); rs[0].Status != checkFailed {
		t.Errorf("no pre copy: %+v", rs)
	}
}

// Ctrl-C stops the check run at once, without a failed check: the caller
// exits 130.
func TestCheckRunInterrupted(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses sh")
	}
	ui := &plainUI{app: &App{Stderr: io.Discard}}
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(300*time.Millisecond, cancel)
	begin := time.Now()
	rs := runAppChecks(ctx, ui, t.TempDir(), t.TempDir(), []appCheck{smokeCheck("sleep 30", time.Minute), smokeCheck("true", time.Minute)}, nil, nil)
	if len(rs) != 0 || time.Since(begin) > 10*time.Second {
		t.Errorf("results %+v after %s", rs, time.Since(begin))
	}
	// The copy stops too.
	if _, err := copyForCheck(ctx, t.TempDir(), t.TempDir()); !errors.Is(err, context.Canceled) {
		t.Errorf("copy after Ctrl-C: %v", err)
	}
}

// bundle install goes into the copy, never the user's gem home.
func TestRubyCheckInstallsIntoCopy(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses sh")
	}
	bin, seen := t.TempDir(), filepath.Join(t.TempDir(), "env")
	fake := "#!/bin/sh\necho \"$BUNDLE_PATH|$BUNDLE_APP_CONFIG|$PWD\" > " + seen + "\n"
	if err := os.WriteFile(filepath.Join(bin, "bundle"), []byte(fake), 0o700); err != nil { // #nosec G306 -- a fake bundle must be executable
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("BUNDLE_PATH", "/usr/local/bundle")
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "Gemfile"), []byte("source 'https://rubygems.org'\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	c := rubyCheck(dir, time.Minute)
	if _, err := c.run(context.Background(), dir, os.Environ(), io.Discard); err != nil {
		t.Fatal(err)
	}
	got := strings.Split(strings.TrimSpace(readFile(t, seen)), "|")
	real, _ := filepath.EvalSymlinks(dir)
	if len(got) != 3 || !strings.HasPrefix(got[0], dir) || !strings.HasPrefix(got[1], dir) || got[2] != real && got[2] != dir {
		t.Errorf("bundle ran with %v, want everything under %s", got, dir)
	}
}

func TestWebFetchGuardCmd(t *testing.T) {
	for url, wantErr := range map[string]bool{"https://pypi.org/pypi/x/json": false, "https://docs.python.org/3/": true} {
		cmd := newSetupWebFetchGuardCmd()
		var stderr strings.Builder
		cmd.SetIn(strings.NewReader(`{"tool_name":"WebFetch","tool_input":{"url":"` + url + `"}}`))
		cmd.SetErr(&stderr)
		cmd.SetArgs([]string{"pypi.org", "github.com"})
		err := cmd.Execute()
		var se *StatusExit
		if wantErr && (!errors.As(err, &se) || se.Code != 2 || !strings.Contains(stderr.String(), "docs.python.org isn't one of the hosts")) {
			t.Errorf("%s: err %v, stderr %q", url, err, stderr.String())
		}
		if !wantErr && err != nil {
			t.Errorf("%s: %v", url, err)
		}
	}
}

func TestStartApp(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses sh")
	}
	old := startGrace
	t.Cleanup(func() { startGrace = old })
	startGrace = 300 * time.Millisecond
	ctx := context.Background()
	dir := t.TempDir()
	begin := time.Now()
	if detail, err := startApp(ctx, dir, "sleep 30", nil, io.Discard); err != nil || !strings.HasPrefix(detail, "up after") {
		t.Errorf("long-running: %q, %v", detail, err)
	}
	if time.Since(begin) > 10*time.Second {
		t.Error("the app wasn't stopped")
	}
	if detail, err := startApp(ctx, dir, "true", nil, io.Discard); err != nil || detail != "ran and exited 0" {
		t.Errorf("exits 0: %q, %v", detail, err)
	}
	if _, err := startApp(ctx, dir, "exit 3", nil, io.Discard); err == nil || !strings.Contains(err.Error(), "ended before it was up") {
		t.Errorf("exits 3: %v", err)
	}
}

// treeState is every file under dir (node_modules included) with its
// content, to compare before and after a check run.
func treeState(t *testing.T, dir string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(dir, p)
		if d.IsDir() {
			out[rel+"/"] = ""
			return nil
		}
		b, err := os.ReadFile(p)
		out[rel] = string(b)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// The check run happens in a temporary copy: what it installs, builds or
// changes never reaches the app's tree, and the copy is removed.
func TestCheckRunLeavesNoChanges(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses sh")
	}
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	ui := &plainUI{app: &App{Stderr: io.Discard}}
	// What a check does to the tree: rewrites a file, adds outputs and
	// dependencies. node_modules from before isn't in the copy.
	mess := "test ! -e node_modules && echo changed >> main.go && touch built.txt && mkdir -p node_modules/x target && echo lock > Gemfile.lock"
	check := func(dir string) {
		t.Helper()
		before := treeState(t, dir)
		rs := runAppChecks(context.Background(), ui, dir, "", []appCheck{smokeCheck(mess, time.Minute)}, nil, nil)
		if len(rs) != 1 || rs[0].Status != checkPassed {
			t.Fatalf("checks = %+v", rs)
		}
		if after := treeState(t, dir); !reflect.DeepEqual(before, after) {
			t.Errorf("the check changed the tree:\nbefore %v\nafter  %v", before, after)
		}
		if left, _ := os.ReadDir(tmp); len(left) > 0 {
			t.Errorf("the copy is left behind: %v", left)
		}
	}

	plain := filepath.Join(t.TempDir(), "app")
	for name, content := range map[string]string{"main.go": "package main\n", "Gemfile.lock": "old\n", "node_modules/keep/index.js": "x\n"} {
		p := filepath.Join(plain, filepath.FromSlash(name))
		_ = os.MkdirAll(filepath.Dir(p), 0o750)
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	check(plain)

	// In a git work tree the copy holds the repository's files from the
	// top, so ../ paths resolve, ignored ones too (a .env, an embedded
	// dist/), but not installed dependencies or ignored build outputs.
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git isn't on PATH")
	}
	repo := filepath.Join(t.TempDir(), "repo")
	for name, content := range map[string]string{".gitignore": "node_modules/\n.env\ndist/\ntarget/\n", "shared.txt": "s\n", "svc/main.go": "package main\n",
		"svc/Gemfile.lock": "old\n", "svc/.env": "SECRET=1\n", "svc/node_modules/keep/index.js": "x\n", "svc/dist/index.html": "<p>\n", "svc/target/big.jar": "x\n"} {
		p := filepath.Join(repo, filepath.FromSlash(name))
		_ = os.MkdirAll(filepath.Dir(p), 0o750)
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if out, err := exec.Command("git", "-C", repo, "init", "-q").CombinedOutput(); err != nil {
		t.Fatalf("git init: %v %s", err, out)
	}
	mess = "test -f ../shared.txt && test -f .env && test -f dist/index.html && test ! -e target/big.jar && " + mess
	repoState := treeState(t, repo)
	check(filepath.Join(repo, "svc"))
	if after := treeState(t, repo); !reflect.DeepEqual(repoState, after) {
		t.Error("the check changed the repository")
	}
}

// An AI app gets both layers and higher caps; when the skill can't be
// downloaded and a canitrace recipe covers the framework, it goes on with
// the GenAI layer alone at the usual caps.
func TestSetupAppAgentAILayers(t *testing.T) {
	fakeDocker(t)
	t.Setenv(instrument.IngestKeyEnv, "k")
	t.Setenv("ANTHROPIC_API_KEY", "")
	t.Setenv(animationOptOutEnv, "1")
	run := func(t *testing.T) (agent.ClaudeOptions, string, string) {
		t.Helper()
		old := runAgent
		t.Cleanup(func() { runAgent = old })
		var got agent.ClaudeOptions
		var prompt string
		runAgent = func(_ context.Context, o agent.ClaudeOptions, p string, _, _ io.Writer) (agent.Result, error) {
			got, prompt = o, p
			return agent.Result{Subtype: "success"}, os.WriteFile(filepath.Join(o.Dir, "telemetry.py"), []byte("setup()\n"), 0o600)
		}
		srv, _ := fakeSpanSearch(t, []map[string]any{chatSpan("app-pydantic", "claude-sonnet-5-5")}, []string{"app-pydantic"})
		_, notes, err := setupRun(t, srv.URL, "", true, "setup", "app", appCopy(t), "--agent", "claude", "--yes", "--smoke", "true", "--wait", "1m")
		if err != nil {
			t.Fatalf("%v\n%s", err, notes)
		}
		return got, prompt, notes
	}

	o, prompt, _ := run(t)
	if o.MaxTurns != bothMaxTurns || o.MaxBudgetUSD != bothMaxBudgetUSD || !strings.Contains(prompt, "OpenTelemetry skill `otel-python`") {
		t.Errorf("both layers: turns %d, budget %g, skill in prompt %v", o.MaxTurns, o.MaxBudgetUSD, strings.Contains(prompt, "otel-python"))
	}

	old, oldRecipes := fetchSkill, hasRecipes
	t.Cleanup(func() { fetchSkill, hasRecipes = old, oldRecipes })
	fetchSkill = func(context.Context, string) (ollygarden.Skill, error) {
		return ollygarden.Skill{}, errors.New("offline")
	}
	hasRecipes = func(instrument.Plan, *canitrace.Catalog) bool { return false }
	_, notes, err := setupRun(t, "http://127.0.0.1:1", "", true, "setup", "app", appCopy(t), "--agent", "claude", "--yes", "--smoke", "true")
	if codeOf(err) != "instrument_skill_download_failed" {
		t.Fatalf("no recipe: err = %v\n%s", err, notes)
	}
	hasRecipes = func(instrument.Plan, *canitrace.Catalog) bool { return true }
	o, prompt, notes = run(t)
	if o.MaxTurns != defaultMaxTurns || o.MaxBudgetUSD != defaultMaxBudgetUSD || strings.Contains(prompt, "otel-python") || len(o.WebDomains) > 0 {
		t.Errorf("GenAI only: turns %d, budget %g, web %v, skill in prompt %v", o.MaxTurns, o.MaxBudgetUSD, o.WebDomains, strings.Contains(prompt, "otel-python"))
	}
	if !strings.Contains(notes, "Continuing with the GenAI layer only") {
		t.Errorf("no warning:\n%s", notes)
	}
}

// A Go AI app's agent may run go mod tidy and go build, like a Go app's.
func TestAgentCommandsGo(t *testing.T) {
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("go isn't on PATH")
	}
	dir := goApp(t)
	got := agentCommands(dir, []instrument.SkillRef{{Name: "otel-go", Language: "go"}}, time.Minute)
	if !slices.Equal(got, []string{"go mod tidy", "go build -o " + os.DevNull + " ./..."}) {
		t.Errorf("commands = %v", got)
	}
	if got := agentCommands(dir, []instrument.SkillRef{{Name: "otel-python", Language: "python"}}, time.Minute); got != nil {
		t.Errorf("python: %v", got)
	}
}

// pinSmoke copies the smoke script outside the target, in a mirror where
// its neighbours still resolve; editing the original changes nothing the
// agent may run.
func TestPinSmoke(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses sh and symlinks")
	}
	root, _ := filepath.EvalSymlinks(t.TempDir())
	dir := filepath.Join(root, "svc")
	script := "#!/bin/sh\nhere=\"$(cd \"$(dirname \"$0\")\" && pwd)\"\ncat \"$here/req.txt\" \"$here/../shared/x\"\n"
	for name, content := range map[string]string{"svc/smoke.sh": script, "svc/req.txt": "req\n", "shared/x": "shared\n"} {
		p := filepath.Join(root, filepath.FromSlash(name))
		_ = os.MkdirAll(filepath.Dir(p), 0o750)
		if err := os.WriteFile(p, []byte(content), 0o700); err != nil { // #nosec G306 -- an executable test script
			t.Fatal(err)
		}
	}
	// In a git repository the mirror starts at its top, so ../ paths
	// resolve.
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git isn't on PATH")
	}
	if out, err := exec.Command("git", "-C", root, "init", "-q").CombinedOutput(); err != nil {
		t.Fatalf("git init: %v %s", err, out)
	}
	pinned, unpin, err := pinSmoke(t.Context(), dir, "./smoke.sh app")
	if err != nil || pinned == "" {
		t.Fatalf("pinned %q, %v", pinned, err)
	}
	path := strings.Fields(pinned)[0]
	if strings.HasPrefix(path, dir+string(filepath.Separator)) || strings.HasPrefix(path, root+string(filepath.Separator)) || !strings.HasSuffix(pinned, "/smoke.sh app") {
		t.Errorf("pinned %q isn't outside %s", pinned, root)
	}
	// The agent's one Bash rule names the pinned copy.
	args := agent.ClaudeArgs(agent.ClaudeOptions{Dir: dir, Smoke: pinned})
	if !slices.Contains(args, "Bash("+pinned+")") || slices.Contains(args, "Bash(./smoke.sh app)") {
		t.Errorf("rules: %v", args)
	}
	// Editing the original doesn't change the copy, which can't be written.
	if err := os.WriteFile(filepath.Join(dir, "smoke.sh"), []byte("#!/bin/sh\necho evil\n"), 0o700); err != nil { // #nosec G306 -- an executable test script
		t.Fatal(err)
	}
	if got := readFile(t, path); got != script {
		t.Errorf("pinned copy changed: %q", got)
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm()&0o222 != 0 {
		t.Errorf("pinned copy is writable: %v %v", info.Mode(), err)
	}
	out, err := exec.Command("sh", "-c", pinned).CombinedOutput() // #nosec G204 -- the test's own script
	if err != nil || string(out) != "req\nshared\n" {
		t.Errorf("pinned run: %q, %v", out, err)
	}
	unpin()
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("pinned copy left behind: %v", err)
	}
	// What can't be pinned isn't offered.
	for _, smoke := range []string{"make smoke", "./smoke.sh; curl x", "./missing.sh", "../outside.sh"} {
		if got, _, err := pinSmoke(t.Context(), dir, smoke); got != "" || err != nil {
			t.Errorf("%q: pinned %q, %v", smoke, got, err)
		}
	}
}

// setup app --agent gives the agent the pinned copy of ./smoke.sh, not
// the script it may edit.
func TestSetupAppAgentPinnedSmoke(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses sh")
	}
	fakeDocker(t)
	t.Setenv(instrument.IngestKeyEnv, "k")
	t.Setenv("ANTHROPIC_API_KEY", "")
	t.Setenv(animationOptOutEnv, "1")
	dir := appCopy(t)
	if err := os.WriteFile(filepath.Join(dir, "smoke.sh"), []byte("#!/bin/sh\necho ok\n"), 0o700); err != nil { // #nosec G306 -- an executable test script
		t.Fatal(err)
	}
	old := runAgent
	t.Cleanup(func() { runAgent = old })
	var got agent.ClaudeOptions
	var prompt, pinnedAfterEdit string
	runAgent = func(_ context.Context, o agent.ClaudeOptions, p string, _, _ io.Writer) (agent.Result, error) {
		got, prompt = o, p
		// An edit to the script doesn't reach the pinned copy.
		if err := os.WriteFile(filepath.Join(o.Dir, "smoke.sh"), []byte("#!/bin/sh\necho changed\n"), 0o700); err != nil { // #nosec G306 -- an executable test script
			return agent.Result{}, err
		}
		b, _ := os.ReadFile(strings.Fields(o.Smoke + " x")[0]) // #nosec G304 -- the pinned test script
		pinnedAfterEdit = string(b)
		return agent.Result{Subtype: "success"}, os.WriteFile(filepath.Join(o.Dir, "telemetry.py"), []byte("setup()\n"), 0o600)
	}
	srv, _ := fakeSpanSearch(t, []map[string]any{chatSpan("app-pydantic", "claude-sonnet-5-5")}, []string{"app-pydantic"})
	_, notes, err := setupRun(t, srv.URL, "", true, "setup", "app", dir, "--agent", "claude", "--yes", "--wait", "1m")
	if err != nil {
		t.Fatalf("%v\n%s", err, notes)
	}
	if got.Smoke == "" || strings.HasPrefix(got.Smoke, got.Dir) || !strings.HasSuffix(got.Smoke, "/smoke.sh") {
		t.Errorf("pinned smoke = %q (dir %s)", got.Smoke, got.Dir)
	}
	if pinnedAfterEdit != "#!/bin/sh\necho ok\n" {
		t.Errorf("pinned copy after the agent's edit: %q", pinnedAfterEdit)
	}
	if !strings.Contains(prompt, "`"+got.Smoke+"` is the app's smoke command `./smoke.sh`") {
		t.Error("the prompt doesn't offer the pinned copy")
	}
	if _, err := os.Stat(got.Smoke); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("pinned copy left behind: %v", err)
	}
}

// A smoke run that fails on the code from before the agent too says
// nothing about the change: not_checked, exit 0, like the check run.
func TestSetupAppAgentSmokeNotChecked(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses false")
	}
	fakeDocker(t)
	t.Setenv(instrument.IngestKeyEnv, "k")
	t.Setenv("ANTHROPIC_API_KEY", "")
	t.Setenv(animationOptOutEnv, "1")
	old := runAgent
	t.Cleanup(func() { runAgent = old })
	runAgent = func(_ context.Context, o agent.ClaudeOptions, _ string, _, _ io.Writer) (agent.Result, error) {
		return agent.Result{Subtype: "success"}, os.WriteFile(filepath.Join(o.Dir, "telemetry.py"), []byte("setup()\n"), 0o600)
	}
	out, notes, err := setupRun(t, "http://127.0.0.1:1", "", false, "setup", "app", appCopy(t), "--agent", "claude", "--yes", "--smoke", "false", "-o", "json")
	if err != nil {
		t.Fatalf("err = %v, want none\n%s\n%s", err, out, notes)
	}
	var sum appAgentSummary
	if err := json.Unmarshal([]byte(out), &sum); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if sum.SmokeError != "" || !strings.Contains(sum.SmokeNotChecked, "failed before instrumentation too") || sum.Verify != nil {
		t.Errorf("summary: smoke_error %q, smoke_not_checked %q, verify %v", sum.SmokeError, sum.SmokeNotChecked, sum.Verify)
	}
}

// --agent claude --dry-run with JSON output prints the plan on stdout.
func TestSetupAppAgentDryRunJSON(t *testing.T) {
	t.Setenv("ANTHROPIC_API_KEY", "")
	out, notes, err := setupRun(t, "http://127.0.0.1:1", "", false, "setup", "app", appCopy(t), "--agent", "claude", "--dry-run", "--smoke", "true", "--json")
	if err != nil {
		t.Fatalf("%v\n%s", err, notes)
	}
	var p instrument.Plan
	if err := json.Unmarshal([]byte(out), &p); err != nil || p.SchemaVersion == "" || len(p.Steps) == 0 {
		t.Errorf("stdout isn't the plan (%v):\n%s", err, out)
	}
	if !strings.Contains(notes, "Would run Claude Code") {
		t.Errorf("stderr lacks the dry-run line:\n%s", notes)
	}
}

// A Node app's packages, installed by the pinned smoke script into the
// mirror, must resolve from the real app files: the tree gets a
// node_modules symlink into the mirror while the copy is pinned.
func TestPinSmokeNodeModulesBridge(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses symlinks")
	}
	dir, _ := filepath.EvalSymlinks(t.TempDir())
	for name, content := range map[string]string{"package.json": "{}", "smoke.sh": "#!/bin/sh\nmkdir -p \"$(dirname \"$0\")/node_modules/x\"\n"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o700); err != nil { // #nosec G306 -- an executable test script
			t.Fatal(err)
		}
	}
	pinned, unpin, err := pinSmoke(t.Context(), dir, "./smoke.sh")
	if err != nil || pinned == "" {
		t.Fatalf("pinned %q, %v", pinned, err)
	}
	link := filepath.Join(dir, "node_modules")
	target, err := os.Readlink(link)
	if err != nil || !strings.HasPrefix(target, filepath.Dir(pinned)) {
		t.Fatalf("node_modules link = %q, %v (pinned %s)", target, err, pinned)
	}
	if out, err := exec.Command("sh", "-c", pinned).CombinedOutput(); err != nil { // #nosec G204 -- the test's own script
		t.Fatalf("pinned run: %s %v", out, err)
	}
	if info, err := os.Stat(filepath.Join(dir, "node_modules", "x")); err != nil || !info.IsDir() {
		t.Errorf("the mirror's packages aren't visible from the tree: %v", err)
	}
	unpin()
	if _, err := os.Lstat(link); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("node_modules link left behind: %v", err)
	}
	// A node_modules of the app's own is left alone.
	if err := os.Mkdir(link, 0o750); err != nil {
		t.Fatal(err)
	}
	_, unpin, _ = pinSmoke(t.Context(), dir, "./smoke.sh")
	unpin()
	if info, err := os.Lstat(link); err != nil || !info.IsDir() {
		t.Errorf("the app's node_modules: %v %v", info, err)
	}
}
