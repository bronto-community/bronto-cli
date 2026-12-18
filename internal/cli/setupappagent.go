package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/bronto-community/bronto-cli/internal/bronto"
	"github.com/bronto-community/bronto-cli/internal/clierr"
	"github.com/bronto-community/bronto-cli/internal/instrument"
	"github.com/bronto-community/bronto-cli/internal/instrument/agent"
	"github.com/bronto-community/bronto-cli/internal/instrument/canitrace"
	"github.com/bronto-community/bronto-cli/internal/instrument/ollygarden"
	"github.com/bronto-community/bronto-cli/internal/instrument/playbooks"
	"github.com/bronto-community/bronto-cli/internal/output"
	"github.com/bronto-community/bronto-cli/internal/timerange"
	"github.com/spf13/cobra"
)

// bronto setup app --agent: the full tier, carried out by a headless
// coding agent. detect → plan → prompt (plan + the OpenTelemetry skill for
// the app's language + embedded GenAI playbooks) → agent edits the code →
// for an AI app, a smoke run with Bronto export → wait for the app's first
// GenAI call → setup verify's checks; for any other app, a check run that
// it still builds or starts (telemetry shown as information) → summary.
// --agent none prints the prompt.

type appAgentFlags struct {
	agent, smoke, model, serviceName string
	start                            []string
	maxTurns                         int
	maxBudgetUSD                     float64
	smokeTimeout                     time.Duration
}

// The agent's caps: an AI app's run does two layers (the OpenTelemetry
// skill's base layer, then the GenAI playbooks), so it gets more.
const (
	defaultMaxTurns     = 30
	defaultMaxBudgetUSD = 3.0
	bothMaxTurns        = 50
	bothMaxBudgetUSD    = 5.0
)

// agentWait is how long --agent waits for the smoke run's GenAI calls
// unless --wait says otherwise.
const agentWait = 2 * time.Minute

func registerAppAgentFlags(cmd *cobra.Command) *appAgentFlags {
	f := &appAgentFlags{}
	fl := cmd.Flags()
	fl.StringVar(&f.agent, "agent", "", "carry out the full tier with a coding agent: claude (runs Claude Code headless), or none (print the agent prompt and playbooks)")
	fl.StringVar(&f.smoke, "smoke", "", "command that runs the app once (default ./smoke.sh when the directory has one); the agent may run a pinned copy of the script, and bronto runs it after the agent, in a temporary copy, with Bronto export")
	fl.StringArrayVar(&f.start, "start", nil, "with --agent, for an app without GenAI code and no smoke command: the command that starts the app for the check run, as lang=command (python, node) when it has more than one to start (default: detected, such as npm start or python main.py)")
	fl.StringVar(&f.model, "model", "sonnet", "with --agent claude: the model")
	fl.IntVar(&f.maxTurns, "max-turns", defaultMaxTurns, fmt.Sprintf("with --agent claude: stop the agent after this many turns (default %d when the agent does both the OpenTelemetry base layer and the GenAI layer)", bothMaxTurns))
	fl.Float64Var(&f.maxBudgetUSD, "max-budget-usd", defaultMaxBudgetUSD, fmt.Sprintf("with --agent claude: stop the agent after spending this much (default %g when the agent does both layers)", bothMaxBudgetUSD))
	fl.StringVar(&f.serviceName, "service-name", "", "service.name for the app (default: the directory name)")
	fl.DurationVar(&f.smokeTimeout, "smoke-timeout", 5*time.Minute, "how long the smoke run may take")
	_ = cmd.RegisterFlagCompletionFunc("agent", cobra.FixedCompletions([]string{"claude", "none"}, cobra.ShellCompDirectiveNoFileComp))
	return f
}

// Seams for tests.
var (
	runAgent = agent.RunClaude
	// hasRecipes: a canitrace recipe covers one of the plan's GenAI steps.
	hasRecipes = agent.HasRecipes
	// fetchSkill downloads and verifies an OpenTelemetry skill.
	fetchSkill = func(ctx context.Context, name string) (ollygarden.Skill, error) {
		return ollygarden.Fetcher{}.Fetch(ctx, name)
	}
)

// appAgentSummary is what an agent run did.
type appAgentSummary struct {
	Target    string   `json:"target"`
	Playbooks []string `json:"playbooks"`
	// Skills are the OpenTelemetry skills the base layer followed.
	Skills   []string     `json:"skills,omitempty"`
	Agent    agent.Result `json:"agent"`
	Changed  []string     `json:"changed_files,omitempty"`
	DiffStat string       `json:"diff_stat,omitempty"`
	NewFiles []string     `json:"new_files,omitempty"`
	// Branch and Commit: the changes committed on their own branch (in a
	// git repository); CommitError why they weren't.
	Branch      string `json:"branch,omitempty"`
	Commit      string `json:"commit,omitempty"`
	CommitError string `json:"commit_error,omitempty"`
	SmokeRunID  string `json:"smoke_run_id,omitempty"` // only with the hidden --run-id
	SmokeError  string `json:"smoke_error,omitempty"`
	// SmokeNotChecked: the smoke run failed on the code from before the
	// agent too (or couldn't run), so it says nothing about the change;
	// not a failure, like a check that is not_checked.
	SmokeNotChecked string `json:"smoke_not_checked,omitempty"`
	// LockfileErrors: lock files of changed manifests bronto couldn't
	// update, and why (the branch may not install with npm ci).
	LockfileErrors []string           `json:"lockfile_errors,omitempty"`
	Verify         *instrument.Report `json:"verify,omitempty"`
	// Checks: an app without GenAI code is checked to still build or
	// start, in place of the smoke run and verify.
	Checks []appCheckResult `json:"checks,omitempty"`
	// Telemetry is what arrived from the check run, information only
	// (TelemetryNote why there's none).
	Telemetry     *instrument.Report `json:"telemetry,omitempty"`
	TelemetryNote string             `json:"telemetry_note,omitempty"`
	Link          string             `json:"link,omitempty"`
}

func runAppAgent(cmd *cobra.Command, app *App, ui setupUI, f instrumentFlags, p instrument.Plan, target string) error {
	af := f.app
	if af.agent != "claude" && af.agent != "none" {
		return clierr.New("usage_invalid_flags", "--agent "+af.agent+": expected claude or none")
	}
	// Resolve symlinks (macOS /tmp is /private/tmp) so the agent's cwd and
	// its edit rules name the same real path.
	dir, err := agent.ResolveDir(p.Target.Location)
	if err != nil {
		return clierr.New("usage_invalid_args", "can't resolve "+p.Target.Location+": "+err.Error())
	}
	if af.serviceName != "" {
		renameService(&p, af.serviceName)
	}
	smoke := af.smoke
	if smoke == "" {
		if _, err := os.Stat(filepath.Join(dir, "smoke.sh")); err == nil {
			smoke = "./smoke.sh"
		}
	}
	files, err := agent.Snapshot(dir)
	if err != nil {
		return err
	}
	recipes, err := canitrace.Default()
	if err != nil {
		return clierr.New("instrument_plan_failed", err.Error())
	}
	// The base layer (an OpenTelemetry skill for the app's language) and
	// the GenAI layer (playbooks): an app without GenAI code gets a check
	// run in place of the smoke run and the GenAI wait.
	skills := agent.Skills(p)
	genai := agent.GenAISteps(p)
	if len(skills) == 0 && len(agent.Playbooks(p)) == 0 {
		return noPlaybookError()
	}
	var checks []appCheck
	if genai {
		if len(af.start) > 0 {
			return clierr.New("usage_invalid_flags", "--start is for an app without GenAI code: an AI app is run with its smoke command").
				WithHint("Pass the command that runs the app once as --smoke.")
		}
	} else if checks, err = appChecks(dir, skills, smoke, af.start, af.smokeTimeout); err != nil {
		return err
	}
	if len(skills) > 0 && genai {
		if !cmd.Flags().Changed("max-turns") {
			af.maxTurns = bothMaxTurns
		}
		if !cmd.Flags().Changed("max-budget-usd") {
			af.maxBudgetUSD = bothMaxBudgetUSD
		}
	}
	bare := os.Getenv("ANTHROPIC_API_KEY") != ""
	in := agent.PromptInput{Plan: p, Dir: dir, Smoke: smoke, Files: agent.Names(files), Recipes: recipes, Commands: agentCommands(dir, skills, af.smokeTimeout)}
	guard := webFetchGuard()
	if len(skills) > 0 && (af.agent == "none" || !bare && guard != "") {
		in.WebDomains = agent.WebDomains
	}
	if len(skills) > 0 && !app.DryRun {
		in.Skills, err = fetchSkills(cmd.Context(), ui, skills)
		switch {
		case err != nil && genai && hasRecipes(p, recipes):
			// The GenAI layer alone still has measured versions to go by.
			app.Notef("Warning: %s\nContinuing with the GenAI layer only (the canitrace recipe and playbooks), without the OpenTelemetry base layer.\n", err.Error())
			p = agent.WithoutSkills(p)
			in.Plan, in.Skills, in.WebDomains = p, nil, nil
			if !cmd.Flags().Changed("max-turns") {
				af.maxTurns = defaultMaxTurns
			}
			if !cmd.Flags().Changed("max-budget-usd") {
				af.maxBudgetUSD = defaultMaxBudgetUSD
			}
		case err != nil:
			return err
		}
	}
	// The agent may run a pinned copy of the smoke script while it works
	// (see pinSmoke); bronto's own smoke run afterwards uses the real one.
	unpin := func() {}
	if smoke != "" && af.agent == "claude" && !app.DryRun {
		pinned, cleanup, err := pinSmoke(cmd.Context(), dir, smoke)
		if err != nil {
			return err
		}
		var once sync.Once
		unpin = func() { once.Do(cleanup) }
		defer unpin()
		in.SmokePinned = pinned
	}
	prompt, err := agent.BuildPrompt(in)
	if errors.Is(err, agent.ErrNoPlaybook) {
		return noPlaybookError()
	}
	if err != nil {
		return err
	}
	if af.agent == "none" {
		_, err := fmt.Fprintln(app.Stdout, prompt)
		return err
	}

	ui.Detected(p)
	app.Notef("%s\n", ui.Style(planText(p, regionOf(app))))
	if smoke == "" && genai {
		return clierr.New("usage_invalid_flags", "no smoke command: the directory has no smoke.sh").
			WithHint("Pass --smoke '<command that runs the app once>'.")
	}
	if app.DryRun {
		app.Notef("\nWould run Claude Code in %s (model %s, at most %d turns, $%.2f) with %s.\n", dir, af.model, af.maxTurns, af.maxBudgetUSD, agentGuides(p))
		for _, c := range checks {
			if c.notChecked != "" {
				app.Notef("Then it couldn't check the %s app: %s.\n", c.language, c.notChecked)
			} else {
				app.Notef("Then check: %s\n", c.command)
			}
		}
		// The human plan went to stderr; --json/-o json still gets the
		// plan on stdout, as without --agent.
		if format, err := app.DetectFormat(false); err != nil || format != output.FormatTable || len(app.FieldFilter) > 0 || app.ListFieldsOnly {
			return onboardingOutput(app, p, "")
		}
		return nil
	}
	key := os.Getenv(instrument.IngestKeyEnv)
	if key == "" && genai {
		return clierr.New("usage_missing_ingest_key", instrument.IngestKeyEnv+" isn't set: the smoke run needs an ingestion key to send telemetry").
			WithHint("Export " + instrument.IngestKeyEnv + " with an ingestion-role key, then rerun.")
	}
	if !f.yes {
		if !app.StdoutIsTTY || !stdinIsTTY() {
			return clierr.New("usage_confirmation_required", "this plan requires confirmation").
				WithHint("Show this plan to the user, then rerun with --yes; or pass --dry-run to only plan.")
		}
		app.Notef("Let Claude Code change the code in %s? [y/N]: ", dir)
		line, err := readLineContext(cmd.Context(), cmd.InOrStdin())
		if err != nil && !errors.Is(err, io.EOF) {
			return err
		}
		if !strings.EqualFold(strings.TrimSpace(line), "y") {
			app.Notef("Nothing changed.\n")
			return nil
		}
	}

	ctx := cmd.Context()
	// The code as it was before the agent, for a failing check or smoke
	// run to be run again on.
	pre, preCleanup, perr := checkCopy(ctx, dir)
	defer preCleanup()
	if perr != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		pre = ""
	}
	sum := appAgentSummary{Target: dir, Playbooks: append([]string{}, agent.Playbooks(p)...), Skills: agent.SkillNames(p)}
	before, err := agent.Snapshot(dir)
	if err != nil {
		return err
	}
	pyCache, err := agent.PyCacheDirs(dir)
	if err != nil {
		return err
	}
	ui.AgentStart(dir, fmt.Sprintf("\nRunning Claude Code (model %s, at most %d turns, $%.2f)...\n", af.model, af.maxTurns, af.maxBudgetUSD))
	progress := app.Stderr
	if ui.Animated() { // the live view shows the agent's calls and edits instead
		progress = io.Discard
	}
	res, err := runAgent(ctx, agent.ClaudeOptions{
		Dir: dir, Smoke: in.SmokePinned, ReadDirs: agentReadDirs(ctx, dir, in.Skills), MaxTurns: af.maxTurns, MaxBudgetUSD: af.maxBudgetUSD, Model: af.model,
		Bare: bare, OnEvent: ui.AgentEvent, Commands: in.Commands, WebDomains: in.WebDomains, WebFetchGuard: guard,
	}, prompt, progress, ui.Output())
	unpin() // only the agent runs the pinned copy
	// The agent's environment keeps Python from writing bytecode, but a
	// smoke script may turn that back on; what it wrote reaching the app
	// through the pinned copy's symlinks doesn't stay in the tree.
	if _, err := agent.RemoveNewPyCacheDirs(dir, pyCache); err != nil {
		app.Notef("! couldn't remove the Python bytecode the agent's runs left: %v\n", err)
	}
	sum.Agent = res
	if err != nil {
		ui.Fail("Claude Code failed")
		return clierr.New("instrument_agent_failed", "the coding agent failed: "+err.Error())
	}
	ui.Done(fmt.Sprintf("Claude Code finished · %d turns · %s · $%.2f", res.Turns, res.Wall.Round(time.Second), res.CostUSD))
	after, err := agent.Snapshot(dir)
	if err != nil {
		return err
	}
	sum.Changed = agent.ChangedFiles(before, after)
	if len(res.DeniedEdits) > 0 || len(sum.Changed) == 0 {
		return agentNoEditsError(res, sum.Changed)
	}
	// The lock files of the manifests the agent changed, so the branch
	// installs with npm ci or a frozen bundle install too.
	if locks, problems := syncLockfiles(ctx, ui, dir, sum.Changed); len(locks) > 0 || len(problems) > 0 {
		if err := ctx.Err(); err != nil {
			return err
		}
		for _, l := range locks {
			app.Notef("✓ updated %s\n", l)
		}
		for _, pr := range problems {
			app.Notef("! lock file not updated: %s\n", pr)
		}
		sum.LockfileErrors = problems
		if len(locks) > 0 {
			if after, err = agent.Snapshot(dir); err != nil {
				return err
			}
			sum.Changed = agent.ChangedFiles(before, after)
		}
	}
	sum.DiffStat, sum.NewFiles = gitChanges(ctx, dir)
	commit := commitAgentChanges(ctx, dir, sum.Changed, p)
	sum.Branch, sum.Commit, sum.CommitError = commit.Branch, commit.Commit, commit.Err
	recordAgentChanges(app, target, dir, before, after, sum.Changed, commit)
	if head, hint, ok := commitLines(commit); ok && ui.Animated() {
		app.Notef("✓ %s\n%s\n", head, paint(sgrDim, hint))
	} else if t := commitText(commit); t != "" {
		app.Notef("%s\n", t)
	}

	if !genai {
		return runBaseChecks(cmd, app, ui, f, p, checks, pre, key, &sum)
	}
	sum.SmokeRunID = p.RunID
	startedAt := timeNow()
	var watched instrument.WatchResult
	// Like the check run: in a temporary copy, and again on the code from
	// before the agent when it fails.
	smokeRes := runAppChecks(ctx, ui, dir, pre, []appCheck{smokeCheck(smoke, af.smokeTimeout)}, smokeEnv(p, key, p.RunID), checkEnv(p, ""))
	if err := ctx.Err(); err != nil {
		return err
	}
	switch r := smokeRes[0]; r.Status {
	case checkFailed:
		sum.SmokeError = r.Detail
	case checkNotChecked:
		sum.SmokeNotChecked = r.Detail
		saveSetupRecord(app, p, startedAt) // for bronto setup verify once the app runs
	default:
		rec := saveSetupRecord(app, p, startedAt)
		capp, err := newApp(cmd, appOptions{})
		if err != nil {
			return err
		}
		capp.notes = app.notes // its notices land above the live region too
		wait := agentWait
		if cmd.Flags().Changed("wait") {
			wait = f.wait
		}
		if !f.noWait {
			w := noteWriter(app)
			q := &brontoQuerier{app: capp, client: bronto.NewClient(capp.HTTPClient, capp.Config.BaseURL()), from: rec.AppliedAt.Add(-watchSkew)}
			ui.Waiting(w, fmt.Sprintf("Waiting for the smoke run's GenAI calls (up to %s)...", humanDuration(wait)), rec.Services)
			var fetch traceFetcher
			if ui.Animated() {
				fetch = genaiTraceFetcher(ctx, q)
			}
			watched, err = instrument.Watch(ctx, q,
				instrument.WatchRequest{Services: rec.Services, GenAIServices: rec.GenAIServices, RunID: rec.RunID, Poll: verifyPoll, Timeout: wait, TraceIDs: fetch != nil}, setupClock,
				func(a instrument.Arrival) { ui.Arrival(w, a, len(a.Service), fetch) })
			ui.Stop()
			if err != nil {
				return err
			}
		}
		rep, err := checkSince(ctx, capp, rec, "since the smoke run")
		if err != nil {
			return err
		}
		sum.Verify = &rep
		if spec, err := timerange.Resolve("1h", "", "", nil); err == nil {
			sum.Link, _ = searchWebURL(ctx, capp, nil, "", instrument.BaseWhere(rec.Services, rec.RunID), spec)
		}
	}
	// The animated renderer ends a healthy run with the link, celebrated.
	celebrate := ui.Animated() && sum.Link != "" && sum.SmokeError == "" && sum.Verify != nil && sum.Verify.ExitCode == 0
	shown := sum
	if celebrate {
		shown.Link = ""
	}
	// The animated renderer shows the agent's Markdown summary readably.
	if r, ok := ui.(interface{ AgentSummary(string) string }); ok && strings.TrimSpace(shown.Agent.Summary) != "" {
		shown.Agent.Summary = r.AgentSummary(shown.Agent.Summary)
	}
	if err := onboardingOutput(app, sum, ui.Style(summaryText(shown))); err != nil {
		return err
	}
	if celebrate {
		ui.Finish(app.Stdout, "", sum.Link, nextStep(watched))
	}
	switch {
	case sum.SmokeError != "":
		return &StatusExit{Code: 1, Status: "smoke_failed"}
	case sum.Verify != nil && sum.Verify.ExitCode != 0:
		return &StatusExit{Code: sum.Verify.ExitCode, Status: string(sum.Verify.Status)}
	}
	return nil
}

// noPlaybookError: nothing the detection found has a playbook or an
// OpenTelemetry skill.
func noPlaybookError() error {
	return clierr.New("instrument_plan_failed", "no OpenTelemetry skill or playbook covers what was found here, so there's nothing for an agent to follow").
		WithHint("Check the detection with bronto setup app --dry-run. Skills exist for Python, Node.js, Go, Java, .NET and Ruby code; GenAI playbooks for " + strings.Join(playbooks.Names(), ", ") + ".")
}

// fetchSkills downloads and verifies the plan's OpenTelemetry skills.
func fetchSkills(ctx context.Context, ui setupUI, refs []instrument.SkillRef) (map[string]ollygarden.Skill, error) {
	names := make([]string, 0, len(refs))
	for _, r := range refs {
		names = append(names, r.Name)
	}
	ui.Start("Fetching the OpenTelemetry skills ("+strings.Join(names, ", ")+")…", "")
	defer ui.Stop()
	out := map[string]ollygarden.Skill{}
	for _, n := range names {
		s, err := fetchSkill(ctx, n)
		if errors.Is(err, ollygarden.ErrChecksum) {
			return nil, clierr.New("instrument_skill_checksum_mismatch", "the OpenTelemetry skill "+n+" doesn't match the checksums this bronto pins for "+ollygarden.Repo+" "+ollygarden.Version+": "+err.Error()).
				WithHint("Nothing was used or changed. Retry later; if it persists, report it: the file at the pinned commit isn't the one bronto was built against.")
		}
		if err != nil {
			return nil, clierr.New("instrument_skill_download_failed", "can't get the OpenTelemetry skill "+n+" from "+ollygarden.Repo+" "+ollygarden.Version+": "+err.Error()).
				WithHint("Check the connection to raw.githubusercontent.com and rerun; downloaded files are cached, so a rerun only fetches what's missing.")
		}
		out[n] = s
	}
	return out, nil
}

// agentGuides says what the agent follows: the OpenTelemetry skills and
// the GenAI playbooks.
func agentGuides(p instrument.Plan) string {
	var parts []string
	if sk := agent.SkillNames(p); len(sk) > 0 {
		parts = append(parts, "the OpenTelemetry skills "+strings.Join(sk, ", ")+" ("+ollygarden.Repo+" "+ollygarden.Version+")")
	}
	if pb := agent.Playbooks(p); len(pb) > 0 {
		parts = append(parts, "the playbooks "+strings.Join(pb, ", "))
	}
	return strings.Join(parts, " and ")
}

// telemetryWait is how long an app without GenAI code is watched for
// spans after its check run started it, unless --wait says otherwise:
// the result is information only.
const telemetryWait = 30 * time.Second

// runBaseChecks ends setup app --agent for an app without GenAI code: the
// check run, the setup record for bronto setup verify, what telemetry
// arrived (information only), the summary. It fails (exit 1,
// check_failed) only when a check failed.
func runBaseChecks(cmd *cobra.Command, app *App, ui setupUI, f instrumentFlags, p instrument.Plan, checks []appCheck, pre, key string, sum *appAgentSummary) error {
	ctx := cmd.Context()
	startedAt := timeNow()
	sum.Checks = runAppChecks(ctx, ui, sum.Target, pre, checks, checkEnv(p, key), checkEnv(p, ""))
	if err := ctx.Err(); err != nil {
		return err // Ctrl-C: exit 130
	}
	rec := saveSetupRecord(app, p, startedAt)
	switch {
	case !startedApp(sum.Checks):
		sum.TelemetryNote = "the check run didn't start the app"
	case key == "":
		sum.TelemetryNote = instrument.IngestKeyEnv + " isn't set, so the check run sent nothing to Bronto"
	case f.noWait:
		sum.TelemetryNote = "not looked for (--no-wait)"
	default:
		rep, err := baseTelemetry(cmd, app, ui, f, rec)
		if err != nil {
			sum.TelemetryNote = "couldn't look: " + err.Error()
		} else {
			sum.Telemetry = &rep
		}
	}
	shown := *sum
	if r, ok := ui.(interface{ AgentSummary(string) string }); ok && strings.TrimSpace(shown.Agent.Summary) != "" {
		shown.Agent.Summary = r.AgentSummary(shown.Agent.Summary)
	}
	if err := onboardingOutput(app, *sum, ui.Style(summaryText(shown)+baseNextText(p))); err != nil {
		return err
	}
	if checksFailed(sum.Checks) {
		return &StatusExit{Code: 1, Status: "check_failed"}
	}
	return nil
}

// baseTelemetry watches for the check run's spans for a while, then runs
// verify's checks once: information only.
func baseTelemetry(cmd *cobra.Command, app *App, ui setupUI, f instrumentFlags, rec lastSetup) (instrument.Report, error) {
	ctx := cmd.Context()
	capp, err := newApp(cmd, appOptions{})
	if err != nil {
		return instrument.Report{}, err
	}
	capp.notes = app.notes
	wait := telemetryWait
	if cmd.Flags().Changed("wait") {
		wait = f.wait
	}
	w := noteWriter(app)
	q := &brontoQuerier{app: capp, client: bronto.NewClient(capp.HTTPClient, capp.Config.BaseURL()), from: rec.AppliedAt.Add(-watchSkew)}
	ui.Waiting(w, fmt.Sprintf("Looking for the check run's telemetry (up to %s, information only)...", humanDuration(wait)), rec.Services)
	_, err = instrument.Watch(ctx, q,
		instrument.WatchRequest{Services: rec.Services, RunID: rec.RunID, Poll: verifyPoll, Timeout: wait}, setupClock,
		func(a instrument.Arrival) { ui.Arrival(w, a, len(a.Service), nil) })
	ui.Stop()
	if err != nil {
		return instrument.Report{}, err
	}
	return checkSince(ctx, capp, rec, "since the check run")
}

// baseNextText is the summary's last lines for an app without GenAI code.
func baseNextText(p instrument.Plan) string {
	return "\n\nNext: run the app where it runs, with the environment the agent documented, and use it; then check that its telemetry arrives:\n  " + p.Verify.Command
}

// agentNoEditsError is the failure for an agent run that was denied edits
// or changed nothing: continuing to verify would only report no data.
func agentNoEditsError(res agent.Result, changed []string) error {
	if len(res.DeniedEdits) > 0 {
		return clierr.New("instrument_agent_failed", fmt.Sprintf("the coding agent was denied %d file edit(s) and changed %d file(s): %s",
			len(res.DeniedEdits), len(changed), strings.Join(res.DeniedEdits, "; "))).
			WithHint("The agent may edit only files under the target directory. Check that the directory is writable and rerun; if it keeps failing, use --agent none and follow the playbooks yourself.")
	}
	return clierr.New("instrument_agent_failed", fmt.Sprintf("the coding agent ended (%s, %d turns) without changing any file", res.Subtype, res.Turns)).
		WithHint("Rerun, raise --max-turns or --max-budget-usd if a cap ended the run, or use --agent none and follow the playbooks yourself.")
}

// renameService points the plan's export and verify at another
// service.name.
func renameService(p *instrument.Plan, name string) {
	old := p.Export.ServiceName
	p.Export = instrument.NewExport(p.Export.Endpoint, name, p.Export.ServiceNamespace, p.Export.RunID, p.Export.CaptureContent)
	for i := range p.Steps {
		if p.Steps[i].Service == old {
			p.Steps[i].Service = name
		}
		if p.Steps[i].Kind == instrument.StepSetEnv {
			p.Steps[i].Env = p.Export.Env
		}
	}
	p.Verify.Service = name
	p.Verify.Services = []string{name}
	if len(p.Verify.GenAIServices) > 0 {
		p.Verify.GenAIServices = []string{name}
	}
	cmd := p.Verify.Command
	p.Verify.Command = strings.Replace(cmd, "--service "+old, "--service "+name, 1)
	for i := range p.Steps {
		if p.Steps[i].Command == cmd {
			p.Steps[i].Command = p.Verify.Command
		}
	}
}

// smokeEnv is the environment of the smoke run: the plan's export
// settings with the real key, the run id when there is one (the hidden
// --run-id), and none of the CLI's own credentials.
func smokeEnv(p instrument.Plan, key, runID string) []string {
	var env []string
	for _, kv := range os.Environ() {
		name, _, _ := strings.Cut(kv, "=")
		if name == "BRONTO_API_KEY" || strings.HasPrefix(name, "BRONTO_IT_") || strings.HasPrefix(name, "OTEL_") {
			continue
		}
		env = append(env, kv)
	}
	e := p.Export
	e.RunID = runID
	for _, v := range e.SDKEnv() {
		if v.Name == "OTEL_RESOURCE_ATTRIBUTES" {
			continue
		}
		env = append(env, v.Name+"="+strings.ReplaceAll(v.Value, instrument.KeyPlaceholderShell, key))
	}
	if attrs := e.SmokeResourceAttributes(); attrs != "" {
		env = append(env, "OTEL_RESOURCE_ATTRIBUTES="+attrs)
	}
	if runID != "" {
		env = append(env, "RUN_ID="+runID)
	}
	return env
}

// smokeWaitDelay is how long runSmoke waits for a finished smoke command's
// output to close before it stops waiting.
const smokeWaitDelay = 2 * time.Second

func runSmoke(ctx context.Context, dir, smoke string, env []string, timeout time.Duration, out io.Writer) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	c := exec.CommandContext(ctx, "sh", "-c", smoke) // #nosec G204 -- the user's own smoke command
	c.Dir, c.Env, c.Stdout, c.Stderr = dir, env, out, out
	// A smoke run that leaves a background process holding the pipes
	// open (uvicorn &) must not hang setup: Run gives up on the output
	// this long after the shell exits.
	c.WaitDelay = smokeWaitDelay
	// ErrWaitDelay: the command succeeded but left a process holding its
	// output open; that is not a failed smoke run.
	if err := c.Run(); err != nil && !errors.Is(err, exec.ErrWaitDelay) {
		return fmt.Errorf("%s: %w", smoke, err)
	}
	return nil
}

// checkSince runs setup verify's checks once for a setup record's
// services, since it ran; label says since when.
func checkSince(ctx context.Context, app *App, rec lastSetup, label string) (instrument.Report, error) {
	q := &brontoQuerier{app: app, client: bronto.NewClient(app.HTTPClient, app.Config.BaseURL()), from: rec.AppliedAt.Add(-watchSkew)}
	req := instrument.CheckRequest{Services: rec.Services, GenAIServices: rec.GenAIServices, RunID: rec.RunID, Code: true}
	if len(rec.GenAIServices) > 0 {
		req.Expect = []string{"genai"}
	}
	return instrument.RunChecks(ctx, q, req, label)
}

// gitChanges is the diff stat and the new files, when dir is in a git
// work tree.
func gitChanges(ctx context.Context, dir string) (string, []string) {
	git := func(args ...string) string {
		out, err := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...).Output() // #nosec G204 -- fixed git subcommands
		if err != nil {
			return ""
		}
		return strings.TrimRight(string(out), "\n")
	}
	stat := git("diff", "--stat", "HEAD", "--", ".")
	var added []string
	if s := git("ls-files", "--others", "--exclude-standard", "--", "."); s != "" {
		added = strings.Split(s, "\n")
	}
	return stat, added
}

func summaryText(s appAgentSummary) string {
	var b strings.Builder
	a := s.Agent
	fmt.Fprintf(&b, "\nAgent: %s, %d turns, %d tool calls, %s, $%.2f (%d in / %d out tokens, %d cache read, %d cache write)\n",
		a.Subtype, a.Turns, a.ToolCalls, a.Wall.Round(time.Second), a.CostUSD, a.InputTokens, a.OutputTokens, a.CacheReadTokens, a.CacheCreateTokens)
	if a.PermissionDenials > 0 {
		fmt.Fprintf(&b, "  %d tool calls were denied (outside the allowed tools)\n", a.PermissionDenials)
	}
	if len(s.Changed) > 0 {
		fmt.Fprintf(&b, "Changed files (by content): %s\n", strings.Join(s.Changed, ", "))
	}
	if s.DiffStat != "" {
		fmt.Fprintf(&b, "Changed:\n%s\n", s.DiffStat)
	}
	if len(s.NewFiles) > 0 {
		fmt.Fprintf(&b, "New files: %s\n", strings.Join(s.NewFiles, ", "))
	}
	switch {
	case s.Commit != "":
		fmt.Fprintf(&b, "Committed on branch %s (%s); undo: bronto setup app --undo\n", s.Branch, short(s.Commit))
	case s.CommitError != "":
		fmt.Fprintf(&b, "Not committed (%s): the changes are uncommitted\n", s.CommitError)
	}
	for _, e := range s.LockfileErrors {
		fmt.Fprintf(&b, "Lock file not updated: %s\n", e)
	}
	if strings.TrimSpace(a.Summary) != "" {
		fmt.Fprintf(&b, "\nAgent's summary:\n%s\n", strings.TrimSpace(a.Summary))
	}
	if len(s.Checks) > 0 {
		b.WriteString("\nCheck run:\n")
		for _, c := range s.Checks {
			switch c.Status {
			case checkPassed:
				fmt.Fprintf(&b, "✓ %s: %s\n", c.Command, c.Detail)
			case checkFailed:
				fmt.Fprintf(&b, "✗ %s: failed: %s\n", c.Command, c.Detail)
			default:
				fmt.Fprintf(&b, "! %s not checked: %s\n", checkLabel(c), c.Detail)
			}
		}
		b.WriteString("\nTelemetry (information only; bronto setup verify checks that it arrives): ")
		switch {
		case s.Telemetry != nil:
			b.WriteString("\n" + reportText(*s.Telemetry) + "\n")
		case s.TelemetryNote != "":
			b.WriteString(s.TelemetryNote + "\n")
		default:
			b.WriteString("none looked for\n")
		}
	} else {
		b.WriteString("\nSmoke run: ")
		switch {
		case s.SmokeError != "":
			fmt.Fprintf(&b, "failed (%s)\n", s.SmokeError)
		case s.SmokeNotChecked != "":
			fmt.Fprintf(&b, "not checked (%s); telemetry not looked for: run the app and check with bronto setup verify\n", s.SmokeNotChecked)
		default:
			b.WriteString("ok\n")
		}
		if s.Verify != nil {
			b.WriteString(reportText(*s.Verify) + "\n")
		}
	}
	if s.Link != "" {
		fmt.Fprintf(&b, "Open in Bronto: %s\n", s.Link)
	}
	return strings.TrimRight(b.String(), "\n")
}

// newSetupWebFetchGuardCmd is the PreToolUse hook setup app --agent gives
// Claude Code: it refuses a WebFetch call to any host but its arguments
// (Claude Code's own pre-approved hosts included, which the allow rules
// can't keep out), by exiting 2 with the reason on stderr.
func newSetupWebFetchGuardCmd() *cobra.Command {
	return &cobra.Command{
		Use:    "webfetch-guard [host...]",
		Short:  "Refuse a coding agent's WebFetch call to other hosts (run by Claude Code as a hook)",
		Hidden: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			if ok, why := agent.WebFetchAllowed(cmd.InOrStdin(), args); !ok {
				_, _ = fmt.Fprintln(cmd.ErrOrStderr(), why)
				return &StatusExit{Code: 2, Status: "denied"}
			}
			return nil
		},
	}
}

// webFetchGuard is the hook command for the agent's WebFetch calls: this
// executable's webfetch-guard, quoted for the shell Claude Code runs
// hooks with. "" when the executable can't be found: then the agent gets
// no WebFetch.
func webFetchGuard() string {
	exe, err := os.Executable()
	if err != nil {
		return ""
	}
	return shellQuote(exe) + " setup webfetch-guard"
}

// shellQuote quotes s for a POSIX shell.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// agentReadDirs are the directories the agent may read besides dir: the
// git work tree dir is in (a parent's go.mod or pom.xml) and the
// downloaded skills.
func agentReadDirs(ctx context.Context, dir string, skills map[string]ollygarden.Skill) []string {
	var out []string
	if top, err := gitIn(ctx, dir, "rev-parse", "--show-toplevel"); err == nil && top != "" {
		if real, err := filepath.EvalSymlinks(top); err == nil {
			out = append(out, real)
		}
	}
	names := make([]string, 0, len(skills))
	for n := range skills {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		d := skills[n].Dir
		if real, err := filepath.EvalSymlinks(d); err == nil {
			d = real
		}
		out = append(out, d)
	}
	return out
}
