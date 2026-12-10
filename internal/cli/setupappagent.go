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
	"github.com/bronto-community/bronto-cli/internal/instrument/playbooks"
	"github.com/bronto-community/bronto-cli/internal/timerange"
	"github.com/spf13/cobra"
)

// bronto setup app --agent: the full tier, carried out by a headless
// coding agent. detect → plan → prompt (plan + embedded playbooks) →
// agent edits the code → a tagged smoke run with a fresh run id →
// setup verify's checks → summary. --agent none prints the prompt.

type appAgentFlags struct {
	agent, smoke, model, serviceName string
	maxTurns                         int
	maxBudgetUSD                     float64
	smokeTimeout, verifyWait         time.Duration
}

func registerAppAgentFlags(cmd *cobra.Command) *appAgentFlags {
	f := &appAgentFlags{}
	fl := cmd.Flags()
	fl.StringVar(&f.agent, "agent", "", "carry out the full tier with a coding agent: claude (runs Claude Code headless), or none (print the agent prompt and playbooks)")
	fl.StringVar(&f.smoke, "smoke", "", "command that runs the app once (default ./smoke.sh when the directory has one); the agent may run it, and bronto runs it again with Bronto export and a run id")
	fl.StringVar(&f.model, "model", "sonnet", "with --agent claude: the model")
	fl.IntVar(&f.maxTurns, "max-turns", 30, "with --agent claude: stop the agent after this many turns")
	fl.Float64Var(&f.maxBudgetUSD, "max-budget-usd", 3, "with --agent claude: stop the agent after spending this much")
	fl.StringVar(&f.serviceName, "service-name", "", "service.name for the app (default: the directory name)")
	fl.DurationVar(&f.smokeTimeout, "smoke-timeout", 5*time.Minute, "how long the smoke run may take")
	fl.DurationVar(&f.verifyWait, "verify-wait", 2*time.Minute, "how long to wait for the smoke run's telemetry")
	_ = cmd.RegisterFlagCompletionFunc("agent", cobra.FixedCompletions([]string{"claude", "none"}, cobra.ShellCompDirectiveNoFileComp))
	return f
}

// Seam for tests.
var runAgent = agent.RunClaude

// appAgentSummary is what an agent run did.
type appAgentSummary struct {
	Target     string             `json:"target"`
	Playbooks  []string           `json:"playbooks"`
	Agent      agent.Result       `json:"agent"`
	DiffStat   string             `json:"diff_stat,omitempty"`
	NewFiles   []string           `json:"new_files,omitempty"`
	SmokeRunID string             `json:"smoke_run_id"`
	SmokeError string             `json:"smoke_error,omitempty"`
	Verify     *instrument.Report `json:"verify,omitempty"`
	Link       string             `json:"link,omitempty"`
}

func runAppAgent(cmd *cobra.Command, app *App, f instrumentFlags, p instrument.Plan) error {
	af := f.app
	if af.agent != "claude" && af.agent != "none" {
		return clierr.New("usage_invalid_flags", "--agent "+af.agent+": expected claude or none")
	}
	dir, err := filepath.Abs(p.Target.Location)
	if err != nil {
		return err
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
	prompt, err := agent.BuildPrompt(agent.PromptInput{Plan: p, Dir: dir, Smoke: smoke})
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

	app.Notef("%s\n", planText(p))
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
		line, err := readLine(cmd.InOrStdin())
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
	app.Notef("\nRunning Claude Code (model %s, at most %d turns, $%.2f)...\n", af.model, af.maxTurns, af.maxBudgetUSD)
	res, err := runAgent(ctx, agent.ClaudeOptions{
		Dir: dir, Smoke: smoke, MaxTurns: af.maxTurns, MaxBudgetUSD: af.maxBudgetUSD, Model: af.model,
		Bare: os.Getenv("ANTHROPIC_API_KEY") != "",
	}, prompt, app.Stderr, app.Stderr)
	sum.Agent = res
	if err != nil {
		return clierr.New("instrument_agent_failed", "the coding agent failed: "+err.Error())
	}
	sum.DiffStat, sum.NewFiles = gitChanges(ctx, dir)

	sum.SmokeRunID = instrument.NewRunID(timeNow())
	app.Notef("\nSmoke run %s...\n", sum.SmokeRunID)
	if err := runSmoke(ctx, dir, smoke, smokeEnv(p, key, sum.SmokeRunID), af.smokeTimeout, app.Stderr); err != nil {
		sum.SmokeError = err.Error()
	} else {
		capp, err := newApp(cmd, appOptions{})
		if err != nil {
			return err
		}
		app.Notef("Checking the run in Bronto (up to %s)...\n", af.verifyWait)
		rep, err := checkRun(ctx, capp, sum.SmokeRunID, af.verifyWait)
		if err != nil {
			return err
		}
		sum.Verify = &rep
		if spec, err := timerange.Resolve("1h", "", "", nil); err == nil {
			sum.Link, _ = searchWebURL(ctx, capp, nil, "", "Resource:"+instrument.RunIDAttribute+"='"+sum.SmokeRunID+"'", spec)
		}
	}
	if err := onboardingOutput(app, sum, summaryText(sum)); err != nil {
		return err
	}
	switch {
	case sum.SmokeError != "":
		return &StatusExit{Code: 1, Status: "smoke_failed"}
	case sum.Verify != nil && sum.Verify.ExitCode != 0:
		return &StatusExit{Code: sum.Verify.ExitCode, Status: string(sum.Verify.Status)}
	}
	return nil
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
	cmd := p.Verify.Command
	p.Verify.Command = strings.Replace(cmd, "--service "+old, "--service "+name, 1)
	for i := range p.Steps {
		if p.Steps[i].Command == cmd {
			p.Steps[i].Command = p.Verify.Command
		}
	}
}

// smokeEnv is the environment of the tagged smoke run: the plan's export
// settings with the real key, the run id, and none of the CLI's own
// credentials.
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
	return append(env, "OTEL_RESOURCE_ATTRIBUTES="+e.SmokeResourceAttributes(), "RUN_ID="+runID)
}

func runSmoke(ctx context.Context, dir, smoke string, env []string, timeout time.Duration, out io.Writer) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	c := exec.CommandContext(ctx, "sh", "-c", smoke) // #nosec G204 -- the user's own smoke command
	c.Dir, c.Env, c.Stdout, c.Stderr = dir, env, out, out
	if err := c.Run(); err != nil {
		return fmt.Errorf("%s: %w", smoke, err)
	}
	return nil
}

// checkRun runs setup verify's checks for a run id, polling while there
// is no data yet.
func checkRun(ctx context.Context, app *App, runID string, wait time.Duration) (instrument.Report, error) {
	spec, err := timerange.Resolve("1h", "", "", nil)
	if err != nil {
		return instrument.Report{}, err
	}
	q := &brontoQuerier{app: app, client: bronto.NewClient(app.HTTPClient, app.Config.BaseURL()), time: spec}
	req := instrument.CheckRequest{RunID: runID, Expect: []string{"genai"}}
	deadline := time.Now().Add(wait)
	for {
		rep, err := instrument.RunChecks(ctx, q, req, "the last 1h")
		if err != nil || rep.Status != instrument.NoData || !time.Now().Before(deadline) {
			return rep, err
		}
		select {
		case <-ctx.Done():
			return rep, ctx.Err()
		case <-time.After(verifyPoll):
		}
	}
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
	if s.DiffStat != "" {
		fmt.Fprintf(&b, "Changed:\n%s\n", s.DiffStat)
	}
	if len(s.NewFiles) > 0 {
		fmt.Fprintf(&b, "New files: %s\n", strings.Join(s.NewFiles, ", "))
	}
	if strings.TrimSpace(a.Summary) != "" {
		fmt.Fprintf(&b, "\nAgent's summary:\n%s\n", strings.TrimSpace(a.Summary))
	}
	fmt.Fprintf(&b, "\nSmoke run %s: ", s.SmokeRunID)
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
