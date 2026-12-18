package cli

import (
	"context"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/bronto-community/bronto-cli/internal/clierr"
	"github.com/bronto-community/bronto-cli/internal/instrument"
	"github.com/bronto-community/bronto-cli/internal/instrument/agent"
	"github.com/spf13/cobra"
)

// bronto setup demo (hidden) replays a canned, clearly made-up setup run
// through the renderer, for recording and review without Bronto, docker
// or a coding agent. Nothing is detected, written, run or sent; the pauses
// stand in for the real work.

// demoLink is the demo's placeholder link (the .example TLD is reserved).
const demoLink = "https://bronto.example/search?service=support-agent"

func newSetupDemoCmd() *cobra.Command {
	var flow string
	var plain bool
	cmd := &cobra.Command{
		Use:    "demo",
		Short:  "Replay a made-up setup run through the renderer",
		Hidden: true,
		Args:   cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			app, err := newApp(cmd, appOptions{noCredentials: true})
			if err != nil {
				return err
			}
			var ui setupUI = &plainUI{app: app}
			if !plain && demoCanAnimate(app, os.Getenv) {
				ui = animateFor(app, newAnimUI(app.Stdout, app.Stderr, pickMascotStyle(true), realUIClock{}, terminalWidth))
			}
			defer ui.Close()
			ctx := cmd.Context()
			if a, ok := ui.(*animUI); ok {
				a.bindContext(ctx)
			}
			d := setupDemo{app: app, ui: ui, sleep: func(dur time.Duration) { sleepCtx(ctx, dur) }}
			switch flow {
			case "app":
				d.appFlow()
			case "compose":
				d.composeFlow()
			default:
				return clierr.New("usage_invalid_flags", fmt.Sprintf("--flow %s: expected app or compose", flow))
			}
			return ctx.Err() // Ctrl-C ends the replay: exit 130
		},
	}
	cmd.Flags().StringVar(&flow, "flow", "app", "app (setup app --agent claude) or compose")
	cmd.Flags().BoolVar(&plain, "plain", false, "replay through the plain renderer")
	return cmd
}

// demoCanAnimate is useAnimation without the need for a terminal on
// stdin: the demo reads nothing.
func demoCanAnimate(app *App, getenv func(string) string) bool {
	return animationAllowed(app, getenv) && isTerminal(app.Stdout) && isTerminal(app.Stderr)
}

// sleepCtx pauses for d or until ctx ends.
func sleepCtx(ctx context.Context, d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
	case <-ctx.Done():
	}
}

type setupDemo struct {
	app   *App
	ui    setupUI
	sleep func(time.Duration)
}

// demoTrace is the made-up first trace: an agent turn that calls a tool.
func demoTrace(string) (*genaiTrace, error) {
	span := func(id, parent, name, op string, start, dur int64, attrs ...string) map[string]any {
		r := map[string]any{"Span:span_id": id, "Span:parent_span_id": parent, "Span:name": name, "Span:gen_ai.operation.name": op,
			"Span:start_time_unix_nano": start, "Span:duration_nano": dur, "Resource:service.name": "support-agent"}
		for i := 0; i+1 < len(attrs); i += 2 {
			r[attrs[i]] = attrs[i+1]
		}
		return r
	}
	ms := int64(time.Millisecond)
	return buildGenAITrace([]map[string]any{
		span("a", "", "invoke_agent support-agent", "invoke_agent", 0, 2380*ms),
		span("b", "a", "chat claude-sonnet", "chat", 10*ms, 1210*ms, "Span:gen_ai.usage.input_tokens", "712", "Span:gen_ai.usage.output_tokens", "100"),
		span("c", "a", "execute_tool lookup_order", "execute_tool", 1230*ms, 42*ms),
		span("d", "a", "chat claude-sonnet", "chat", 1280*ms, 1090*ms, "Span:gen_ai.usage.input_tokens", "921", "Span:gen_ai.usage.output_tokens", "64"),
	}), nil
}

func (d setupDemo) prompt(question, answer string, think time.Duration) {
	d.app.Notef("%s", question)
	d.sleep(think)
	d.app.Notef("%s\n", answer)
}

// appFlow is setup app --agent claude on a made-up support agent.
func (d setupDemo) appFlow() {
	const dir = "/demo/support-agent"
	ui := d.ui
	ui.Intro(instrument.Target{Kind: instrument.KindApp, Location: "~/code/support-agent"})
	ui.Start("Looking at what's there…", "")
	d.sleep(500 * time.Millisecond)
	ui.Stop()
	p := instrument.Plan{
		Target: instrument.Target{Kind: instrument.KindApp, Location: dir}, Tier: instrument.TierFull,
		Export: instrument.Export{ServiceName: "support-agent"},
		Detection: instrument.Detection{Languages: []string{"python"}, Components: []instrument.Component{
			{Name: "pydantic-ai", Category: "agent-framework"}, {Name: "anthropic", Category: "llm-client"}}},
		Steps: []instrument.Step{{Kind: instrument.StepAgentEdit, Service: "support-agent", Playbook: "pydantic-ai", Files: []string{"pyproject.toml"},
			Summary: "Instrument pydantic-ai (python) with GenAI semantic conventions; message content off"}},
		Verify: instrument.VerifyExpectations{Services: []string{"support-agent"}},
	}
	ui.Detected(p)
	d.app.Notef("%s\n", ui.Style(planText(p, "eu")))
	d.prompt("Let Claude Code change the code in ~/code/support-agent? [y/N]: ", "y", 900*time.Millisecond)

	ui.AgentStart(dir, "\nRunning Claude Code (model sonnet, at most 30 turns, $3.00)...\n")
	step := func(tool, file string, think time.Duration, edit *agent.Event) {
		ui.AgentEvent(agent.Event{Kind: agent.EventTool, Tool: tool, Detail: file})
		d.sleep(600 * time.Millisecond)
		if edit != nil {
			edit.Kind, edit.Path = agent.EventEdit, file
			ui.AgentEvent(*edit)
		}
		ui.AgentEvent(agent.Event{Kind: agent.EventToolDone, Tool: tool, Detail: file})
		d.sleep(think)
	}
	d.sleep(900 * time.Millisecond)
	step("Read", dir+"/pyproject.toml", 500*time.Millisecond, nil)
	step("Read", dir+"/agent.py", 1200*time.Millisecond, nil)
	step("Edit", dir+"/pyproject.toml", 700*time.Millisecond, &agent.Event{Added: 3})
	step("Edit", dir+"/telemetry.py", 900*time.Millisecond, &agent.Event{Created: true, Added: 38})
	step("Edit", dir+"/agent.py", 700*time.Millisecond, &agent.Event{Added: 4, Removed: 1})
	if ui.Animated() { // the same file again: the list keeps one line for it
		step("Edit", dir+"/agent.py", 700*time.Millisecond, &agent.Event{Added: 2})
	}
	step("Bash", "./smoke.sh", 800*time.Millisecond, nil)
	ui.Done("Claude Code finished · 9 turns · 48s · $0.21")
	if r, ok := ui.(interface{ AgentSummary(string) string }); ok {
		d.app.Notef("\nAgent's summary:\n%s\n", r.AgentSummary(demoAgentSummary))
	}
	head, hint, _ := commitLines(appCommit{Repo: "r", Branch: "bronto/setup-instrumentation", Base: "main", Commit: "0123456789ab"})
	if ui.Animated() {
		d.app.Notef("✓ %s\n%s\n", head, paint(sgrDim, hint))
	} else {
		d.app.Notef("%s\n", commitText(appCommit{Repo: "r", Branch: "bronto/setup-instrumentation", Base: "main", Commit: "0123456789ab"}))
	}

	ui.Start("Smoke run (./smoke.sh)…", "\nSmoke run (./smoke.sh)...\n")
	d.sleep(700 * time.Millisecond)
	_, _ = io.WriteString(ui.Output(), "customer: where is order 4182?\n")
	d.sleep(900 * time.Millisecond)
	_, _ = io.WriteString(ui.Output(), "agent: order 4182 shipped yesterday, arriving Thursday.\n")
	d.sleep(400 * time.Millisecond)
	ui.Done("smoke run ok")

	w := noteWriter(d.app)
	ui.Waiting(w, "Waiting for the smoke run's GenAI calls (up to 2m)...", []string{"support-agent"})
	d.sleep(3 * time.Second)
	ui.Arrival(w, instrument.Arrival{Service: "support-agent", Operation: "chat", Model: "claude-sonnet", InputTokens: 712, OutputTokens: 100, Duration: 1210 * time.Millisecond, TraceID: "demo"}, len("support-agent"), demoTrace)
	ui.Stop()
	_, _ = fmt.Fprintln(d.app.Stdout, ui.Style("\nhealthy: service support-agent, since the smoke run\n✓ genai:invoke_agent: 1 span match\n✓ genai:chat: 2 span matches (claude-sonnet)\n✓ genai:execute_tool: 1 span match"))
	ui.Finish(d.app.Stdout, "Open in Bronto: "+demoLink, demoLink, "bronto traces show 4bf92f3577b34da6a3ce929d0e0e4736")
}

// composeFlow is setup compose on a made-up stack: an agent, an API, a web
// front end.
func (d setupDemo) composeFlow() {
	ui := d.ui
	ui.Intro(instrument.Target{Kind: instrument.KindCompose, Location: "~/code/shop/compose.yaml"})
	ui.Start("Looking at what's there…", "")
	d.sleep(500 * time.Millisecond)
	ui.Stop()
	p := instrument.Plan{
		Target: instrument.Target{Kind: instrument.KindCompose}, Tier: instrument.TierBaseline,
		Detection: instrument.Detection{Services: []instrument.Service{
			{Name: "support-agent", Components: []instrument.Component{{Name: "anthropic", Category: "llm-client"}}},
			{Name: "api", Components: []instrument.Component{{Name: "openai", Category: "llm-client"}}},
			{Name: "web"}}},
		Verify: instrument.VerifyExpectations{Services: []string{"support-agent", "api", "web"}, GenAIServices: []string{"api", "support-agent"}},
	}
	ui.Detected(p)
	_, _ = fmt.Fprintln(d.app.Stdout, ui.Style(`Plan: OBI sidecar for support-agent, api, web + collector → Bronto (eu)
  modify  compose.yaml           add bronto-obi-support-agent, bronto-obi-api, bronto-obi-web and bronto-collector
  create  bronto/obi.yaml        OBI configuration (GenAI capture on), shared by the sidecars
  create  bronto/collector.yaml  collector configuration (exports to Bronto)
  create  .env                   BRONTO_INGEST_KEY (the new ingestion key; the plan never shows it)
  key     create ingestion-only key bronto-ingest-compose-shop (no expiry), stored in .env
  Message content off · baseline tier · the full plan: --dry-run --json`))
	d.prompt("Apply? [y/N]: ", "y", 900*time.Millisecond)
	ui.Start("Creating ingestion key bronto-ingest-compose-shop…", "")
	d.sleep(700 * time.Millisecond)
	ui.Stop()
	d.app.Notef("✓ created ingestion key bronto-ingest-compose-shop (no expiry)\n✓ .env: BRONTO_INGEST_KEY set\n")
	ui.Start("Writing the files…", "")
	d.sleep(300 * time.Millisecond)
	ui.Stop()
	d.app.Notef("✓ compose.yaml updated\n✓ bronto/obi.yaml created\n✓ bronto/collector.yaml created\n")
	d.prompt("Start the stack now (docker compose up -d)? [Y/n]: ", "", 700*time.Millisecond)
	ui.Start("Starting the stack (docker compose up -d)…", "Starting the stack (docker compose up -d)...\n")
	d.sleep(2500 * time.Millisecond)
	ui.Stop()
	d.app.Notef("✓ stack started (3s)\n")

	w := d.app.Stdout
	ui.Waiting(w, "Waiting for traces and GenAI calls… use your app (Ctrl-C to stop; check later with `bronto setup verify`)", []string{"support-agent", "api", "web"})
	d.sleep(3 * time.Second)
	width := len("support-agent")
	ui.Arrival(w, instrument.Arrival{Service: "web", Span: "GET /checkout", Duration: 35 * time.Millisecond}, width, nil)
	d.sleep(time.Second)
	ui.Arrival(w, instrument.Arrival{Service: "support-agent", Operation: "chat", Model: "claude-sonnet", InputTokens: 712, OutputTokens: 100, Duration: 1210 * time.Millisecond, TraceID: "demo"}, width, demoTrace)
	d.sleep(2 * time.Second)
	ui.Arrival(w, instrument.Arrival{Service: "api", Operation: "chat", Model: "gpt-5-mini", InputTokens: 340, OutputTokens: 58, Duration: 640 * time.Millisecond}, width, nil)
	ui.Stop()
	ui.Finish(w, "Data is in Bronto → "+demoLink, demoLink, "bronto traces show 4bf92f3577b34da6a3ce929d0e0e4736")
}

// demoAgentSummary is a closing summary as Claude Code writes it: Markdown.
const demoAgentSummary = `I instrumented the support agent with **pydantic-ai**'s built-in OpenTelemetry support.

**What changed:**
- ` + "`pyproject.toml`" + `: pinned ` + "`opentelemetry-sdk`" + ` and the OTLP/HTTP exporter
- ` + "`telemetry.py`" + ` (new): sets up the tracer provider and ` + "`Agent.instrument_all()`" + `, with message content off
- ` + "`agent.py`" + `: calls ` + "`setup_telemetry()`" + ` before the agent is created

**Smoke run:** the app starts and finishes against the mock LLM.`
