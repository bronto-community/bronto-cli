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
// each instrumented service's first GenAI call and prints it as it arrives
// (instrument.Watch, one search per poll). On a terminal it waits by
// default; elsewhere only with --wait, so scripts and agents get the plan
// (or JSON) and return at once.
//
// Exit codes: 0 when every service arrived, when the user stopped waiting
// with Ctrl-C (the setup itself is done) or when nothing waited; 7 (needs
// attention) when some services arrived and others didn't before --wait
// ran out; 6 when none did (as bronto setup verify).

// defaultSetupWait is how long setup waits on a terminal.
const defaultSetupWait = 10 * time.Minute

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
	ui.Waiting(w, "Waiting for GenAI calls… use your app (Ctrl-C to stop; check later with `bronto setup verify`)", rec.Services)
	defer ui.Stop()
	var fetch traceFetcher
	if ui.Animated() {
		fetch = genaiTraceFetcher(ctx, q)
	}
	return instrument.Watch(ctx, q, instrument.WatchRequest{
		Services: rec.Services, RunID: rec.RunID, Poll: verifyPoll, Timeout: wait, TraceIDs: fetch != nil,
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
	for _, s := range res.Missing {
		_, _ = fmt.Fprintf(w, "  ✗ %-*s  no GenAI call yet\n", width, s)
	}
	switch res.Status {
	case instrument.NoData:
		_, _ = fmt.Fprintf(w, "No GenAI calls arrived in %s. Use your app (a request that reaches an LLM), then: bronto setup verify\n", humanDuration(wait))
		return &StatusExit{Code: instrument.NoData.ExitCode(), Status: string(instrument.NoData)}
	case instrument.NeedsAttention:
		_, _ = fmt.Fprintf(w, "Not every service sent a GenAI call in %s. %s\n", humanDuration(wait), later)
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

// arrivalLine is one service's first GenAI call:
//
//	✓ support-agent   chat claude-sonnet-5-5   812 tokens   1.2 s
func arrivalLine(a instrument.Arrival, width int) string {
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
