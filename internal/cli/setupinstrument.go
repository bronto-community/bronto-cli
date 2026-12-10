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
	// setup cluster only.
	out   string
	apply bool
	// setup compose only.
	sharedOBI bool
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
	fl.StringVar(&f.runID, "run-id", "", "tag the smoke run with this id instead of a generated one")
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
			"aren't supported yet. Applying the plan itself isn't available yet: use --dry-run to only\n" +
			"plan. With --agent claude (prototype), Claude Code runs headless with the plan and the\n" +
			"embedded playbooks, limited to editing files here and running the --smoke command; bronto\n" +
			"then runs the smoke command once with Bronto export and a fresh run id and checks the\n" +
			"telemetry like setup verify. --agent none prints the agent prompt instead.",
		Example: "  bronto setup app --dry-run\n" +
			"  bronto setup app ./services/agent --dry-run --json\n" +
			"  bronto setup app --tier baseline --dry-run\n" +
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
			"written into a file. OBI needs Linux with BTF (Docker Desktop's VM works). The collector\n" +
			"tags telemetry with the run id only while BRONTO_INSTRUMENT_RUN_ID is set, for the verify\n" +
			"run. With --tier auto, services built from local code with an agent framework get\n" +
			"full-tier steps for a coding agent instead of a sidecar.",
		Example: "  bronto setup compose --dry-run\n" +
			"  bronto setup compose deploy/docker-compose.yml --dry-run --json\n" +
			"  bronto setup compose --yes --tier baseline\n" +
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
			"BRONTO_INGEST_KEY as secret bronto/bronto-ingest, both charts with helm, and the run id\n" +
			"on the collector for the verify run.",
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
		for _, name := range []string{"compose.yaml", "compose.yml", "docker-compose.yaml", "docker-compose.yml"} {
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
	runID := f.runID
	if runID == "" {
		runID = instrument.NewRunID(timeNow())
	} else if !runIDRe.MatchString(runID) {
		return clierr.New("usage_invalid_flags", "--run-id "+runID+": use letters, digits, '.', '_' and '-' (up to 64)")
	}
	pr := f.pr
	if t.Kind == instrument.KindCluster && f.out != "" && inGitRepo(cmd.Context(), f.out) {
		pr = true
	}
	p, err := instrument.DefaultPlanner{}.Plan(cmd.Context(), d, instrument.Options{
		Tier: tier, CaptureContent: f.captureContent, PR: pr, RunID: runID,
		Endpoint: endpoint, ServiceNamespace: f.namespace, Install: f.apply, SharedOBI: f.sharedOBI,
	})
	if err != nil {
		return clierr.New("instrument_plan_failed", err.Error())
	}
	if f.app != nil && f.app.agent != "" {
		return runAppAgent(cmd, app, f, p)
	}
	if err := onboardingOutput(app, p, planText(p)); err != nil {
		return err
	}
	if app.DryRun {
		return nil
	}
	if !f.yes {
		if !app.StdoutIsTTY || !stdinIsTTY() {
			return clierr.New("usage_confirmation_required", "this plan requires confirmation").
				WithHint("Show this plan to the user, then rerun with --yes; or pass --dry-run to only plan.")
		}
		if _, err := fmt.Fprint(app.Stderr, "Apply this plan? [y/N]: "); err != nil {
			return err
		}
		line, err := readLine(cmd.InOrStdin())
		if err != nil && !errors.Is(err, io.EOF) {
			return err
		}
		if !strings.EqualFold(strings.TrimSpace(line), "y") {
			app.Notef("Nothing changed.\n")
			return nil
		}
	}
	if f.apply && os.Getenv(instrument.IngestKeyEnv) == "" {
		return clierr.New("usage_missing_ingest_key", instrument.IngestKeyEnv+" isn't set: --apply stores it as the collector's secret").
			WithHint("Export an ingestion-only key as " + instrument.IngestKeyEnv + ", never the CLI's management key.")
	}
	res, err := instrumentApplier(p, f).Apply(cmd.Context(), p)
	if errors.Is(err, instrument.ErrNotImplemented) {
		return clierr.New("instrument_not_implemented", "applying a plan isn't available yet; nothing was changed").
			WithHint("Rerun with --dry-run --json and hand the plan to a coding agent, or write the files in the plan yourself.")
	}
	for _, w := range res.Written {
		app.Notef("wrote %s\n", w)
	}
	for _, r := range res.Ran {
		app.Notef("ran %s\n", r)
	}
	if err != nil {
		return clierr.New("instrument_apply_failed", err.Error()).
			WithHint("Fix the cause and rerun; applying again replaces what an earlier run wrote or installed.")
	}
	if res.Branch != "" {
		app.Notef("committed to local branch %s (%s); nothing was pushed\n", res.Branch, short(res.Commit))
		app.Notef("pull request description: %s\n", res.PRDescription)
	}
	next := []string{}
	for _, s := range p.Steps {
		if !s.Automated && s.Command != "" {
			next = append(next, "  $ "+s.Command)
		} else if !s.Automated {
			next = append(next, "  "+s.Summary)
		}
		if s.Kind == instrument.StepVerify {
			next = append(next, "  $ "+s.Command)
		}
	}
	if len(next) > 0 {
		app.Notef("Next:\n%s\n", strings.Join(next, "\n"))
	}
	return nil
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

// planText is the plan for a terminal.
func planText(p instrument.Plan) string {
	var b strings.Builder
	loc := p.Target.Location
	if loc == "" {
		loc = "(current context)"
	}
	fmt.Fprintf(&b, "Plan for %s %s: %s tier, message content %s, run id %s\n", p.Target.Kind, loc, p.Tier, map[bool]string{true: "on", false: "off"}[p.CaptureContent], p.RunID)
	fmt.Fprintf(&b, "Exports to %s over OTLP/HTTP; the key comes from %s.\n", p.Export.Endpoint, p.Export.KeyEnv)
	found := make([]string, 0, len(p.Detection.Components)+len(p.Detection.Services))
	for _, c := range p.Detection.Components {
		found = append(found, c.Name)
	}
	for _, s := range p.Detection.Services {
		names := []string{}
		for _, c := range s.Components {
			names = append(names, c.Name)
		}
		svc := s.Name
		if s.Namespace != "" {
			svc = s.Namespace + "/" + s.Name
		}
		if len(names) > 0 {
			svc += " (" + strings.Join(names, ", ") + ")"
		}
		found = append(found, svc)
	}
	if len(found) > 0 {
		label := "Found"
		if len(p.Detection.Services) > 0 {
			label = "Services"
		}
		fmt.Fprintf(&b, "%s: %s\n", label, strings.Join(found, ", "))
	}
	b.WriteString("\nSteps:\n")
	for i, s := range p.Steps {
		who := "you or your agent"
		if s.Automated {
			who = "bronto"
		}
		fmt.Fprintf(&b, "  %d. [%s, %s] %s\n", i+1, s.Tier, who, s.Summary)
		if s.Playbook != "" {
			fmt.Fprintf(&b, "     playbook: %s\n", s.Playbook)
		}
		if len(s.Files) > 0 {
			fmt.Fprintf(&b, "     files: %s\n", strings.Join(s.Files, ", "))
		}
		if s.Command != "" {
			fmt.Fprintf(&b, "     $ %s\n", s.Command)
		}
		for _, e := range s.Env {
			fmt.Fprintf(&b, "     %s=%s\n", e.Name, e.Value)
		}
	}
	if len(p.Files) > 0 {
		b.WriteString("\nFiles:\n")
		dir := ""
		if p.Target.Kind == instrument.KindCompose {
			dir = filepath.Dir(p.Target.Location)
		}
		for _, fc := range p.Files {
			fmt.Fprintf(&b, "  %s %s: %s\n", fc.Action, filepath.Join(dir, fc.Path), fc.Summary)
		}
		b.WriteString("  (contents: --json, or -o json --jq '.files[].content')\n")
	}
	for _, w := range p.Warnings {
		fmt.Fprintf(&b, "\nWarning: %s", w)
	}
	if len(p.Warnings) > 0 {
		b.WriteString("\n")
	}
	fmt.Fprintf(&b, "\nThen check: %s", p.Verify.Command)
	return b.String()
}
