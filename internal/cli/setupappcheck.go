package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/bronto-community/bronto-cli/internal/clierr"
	"github.com/bronto-community/bronto-cli/internal/instrument"
)

// setup app --agent on an app without GenAI code: after the agent's edits
// (the OpenTelemetry base layer), a check run says whether the app still
// builds or starts. Python and Node apps get their dependencies installed
// and are started, then stopped once up; Go, Java, .NET and Ruby apps are
// built (or bundled). A smoke command (--smoke, ./smoke.sh) replaces the
// language checks. Whether telemetry arrives is shown as information
// only: an app may stay quiet at start-up, and bronto setup verify checks
// arrival later.
//
// Checks, and an AI app's smoke run, run in a temporary copy of the app,
// so installs and build outputs never touch the user's tree. A check that
// fails is run again on a copy taken before the agent ran: failing there
// too, it says nothing about the agent's change and counts as not
// checked.

// appCheckResult is one check's outcome, as the summary reports it.
type appCheckResult struct {
	Language string `json:"language,omitempty"`
	Kind     string `json:"kind"` // smoke, start, build
	Command  string `json:"command,omitempty"`
	Status   string `json:"status"` // passed, failed, not_checked
	Detail   string `json:"detail,omitempty"`
}

const (
	checkPassed     = "passed"
	checkFailed     = "failed"
	checkNotChecked = "not_checked"
)

// appCheck is a check to run.
type appCheck struct {
	language, kind string
	// command is what the check runs, as shown.
	command string
	// agentCommands are commands the agent may run too, exactly: for Go,
	// go mod tidy (which writes go.sum for the modules it added) and the
	// build, which writes nothing into the tree. Other builds leave
	// outputs behind (target/, bin/, a rewritten Gemfile.lock), so only
	// the check runs them, in a copy.
	agentCommands []string
	// notChecked says why the check can't run (a toolchain is missing).
	notChecked string
	// run runs the check in dir: a temporary copy of the app (checkCopy).
	run func(ctx context.Context, dir string, env []string, out io.Writer) (string, error)
}

// Seams for tests.
var (
	checkLookPath = exec.LookPath
	// startGrace: a started app still running after this long is up.
	startGrace = 10 * time.Second
)

// stopGrace is how long a started app gets to stop after SIGTERM.
const stopGrace = 5 * time.Second

// appChecks are the checks for an app with base steps for skills: the
// smoke command when there is one, else one per language. starts are
// --start's values (see appStarts).
func appChecks(dir string, skills []instrument.SkillRef, smoke string, starts []string, timeout time.Duration) ([]appCheck, error) {
	if smoke != "" {
		if len(starts) > 0 {
			return nil, clierr.New("usage_invalid_flags", "--start doesn't go with a smoke command ("+smoke+"): the smoke command runs the app").
				WithHint("Drop --start, or pass the start command as --smoke.")
		}
		return []appCheck{smokeCheck(smoke, timeout)}, nil
	}
	byLang, err := appStarts(skills, starts)
	if err != nil {
		return nil, err
	}
	var out []appCheck
	for _, sk := range skills {
		var c appCheck
		switch sk.Language {
		case "python":
			c = pythonCheck(dir, byLang["python"], timeout)
		case "javascript", "typescript":
			c = nodeCheck(dir, byLang["node"], timeout)
		case "go":
			c = goCheck(dir, timeout)
		case "java":
			c = javaCheck(dir, timeout)
		case "dotnet":
			c = dotnetCheck(dir, timeout)
		case "ruby":
			c = rubyCheck(dir, timeout)
		default:
			continue
		}
		out = append(out, c)
	}
	return out, nil
}

// startLanguages are the languages the check run starts (the others are
// built), with the names --start takes for them.
var startLanguages = map[string]string{"python": "python", "node": "node", "javascript": "node", "typescript": "node"}

// appStarts resolves --start's values to a start command per language
// (python, node). A value lang=command is for that language; a plain
// command applies only when the check run starts exactly one language, so
// it can't land on the wrong app.
func appStarts(skills []instrument.SkillRef, starts []string) (map[string]string, error) {
	var langs []string // the languages the check run starts, in skill order
	for _, sk := range skills {
		if l, ok := startLanguages[sk.Language]; ok && !contains(langs, l) {
			langs = append(langs, l)
		}
	}
	out := map[string]string{}
	for _, v := range starts {
		lang, command := "", v
		if k, c, ok := strings.Cut(v, "="); ok && startLanguages[k] != "" && strings.TrimSpace(c) != "" {
			lang, command = startLanguages[k], c
		}
		switch {
		case lang == "" && len(langs) == 1:
			lang = langs[0]
		case lang == "" && len(langs) == 0:
			return nil, clierr.New("usage_invalid_flags", "--start: the check run starts no app here (it starts Python and Node.js apps; the others are built)").
				WithHint("Drop --start, or pass --smoke '<command that runs the app once>'.")
		case lang == "":
			return nil, clierr.New("usage_invalid_flags", "--start: the check run starts the "+strings.Join(langs, " and ")+" code here; say which the command is for").
				WithHint("Pass it as --start " + langs[0] + "='<command>', e.g. --start python='gunicorn app:app'.")
		case !contains(langs, lang):
			return nil, clierr.New("usage_invalid_flags", "--start "+lang+"=…: the check run starts no "+lang+" app here").
				WithHint("The check run starts: " + orNone(langs) + ".")
		}
		if _, dup := out[lang]; dup {
			return nil, clierr.New("usage_invalid_flags", "--start: more than one start command for "+lang)
		}
		out[lang] = command
	}
	return out, nil
}

func orNone(s []string) string {
	if len(s) == 0 {
		return "none"
	}
	return strings.Join(s, ", ")
}

// smokeCheck runs the smoke command (with sh).
func smokeCheck(smoke string, timeout time.Duration) appCheck {
	c := appCheck{kind: "smoke", command: smoke, run: func(ctx context.Context, dir string, env []string, out io.Writer) (string, error) {
		return "exited 0", runSmoke(ctx, dir, smoke, env, timeout, out)
	}}
	if onPath("sh") == "" {
		c.notChecked = noShell
	}
	return c
}

// noShell: start and smoke commands run with sh (on Windows, Git for
// Windows has one).
const noShell = "sh isn't on PATH, and the command runs with it"

// agentCommands are the commands the agent may run for the plan's skills:
// Go's go mod tidy and build, when go is on PATH. Other builds and
// installs leave outputs in the tree or run the project's own scripts,
// so only bronto runs them, in a copy.
func agentCommands(dir string, skills []instrument.SkillRef, timeout time.Duration) []string {
	for _, sk := range skills {
		if sk.Language == "go" {
			if c := goCheck(dir, timeout); c.notChecked == "" {
				return c.agentCommands
			}
		}
	}
	return nil
}

func onPath(names ...string) string {
	for _, n := range names {
		if _, err := checkLookPath(n); err == nil {
			return n
		}
	}
	return ""
}

func fileIn(dir, name string) bool {
	info, err := os.Stat(filepath.Join(dir, name))
	return err == nil && !info.IsDir()
}

// buildCheck runs one fixed command (argv, no shell).
func buildCheck(lang string, argv []string, timeout time.Duration) appCheck {
	cmd := strings.Join(argv, " ")
	return appCheck{language: lang, kind: "build", command: cmd,
		run: func(ctx context.Context, dir string, env []string, out io.Writer) (string, error) {
			return "succeeded", runArgv(ctx, dir, argv, env, timeout, out)
		}}
}

func goCheck(dir string, timeout time.Duration) appCheck {
	switch {
	case !fileIn(dir, "go.mod"):
		return appCheck{language: "go", kind: "build", notChecked: "no go.mod at the top of the directory"}
	case onPath("go") == "":
		return appCheck{language: "go", kind: "build", notChecked: "go isn't on PATH"}
	}
	// -o os.DevNull: a single main package would otherwise leave its
	// binary in the directory, among the agent's changes.
	c := buildCheck("go", []string{"go", "build", "-o", os.DevNull, "./..."}, timeout)
	c.agentCommands = []string{"go mod tidy", c.command}
	return c
}

func javaCheck(dir string, timeout time.Duration) appCheck {
	no := func(why string) appCheck { return appCheck{language: "java", kind: "build", notChecked: why} }
	var argv []string
	switch {
	case fileIn(dir, "pom.xml") && fileIn(dir, "mvnw"):
		argv = []string{"./mvnw", "-q", "compile"}
	case fileIn(dir, "pom.xml") && onPath("mvn") != "":
		argv = []string{"mvn", "-q", "compile"}
	case fileIn(dir, "pom.xml"):
		return no("mvn isn't on PATH")
	case (fileIn(dir, "build.gradle") || fileIn(dir, "build.gradle.kts")) && fileIn(dir, "gradlew"):
		argv = []string{"./gradlew", "compileJava"}
	case fileIn(dir, "build.gradle") || fileIn(dir, "build.gradle.kts"):
		if onPath("gradle") == "" {
			return no("gradle isn't on PATH")
		}
		argv = []string{"gradle", "compileJava"}
	default:
		return no("no pom.xml or build.gradle at the top of the directory")
	}
	if onPath("java") == "" {
		return no("java isn't on PATH")
	}
	return buildCheck("java", argv, timeout)
}

func dotnetCheck(dir string, timeout time.Duration) appCheck {
	no := func(why string) appCheck { return appCheck{language: "dotnet", kind: "build", notChecked: why} }
	if onPath("dotnet") == "" {
		return no("dotnet isn't on PATH")
	}
	var slns, projs []string
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		switch filepath.Ext(e.Name()) {
		case ".sln":
			slns = append(slns, e.Name())
		case ".csproj", ".fsproj":
			projs = append(projs, e.Name())
		}
	}
	switch {
	case len(slns) == 1 && !strings.ContainsAny(slns[0], " \t"):
		return buildCheck("dotnet", []string{"dotnet", "build", slns[0]}, timeout)
	case len(slns) == 0 && len(projs) == 1:
		return buildCheck("dotnet", []string{"dotnet", "build"}, timeout)
	}
	return no("no single solution or project file at the top of the directory")
}

func rubyCheck(dir string, timeout time.Duration) appCheck {
	switch {
	case !fileIn(dir, "Gemfile"):
		return appCheck{language: "ruby", kind: "build", notChecked: "no Gemfile at the top of the directory"}
	case onPath("bundle") == "":
		return appCheck{language: "ruby", kind: "build", notChecked: "bundle isn't on PATH"}
	}
	// The gems go into the copy (BUNDLE_PATH), never the user's gem home;
	// bundler's settings too, so a user's BUNDLE_PATH or frozen setting
	// doesn't apply.
	argv := []string{"bundle", "install"}
	return appCheck{language: "ruby", kind: "build", command: "bundle install (into the copy)",
		run: func(ctx context.Context, dir string, env []string, out io.Writer) (string, error) {
			env = append(env, "BUNDLE_PATH="+filepath.Join(dir, ".bronto-check-bundle"), "BUNDLE_APP_CONFIG="+filepath.Join(dir, ".bronto-check-bundle", "config"), "BUNDLE_FROZEN=false", "BUNDLE_DEPLOYMENT=false")
			return "succeeded", runArgv(ctx, dir, argv, env, timeout, out)
		}}
}

func pythonCheck(dir, start string, timeout time.Duration) appCheck {
	c := appCheck{language: "python", kind: "start"}
	py := onPath("python3", "python")
	if py == "" {
		c.notChecked = "python3 isn't on PATH"
		return c
	}
	if start == "" {
		start = pythonStart(dir)
	}
	if start == "" {
		c.notChecked = "couldn't tell how to start the app: pass --start python='<command>'"
		return c
	}
	// The dependencies go into a new virtualenv in the copy.
	var install []string // as shown
	var installArgs func(venvPython string) []string
	switch {
	case fileIn(dir, "requirements.txt"):
		install = []string{"pip", "install", "-r", "requirements.txt"}
		installArgs = func(vp string) []string { return []string{vp, "-m", "pip", "install", "-q", "-r", "requirements.txt"} }
	case fileIn(dir, "pyproject.toml") && onPath("uv") != "":
		// The dependencies only, without building the project in place.
		install = []string{"uv", "pip", "install", "-r", "pyproject.toml"}
		installArgs = func(vp string) []string {
			return []string{"uv", "pip", "install", "-q", "--python", vp, "-r", "pyproject.toml"}
		}
	case fileIn(dir, "pyproject.toml") || fileIn(dir, "setup.py"):
		install = []string{"pip", "install", "."}
		installArgs = func(vp string) []string { return []string{vp, "-m", "pip", "install", "-q", "."} }
	}
	c.command = "in a new virtualenv: "
	if install != nil {
		c.command += strings.Join(install, " ") + " && "
	}
	c.command += start
	if onPath("sh") == "" {
		c.notChecked = noShell
		return c
	}
	c.run = func(ctx context.Context, dir string, env []string, out io.Writer) (string, error) {
		// In the copy, never the user's environment.
		venv := filepath.Join(dir, ".bronto-check-venv")
		if err := runArgv(ctx, dir, []string{py, "-m", "venv", venv}, env, timeout, out); err != nil {
			return "", err
		}
		bin := filepath.Join(venv, "bin")
		if runtime.GOOS == "windows" {
			bin = filepath.Join(venv, "Scripts")
		}
		if installArgs != nil {
			if err := runArgv(ctx, dir, installArgs(filepath.Join(bin, "python")), env, timeout, out); err != nil {
				return "", err
			}
		}
		env = append(prependPath(env, bin), "VIRTUAL_ENV="+venv)
		return startApp(ctx, dir, start, env, out)
	}
	return c
}

// pythonStart guesses how a Python app starts: a Procfile's web process,
// Django's manage.py, or a main module at the top.
func pythonStart(dir string) string {
	if cmd := procfileWeb(dir); cmd != "" {
		return cmd
	}
	if fileIn(dir, "manage.py") {
		return "python manage.py runserver --noreload"
	}
	for _, f := range []string{"main.py", "app.py", "server.py", "run.py"} {
		if fileIn(dir, f) {
			return "python " + f
		}
	}
	return ""
}

// procfileWeb is a Procfile's web command.
func procfileWeb(dir string) string {
	b, err := os.ReadFile(filepath.Join(dir, "Procfile")) // #nosec G304 -- the target the user named
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(b), "\n") {
		if name, cmd, ok := strings.Cut(line, ":"); ok && strings.TrimSpace(name) == "web" {
			return strings.TrimSpace(cmd)
		}
	}
	return ""
}

func nodeCheck(dir, start string, timeout time.Duration) appCheck {
	c := appCheck{language: "node", kind: "start"}
	if onPath("node") == "" || onPath("npm") == "" {
		c.notChecked = "node and npm aren't on PATH"
		return c
	}
	if start == "" {
		start = nodeStart(dir)
	}
	if start == "" {
		c.notChecked = "couldn't tell how to start the app (no start script): pass --start node='<command>'"
		return c
	}
	if onPath("sh") == "" {
		c.notChecked = noShell
		return c
	}
	// No package-lock: the agent may have added packages a lock file
	// doesn't have yet, and the check must not rewrite it. The packages go
	// into the copy's node_modules, never a global prefix.
	install := []string{"npm", "install", "--no-package-lock", "--no-audit", "--no-fund"}
	c.command = strings.Join(install, " ") + " && " + start
	c.run = func(ctx context.Context, dir string, env []string, out io.Writer) (string, error) {
		if err := runArgv(ctx, dir, install, append(env, "npm_config_global=false"), timeout, out); err != nil {
			return "", err
		}
		return startApp(ctx, dir, start, prependPath(env, filepath.Join(dir, "node_modules", ".bin")), out)
	}
	return c
}

// nodeStart guesses how a Node app starts: npm start, the package's main,
// or a usual entry file.
func nodeStart(dir string) string {
	var pkg struct {
		Main    string            `json:"main"`
		Scripts map[string]string `json:"scripts"`
	}
	if b, err := os.ReadFile(filepath.Join(dir, "package.json")); err == nil { // #nosec G304 -- the target the user named
		_ = json.Unmarshal(b, &pkg)
	}
	if pkg.Scripts["start"] != "" {
		return "npm start"
	}
	if pkg.Main != "" && fileIn(dir, pkg.Main) && !strings.ContainsAny(pkg.Main, " \t'\"$`;&|") {
		return "node " + pkg.Main
	}
	for _, f := range []string{"index.js", "server.js", "app.js", "main.js", "src/index.js", "src/server.js"} {
		if fileIn(dir, filepath.FromSlash(f)) {
			return "node " + f
		}
	}
	return ""
}

// prependPath puts dir first on env's PATH.
func prependPath(env []string, dir string) []string {
	out := make([]string, 0, len(env)+1)
	found := false
	for _, kv := range env {
		if name, val, _ := strings.Cut(kv, "="); strings.EqualFold(name, "PATH") && !found {
			kv = name + "=" + dir + string(os.PathListSeparator) + val
			found = true
		}
		out = append(out, kv)
	}
	if !found {
		out = append(out, "PATH="+dir)
	}
	return out
}

// runArgv runs a command (no shell) in dir and fails when it does.
func runArgv(ctx context.Context, dir string, argv []string, env []string, timeout time.Duration, out io.Writer) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	c := exec.CommandContext(ctx, argv[0], argv[1:]...) // #nosec G204 -- fixed check commands
	c.Dir, c.Env, c.Stdout, c.Stderr = dir, env, out, out
	c.WaitDelay = smokeWaitDelay
	// A timeout or Ctrl-C ends what the command started too (a build's
	// daemons, an install's scripts).
	ownProcessGroup(c)
	c.Cancel = func() error { signalGroup(c, true); return nil }
	if err := c.Run(); err != nil && !errors.Is(err, exec.ErrWaitDelay) {
		return fmt.Errorf("%s: %w", strings.Join(argv, " "), err)
	}
	return nil
}

// startApp starts command in dir and passes once the app is up: still
// running after startGrace (then it's stopped), or done with exit 0.
func startApp(ctx context.Context, dir, command string, env []string, out io.Writer) (string, error) {
	c := exec.Command("sh", "-c", command) // #nosec G204 -- the app's own start command
	c.Dir, c.Env, c.Stdout, c.Stderr = dir, env, out, out
	c.WaitDelay = smokeWaitDelay
	ownProcessGroup(c)
	if err := c.Start(); err != nil {
		return "", fmt.Errorf("%s: %w", command, err)
	}
	done := make(chan error, 1)
	go func() { done <- c.Wait() }()
	// stop ends the app; how it exits once signalled doesn't matter.
	stop := func() {
		signalGroup(c, false)
		select {
		case err := <-done:
			_ = err
		case <-time.After(stopGrace):
			signalGroup(c, true)
			err := <-done
			_ = err
		}
	}
	select {
	case err := <-done:
		if err != nil && !errors.Is(err, exec.ErrWaitDelay) {
			return "", fmt.Errorf("%s ended before it was up: %w", command, err)
		}
		return "ran and exited 0", nil
	case <-time.After(startGrace):
		stop()
		return fmt.Sprintf("up after %s, then stopped", startGrace), nil
	case <-ctx.Done():
		stop()
		return "", ctx.Err()
	}
}

// checkEnv is the check run's environment: the smoke run's (Bronto
// export, the run id) when there's an ingestion key, else the
// environment without the CLI's credentials and OpenTelemetry settings.
func checkEnv(p instrument.Plan, key string) []string {
	if key != "" {
		return smokeEnv(p, key, p.RunID)
	}
	var env []string
	for _, kv := range os.Environ() {
		name, _, _ := strings.Cut(kv, "=")
		if strings.HasPrefix(name, "BRONTO_") || strings.HasPrefix(name, "OTEL_") {
			continue
		}
		env = append(env, kv)
	}
	return env
}

// runAppChecks runs the checks in order, reporting each, in a temporary
// copy of dir that is removed afterwards: installs and build outputs never
// touch the user's tree, so the agent's commit stays the only change. A
// check that fails runs again in pre, a copy of dir from before the agent
// ran (when there is one), with preEnv: failing there too, it's not
// checked. On Ctrl-C it stops and returns what it has; the caller
// returns ctx.Err().
func runAppChecks(ctx context.Context, ui setupUI, dir, pre string, checks []appCheck, env, preEnv []string) []appCheckResult {
	var out []appCheckResult
	work, cleanup, cerr := checkCopy(ctx, dir)
	defer cleanup()
	for _, c := range checks {
		if ctx.Err() != nil {
			break
		}
		r := appCheckResult{Language: c.language, Kind: c.kind, Command: c.command}
		if c.notChecked != "" {
			r.Status, r.Detail = checkNotChecked, c.notChecked
			ui.Note("! %s not checked: %s\n", checkLabel(r), c.notChecked)
			out = append(out, r)
			continue
		}
		if cerr != nil {
			r.Status, r.Detail = checkFailed, "couldn't copy the app to check it: "+cerr.Error()
			out = append(out, r)
			continue
		}
		name := "Check"
		if c.kind == "smoke" {
			name = "Smoke run"
		}
		ui.Start(name+" ("+c.command+")…", fmt.Sprintf("\n%s (%s, in a temporary copy)...\n", name, c.command))
		detail, err := c.run(ctx, work, env, ui.Output())
		if ctx.Err() != nil {
			ui.Stop()
			break
		}
		if err == nil {
			ui.Done(checkLabel(r) + " ok: " + detail)
			r.Status, r.Detail = checkPassed, detail
			out = append(out, r)
			continue
		}
		ui.Fail(strings.ToLower(name[:1]) + name[1:] + " (" + c.command + ")")
		r.Status, r.Detail = checkFailed, err.Error()
		if pre != "" {
			ui.Start("The same on the code from before the agent…", fmt.Sprintf("\nThe same %s on the code from before the agent (%s)...\n", strings.ToLower(name), c.command))
			_, perr := c.run(ctx, pre, preEnv, ui.Output())
			ui.Stop()
			if ctx.Err() != nil {
				break
			}
			if perr != nil {
				r.Status, r.Detail = checkNotChecked, "failed before instrumentation too: "+err.Error()
				ui.Note("! %s not checked: it failed on the code from before the agent too\n", checkLabel(r))
			} else {
				ui.Note("✗ %s: it passes on the code from before the agent, so the agent's change broke it\n", checkLabel(r))
			}
		}
		out = append(out, r)
	}
	return out
}

// checkLabel names a check: "go build", "python start", "smoke run".
func checkLabel(r appCheckResult) string {
	if r.Kind == "smoke" {
		return "smoke run"
	}
	return r.Language + " " + r.Kind
}

// startedApp reports whether a check ran the app (so telemetry may have
// been sent).
func startedApp(rs []appCheckResult) bool {
	for _, r := range rs {
		if r.Status == checkPassed && (r.Kind == "start" || r.Kind == "smoke") {
			return true
		}
	}
	return false
}

func checksFailed(rs []appCheckResult) bool {
	for _, r := range rs {
		if r.Status == checkFailed {
			return true
		}
	}
	return false
}

// copySkipDirs are left out of a copy: VCS data, installed dependencies
// and caches, which the check recreates.
var copySkipDirs = map[string]bool{
	".git": true, ".hg": true, ".svn": true, "node_modules": true, ".venv": true, "venv": true,
	"__pycache__": true, ".mypy_cache": true, ".pytest_cache": true, ".ruff_cache": true, ".tox": true,
	".gradle": true,
}

// ignoredSkipDirs are also left out when git ignores them: build outputs
// and caches (a tracked bin/ of scripts is copied). dist/ and the like
// are copied: code may embed a built dist/ (go:embed).
var ignoredSkipDirs = map[string]bool{
	"target": true, "bin": true, "obj": true, "build": true, "out": true,
	".next": true, ".nuxt": true, ".svelte-kit": true, ".turbo": true, ".parcel-cache": true, ".cache": true,
	"coverage": true, ".terraform": true, ".idea": true, ".vs": true,
}

// skipCopy is whether a path (relative, slash-separated) is in a
// directory a copy leaves out; ignored says git ignores it.
func skipCopy(rel string, ignored bool) bool {
	parts := strings.Split(rel, "/")
	for i, part := range parts {
		if copySkipDirs[part] || ignored && ignoredSkipDirs[part] {
			return true
		}
		if ignored && part == "vendor" && i+1 < len(parts) && parts[i+1] == "bundle" {
			return true
		}
	}
	return false
}

// checkCopy copies the app in dir to a new temporary directory and returns
// the copy of dir in it, and a cleanup that removes the copy. In a git
// work tree it copies the repository's files, so paths outside dir (a
// parent pom.xml, a Go replace ../lib) still resolve: tracked, new and
// ignored ones (an embedded dist/, a .env the app loads), without
// installed dependencies, build outputs and caches. Elsewhere it copies
// dir without VCS data, installed dependencies and caches. The original
// is only read.
func checkCopy(ctx context.Context, dir string) (string, func(), error) {
	tmp, err := os.MkdirTemp("", "bronto-check-")
	if err != nil {
		return "", func() {}, err
	}
	cleanup := func() { _ = os.RemoveAll(tmp) }
	work, err := copyForCheck(ctx, dir, tmp)
	if err != nil {
		cleanup()
		return "", func() {}, err
	}
	return work, cleanup, nil
}

func copyForCheck(ctx context.Context, dir, tmp string) (string, error) {
	if top, files, ignored, ok := gitFiles(ctx, dir); ok {
		real, err := filepath.EvalSymlinks(dir) // git names the top with symlinks resolved
		if err != nil {
			return "", err
		}
		rel, err := filepath.Rel(top, real)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return "", fmt.Errorf("%s isn't inside its git work tree %s", dir, top)
		}
		for _, f := range files {
			if err := ctx.Err(); err != nil {
				return "", err
			}
			if skipCopy(f, false) {
				continue
			}
			if err := copyEntry(filepath.Join(top, filepath.FromSlash(f)), filepath.Join(tmp, filepath.FromSlash(f))); err != nil {
				return "", err
			}
		}
		for _, f := range ignored {
			if skipCopy(strings.TrimSuffix(f, "/"), true) {
				continue
			}
			src := filepath.Join(top, filepath.FromSlash(strings.TrimSuffix(f, "/")))
			if err := copyTree(ctx, src, filepath.Join(tmp, filepath.FromSlash(strings.TrimSuffix(f, "/"))), true); err != nil {
				return "", err
			}
		}
		work := filepath.Join(tmp, rel)
		return work, os.MkdirAll(work, 0o700)
	}
	work := filepath.Join(tmp, filepath.Base(dir))
	return work, copyTree(ctx, dir, work, false)
}

// copyTree copies src (a file or a directory) to dst, leaving out
// skipCopy's directories; ignored: git ignores src.
func copyTree(ctx context.Context, src, dst string, ignored bool) error {
	return filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		rel, _ := filepath.Rel(src, path)
		if d.IsDir() && path != src && skipCopy(d.Name(), ignored) {
			return filepath.SkipDir
		}
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o700)
		}
		return copyEntry(path, target)
	})
}

// gitFiles are the files of the git work tree dir is in, relative to its
// top and slash-separated: the ones git doesn't ignore (tracked and new),
// and the ignored ones (an ignored directory as one entry ending in "/").
// ok is false outside git.
func gitFiles(ctx context.Context, dir string) (string, []string, []string, bool) {
	top, err := exec.CommandContext(ctx, "git", "-C", dir, "rev-parse", "--show-toplevel").Output() // #nosec G204 -- fixed git subcommand
	if err != nil {
		return "", nil, nil, false
	}
	root, err := filepath.EvalSymlinks(strings.TrimSpace(string(top)))
	if err != nil {
		return "", nil, nil, false
	}
	list := func(args ...string) ([]string, error) {
		out, err := exec.CommandContext(ctx, "git", append([]string{"-C", root, "ls-files", "-z"}, args...)...).Output() // #nosec G204 -- fixed git subcommand
		if err != nil {
			return nil, err
		}
		var files []string
		for _, f := range strings.Split(string(out), "\x00") {
			if f != "" {
				files = append(files, f)
			}
		}
		return files, nil
	}
	files, err := list("-c", "-o", "--exclude-standard")
	if err != nil {
		return "", nil, nil, false
	}
	ignored, err := list("-o", "-i", "--exclude-standard", "--directory")
	if err != nil {
		return "", nil, nil, false
	}
	return root, files, ignored, true
}

// copyEntry copies a regular file (keeping its permission bits) or a
// symlink; anything else (a deleted file, a submodule) is skipped.
func copyEntry(src, dst string) error {
	info, err := os.Lstat(src)
	if err != nil || info.IsDir() {
		return nil //nolint:nilerr // gone since git listed it, or a submodule: nothing to copy
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		target, err := os.Readlink(src)
		if err != nil {
			return err
		}
		return os.Symlink(target, dst)
	}
	if !info.Mode().IsRegular() {
		return nil
	}
	in, err := os.Open(src) // #nosec G304 -- a file of the app being checked
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, info.Mode().Perm()|0o200) // #nosec G302,G304 -- keeps the file's own mode (mvnw stays executable)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}
