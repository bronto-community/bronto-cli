package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/bronto-community/bronto-cli/internal/clierr"
	"github.com/bronto-community/bronto-cli/internal/instrument"
	"github.com/spf13/cobra"
)

// bronto setup app|compose|cluster: make a target emit telemetry to Bronto.
// They share one flow: detect what the target is made of, plan (tier,
// steps, generated files, what verify must find), show the plan, and on
// approval apply it: compose writes its files, cluster writes Helm values
// (to a local branch in a git repository) and with --apply installs them.
// setup app has no applier: with --agent, a coding agent carries out its
// full tier instead (setupappagent.go).

// instrumentFlags are the flags the three commands share. --dry-run is
// the global flag.
type instrumentFlags struct {
	yes, json, captureContent, pr bool
	tier, namespace, runID        string
	// After applying: wait for GenAI spans (see setupwatch.go).
	wait   time.Duration
	noWait bool
	// setup cluster only.
	out   string
	apply bool
	// setup compose only.
	sharedOBI, noUp bool
	// setup app only: --agent and friends.
	app *appAgentFlags
}

func (f *instrumentFlags) register(cmd *cobra.Command) {
	fl := cmd.Flags()
	fl.BoolVar(&f.yes, "yes", false, "apply the displayed plan without prompting")
	fl.BoolVar(&f.json, "json", false, "print the plan as JSON (the same as -o json)")
	fl.StringVar(&f.tier, "tier", string(instrument.TierAuto), "auto, baseline (OBI with GenAI capture plus a collector, no code changes) or full (code instrumentation by a coding agent)")
	fl.BoolVar(&f.captureContent, "capture-content", false, "also send prompts, completions and tool arguments (off by default)")
	fl.BoolVar(&f.pr, "pr", false, "deliver the changes as a pull request instead of local files")
	fl.StringVar(&f.namespace, "namespace", "", "service.namespace for the instrumented services (the log collection)")
	fl.DurationVar(&f.wait, "wait", defaultSetupWait, "after applying, wait up to this long for each service's first GenAI call (without --wait, only on a terminal)")
	fl.BoolVar(&f.noWait, "no-wait", false, "don't wait for GenAI calls after applying")
	// CI and tests only: tag the verify run with a run id (the collector's
	// run-id processor, the smoke run's resource attribute). Also read from
	// BRONTO_INSTRUMENT_RUN_ID. Hidden: users never need it.
	fl.StringVar(&f.runID, "run-id", "", "tag the verify run with this id (CI)")
	_ = fl.MarkHidden("run-id")
	_ = cmd.RegisterFlagCompletionFunc("tier", cobra.FixedCompletions([]string{"auto", "baseline", "full"}, cobra.ShellCompDirectiveNoFileComp))
}

// Seams for tests.
var (
	instrumentKubectl instrument.Kubectl = runKubectl
	instrumentExec    instrument.Exec    = runCmd
	instrumentApplier                    = defaultInstrumentApplier
)

// defaultInstrumentApplier picks the applier for a plan's target.
func defaultInstrumentApplier(p instrument.Plan, f instrumentFlags) instrument.Applier {
	switch p.Target.Kind {
	case instrument.KindCompose:
		return instrument.FileApplier{Dir: filepath.Dir(p.Target.Location)}
	case instrument.KindCluster:
		return instrument.ClusterApplier{Out: f.out, Install: f.apply, IngestKey: os.Getenv(instrument.IngestKeyEnv), Exec: instrumentExec}
	}
	return instrument.NotImplementedApplier{}
}

// runCmd runs a program for an applier (git, kubectl, helm), returning
// stdout; stderr goes into the error.
func runCmd(ctx context.Context, c instrument.Cmd) ([]byte, error) {
	path, err := exec.LookPath(c.Argv[0])
	if err != nil {
		return nil, fmt.Errorf("%s isn't on PATH", c.Argv[0])
	}
	cmd := exec.CommandContext(ctx, path, c.Argv[1:]...) // #nosec G204 -- fixed programs, arguments built by the applier
	if len(c.Env) > 0 {
		cmd.Env = append(os.Environ(), c.Env...)
	}
	cmd.Dir = c.Dir
	cmd.Stdin = bytes.NewReader(c.Stdin)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		if msg := strings.TrimSpace(stderr.String()); msg != "" {
			return out, fmt.Errorf("%w: %s", err, msg)
		}
	}
	return out, err
}

// inGitRepo reports whether dir is inside a git work tree.
func inGitRepo(ctx context.Context, dir string) bool {
	_, err := instrumentExec(ctx, instrument.Cmd{Argv: []string{"git", "-C", dir, "rev-parse", "--show-toplevel"}})
	return err == nil
}

var runIDRe = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)

func runKubectl(ctx context.Context, args ...string) ([]byte, error) {
	path, err := exec.LookPath("kubectl")
	if err != nil {
		return nil, clierr.New("instrument_detect_failed", "kubectl isn't on PATH").
			WithHint("Install kubectl and point it at the cluster, or plan from a compose file with bronto setup compose.")
	}
	out, err := exec.CommandContext(ctx, path, args...).Output() // #nosec G204 -- read-only kubectl get with fixed verbs
	if err != nil {
		var ee *exec.ExitError
		msg := err.Error()
		if errors.As(err, &ee) && len(ee.Stderr) > 0 {
			msg = strings.TrimSpace(string(ee.Stderr))
		}
		return nil, clierr.New("instrument_detect_failed", "kubectl get failed: "+msg)
	}
	return out, nil
}

func newSetupAppCmd() *cobra.Command {
	var f instrumentFlags
	cmd := &cobra.Command{
		Use:   "app [dir]",
		Short: "Plan instrumenting an application for Bronto: detect its frameworks and LLM clients, then show the plan",
		Long: "Detects the languages, agent frameworks and LLM clients in a directory (default: the\n" +
			"current one) and plans how to make it send traces, metrics and logs to Bronto. With\n" +
			"--tier auto, code with an agent framework or LLM client gets the full tier: code changes\n" +
			"a coding agent makes by following Bronto's playbook for the framework. The plan (shown,\n" +
			"or JSON with --json) is the contract that agent works from. Remote repositories (owner/repo)\n" +
			"aren't supported yet. Without --dry-run it prints the steps for you or your agent, then\n" +
			"waits on a terminal for the app's first GenAI call (--wait, --no-wait). With --agent\n" +
			"claude (prototype), Claude Code runs headless with the plan and the embedded playbooks,\n" +
			"limited to editing files here and running the --smoke command; bronto then runs the\n" +
			"smoke command once with Bronto export and waits for its GenAI calls. --agent none\n" +
			"prints the agent prompt instead.",
		Example: "  bronto setup app --dry-run\n" +
			"  bronto setup app ./services/agent --dry-run --json\n" +
			"  bronto setup app --tier baseline --dry-run\n" +
			"  bronto setup app ./services/agent\n" +
			"  bronto setup app --agent none > prompt.md\n" +
			"  bronto setup app --agent claude --smoke ./smoke.sh --yes",
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			loc := "."
			if len(args) == 1 {
				loc = args[0]
			}
			t, err := appTarget(loc)
			if err != nil {
				return err
			}
			return runInstrument(cmd, f, t, instrument.AppDetector{})
		},
	}
	f.register(cmd)
	f.app = registerAppAgentFlags(cmd)
	return cmd
}

func newSetupComposeCmd() *cobra.Command {
	var f instrumentFlags
	cmd := &cobra.Command{
		Use:   "compose [file]",
		Short: "Add zero-code instrumentation to a Docker Compose stack: OBI with GenAI capture plus a collector",
		Long: "Reads a compose file (default: compose.yaml or docker-compose.yml here) and plans the\n" +
			"baseline tier: a bronto-obi-<service> sidecar (OpenTelemetry eBPF Instrumentation, GenAI\n" +
			"capture on) next to each service with an agent framework or LLM client, and\n" +
			"bronto-collector (exports OTLP/HTTP to Bronto), added to the end of the file's services,\n" +
			"plus their configuration in bronto/ next to it. Each sidecar shares its service's PID and\n" +
			"network namespaces (pid and network_mode service:<name>), finds its process by port, and\n" +
			"names it after the service; it runs privileged but needs neither the host's PID namespace\n" +
			"nor the Docker socket. --shared-obi plans one bronto-obi for every container instead,\n" +
			"privileged in the host's PID namespace and with the Docker socket mounted. The rest of the\n" +
			"file stays as it is, comments included; applying again replaces the services an earlier\n" +
			"run added. The ingestion key is read from BRONTO_INGEST_KEY (the shell or .env) and never\n" +
			"written into a file. OBI needs Linux with BTF (Docker Desktop's VM works). --tier auto\n" +
			"is the baseline; with --tier full, services built from local code with an agent\n" +
			"framework get code-change steps for a coding agent instead of a sidecar.\n\n" +
			"After applying, it offers to start the stack (docker compose up -d; --yes starts it,\n" +
			"--no-up skips it), then waits on a terminal for each service's first GenAI call and\n" +
			"prints it as it arrives (--wait, --no-wait; elsewhere only with --wait). Ctrl-C stops\n" +
			"waiting; bronto setup verify checks the same services later.",
		Example: "  bronto setup compose --dry-run\n" +
			"  bronto setup compose deploy/docker-compose.yml --dry-run --json\n" +
			"  bronto setup compose\n" +
			"  bronto setup compose --yes --wait 5m\n" +
			"  bronto setup compose --shared-obi --dry-run",
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			file := ""
			if len(args) == 1 {
				file = args[0]
			}
			t, err := composeTarget(file)
			if err != nil {
				return err
			}
			return runInstrument(cmd, f, t, instrument.ComposeDetector{})
		},
	}
	f.register(cmd)
	cmd.Flags().BoolVar(&f.noUp, "no-up", false, "don't offer to start the stack (docker compose up -d) after applying")
	cmd.Flags().BoolVar(&f.sharedOBI, "shared-obi", false, "one OBI for every container (host PID namespace, mounts the Docker socket) instead of a sidecar per service")
	return cmd
}

func newSetupClusterCmd() *cobra.Command {
	var f instrumentFlags
	cmd := &cobra.Command{
		Use:   "cluster [context]",
		Short: "Add zero-code instrumentation to a Kubernetes cluster: OBI DaemonSet with GenAI capture plus a collector",
		Long: "Lists the cluster's workloads with kubectl, read-only (default: the current context),\n" +
			"and plans the baseline tier: Helm values for the upstream OBI and collector charts (pinned\n" +
			"versions), with GenAI capture on, exporting to Bronto. Applying writes the values into\n" +
			"--out (default: here). When that directory is in a git repository, such as the GitOps\n" +
			"repository behind the cluster, they go to a new local branch instead, with a pull request\n" +
			"description in the git directory; the working tree and current branch stay untouched, and\n" +
			"nothing is pushed. --apply also installs them into the cluster: the ingestion key from\n" +
			"BRONTO_INGEST_KEY as secret bronto/bronto-ingest and both charts with helm, then waits on\n" +
			"a terminal for the first GenAI calls from the workloads it found (--wait, --no-wait).",
		Example: "  bronto setup cluster --dry-run\n" +
			"  bronto setup cluster kind-dev --dry-run --json\n" +
			"  bronto setup cluster --out ~/src/gitops/clusters/prod --yes\n" +
			"  BRONTO_INGEST_KEY=... bronto setup cluster kind-dev --apply --yes",
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			kctx := ""
			if len(args) == 1 {
				kctx = args[0]
			}
			return runInstrument(cmd, f, instrument.Target{Kind: instrument.KindCluster, Location: kctx}, instrument.ClusterDetector{Kubectl: instrumentKubectl})
		},
	}
	f.register(cmd)
	cmd.Flags().StringVar(&f.out, "out", ".", "directory to write the Helm values into; inside a git repository they go to a new local branch with a pull request description instead (never pushed)")
	cmd.Flags().BoolVar(&f.apply, "apply", false, "also install into the cluster with kubectl and helm (key from "+instrument.IngestKeyEnv+")")
	return cmd
}

var remoteRepoRe = regexp.MustCompile(`^(?:https?://)?(?:github\.com/)?([A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+?)(?:\.git)?/?$`)

func appTarget(loc string) (instrument.Target, error) {
	if info, err := os.Stat(loc); err == nil {
		if !info.IsDir() {
			return instrument.Target{}, clierr.New("usage_invalid_args", loc+" is a file, not a directory").
				WithHint("For a compose file, run bronto setup compose " + loc + ".")
		}
		return instrument.Target{Kind: instrument.KindApp, Location: loc}, nil
	}
	if m := remoteRepoRe.FindStringSubmatch(loc); m != nil {
		return instrument.Target{}, clierr.New("usage_invalid_args", "remote repositories ("+m[1]+") aren't supported yet").
			WithHint("Clone it and run bronto setup app <directory>.")
	}
	return instrument.Target{}, clierr.New("usage_invalid_args", "no directory "+loc)
}

func composeTarget(file string) (instrument.Target, error) {
	if file == "" {
		for _, name := range composeFileNames {
			if _, err := os.Stat(name); err == nil {
				file = name
				break
			}
		}
		if file == "" {
			return instrument.Target{}, clierr.New("usage_invalid_args", "no compose file here (compose.yaml, compose.yml, docker-compose.yaml or docker-compose.yml)").
				WithHint("Pass the file: bronto setup compose <file>.")
		}
	}
	if info, err := os.Stat(file); err != nil || info.IsDir() {
		return instrument.Target{}, clierr.New("usage_invalid_args", "no compose file "+file)
	}
	return instrument.Target{Kind: instrument.KindCompose, Location: file}, nil
}

func runInstrument(cmd *cobra.Command, f instrumentFlags, t instrument.Target, det instrument.Detector) error {
	tier, err := instrument.ParseTier(f.tier)
	if err != nil {
		return clierr.New("usage_invalid_flags", "--tier "+f.tier+": "+err.Error())
	}
	if f.noWait && cmd.Flags().Changed("wait") {
		return clierr.New("usage_conflicting_flags", "pass --wait or --no-wait, not both")
	}
	if f.json && !cmd.Flags().Changed("output") {
		if err := cmd.Flags().Set("output", "json"); err != nil {
			return err
		}
	}
	app, err := newApp(cmd, appOptions{noCredentials: true})
	if err != nil {
		return err
	}
	endpoint, err := instrumentEndpoint(app)
	if err != nil {
		return err
	}
	d, err := det.Detect(cmd.Context(), t)
	if err != nil {
		var ce *clierr.Error
		if errors.As(err, &ce) {
			return err
		}
		return clierr.New("instrument_detect_failed", err.Error())
	}
	// Run ids are for CI and tests only (the hidden --run-id, or the
	// collector's own variable): without one, nothing generated mentions
	// them.
	runID := f.runID
	if runID == "" {
		runID = os.Getenv(instrument.RunIDEnv)
	}
	if runID != "" && !runIDRe.MatchString(runID) {
		return clierr.New("usage_invalid_flags", "--run-id "+runID+": use letters, digits, '.', '_' and '-' (up to 64)")
	}
	pr := f.pr
	if t.Kind == instrument.KindCluster && f.out != "" && inGitRepo(cmd.Context(), f.out) {
		pr = true
	}
	p, err := instrument.DefaultPlanner{}.Plan(cmd.Context(), d, instrument.Options{
		Tier: tier, CaptureContent: f.captureContent, PR: pr, RunID: runID,
		Endpoint: endpoint, ServiceNamespace: f.namespace, Install: f.apply, SharedOBI: f.sharedOBI,
		ComposeDefaultFile: t.Kind == instrument.KindCompose && isDefaultComposeFile(t.Location),
	})
	if err != nil {
		return clierr.New("instrument_plan_failed", err.Error())
	}
	if f.app != nil && f.app.agent != "" {
		return runAppAgent(cmd, app, f, p)
	}
	if err := onboardingOutput(app, p, planText(p, regionOf(app))); err != nil {
		return err
	}
	if app.DryRun {
		return nil
	}
	if t.Kind == instrument.KindApp {
		// Nothing for the CLI to apply: the steps are for the user or their
		// coding agent. Then wait for the app's first GenAI call.
		rec := saveSetupRecord(app, p, timeNow())
		printNext(app, p, true)
		return waitAfterSetup(cmd, app, f, rec, true)
	}
	if !f.yes {
		if !app.StdoutIsTTY || !stdinIsTTY() {
			return clierr.New("usage_confirmation_required", "this plan requires confirmation").
				WithHint("Show this plan to the user, then rerun with --yes; or pass --dry-run to only plan.")
		}
		ok, err := confirm(cmd, app, "Apply? [y/N]: ", false)
		if err != nil {
			return err
		}
		if !ok {
			app.Notef("Nothing changed.\n")
			return nil
		}
	}
	if f.apply && os.Getenv(instrument.IngestKeyEnv) == "" {
		return clierr.New("usage_missing_ingest_key", instrument.IngestKeyEnv+" isn't set: --apply stores it as the collector's secret").
			WithHint("Export an ingestion-only key as " + instrument.IngestKeyEnv + ", never the CLI's management key.")
	}
	appliedAt := timeNow()
	res, err := instrumentApplier(p, f).Apply(cmd.Context(), p)
	actions := map[string]instrument.FileAction{}
	for _, fc := range p.Files {
		actions[filepath.Base(fc.Path)] = fc.Action
	}
	for _, w := range res.Written {
		verb := "created"
		if actions[filepath.Base(w)] == instrument.FileModify {
			verb = "updated"
		}
		app.Notef("✓ %s %s\n", displayPath(w), verb)
	}
	for _, r := range res.Ran {
		app.Notef("✓ ran %s\n", r)
	}
	if err != nil {
		return clierr.New("instrument_apply_failed", err.Error()).
			WithHint("Fix the cause and rerun; applying again replaces what an earlier run wrote or installed.")
	}
	if res.Branch != "" {
		app.Notef("✓ committed to local branch %s (%s); nothing was pushed\n", res.Branch, short(res.Commit))
		app.Notef("  pull request description: %s\n", res.PRDescription)
	}
	rec := saveSetupRecord(app, p, appliedAt)
	running := false
	switch t.Kind {
	case instrument.KindCompose:
		if running, err = composeUp(cmd, app, f, p); err != nil {
			return err
		}
	case instrument.KindCluster:
		running = f.apply
	}
	printNext(app, p, running)
	return waitAfterSetup(cmd, app, f, rec, running)
}

// confirm asks a yes/no question on the terminal; def is the answer to
// an empty line.
func confirm(cmd *cobra.Command, app *App, question string, def bool) (bool, error) {
	if _, err := fmt.Fprint(app.Stderr, question); err != nil {
		return false, err
	}
	line, err := readLine(cmd.InOrStdin())
	if err != nil && !errors.Is(err, io.EOF) {
		return false, err
	}
	switch strings.ToLower(strings.TrimSpace(line)) {
	case "y", "yes":
		return true, nil
	case "":
		return def, nil
	}
	return false, nil
}

// displayPath is path relative to the working directory when it is below
// it, else as is.
func displayPath(path string) string {
	wd, err := os.Getwd()
	if err != nil {
		return path
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return path
	}
	if rel, err := filepath.Rel(wd, abs); err == nil && !strings.HasPrefix(rel, "..") {
		return rel
	}
	return path
}

// isDefaultComposeFile reports whether file is the compose file docker
// compose picks in its directory without -f (and COMPOSE_FILE isn't set).
func isDefaultComposeFile(file string) bool {
	if os.Getenv("COMPOSE_FILE") != "" {
		return false
	}
	dir := filepath.Dir(file)
	for _, name := range composeFileNames {
		if _, err := os.Stat(filepath.Join(dir, name)); err == nil {
			return name == filepath.Base(file)
		}
	}
	return false
}

// composeFileNames are the files docker compose looks for, in its order.
var composeFileNames = []string{"compose.yaml", "compose.yml", "docker-compose.yaml", "docker-compose.yml"}

// ingestKeyAvailable reports whether docker compose will find the
// ingestion key: in the environment or in the .env file next to the
// compose file.
func ingestKeyAvailable(dir string) bool {
	if os.Getenv(instrument.IngestKeyEnv) != "" {
		return true
	}
	b, err := os.ReadFile(filepath.Join(dir, ".env")) // #nosec G304 -- the compose project's own .env
	if err != nil {
		return false
	}
	for _, line := range strings.Split(string(b), "\n") {
		k, v, ok := strings.Cut(strings.TrimSpace(line), "=")
		if ok && strings.TrimSpace(k) == instrument.IngestKeyEnv && strings.Trim(strings.TrimSpace(v), `"'`) != "" {
			return true
		}
	}
	return false
}

// composeUp starts the stack after applying, when the user wants it:
// --yes starts it, --no-up skips it, otherwise it asks. It reports
// whether the stack was started.
func composeUp(cmd *cobra.Command, app *App, f instrumentFlags, p instrument.Plan) (bool, error) {
	if f.noUp {
		return false, nil
	}
	dir := filepath.Dir(p.Target.Location)
	argv := instrument.ComposeUpArgs(filepath.Base(p.Target.Location), isDefaultComposeFile(p.Target.Location))
	if !ingestKeyAvailable(dir) {
		app.Notef("! %s isn't set (in the shell or %s): set it to an ingestion key, then start the stack.\n", instrument.IngestKeyEnv, displayPath(filepath.Join(dir, ".env")))
		return false, nil
	}
	if !f.yes {
		ok, err := confirm(cmd, app, "Start the stack now ("+instrument.ShellJoin(argv)+")? [Y/n]: ", true)
		if err != nil || !ok {
			return false, err
		}
	}
	var env []string
	if p.RunID != "" {
		env = []string{instrument.RunIDEnv + "=" + p.RunID}
	}
	app.Notef("Starting the stack (%s)...\n", instrument.ShellJoin(argv))
	start := time.Now()
	out, err := instrumentExec(cmd.Context(), instrument.Cmd{Argv: argv, Env: env, Dir: dir})
	if err != nil {
		if cmd.Context().Err() != nil {
			return false, cmd.Context().Err()
		}
		return false, clierr.New("instrument_apply_failed", "the files are written, but "+instrument.ShellJoin(argv)+" failed: "+lastLines(err.Error(), out)).
			WithHint("Fix the cause, start the stack with " + instrument.ShellJoin(argv) + ", then check it with bronto setup verify.")
	}
	app.Notef("✓ stack started (%s)\n", time.Since(start).Round(time.Second))
	return true, nil
}

// lastLines is an error message with the end of a command's output.
func lastLines(msg string, out []byte) string {
	lines := strings.Split(strings.TrimSpace(msg+"\n"+string(out)), "\n")
	if len(lines) > 12 {
		lines = lines[len(lines)-12:]
	}
	return strings.Join(lines, "\n")
}

// printNext lists the steps left for the user or their agent: those the
// CLI doesn't carry out, minus "use the app" (the wait says that). When
// the stack isn't running, starting it is one of them.
func printNext(app *App, p instrument.Plan, running bool) {
	var next []string
	keySet := p.Target.Kind == instrument.KindCompose && ingestKeyAvailable(filepath.Dir(p.Target.Location))
	for _, s := range p.Steps {
		switch {
		case s.Automated && s.Kind == instrument.StepRun && !running && s.Command != "":
			next = append(next, s.Summary, "$ "+s.Command)
		case s.Automated, useAppStep(s):
		case keySet && keyStep(s):
		default:
			next = append(next, s.Summary)
			if s.Command != "" {
				next = append(next, "$ "+s.Command)
			}
			for _, e := range s.Env {
				next = append(next, e.Name+"="+e.Value)
			}
		}
	}
	if len(next) == 0 {
		return
	}
	var b strings.Builder
	b.WriteString("Next, for you or your agent:\n")
	n := 0
	for _, line := range next {
		if strings.HasPrefix(line, "$ ") || strings.Contains(line, "=") && !strings.Contains(line, " ") {
			fmt.Fprintf(&b, "     %s\n", line)
			continue
		}
		n++
		fmt.Fprintf(&b, "  %d. %s\n", n, line)
	}
	app.Notef("%s", b.String())
}

// keyStep is the compose plan's "put the ingestion key in .env" step.
func keyStep(s instrument.Step) bool {
	return s.Kind == instrument.StepSetEnv && s.Service == instrument.CollectorName
}

// useAppStep is a plan's "use the app" step: no command, no env.
func useAppStep(s instrument.Step) bool {
	return s.Kind == instrument.StepRun && s.Command == "" && len(s.Env) == 0
}

// regionOf is the configured region, for display.
func regionOf(app *App) string {
	if v, ok := app.Config.Get("region"); ok {
		return v.Val
	}
	return ""
}

func short(sha string) string {
	if len(sha) > 12 {
		return sha[:12]
	}
	return sha
}

// instrumentEndpoint is the ingestion base URL generated configs send to:
// the configured ingest_url, else the region's endpoint.
func instrumentEndpoint(app *App) (string, error) {
	if _, ok := app.Config.Get("ingest_url"); ok {
		return ingestionEndpoint(app), nil
	}
	if r, _ := app.Config.Get("region"); r.Val == "" {
		return "", clierr.New("usage_region_required", "no region: the plan needs the ingestion endpoint").
			WithHint("Pass --region eu or --region us, or sign in first.")
	}
	return ingestionEndpoint(app), nil
}

// planText is the plan for a terminal: one line saying what happens,
// the files, the steps left for the user or their agent, and warnings.
// The JSON form (--json) has everything.
func planText(p instrument.Plan, region string) string {
	var b strings.Builder
	dest := "Bronto"
	if region != "" {
		dest += " (" + region + ")"
	}
	fmt.Fprintf(&b, "Plan: %s → %s\n", planHeadline(p), dest)
	dir := ""
	if p.Target.Kind == instrument.KindCompose {
		dir = filepath.Dir(p.Target.Location)
	}
	width := 0
	for _, fc := range p.Files {
		width = max(width, len(displayPath(filepath.Join(dir, fc.Path))))
	}
	for _, fc := range p.Files {
		fmt.Fprintf(&b, "  %-6s  %-*s  %s\n", fc.Action, width, displayPath(filepath.Join(dir, fc.Path)), fc.Summary)
	}
	keySet := p.Target.Kind == instrument.KindCompose && ingestKeyAvailable(dir)
	n := 0
	for _, s := range p.Steps {
		if s.Automated || useAppStep(s) || keySet && keyStep(s) {
			continue
		}
		if n == 0 {
			b.WriteString("  For you or your agent:\n")
		}
		n++
		fmt.Fprintf(&b, "    %d. %s\n", n, s.Summary)
		if s.Playbook != "" {
			fmt.Fprintf(&b, "       playbook %s, in %s\n", s.Playbook, strings.Join(s.Files, ", "))
		}
		if s.Command != "" {
			fmt.Fprintf(&b, "       $ %s\n", s.Command)
		}
		for _, e := range s.Env {
			fmt.Fprintf(&b, "       %s=%s\n", e.Name, e.Value)
		}
	}
	for _, w := range p.Warnings {
		fmt.Fprintf(&b, "  ! %s\n", w)
	}
	fmt.Fprintf(&b, "  Message content %s · %s tier · the full plan: --dry-run --json", onOffText(p.CaptureContent), p.Tier)
	return b.String()
}

// planHeadline says in a few words what a plan sets up.
func planHeadline(p instrument.Plan) string {
	full := []string{}
	for _, s := range p.Steps {
		if s.Kind == instrument.StepAgentEdit && s.Service != "" && !contains(full, s.Service) {
			full = append(full, s.Service)
		}
	}
	obi := []string{}
	for _, s := range p.Verify.Services {
		if !contains(full, s) {
			obi = append(obi, s)
		}
	}
	svcs := strings.Join(obi, ", ")
	switch p.Target.Kind {
	case instrument.KindCompose:
		h := "collector"
		shared := false
		for _, fc := range p.Files {
			shared = shared || strings.Contains(fc.Content, "\n  "+instrument.OBIName+":")
		}
		switch {
		case shared:
			h = "shared OBI for " + svcs + " + collector"
		case svcs != "":
			h = "OBI sidecar for " + svcs + " + collector"
		}
		if len(full) > 0 {
			h += "; code changes (full tier) for " + strings.Join(full, ", ")
		}
		return h
	case instrument.KindCluster:
		where := "the current context"
		if p.Target.Location != "" {
			where = p.Target.Location
		}
		return "OBI DaemonSet + collector in " + where
	}
	svc := p.Export.ServiceName
	if p.Tier == instrument.TierFull {
		comps := []string{}
		for _, c := range p.Detection.Components {
			if c.Category == "agent-framework" || c.Category == "llm-client" {
				comps = append(comps, c.Name)
			}
		}
		if len(comps) == 0 {
			return "instrument " + svc + " in code"
		}
		return "instrument " + svc + " in code (" + strings.Join(comps, ", ") + ")"
	}
	return "export " + svc + "'s telemetry"
}

func onOffText(b bool) string {
	if b {
		return "on"
	}
	return "off"
}
