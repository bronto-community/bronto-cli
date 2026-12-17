package cli

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/bronto-community/bronto-cli/internal/bronto"
	"github.com/bronto-community/bronto-cli/internal/clierr"
	"github.com/bronto-community/bronto-cli/internal/coerce"
	"github.com/bronto-community/bronto-cli/internal/instrument"
	"github.com/bronto-community/bronto-cli/internal/timerange"
	"github.com/bronto-community/bronto-cli/internal/traces"
)

// StatusExit ends a command that has already printed its report with a
// specific exit code, unrendered: bronto setup verify's check mode exits
// 7 (needs attention) or 6 (no data yet) after printing the report.
type StatusExit struct {
	Code   int
	Status string
}

func (e *StatusExit) Error() string { return fmt.Sprintf("status %s (exit %d)", e.Status, e.Code) }

// checkOptions is setup verify's check mode: what telemetry to look for.
type checkOptions struct {
	services     []string
	runID, since string
	expect       []string
	// genaiServices: the GenAI checks are for these services only.
	genaiServices []string
	wait          time.Duration
	// code: the services were instrumented in code (the last setup was app).
	code bool
	// from replaces since when set: the last setup's time.
	from time.Time
	// target labels the report: what the last setup instrumented.
	target string
}

// brontoQuerier implements instrument.Querier over the search API.
type brontoQuerier struct {
	app    *App
	client *bronto.Client
	time   timerange.Spec
	// from, when set, replaces time: from then until now, at each search.
	from time.Time
	ds   []datasetInfo // loaded on the first log count
}

func (q *brontoQuerier) span() timerange.Spec {
	if q.from.IsZero() {
		return q.time
	}
	return timerange.Spec{FromTs: q.from.UnixMilli(), ToTs: timeNow().UnixMilli()}
}

func (q *brontoQuerier) CountSpans(ctx context.Context, where string) (int, error) {
	resp, err := q.client.Search(ctx, bronto.SearchRequest{
		FromExpr: traces.FromExpr, Time: q.span(), Select: []string{"count(*)"}, Where: where,
	})
	if err != nil {
		return 0, err
	}
	return countFrom(resp), nil
}

// Spans reads spans' fields in one search: the select projection, keyed
// by the field names.
func (q *brontoQuerier) Spans(ctx context.Context, where string, fields []string, limit int) ([]map[string]any, error) {
	mrf := true
	resp, err := q.client.Search(ctx, bronto.SearchRequest{
		FromExpr: traces.FromExpr, Time: q.span(), Select: fields,
		Where: where, Limit: limit, MostRecentFirst: &mrf,
	})
	if err != nil {
		return nil, err
	}
	return resp.SelectedRows(), nil
}

// CountLogs counts records in the datasets named after the service, in
// any collection but .traces: Bronto creates both .traces/<svc> and a
// log dataset (often default/<svc>) for a service.
func (q *brontoQuerier) CountLogs(ctx context.Context, service, where string) (int, error) {
	if q.ds == nil {
		ds, err := listDatasets(ctx, q.app)
		if err != nil {
			return 0, err
		}
		q.ds = ds
	}
	var ids []string
	for _, d := range q.ds {
		if d.name == service && d.collection != tracesCollection {
			ids = append(ids, d.id)
		}
	}
	if len(ids) == 0 {
		return 0, nil
	}
	resp, err := q.client.Search(ctx, bronto.SearchRequest{From: ids, Time: q.span(), Select: []string{"count(*)"}, Where: where})
	if err != nil {
		return 0, err
	}
	return countFrom(resp), nil
}

// countFrom reads a count(*) result: keyed by the expression in result
// rows, or "value" in group rows; numbers may arrive as strings ("3.0").
func countFrom(resp *bronto.SearchResponse) int {
	rows := resp.SelectedRows()
	if len(rows) == 0 {
		rows = resp.GroupRows()
	}
	total := 0
	for _, row := range rows {
		v, ok := row["count(*)"]
		if !ok {
			v = row["value"]
		}
		if f, ok := coerce.NumberOrParse(v); ok {
			total += int(f)
		}
	}
	return total
}

// runCheck is setup verify's check mode: query, poll until --wait if
// there's no data yet, print the report, exit 0/1/2.
func runCheck(ctx context.Context, app *App, o checkOptions) error {
	q := &brontoQuerier{app: app, client: bronto.NewClient(app.HTTPClient, app.Config.BaseURL()), from: o.from}
	label := "since " + o.from.Local().Format("Jan 2 15:04")
	if o.from.IsZero() {
		spec, err := timerange.Resolve(o.since, "", "", nil)
		if err != nil {
			return err
		}
		q.time = spec
		label = spec.TimeRange
		if label == "" {
			label = "the last " + o.since
		}
	}
	req := instrument.CheckRequest{Services: o.services, GenAIServices: o.genaiServices, RunID: o.runID, Expect: o.expect, Code: o.code}
	for _, e := range o.expect {
		if e == "no-content" {
			req.NoFields = []string{"gen_ai.input.messages", "gen_ai.output.messages"}
		}
	}
	deadline := time.Now().Add(o.wait)
	var rep instrument.Report
	var err error
	for {
		rep, err = instrument.RunChecks(ctx, q, req, label)
		if err != nil {
			return err
		}
		if rep.Status != instrument.NoData || !time.Now().Before(deadline) {
			break
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(verifyPoll):
		}
	}
	rep.Target = o.target
	if err := onboardingOutput(app, rep, reportText(rep)); err != nil {
		return err
	}
	if rep.ExitCode != 0 {
		return &StatusExit{Code: rep.ExitCode, Status: string(rep.Status)}
	}
	return nil
}

func reportText(r instrument.Report) string {
	var b strings.Builder
	who := []string{}
	if r.Target != "" {
		who = append(who, r.Target)
	}
	if r.Service != "" {
		who = append(who, "service "+r.Service)
	}
	if len(r.ExpectedServices) > 0 {
		who = append(who, "services "+strings.Join(r.ExpectedServices, ", "))
	}
	if len(r.GenAIServices) > 0 && len(r.ExpectedServices) > 0 {
		who = append(who, "GenAI from "+strings.Join(r.GenAIServices, ", "))
	}
	if r.RunID != "" {
		who = append(who, "run "+r.RunID)
	}
	fmt.Fprintf(&b, "%s: %s, %s\n", strings.ReplaceAll(string(r.Status), "_", " "), strings.Join(who, ", "), r.Since)
	if len(r.Services) > 0 {
		sorted := append([]string{}, r.Services...)
		sort.Strings(sorted)
		fmt.Fprintf(&b, "services: %s\n", strings.Join(sorted, ", "))
	}
	for _, c := range r.Checks {
		mark := "✓"
		switch {
		case !c.OK && c.Required:
			mark = "✗"
		case !c.OK:
			mark = "!"
		}
		fmt.Fprintf(&b, "%s %s: %s\n", mark, c.Check, c.Detail)
		if !c.OK && c.Fix != "" {
			fmt.Fprintf(&b, "    fix: %s\n", c.Fix)
		}
	}
	return strings.TrimRight(b.String(), "\n")
}

func validateExpect(expect []string) error {
	for _, e := range expect {
		if e != "genai" && e != "traces" && e != "no-content" {
			return clierr.New("usage_invalid_flags", "--expect "+e+": expected genai, no-content or traces")
		}
	}
	return nil
}
