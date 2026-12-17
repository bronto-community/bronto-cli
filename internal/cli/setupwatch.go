package cli

import (
	"context"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/bronto-community/bronto-cli/internal/bronto"
	"github.com/bronto-community/bronto-cli/internal/instrument"
	"github.com/bronto-community/bronto-cli/internal/output"
	"github.com/bronto-community/bronto-cli/internal/termsafe"
	"github.com/bronto-community/bronto-cli/internal/timerange"
	"github.com/spf13/cobra"
)

// After bronto setup app, compose or cluster applies a plan, it waits for
// each instrumented service's first spans (for a service that calls an
// LLM, its first GenAI call) and prints them as they arrive
// (instrument.Watch, a search or two per poll). On a terminal it waits by
// default; elsewhere only with --wait, so scripts and agents get the plan
// (or JSON) and return at once.
//
// The wait passes when every service that calls an LLM sent a GenAI call
// and at least one span arrived; then it watches the others for
// setupSettle more. A service that sent nothing else is listed, but isn't
// a failure: a one-shot job or a cache may stay quiet.
//
// Exit codes: 0 when the wait passed, when the user stopped waiting with
// Ctrl-C (the setup itself is done) or when nothing waited; 7 (needs
// attention) when spans arrived but a service that calls an LLM sent no
// GenAI call before --wait ran out; 6 when nothing arrived (as bronto
// setup verify).

// defaultSetupWait is how long setup waits on a terminal.
const defaultSetupWait = 10 * time.Minute

// setupSettle is how long the wait goes on for the other services once it
// passed.
const setupSettle = 30 * time.Second

// watchSkew is how far before the apply the search starts: the
// machine's clock and the spans' may differ a little.
const watchSkew = 10 * time.Second

// setupClock is the wait's clock; a var for tests.
var setupClock instrument.Clock = instrument.RealClock{}

// interactive reports whether a person is at the terminal and the output
// is text.
func interactive(app *App) bool {
	format, err := app.DetectFormat(false)
	return err == nil && format == output.FormatTable && app.StdoutIsTTY && stdinIsTTY()
}

// shouldWait: --no-wait never, --wait always, else on a terminal when the
// services are running (or, for an app, may be).
func shouldWait(cmd *cobra.Command, app *App, f instrumentFlags, running bool) bool {
	switch {
	case f.noWait:
		return false
	case cmd.Flags().Changed("wait"):
		return true
	}
	return running && interactive(app)
}

// waitAfterSetup waits for the record's services when it should, else
// says how to check later.
func waitAfterSetup(cmd *cobra.Command, app *App, ui setupUI, f instrumentFlags, rec lastSetup, running bool) error {
	if !shouldWait(cmd, app, f, running) {
		app.Notef("Check that data arrives: bronto setup verify\n")
		return nil
	}
	if len(rec.Services) == 0 && rec.RunID == "" {
		// Nothing to filter on: a wait would match any span in the org.
		app.Notef("No workloads to wait for yet: once they run, check with bronto setup verify --service <name>\n")
		return nil
	}
	return watchSetup(cmd, app, ui, rec, f.wait)
}

// watchSetup is the wait itself. Text goes to stdout, or to stderr when
// stdout carries JSON.
func watchSetup(cmd *cobra.Command, app *App, ui setupUI, rec lastSetup, wait time.Duration) error {
	ctx := cmd.Context()
	capp, err := newApp(cmd, appOptions{})
	if err != nil {
		return err
	}
	capp.notes = app.notes // its notices land above the live region too
	w := app.Stdout
	if format, _ := app.DetectFormat(false); format != output.FormatTable {
		w = app.Stderr
	}
	q := &brontoQuerier{app: capp, client: bronto.NewClient(capp.HTTPClient, capp.Config.BaseURL()), from: rec.AppliedAt.Add(-watchSkew)}
	width := 0
	for _, s := range rec.Services {
		width = max(width, len(s))
	}
	res, err := watchArrivals(ctx, ui, w, q, rec, wait, width)
	if err != nil {
		return err
	}
	return finishWatch(cmd, capp, ui, w, rec, wait, res, width)
}

// watchArrivals waits for rec's services, reporting each arrival to ui
// (on w). The animated renderer also shows each arrival's trace, one
// search per service.
func watchArrivals(ctx context.Context, ui setupUI, w io.Writer, q *brontoQuerier, rec lastSetup, wait time.Duration, width int) (instrument.WatchResult, error) {
	what := "traces"
	if len(rec.GenAIServices) > 0 {
		what = "traces and GenAI calls"
	}
	ui.Waiting(w, "Waiting for "+what+"… use your app (Ctrl-C to stop; check later with `bronto setup verify`)", rec.Services)
	defer ui.Stop()
	var fetch traceFetcher
	if ui.Animated() {
		fetch = genaiTraceFetcher(ctx, q)
	}
	return instrument.Watch(ctx, q, instrument.WatchRequest{
		Services: rec.Services, GenAIServices: rec.GenAIServices, RunID: rec.RunID, Poll: verifyPoll, Timeout: wait, Settle: setupSettle, TraceIDs: fetch != nil,
	}, setupClock, func(a instrument.Arrival) {
		ui.Arrival(w, a, max(width, len(a.Service)), fetch)
	})
}

func finishWatch(cmd *cobra.Command, capp *App, ui setupUI, w io.Writer, rec lastSetup, wait time.Duration, res instrument.WatchResult, width int) error {
	later := "Check later with: bronto setup verify"
	if res.Interrupted {
		_, _ = fmt.Fprintf(w, "\nStopped waiting. %s\n", later)
		return nil
	}
	// A service that calls an LLM and sent no GenAI call fails the wait
	// (✗); another one that sent nothing is information (!).
	var noCall []string
	for _, s := range res.Missing {
		mark, missing := "!", "no spans yet"
		if contains(rec.GenAIServices, s) {
			mark, missing = "✗", "no GenAI call yet"
			noCall = append(noCall, s)
		}
		_, _ = fmt.Fprintf(w, "  %s %-*s  %s\n", mark, width, s, missing)
	}
	switch res.Status {
	case instrument.NoData:
		_, _ = fmt.Fprintf(w, "%s. %s, then: bronto setup verify\n", noDataText(rec, wait), useText(rec))
		return &StatusExit{Code: instrument.NoData.ExitCode(), Status: string(instrument.NoData)}
	case instrument.NeedsAttention:
		_, _ = fmt.Fprintf(w, "No GenAI call from %s in %s. Make requests that reach an LLM, then: bronto setup verify\n", orList(noCall), humanDuration(wait))
		return &StatusExit{Code: instrument.NeedsAttention.ExitCode(), Status: string(instrument.NeedsAttention)}
	}
	spec, err := timerange.Resolve("1h", "", "", nil)
	if err == nil {
		if link, err := searchWebURL(cmd.Context(), capp, nil, "", instrument.BaseWhere(rec.Services, rec.RunID), spec); err == nil {
			ui.Finish(w, "Data is in Bronto → "+link, link, nextStep(res))
			return nil
		}
	}
	_, _ = fmt.Fprintln(w, "Data is in Bronto. Check it any time with: bronto setup verify")
	return nil
}

// noDataText says what didn't arrive: a span from any service, or (for
// the services that call an LLM, whose other spans don't count) a GenAI
// call.
func noDataText(rec lastSetup, wait time.Duration) string {
	if len(rec.GenAIServices) == 0 {
		return "No spans arrived in " + humanDuration(wait)
	}
	var others int
	for _, s := range rec.Services {
		if !contains(rec.GenAIServices, s) {
			others++
		}
	}
	text := "No GenAI call from " + orList(rec.GenAIServices)
	if others > 0 {
		text += ", and no spans from the other services,"
	}
	return text + " in " + humanDuration(wait)
}

// orList is "a", "a or b", "a, b or c".
func orList(names []string) string {
	if len(names) < 2 {
		return strings.Join(names, "")
	}
	return strings.Join(names[:len(names)-1], ", ") + " or " + names[len(names)-1]
}

func useText(rec lastSetup) string {
	if len(rec.GenAIServices) > 0 {
		return "Use your app, including requests that reach an LLM"
	}
	return "Use your app"
}

// nextStep is the one command the animated renderer suggests after data
// arrived: a look at the first trace when its id is known.
func nextStep(res instrument.WatchResult) string {
	for _, a := range res.Arrived {
		if a.TraceID != "" {
			return "bronto traces show " + a.TraceID
		}
	}
	return "bronto setup verify"
}

// arrivalLine is one service's first GenAI call, or its first span:
//
//	✓ support-agent   chat claude-sonnet-5-5   812 tokens   1.2 s
//	✓ web             span GET /checkout   35 ms
func arrivalLine(a instrument.Arrival, width int) string {
	if a.Operation != "chat" {
		line := fmt.Sprintf("  ✓ %-*s  span %s", width, termsafe.Line(a.Service), termsafe.Line(a.Span))
		if a.Duration > 0 {
			line += "   " + humanSpan(a.Duration)
		}
		return strings.TrimRight(line, " ")
	}
	model := termsafe.Line(a.Model)
	if model == "" {
		model = "(no model)"
	}
	tokens := ""
	if t := a.Tokens(); t > 0 {
		tokens = fmt.Sprintf("%d tokens", t)
	}
	dur := ""
	if a.Duration > 0 {
		dur = humanSpan(a.Duration)
	}
	return strings.TrimRight(fmt.Sprintf("  ✓ %-*s  chat %-20s  %11s  %s", width, termsafe.Line(a.Service), model, tokens, dur), " ")
}

// humanSpan is a call's duration: 850 ms, 1.2 s.
func humanSpan(d time.Duration) string {
	if d < time.Second {
		return fmt.Sprintf("%d ms", d.Milliseconds())
	}
	return fmt.Sprintf("%.1f s", d.Seconds())
}

// humanDuration is a wait: 10m, 90s, 1h30m.
func humanDuration(d time.Duration) string {
	s := d.Round(time.Second).String()
	if strings.HasSuffix(s, "m0s") {
		s = s[:len(s)-2]
	}
	if strings.HasSuffix(s, "h0m") {
		s = s[:len(s)-2]
	}
	return s
}
