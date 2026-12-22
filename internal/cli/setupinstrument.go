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
	"slices"
	"strings"
	"time"

	"github.com/bronto-community/bronto-cli/internal/clierr"
	"github.com/bronto-community/bronto-cli/internal/instrument"
	"github.com/bronto-community/bronto-cli/internal/instrument/canitrace"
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
	yes, json, captureContent     bool
	tier, serviceNamespace, runID string
	// After applying: wait for each service's first spans (see setupwatch.go).
	wait   time.Duration
	noWait bool
	// setup cluster only. pr is --pr: owner/repo, or prFromOrigin.
	out, pr              string
	apply, allNamespaces bool
	// namespaces are the Kubernetes namespaces to instrument (-n).
	namespaces []string
	// setup compose only.
	sharedOBI, noUp bool
	// setup app only: --agent and friends.
	app *appAgentFlags
	// Something already there: amend, replace or add.
	existing string
	// --undo removes what the recorded setup added; --force even where it
	// changed since.
	undo, force bool
	// setup compose and cluster: the ingestion key.
	keys keyFlags
	// ingestKey and keepSecret are what the cluster applier stores: set
	// after the key is planned (and created), not by flags.
	ingestKey  string
	keepSecret bool
	// github is --pr's client, set once the plan is approved.
	github *instrument.GitHub
}

func (f *instrumentFlags) register(cmd *cobra.Command) {
	fl := cmd.Flags()
	fl.BoolVar(&f.yes, "yes", false, "apply the displayed plan without prompting")
	fl.BoolVar(&f.json, "json", false, "print the plan as JSON (the same as -o json)")
	fl.StringVar(&f.tier, "tier", string(instrument.TierAuto), "auto, baseline (OBI with GenAI capture plus a collector, no code changes) or full (code instrumentation by a coding agent)")
	fl.BoolVar(&f.captureContent, "capture-content", false, "also send prompts, completions and tool arguments (off by default)")
	fl.StringVar(&f.serviceNamespace, "service-namespace", "", "service.namespace for the instrumented services (the log collection)")
	fl.DurationVar(&f.wait, "wait", defaultSetupWait, "after applying, wait up to this long for data from each service, a GenAI call from those that call an LLM (without --wait, only on a terminal)")
	fl.BoolVar(&f.noWait, "no-wait", false, "don't wait for data after applying")
	// CI and tests only: tag the verify run with a run id (the collector's
	// run-id processor, the smoke run's resource attribute). Also read from
	// BRONTO_INSTRUMENT_RUN_ID. Hidden: users never need it.
	fl.StringVar(&f.runID, "run-id", "", "tag the verify run with this id (CI)")
	_ = fl.MarkHidden("run-id")
	fl.StringVar(&f.existing, "existing", "", "when telemetry is already set up here: amend (change it: update an earlier bronto setup in place, give the rest a step to send to Bronto too), replace (Bronto's setup in its place) or add (Bronto's next to it)")
	fl.BoolVar(&f.undo, "undo", false, "remove exactly what bronto setup added to this target (from this machine's setup record), after showing the plan")
	fl.BoolVar(&f.force, "force", false, "with --undo: also remove what changed since setup added it")
	_ = cmd.RegisterFlagCompletionFunc("tier", cobra.FixedCompletions([]string{"auto", "baseline", "full"}, cobra.ShellCompDirectiveNoFileComp))
	_ = cmd.RegisterFlagCompletionFunc("existing", cobra.FixedCompletions([]string{"amend", "replace", "add"}, cobra.ShellCompDirectiveNoFileComp))
}

// registerKeys adds the ingestion key flags (setup compose and cluster).
func (f *instrumentFlags) registerKeys(cmd *cobra.Command) {
	fl := cmd.Flags()
	fl.BoolVar(&f.keys.rotate, "rotate-key", false, "create a new ingestion key even if the one stored for this target still works, roll it out, then revoke the old one")
	fl.StringVar(&f.keys.ttl, "key-ttl", "", "give a new ingestion key this lifetime (90d, 720h; at most 810d); default: no expiry")
	fl.BoolVar(&f.keys.fromEnv, "key-from-env", false, "use the ingestion key in "+instrument.IngestKeyEnv+" instead of creating one; nothing is created or stored in .env")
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
		return instrument.ClusterApplier{Out: f.out, Install: f.apply, IngestKey: f.ingestKey, KeepSecret: f.keepSecret, Exec: instrumentExec, GitHub: f.github}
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
			"--tier auto, code in Python, Node.js, Go, Java, .NET or Ruby, or with an agent framework or\n" +
			"LLM client, gets the full tier: code changes a coding agent makes by following the\n" +
			"OpenTelemetry skill for the language (ollygarden/opentelemetry-agent-skills, pinned and\n" +
			"checksum-verified) under Bronto's export rules, plus Bronto's GenAI playbook for an agent\n" +
			"framework. The plan (shown, or JSON with --json) is the contract that agent works from.\n" +
			"Remote repositories (owner/repo) aren't supported yet. Without --dry-run it prints the\n" +
			"steps for you or your agent, then waits on a terminal for the app's first spans, or its\n" +
			"first GenAI call when it calls an LLM (--wait, --no-wait). With --agent claude (prototype),\n" +
			"Claude Code runs headless with the plan, the skill and the playbooks, limited to reading\n" +
			"the repository and the skill, editing files here, running go mod tidy and go build for Go\n" +
			"and a pinned copy of the smoke script, and fetching from package registries, GitHub and\n" +
			"the OpenTelemetry docs. For an app that calls an LLM, the CLI then runs the smoke command\n" +
			"once with Bronto export and waits for its GenAI calls. For any other app it checks that the\n" +
			"app still builds (Go, Java, .NET, Ruby) or starts (Python, Node.js; --start names the\n" +
			"command, as python=... or node=... when there are both); telemetry that arrives is shown\n" +
			"as information, and bronto setup verify checks it later. The smoke run and the check run\n" +
			"in a temporary copy, so they leave nothing behind; one that fails runs again on the code\n" +
			"from before the agent, and failing there too it's not counted. In a git repository the\n" +
			"agent's changes are committed on a new branch,\n" +
			"bronto/setup-instrumentation, with your git configuration (if the commit fails they stay\n" +
			"uncommitted). --agent none prints the agent prompt instead.\n\n" + existingAndUndoHelp,
		Example: "  bronto setup app --dry-run\n" +
			"  bronto setup app ./services/agent --dry-run --json\n" +
			"  bronto setup app --tier baseline --dry-run\n" +
			"  bronto setup app ./services/agent\n" +
			"  bronto setup app --agent none > prompt.md\n" +
			"  bronto setup app --agent claude --smoke ./smoke.sh --yes\n" +
			"  bronto setup app ./services/api --agent claude --start 'npm run serve' --yes\n" +
			"  bronto setup app --agent claude --start python='gunicorn app:app' --start node='npm start' --yes\n" +
			"  bronto setup app --undo",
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
		Short: "Add zero-code instrumentation to a Docker Compose stack: OBI plus a collector",
		Long: "Reads a compose file (default: compose.yaml or docker-compose.yml here) and plans the\n" +
			"baseline tier: a bronto-obi-<service> sidecar (OpenTelemetry eBPF Instrumentation) next\n" +
			"to each service, and bronto-collector (exports OTLP/HTTP to Bronto), added to the end of\n" +
			"the file's services, plus their configuration in bronto/ next to it. OBI records HTTP,\n" +
			"gRPC, SQL, Redis and Kafka calls, and LLM calls with GenAI capture on: services where\n" +
			"setup finds an agent framework or LLM client are also checked for GenAI spans. The\n" +
			"collector and OBI themselves get no sidecar, nor does a one-shot job another service\n" +
			"waits for (depends_on condition service_completed_successfully, such as a migration).\n" +
			"A service behind compose profiles gets a sidecar with the same profiles (setup doesn't\n" +
			"wait for it), and the collector joins every network the instrumented services are on.\n" +
			"Each sidecar shares its service's PID and\n" +
			"network namespaces (pid and network_mode service:<name>), finds its process by port, and\n" +
			"names it after the service; it runs privileged but needs neither the host's PID namespace\n" +
			"nor the Docker socket. --shared-obi plans one bronto-obi for every container instead,\n" +
			"privileged in the host's PID namespace and with the Docker socket mounted. The rest of the\n" +
			"file stays as it is, comments included; applying again replaces the services an earlier\n" +
			"run added. The collector reads its ingestion key from BRONTO_INGEST_KEY, never from the\n" +
			"compose file: applying creates an ingestion-only key bronto-ingest-compose-<project>\n" +
			"(no expiry unless --key-ttl) and stores it in .env next to the file, which it adds to\n" +
			".gitignore in a git repository; a rerun reuses it, --rotate-key replaces it (the old\n" +
			"key is revoked once the stack runs with the new one), and --key-from-env uses yours from\n" +
			"the shell instead. OBI needs Linux with BTF (Docker Desktop's VM works). --tier auto\n" +
			"is the baseline; with --tier full, services built from local code with an agent\n" +
			"framework get code-change steps for a coding agent instead of a sidecar.\n\n" +
			"After applying, it offers to start the stack (docker compose up -d; --yes starts it,\n" +
			"--no-up skips it), then waits on a terminal for each service's first spans (a GenAI call\n" +
			"from those that call an LLM) and prints them as they arrive (--wait, --no-wait; elsewhere\n" +
			"only with --wait). The wait passes once each service that calls an LLM sent a GenAI call\n" +
			"and at least one span arrived; a quiet other service is listed, not a failure. Ctrl-C\n" +
			"stops waiting; bronto setup verify checks the same services later.\n\n" + existingAndUndoHelp,
		Example: "  bronto setup compose --dry-run\n" +
			"  bronto setup compose deploy/docker-compose.yml --dry-run --json\n" +
			"  bronto setup compose\n" +
			"  bronto setup compose --yes --wait 5m\n" +
			"  bronto setup compose --shared-obi --dry-run\n" +
			"  bronto setup compose --rotate-key --yes\n" +
			"  BRONTO_INGEST_KEY=... bronto setup compose --key-from-env --yes\n" +
			"  bronto setup compose --existing add --yes\n" +
			"  bronto setup compose --undo",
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
	f.registerKeys(cmd)
	cmd.Flags().BoolVar(&f.noUp, "no-up", false, "don't offer to start the stack (docker compose up -d) after applying")
	cmd.Flags().BoolVar(&f.sharedOBI, "shared-obi", false, "one OBI for every container (host PID namespace, mounts the Docker socket) instead of a sidecar per service")
	return cmd
}

func newSetupClusterCmd() *cobra.Command {
	var f instrumentFlags
	cmd := &cobra.Command{
		Use:   "cluster [context]",
		Short: "Add zero-code instrumentation to a Kubernetes cluster: OBI DaemonSet plus a collector",
		Long: "Lists the cluster's workloads with kubectl, read-only (default: the current context),\n" +
			"and plans the baseline tier for the namespaces you choose: Helm values for the upstream\n" +
			"OBI and collector charts (pinned versions), with GenAI capture on, exporting to Bronto.\n" +
			"OBI instruments every workload in those namespaces; workloads where setup finds an LLM\n" +
			"client are also checked for GenAI spans. Pass the namespaces with -n (repeatable), or\n" +
			"--all-namespaces for every namespace but the system ones. Without either, a terminal\n" +
			"lists the namespaces that have workloads (those with an LLM client marked AI) to pick\n" +
			"from; elsewhere setup cluster stops with usage_namespace_required and lists them. A -n\n" +
			"namespace with nothing deployed yet (a GitOps pull request may deploy there) only warns.\n\n" +
			"Applying writes the values into --out (default: here). When that directory is in a git\n" +
			"repository, such as the GitOps repository behind the cluster, they go to a new local\n" +
			"branch instead, with a pull request description in the git directory; the working tree\n" +
			"and current branch stay untouched, and nothing is pushed. --pr opens a pull request on\n" +
			"GitHub instead: on the repository given (--pr=owner/repo) or the origin of the clone --out\n" +
			"is in, through the GitHub API (no push, no local commit), on branch\n" +
			"bronto/instrument-cluster-<context>; rerunning updates that branch and its open pull\n" +
			"request. The token comes from GH_TOKEN, GITHUB_TOKEN or gh auth\n" +
			"token. --apply also installs them into the cluster: an ingestion-only key\n" +
			"bronto-ingest-cluster-<context> (created, no expiry unless --key-ttl; --key-from-env uses\n" +
			"BRONTO_INGEST_KEY instead) as secret bronto/bronto-ingest, labelled\n" +
			"app.kubernetes.io/managed-by=bronto-setup, and both charts with helm, then waits on a\n" +
			"terminal for the first spans from the workloads (a GenAI call from those that call an\n" +
			"LLM; --wait, --no-wait). A rerun keeps the key in the secret; --rotate-key replaces it,\n" +
			"restarts the collector and then revokes the old key. Without --apply no key is created.\n\n" +
			"On GKE Autopilot, EKS Fargate and OpenShift, OBI's privileged DaemonSet can't run: setup\n" +
			"cluster stops and says what to do instead.\n\n" + existingAndUndoHelp,
		Example: "  bronto setup cluster --dry-run\n" +
			"  bronto setup cluster kind-dev -n shop --dry-run --json\n" +
			"  bronto setup cluster -n shop -n agents --out ~/src/gitops/clusters/prod --yes\n" +
			"  bronto setup cluster prod -n shop --out ~/src/gitops/clusters/prod --pr --yes\n" +
			"  bronto setup cluster prod --all-namespaces --pr=acme/gitops --dry-run\n" +
			"  bronto setup cluster kind-dev -n shop --apply --yes\n" +
			"  BRONTO_INGEST_KEY=... bronto setup cluster kind-dev -n shop --apply --key-from-env --yes\n" +
			"  bronto setup cluster kind-dev --undo",
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			kctx := ""
			if len(args) == 1 {
				kctx = args[0]
				// --pr takes its value only with =: "--pr owner/repo" made
				// owner/repo the context.
				if f.pr == prFromOrigin && instrument.ValidRepo(kctx) && !isKubeContext(cmd.Context(), kctx) {
					return clierr.New("usage_invalid_args", kctx+" isn't a kube context").
						WithHint("For the pull request's repository, write --pr=" + kctx + ".")
				}
			}
			return runInstrument(cmd, f, instrument.Target{Kind: instrument.KindCluster, Location: kctx}, instrument.ClusterDetector{Kubectl: instrumentKubectl})
		},
	}
	f.register(cmd)
	f.registerKeys(cmd)
	cmd.Flags().StringVar(&f.out, "out", ".", "directory to write the Helm values into; inside a git repository they go to a new local branch with a pull request description instead (never pushed)")
	cmd.Flags().BoolVar(&f.apply, "apply", false, "also install into the cluster with kubectl and helm (key from "+instrument.IngestKeyEnv+")")
	cmd.Flags().StringVar(&f.pr, "pr", "", "open a pull request on GitHub: --pr=owner/repo, or --pr alone for the origin of the clone --out is in")
	cmd.Flags().Lookup("pr").NoOptDefVal = prFromOrigin
	cmd.Flags().StringSliceVarP(&f.namespaces, "namespace", "n", nil, "Kubernetes namespace to instrument, every workload in it; repeatable or comma-separated")
	cmd.Flags().BoolVar(&f.allNamespaces, "all-namespaces", false, "instrument every namespace but the system ones (instead of -n)")
	return cmd
}

// existingAndUndoHelp is the part of setup app, compose and cluster's
// help about what is already there and --undo.
const existingAndUndoHelp = "When telemetry is already set up there (a collector, OBI or Beyla, the OpenTelemetry\n" +
	"Operator, an OpenTelemetry SDK, or what an earlier bronto setup added that this machine has\n" +
	"no record of), applying stops and says what it found (a terminal asks): --existing amend\n" +
	"changes what is there (an earlier bronto setup is updated in place; the rest is kept and\n" +
	"gets a step to send to Bronto too; compose adds no second OBI), replace puts Bronto's setup\n" +
	"in its place (compose removes a foreign OBI; anything else gets a step to remove it), add\n" +
	"puts Bronto's next to it. A rerun of a setup recorded here updates it in place.\n\n" +
	"Everything setup adds is recorded per target in last-setup.json next to the CLI's config\n" +
	"(content hashes, no secrets), and --undo removes exactly that, after showing the plan:\n" +
	"stops what it started, restores or deletes the files, takes out the lines it added, deletes\n" +
	"its branch, secret and namespace, and revokes the keys it created. What changed since stops\n" +
	"it (a terminal asks); --force undoes it all the same."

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
		// COMPOSE_FILE names the project's files: the first is the main one.
		if v, base, _ := composeFileVar("."); v != "" {
			if entries := splitComposeFile(v, base, composePathSeparator(".")); len(entries) > 0 {
				file = displayPath(entries[0])
			}
		}
	}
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
	if f.keys.fromEnv && (f.keys.rotate || f.keys.ttl != "") {
		return clierr.New("usage_conflicting_flags", "--key-from-env uses your key: --rotate-key and --key-ttl are for keys setup creates")
	}
	if f.force && !f.undo {
		return clierr.New("usage_invalid_flags", "--force goes with --undo")
	}
	if f.allNamespaces && len(f.namespaces) > 0 {
		return clierr.New("usage_conflicting_flags", "pass -n/--namespace or --all-namespaces, not both")
	}
	var ttl time.Duration
	if f.keys.ttl != "" {
		if ttl, err = parseKeyTTL(f.keys.ttl); err != nil {
			return err
		}
	}
	if f.json && !cmd.Flags().Changed("output") {
		if err := cmd.Flags().Set("output", "json"); err != nil {
			return err
		}
	}
	if f.undo {
		return runUndo(cmd, f, t)
	}
	app, err := newApp(cmd, appOptions{noCredentials: true})
	if err != nil {
		return err
	}
	endpoint, err := instrumentEndpoint(app)
	if err != nil {
		return err
	}
	ctx := cmd.Context()
	ui := newSetupUI(app)
	defer ui.Close()
	if a, ok := ui.(*animUI); ok {
		a.bindContext(ctx) // Ctrl-C cuts the animation's pauses short
	}
	if f.app == nil || f.app.agent != "none" {
		ui.Intro(t)
	}
	ui.Start("Looking at what's there…", "")
	d, err := det.Detect(ctx, t)
	ui.Stop()
	if err != nil {
		var ce *clierr.Error
		if errors.As(err, &ce) {
			return err
		}
		return clierr.New("instrument_detect_failed", err.Error())
	}
	if d.Platform != nil && d.Platform.Blocks {
		msg, hint := d.Platform.Stop()
		return clierr.New("instrument_cluster_unsupported", msg).WithHint(hint)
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
	// The Kubernetes namespaces to instrument: -n, or the user's pick.
	if t.Kind == instrument.KindCluster && !f.allNamespaces {
		var ok bool
		if f.namespaces, ok, err = clusterNamespaces(cmd, app, f, d); err != nil || !ok {
			return err
		}
	}
	pr := f.pr != ""
	var prRepo, prPrefix string
	if pr {
		if prRepo, prPrefix, err = prTarget(ctx, f.pr, f.out); err != nil {
			return err
		}
	} else if t.Kind == instrument.KindCluster && f.out != "" && inGitRepo(ctx, f.out) {
		pr = true
	}
	// What setup recorded here before, and what is already there.
	target := manifestTarget(ctx, t)
	man, err := readManifest(t.Kind, target)
	if err != nil {
		app.Notef("! can't read the setup record (%v): treating this as a first setup\n", err)
		man = nil
	}
	valuesDir := "" // where an earlier setup cluster's Helm values would be
	if t.Kind == instrument.KindCluster && (f.pr == "" || f.pr == prFromOrigin) {
		valuesDir = f.out
	}
	found := findExisting(ctx, d, t.Location, valuesDir, man)
	agentRun := f.app != nil && f.app.agent == "claude"
	applying := !app.DryRun && (t.Kind != instrument.KindApp || agentRun)
	mode, proceed, err := decideExisting(cmd, app, f, found, applying)
	if err != nil || !proceed {
		return err
	}
	var composeFilesFor []string
	composeWarn := ""
	if t.Kind == instrument.KindCompose {
		composeFilesFor, composeWarn = composeFiles(t.Location)
	}
	// canitrace recipes for the code an agent instruments (the embedded
	// snapshot, or BRONTO_CANITRACE_DIR).
	var recipes *canitrace.Catalog
	if t.Kind == instrument.KindApp || t.Kind == instrument.KindCompose {
		if recipes, err = canitrace.Default(); err != nil {
			return clierr.New("instrument_plan_failed", err.Error())
		}
	}
	p, err := instrument.DefaultPlanner{}.Plan(ctx, d, instrument.Options{
		Tier: tier, CaptureContent: f.captureContent, PR: pr, RunID: runID,
		Endpoint: endpoint, ServiceNamespace: f.serviceNamespace, Install: f.apply, SharedOBI: f.sharedOBI,
		PRRepo: prRepo, PRPrefix: prPrefix, Namespaces: f.namespaces, AllNamespaces: f.allNamespaces,
		ComposeFiles: composeFilesFor,
		Existing:     found, ExistingMode: mode, Recipes: recipes,
	})
	if errors.Is(err, instrument.ErrNoWorkloads) {
		return clierr.New("instrument_no_workloads", err.Error()).
			WithHint("Deploy the workloads first, or name the namespaces they'll run in with -n (a GitOps pull request may deploy them).")
	}
	if err != nil {
		return clierr.New("instrument_plan_failed", err.Error())
	}
	if composeWarn != "" {
		p.Warnings = append(p.Warnings, composeWarn)
	}
	if mode == "" && instrument.NeedsDecision(found) {
		p.Warnings = append(p.Warnings, "Telemetry is already set up here (see "+strings.Join(existingNames(found), ", ")+"): applying stops unless --existing amend, replace or add says how to proceed.")
	}
	// The ingestion key (compose, cluster).
	var kc keyChoice
	gitignore := false
	switch t.Kind {
	case instrument.KindCompose:
		dir := filepath.Dir(t.Location)
		if kc, err = planComposeKey(f.keys, dir, composeProject(t.Location, d.Source), man, ttl); err != nil {
			return err
		}
		gitignore = kc.plan.Source == instrument.KeyCreate && gitignoreNeeded(ctx, dir)
		planComposeKeyFiles(&p, kc, dir, gitignore)
	case instrument.KindCluster:
		kctx := target
		if kc, err = planClusterKey(f.keys, f.apply, kctx, man, ttl, func() bool { return clusterSecretExists(ctx, t.Location) }); err != nil {
			return err
		}
		planClusterKeyStep(&p, kc)
	}
	if t.Kind != instrument.KindApp {
		p.Key = &kc.plan
	}
	if f.app != nil && f.app.agent != "" {
		return runAppAgent(cmd, app, ui, f, p, target)
	}
	ui.Detected(p)
	if err := onboardingOutput(app, p, ui.Style(planText(p, regionOf(app)))); err != nil {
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
		return waitAfterSetup(cmd, app, ui, f, rec, true)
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
	if p.PullRequest != nil {
		if f.github, err = githubClient(ctx); err != nil {
			return err
		}
	}
	appliedAt := timeNow()
	// Create the key first: the target is useless without it. It goes into
	// the record at once, so --undo revokes it even if what follows fails.
	var capp *App
	if kc.plan.Source == instrument.KeyCreate || len(kc.revoke) > 0 {
		if capp, err = newApp(cmd, appOptions{}); err != nil {
			var ce *clierr.Error
			if errors.As(err, &ce) {
				return ce.WithHint("Creating an ingestion key needs the CLI's credentials (bronto auth login). Or bring your own: export " + instrument.IngestKeyEnv + " and pass --key-from-env.")
			}
			return err
		}
		capp.notes = app.notes // its notices land above the live region too
	}
	var newKey *createdKey
	if kc.plan.Source == instrument.KeyCreate {
		ui.Start("Creating ingestion key "+kc.plan.Name+"…", "")
		k, err := createIngestKey(ctx, capp, kc.plan.Name, kc.ttl)
		if err != nil {
			ui.Fail("creating ingestion key " + kc.plan.Name)
			if k.ID != "" {
				recordManifest(app, t.Kind, target, func(m *setupManifest) { m.Keys = append(m.Keys, k.manifestKey) })
			}
			return err
		}
		ui.Stop()
		newKey, kc.secret = &k, k.secret
		recordManifest(app, t.Kind, target, func(m *setupManifest) { m.Keys = append(m.Keys, k.manifestKey) })
		app.Notef("✓ created ingestion key %s (%s)\n", k.Name, keyLife(k.ExpiresAt))
	}
	f.ingestKey = kc.secret
	f.keepSecret = kc.plan.Source == instrument.KeyReuse
	baseDir := f.out
	if t.Kind == instrument.KindCompose {
		baseDir = filepath.Dir(t.Location)
		if err := storeComposeKey(app, t, target, baseDir, kc, newKey, gitignore); err != nil {
			return err
		}
	}
	before := snapshotFiles(p, baseDir)
	nsExisted := t.Kind == instrument.KindCluster && f.apply && clusterNamespaceExists(ctx, t.Location)
	step := applyStepLabel(p, f)
	ui.Start(step+"…", "")
	res, err := instrumentApplier(p, f).Apply(ctx, p)
	if err != nil {
		ui.Fail(step)
	}
	ui.Stop()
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
	recordApplied(ctx, app, t, target, f, p, before, res, newKey, nsExisted)
	if err != nil {
		return clierr.New("instrument_apply_failed", err.Error()).
			WithHint("Fix the cause and rerun; applying again replaces what an earlier run wrote or installed. bronto setup " + string(t.Kind) + " --undo removes it.")
	}
	switch {
	case res.PRURL != "":
		verb := "updated"
		if res.PRCreated {
			verb = "opened"
		}
		app.Notef("✓ %s pull request %s (branch %s)\n", verb, res.PRURL, res.Branch)
		if res.Commit == "" {
			app.Notef("  the branch already had these files: no new commit\n")
		}
	case res.Branch != "":
		app.Notef("✓ committed to local branch %s (%s); nothing was pushed\n", res.Branch, short(res.Commit))
		app.Notef("  pull request description: %s\n", res.PRDescription)
	}
	rec := saveSetupRecord(app, p, appliedAt)
	running := false
	switch t.Kind {
	case instrument.KindCompose:
		upKey := "" // a new key: it must win over an old one in the shell
		if newKey != nil {
			upKey = newKey.secret
		}
		if running, err = composeUp(cmd, app, ui, f, p, upKey); err != nil {
			return err
		}
	case instrument.KindCluster:
		running = f.apply
		if running && newKey != nil && man.hasResource("helm-release") {
			// The collector reads the key at start: restart it on the new one.
			if err := restartCollector(ctx, app, t.Location); err != nil {
				return err
			}
		}
	}
	// Rotation: the new key is in use, so the old ones can go.
	if len(kc.revoke) > 0 {
		revokeOld(ctx, app, capp, t.Kind, target, kc.revoke, running)
	}
	printNext(app, p, running)
	return waitAfterSetup(cmd, app, ui, f, rec, running)
}

// applyStepLabel says what applying p does, for the animated renderer.
func applyStepLabel(p instrument.Plan, f instrumentFlags) string {
	switch {
	case p.PullRequest != nil:
		return "Pushing the branch and the pull request"
	case p.Target.Kind == instrument.KindCluster && f.apply:
		return "Installing OBI and the collector with Helm"
	case p.Target.Kind == instrument.KindCluster:
		return "Writing the Helm values"
	}
	return "Writing the files"
}

// confirm asks a yes/no question on the terminal; def is the answer to
// an empty line.
func confirm(cmd *cobra.Command, app *App, question string, def bool) (bool, error) {
	if _, err := fmt.Fprint(app.Stderr, question); err != nil {
		return false, err
	}
	line, err := readLineContext(cmd.Context(), cmd.InOrStdin())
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

// composeFiles is how setup's docker compose commands, run from the
// compose file's directory, name the compose files: as the user's own
// docker compose up there would. nil leaves it to docker compose: the
// file is the default one (so docker-compose.override.yml applies too),
// or the directory's .env sets COMPOSE_FILE and lists it. With COMPOSE_FILE
// in the environment they are its files, as -f (relative paths resolved
// against the working directory, not the compose file's). When
// COMPOSE_FILE leaves the file out, it is the file alone, and warn says
// why the user's own docker compose up won't start what setup added.
func composeFiles(file string) (files []string, warn string) {
	dir := filepath.Dir(file)
	abs, err := filepath.Abs(file)
	if err != nil {
		return []string{filepath.Base(file)}, ""
	}
	if v, base, fromEnv := composeFileVar(dir); v != "" {
		entries := splitComposeFile(v, base, composePathSeparator(dir))
		if !slices.ContainsFunc(entries, func(e string) bool { return canonicalPath(e) == canonicalPath(abs) }) {
			return []string{filepath.Base(file)}, "COMPOSE_FILE (" + v + ") doesn't list " + displayPath(file) + ": setup starts it with -f, but your own docker compose up won't start what setup added until you add it to COMPOSE_FILE."
		}
		if !fromEnv {
			return nil, "" // the directory's .env: docker compose reads it there
		}
		for i, e := range entries {
			if rel, err := filepath.Rel(filepath.Dir(abs), e); err == nil && !strings.HasPrefix(rel, "..") {
				entries[i] = rel
			}
		}
		return entries, ""
	}
	for _, name := range composeFileNames {
		if _, err := os.Stat(filepath.Join(dir, name)); err == nil {
			if name == filepath.Base(file) {
				return nil, ""
			}
			break
		}
	}
	return []string{filepath.Base(file)}, ""
}

// composeFileVar is COMPOSE_FILE: from the environment (fromEnv), whose
// relative paths are relative to the working directory, or else from the
// .env file in dir, whose relative paths are relative to dir. base is the
// directory they are relative to.
func composeFileVar(dir string) (value, base string, fromEnv bool) {
	if v := os.Getenv("COMPOSE_FILE"); v != "" {
		wd, err := os.Getwd()
		if err != nil {
			wd = "."
		}
		return v, wd, true
	}
	return dotenvValue(filepath.Join(dir, ".env"), "COMPOSE_FILE"), dir, false
}

// canonicalPath is path with symlinks resolved, when it exists.
func canonicalPath(path string) string {
	if p, err := filepath.EvalSymlinks(path); err == nil {
		return p
	}
	return path
}

func composePathSeparator(dir string) string {
	if v := os.Getenv("COMPOSE_PATH_SEPARATOR"); v != "" {
		return v
	}
	if v := dotenvValue(filepath.Join(dir, ".env"), "COMPOSE_PATH_SEPARATOR"); v != "" {
		return v
	}
	return string(os.PathListSeparator)
}

// splitComposeFile is COMPOSE_FILE's files as absolute paths, relative
// ones resolved against base.
func splitComposeFile(v, base, sep string) []string {
	var out []string
	for _, e := range strings.Split(v, sep) {
		if e = strings.TrimSpace(e); e == "" {
			continue
		}
		if !filepath.IsAbs(e) {
			e = filepath.Join(base, e)
		}
		if a, err := filepath.Abs(e); err == nil {
			e = a
		}
		out = append(out, e)
	}
	return out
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
	b, err := os.ReadFile(filepath.Join(dir, ".env")) // #nosec G304 -- the compose project's own .env (its directory: the user's argument, or setup's own record)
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
func composeUp(cmd *cobra.Command, app *App, ui setupUI, f instrumentFlags, p instrument.Plan, key string) (bool, error) {
	if f.noUp {
		return false, nil
	}
	dir := filepath.Dir(p.Target.Location)
	files, _ := composeFiles(p.Target.Location)
	argv := instrument.ComposeUpArgs(files)
	if key == "" && !ingestKeyAvailable(dir) {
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
	if key != "" {
		// The key setup just stored (or --key-from-env's): it wins over a
		// different one in the shell, which docker compose prefers to .env.
		env = append(env, instrument.IngestKeyEnv+"="+key)
	}
	ui.Start("Starting the stack ("+instrument.ShellJoin(argv)+")…", fmt.Sprintf("Starting the stack (%s)...\n", instrument.ShellJoin(argv)))
	start := time.Now()
	out, err := instrumentExec(cmd.Context(), instrument.Cmd{Argv: argv, Env: env, Dir: dir})
	if err != nil {
		ui.Fail("starting the stack")
	}
	ui.Stop()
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
	shown := func(i int) string {
		if pr := p.PullRequest; pr != nil && i < len(pr.Files) {
			return pr.Files[i]
		}
		return displayPath(filepath.Join(dir, p.Files[i].Path))
	}
	if pr := p.PullRequest; pr != nil {
		base := pr.Base
		if base == "" {
			base = "the default branch"
		}
		fmt.Fprintf(&b, "  Pull request on %s, branch %s → %s: %q\n", pr.Repo, pr.Branch, base, pr.Title)
	}
	width := 0
	for i := range p.Files {
		width = max(width, len(shown(i)))
	}
	for i, fc := range p.Files {
		fmt.Fprintf(&b, "  %-6s  %-*s  %s\n", fc.Action, width, shown(i), fc.Summary)
	}
	if p.Key != nil {
		fmt.Fprintf(&b, "  key     %s\n", keyText(p.Key))
	}
	for _, e := range p.Existing {
		how := ""
		switch {
		case e.Recorded:
			how = ": updated in place"
		case p.ExistingMode != "":
			how = ": --existing " + string(p.ExistingMode)
		}
		fmt.Fprintf(&b, "  found   %s%s\n", e.Label(), how)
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
		if s.Skill != nil {
			fmt.Fprintf(&b, "       OpenTelemetry skill %s (%s %s)\n", s.Skill.Name, s.Skill.Repo, s.Skill.Version)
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
		return "OBI DaemonSet (" + obiScope(p) + ") + collector in " + where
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

// obiScope says which namespaces a cluster plan's OBI instruments.
func obiScope(p instrument.Plan) string {
	for _, fc := range p.Files {
		if fc.Path == instrument.HelmOBIValues && strings.Contains(fc.Content, "k8s_namespace: '*'") {
			return "every namespace but the system ones"
		}
	}
	var ns []string
	for _, s := range p.Detection.Services {
		if contains(p.Verify.Services, s.Name) && !contains(ns, s.Namespace) {
			ns = append(ns, s.Namespace)
		}
	}
	if len(ns) == 1 {
		return "namespace " + ns[0]
	}
	return "namespaces " + strings.Join(ns, ", ")
}

func onOffText(b bool) string {
	if b {
		return "on"
	}
	return "off"
}
