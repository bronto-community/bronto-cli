package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/bronto-community/bronto-cli/internal/bronto"
	"github.com/bronto-community/bronto-cli/internal/clierr"
	"github.com/bronto-community/bronto-cli/internal/instrument"
	"github.com/bronto-community/bronto-cli/internal/instrument/agent"
	"github.com/bronto-community/bronto-cli/internal/instrument/canitrace"
	"github.com/bronto-community/bronto-cli/internal/instrument/playbooks"
	"github.com/bronto-community/bronto-cli/internal/timerange"
	"github.com/spf13/cobra"
)

// bronto setup app --agent: the full tier, carried out by a headless
// coding agent. detect → plan → prompt (plan + embedded playbooks) →
// agent edits the code → a smoke run with Bronto export → wait for the
// app's first GenAI call → setup verify's checks → summary. --agent none
// prints the prompt.

type appAgentFlags struct {
	agent, smoke, model, serviceName string
	maxTurns                         int
	maxBudgetUSD                     float64
	smokeTimeout                     time.Duration
}

// agentWait is how long --agent waits for the smoke run's GenAI calls
// unless --wait says otherwise.
const agentWait = 2 * time.Minute

func registerAppAgentFlags(cmd *cobra.Command) *appAgentFlags {
	f := &appAgentFlags{}
	fl := cmd.Flags()
	fl.StringVar(&f.agent, "agent", "", "carry out the full tier with a coding agent: claude (runs Claude Code headless), or none (print the agent prompt and playbooks)")
	fl.StringVar(&f.smoke, "smoke", "", "command that runs the app once (default ./smoke.sh when the directory has one); the agent may run it, and bronto runs it again with Bronto export")
	fl.StringVar(&f.model, "model", "sonnet", "with --agent claude: the model")
	fl.IntVar(&f.maxTurns, "max-turns", 30, "with --agent claude: stop the agent after this many turns")
	fl.Float64Var(&f.maxBudgetUSD, "max-budget-usd", 3, "with --agent claude: stop the agent after spending this much")
	fl.StringVar(&f.serviceName, "service-name", "", "service.name for the app (default: the directory name)")
	fl.DurationVar(&f.smokeTimeout, "smoke-timeout", 5*time.Minute, "how long the smoke run may take")
	_ = cmd.RegisterFlagCompletionFunc("agent", cobra.FixedCompletions([]string{"claude", "none"}, cobra.ShellCompDirectiveNoFileComp))
	return f
}

// Seam for tests.
var runAgent = agent.RunClaude

// appAgentSummary is what an agent run did.
type appAgentSummary struct {
	Target    string       `json:"target"`
	Playbooks []string     `json:"playbooks"`
	Agent     agent.Result `json:"agent"`
	Changed   []string     `json:"changed_files,omitempty"`
	DiffStat  string       `json:"diff_stat,omitempty"`
	NewFiles  []string     `json:"new_files,omitempty"`
	// Branch and Commit: the changes committed on their own branch (in a
	// git repository); CommitError why they weren't.
	Branch      string             `json:"branch,omitempty"`
	Commit      string             `json:"commit,omitempty"`
	CommitError string             `json:"commit_error,omitempty"`
	SmokeRunID  string             `json:"smoke_run_id,omitempty"` // only with the hidden --run-id
	SmokeError  string             `json:"smoke_error,omitempty"`
	Verify      *instrument.Report `json:"verify,omitempty"`
	Link        string             `json:"link,omitempty"`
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
	prompt, err := agent.BuildPrompt(agent.PromptInput{Plan: p, Dir: dir, Smoke: smoke, Files: agent.Names(files), Recipes: recipes})
	if errors.Is(err, agent.ErrNoPlaybook) {
		return clierr.New("instrument_plan_failed", "no playbook covers what was found here, so there's nothing for an agent to follow").
			WithHint("Check the detection with bronto setup app --dry-run; playbooks exist for " + strings.Join(playbooks.Names(), ", ") + ".")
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
	if smoke == "" {
		return clierr.New("usage_invalid_flags", "no smoke command: the directory has no smoke.sh").
			WithHint("Pass --smoke '<command that runs the app once>'.")
	}
	if app.DryRun {
		app.Notef("\nWould run Claude Code in %s (model %s, at most %d turns, $%.2f) with the playbooks %s.\n", dir, af.model, af.maxTurns, af.maxBudgetUSD, strings.Join(agent.Playbooks(p), ", "))
		return nil
	}
	key := os.Getenv(instrument.IngestKeyEnv)
	if key == "" {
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
	sum := appAgentSummary{Target: dir, Playbooks: agent.Playbooks(p)}
	before, err := agent.Snapshot(dir)
	if err != nil {
		return err
	}
	ui.AgentStart(dir, fmt.Sprintf("\nRunning Claude Code (model %s, at most %d turns, $%.2f)...\n", af.model, af.maxTurns, af.maxBudgetUSD))
	progress := app.Stderr
	if ui.Animated() { // the live view shows the agent's calls and edits instead
		progress = io.Discard
	}
	res, err := runAgent(ctx, agent.ClaudeOptions{
		Dir: dir, Smoke: smoke, MaxTurns: af.maxTurns, MaxBudgetUSD: af.maxBudgetUSD, Model: af.model,
		Bare: os.Getenv("ANTHROPIC_API_KEY") != "", OnEvent: ui.AgentEvent,
	}, prompt, progress, ui.Output())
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
	sum.DiffStat, sum.NewFiles = gitChanges(ctx, dir)
	commit := commitAgentChanges(ctx, dir, sum.Changed, p)
	sum.Branch, sum.Commit, sum.CommitError = commit.Branch, commit.Commit, commit.Err
	recordAgentChanges(app, target, dir, before, after, sum.Changed, commit)
	if head, hint, ok := commitLines(commit); ok && ui.Animated() {
		app.Notef("✓ %s\n%s\n", head, paint(sgrDim, hint))
	} else if t := commitText(commit); t != "" {
		app.Notef("%s\n", t)
	}

	sum.SmokeRunID = p.RunID
	startedAt := timeNow()
	ui.Start("Smoke run ("+smoke+")…", fmt.Sprintf("\nSmoke run (%s)...\n", smoke))
	var watched instrument.WatchResult
	if err := runSmoke(ctx, dir, smoke, smokeEnv(p, key, p.RunID), af.smokeTimeout, ui.Output()); err != nil {
		ui.Fail("smoke run (" + smoke + ")")
		sum.SmokeError = err.Error()
	} else {
		ui.Done("smoke run ok")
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
		rep, err := checkSince(ctx, capp, rec)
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
// services, since it ran.
func checkSince(ctx context.Context, app *App, rec lastSetup) (instrument.Report, error) {
	q := &brontoQuerier{app: app, client: bronto.NewClient(app.HTTPClient, app.Config.BaseURL()), from: rec.AppliedAt.Add(-watchSkew)}
	req := instrument.CheckRequest{Services: rec.Services, GenAIServices: rec.GenAIServices, RunID: rec.RunID, Code: true}
	if len(rec.GenAIServices) > 0 {
		req.Expect = []string{"genai"}
	}
	return instrument.RunChecks(ctx, q, req, "since the smoke run")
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
	if strings.TrimSpace(a.Summary) != "" {
		fmt.Fprintf(&b, "\nAgent's summary:\n%s\n", strings.TrimSpace(a.Summary))
	}
	b.WriteString("\nSmoke run: ")
	if s.SmokeError != "" {
		fmt.Fprintf(&b, "failed (%s)\n", s.SmokeError)
	} else {
		b.WriteString("ok\n")
	}
	if s.Verify != nil {
		b.WriteString(reportText(*s.Verify) + "\n")
	}
	if s.Link != "" {
		fmt.Fprintf(&b, "Open in Bronto: %s\n", s.Link)
	}
	return strings.TrimRight(b.String(), "\n")
}
