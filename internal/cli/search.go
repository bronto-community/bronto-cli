package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os/exec"
	"regexp"
	"runtime"
	"strconv"
	"strings"

	"github.com/spf13/cobra"

	"github.com/bronto-community/bronto-cli/internal/bronto"
	"github.com/bronto-community/bronto-cli/internal/clierr"
	"github.com/bronto-community/bronto-cli/internal/output"
	"github.com/bronto-community/bronto-cli/internal/patterns"
	"github.com/bronto-community/bronto-cli/internal/query"
	"github.com/bronto-community/bronto-cli/internal/timerange"
)

func newSearchCmd() *cobra.Command {
	var (
		histogram       bool
		saved           string
		printURL        bool
		openURL         bool
		showPatterns    bool
		datasets        []string
		fromExpr        string
		since, from, to string
		selects         []string
		groups          []string
		slices          int
		limit           int
		orderBy         string
		oldestFirst     bool
		explainOnly     bool
		expand          bool
		localPath       string
		filters         []filterClause
		exactFields     bool
		showQuery       bool
	)
	cmd := &cobra.Command{
		Use:   "search [query]",
		Short: "Search events with a one-off query",
		Long: "Runs a query (a Bronto WHERE expression) against one or more datasets.\n" +
			"Without a time flag or a saved search's range it searches the last 15 minutes.\n" +
			"Pass '-' as the query to read it from stdin.\n\n" +
			"With -g/--group-by the table has one row per group: its value over the range,\n" +
			"the event count and a sparkline. Piped output is the full JSON, every bucket\n" +
			"included: for a readable summary in scripts or agents, add -o table.",
		Example: "  bronto search \"status >= 500\" --since 1h\n" +
			"  bronto search \"level = 'error'\" -d <dataset-uuid> --limit 50\n" +
			"  bronto search -d <dataset> --eq model=claude-fable-5 --gt duration_ms=1000\n" +
			"  bronto search --select \"count()\" -g host --since 15m\n" +
			"  # A readable summary in scripts or agents (piped output is JSON otherwise)\n" +
			"  bronto search -d <dataset> -g host --since 1h -o table\n" +
			"  bronto search --explain-only --since 1d",
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			// --local reads a file and never calls the API, so it must not
			// refresh (or need) a browser session.
			app, err := newApp(cmd, appOptions{offline: localPath != ""})
			if err != nil {
				return err
			}
			if expand {
				if len(groups) > 0 || explainOnly {
					return clierr.New("usage_invalid_flags",
						"-x/--expand applies to event results, not aggregates or query plans").
						WithHint("Drop -x, or drop -g/--group-by and --explain-only.")
				}
				f, err := app.DetectFormat(true)
				if err != nil {
					return err
				}
				if f != output.FormatTable {
					return clierr.New("usage_invalid_flags",
						"-x/--expand requires table output").
						WithHint("json/jsonl already carry every field; pass -o table to force the expanded view in a pipe.")
				}
			}
			where := ""
			if len(args) == 1 {
				where = args[0]
				if where == "-" && localPath == "-" {
					return clierr.New("usage_invalid_flags",
						"the query and --local cannot both read stdin").
						WithHint("Pass the query inline, or read the data from a file.")
				}
				if where == "-" {
					b, err := io.ReadAll(cmd.InOrStdin())
					if err != nil {
						return err
					}
					where = strings.TrimSpace(string(b))
				}
			}
			if localPath != "" {
				if len(filters) > 0 {
					return clierr.New("usage_invalid_flags",
						"structured filter flags (--eq/--gt/…) build a server query and don't apply to --local").
						WithHint("Write the condition in the offline query, e.g. bronto search --local dump.jsonl \"status >= 500\".")
				}
				if len(datasets) > 0 || fromExpr != "" || len(selects) > 0 || len(groups) > 0 ||
					explainOnly || since != "" || from != "" || to != "" {
					return clierr.New("usage_invalid_flags",
						"--local evaluates the query offline: dataset, time-range, select, and group flags do not apply").
						WithHint("Filter on your own fields in the query, e.g. bronto search --local dump.jsonl \"status >= 500\".")
				}
				// Server-only views and ordering: --local keeps file order
				// and prints matching events, nothing else.
				for _, name := range []string{"histogram", "patterns", "url", "open", "order-by", "oldest-first", "saved"} {
					if cmd.Flags().Changed(name) {
						return clierr.New("usage_invalid_flags",
							"--"+name+" needs a server search and doesn't apply to --local").
							WithHint("Drop --" + name + "; --local prints the matching lines in file order.")
					}
				}
				if limit < 1 || limit > 10000 {
					return clierr.New("usage_invalid_limit",
						fmt.Sprintf("limit must be between 1 and 10000, got %d", limit))
				}
				return runLocalSearch(app, cmd.InOrStdin(), localPath, where, limit)
			}
			// --saved fills defaults BEFORE dataset resolution so its
			// stored from-ids participate in scope selection.
			var savedTimeRange string
			if saved != "" {
				sd, tr, serr := loadSavedSearch(cmd.Context(), app, saved)
				if serr != nil {
					return serr
				}
				savedTimeRange = tr
				if where == "" && len(args) == 0 {
					where = sd.where
				}
				if len(datasets) == 0 && fromExpr == "" && len(sd.from) > 0 {
					datasets = sd.from
				}
			}
			ids, expr, err := resolveDataset(cmd.Context(), app, datasets, fromExpr)
			if err != nil {
				return err
			}
			if histogram && (len(selects) > 0 || len(groups) > 0 || explainOnly) {
				return clierr.New("usage_invalid_flags",
					"--histogram computes its own count aggregate and cannot combine with --select, --group-by, or --explain-only")
			}
			if showPatterns && (len(selects) > 0 || len(groups) > 0 || explainOnly) {
				return clierr.New("usage_invalid_flags",
					"--patterns clusters raw events and cannot combine with --select, --group-by, or --explain-only")
			}
			if showPatterns && !cmd.Flags().Changed("limit") {
				limit = 2000 // clustering wants a real sample, not the default page
			}
			if explainOnly {
				// The plan is one JSON document; it has no rows for csv.
				if f, ferr := app.DetectFormat(false); ferr == nil && f == output.FormatCSV {
					return clierr.New("usage_invalid_flags",
						"--explain-only prints a JSON document and cannot be rendered as csv").
						WithHint("Drop -o csv, or pass -o json.")
				}
			}
			if limit < 1 || limit > 10000 {
				return clierr.New("usage_invalid_limit",
					fmt.Sprintf("limit must be between 1 and 10000, got %d", limit)).
					WithHint("The API caps event queries at 10000 results; use pagination or narrower time ranges for more.")
			}
			spec, err := timerange.Resolve(since, from, to, nil)
			if err != nil {
				return err
			}
			if spec.IsZero() && savedTimeRange != "" {
				spec.TimeRange = savedTimeRange
			}
			if spec.IsZero() {
				spec.TimeRange = "Last 15 minutes"
			}
			if len(filters) > 0 {
				// Resolve friendly field names against the single resolved
				// dataset when there is one; otherwise names are used verbatim.
				var logID string
				if len(ids) == 1 {
					logID = ids[0]
				}
				idxRange := spec.TimeRange
				if idxRange == "" { // absolute from/to: field index still needs a relative range
					idxRange = "Last 1 hour"
				}
				compiled, note, ferr := compileFilters(cmd.Context(), app, filters, exactFields, logID, idxRange)
				if ferr != nil {
					return ferr
				}
				if note != "" && !app.Quiet && app.StdoutIsTTY {
					_, _ = fmt.Fprintln(app.Stderr, "Note: "+note)
				}
				where = andWhere(where, compiled)
				if !app.Quiet && app.StdoutIsTTY && !showQuery {
					_, _ = fmt.Fprintln(app.Stderr, "filter: "+where)
				}
			}
			if showQuery {
				_, err := fmt.Fprintln(app.Stdout, where)
				return err
			}
			// The API requires select on every search, explain-only and
			// grouped ones included (400 "should contain property select").
			effSelect := selects
			switch {
			case len(effSelect) > 0:
			case len(groups) > 0:
				effSelect = []string{"count(*)"} // same default as tail -g
			default:
				// "*" makes the API populate the parsed KVs (message_kvs)
				// in events; without it only @raw comes back and the human
				// table has nothing to promote. "@raw" must stay explicit:
				// under a bare "*" the API nulls it out (probed live
				// 2026-07-22 against do11y/docs-analytics).
				effSelect = []string{"@time", "@raw", "*"}
			}
			if printURL || openURL {
				u, err := searchWebURL(cmd.Context(), app, ids, expr, where, spec)
				if err != nil {
					return err
				}
				if printURL {
					_, err := fmt.Fprintln(app.Stdout, u)
					return err
				}
				if !app.Quiet {
					_, _ = fmt.Fprintf(app.Stderr, "Opening %s in your browser.\n", u)
				}
				return browserOpen(u)
			}
			// Always explicit: the live API defaults to oldest first.
			mostRecentFirst := !oldestFirst
			req := bronto.SearchRequest{
				From: ids, FromExpr: expr, Time: spec, Where: where,
				Select: effSelect, Groups: groups, Limit: limit, Slices: slices,
				MostRecentFirst: &mostRecentFirst, OrderBy: orderBy, ExplainOnly: explainOnly,
			}
			if histogram {
				client := bronto.NewClient(app.HTTPClient, app.Config.BaseURL())
				return runHistogram(cmd.Context(), app, client, req, slices)
			}
			client := bronto.NewClient(app.HTTPClient, app.Config.BaseURL())
			resp, err := client.Search(cmd.Context(), req)
			if err != nil {
				return enrichQueryError(err, where, effSelect)
			}
			if showPatterns {
				return printPatterns(app, resp.EventRows())
			}
			if !app.Quiet && app.StdoutIsTTY {
				if ms, ok := resp.Explain["Execution time (millis)"]; ok {
					_, _ = fmt.Fprintf(app.Stderr, "Execution time: %v ms\n", ms)
				}
			}
			switch {
			case explainOnly:
				p, err := app.Printer(false)
				if err != nil {
					return err
				}
				return p.PrintJSON(resp.Explain)
			case len(resp.Groups) > 0 || len(groups) > 0:
				p, err := app.Printer(false)
				if err != nil {
					return err
				}
				rows := resp.GroupRows()
				if len(rows) == 0 && len(resp.GroupsSeries) > 0 {
					rows = resp.GroupsSeries
				}
				if format, ferr := app.DetectFormat(false); ferr == nil &&
					(format == output.FormatTable || format == output.FormatCSV) && hasGroupValues(rows) {
					cols, summary := groupSummaryRows(rows, groups, format == output.FormatTable)
					return p.PrintRows(cols, summary)
				}
				return p.PrintRows(bronto.EventColumns(rows, 0), rows)
			default:
				events := resp.EventRows()
				if len(selects) > 0 {
					// The user asked for specific columns: honor the
					// projection (EventRows would silently ignore --select).
					events = resp.SelectedRows()
				}
				if len(events) == 0 {
					p, err := app.Printer(false)
					if err != nil {
						return err
					}
					switch {
					case len(resp.GroupsSeries) > 0:
						return p.PrintRows(bronto.EventColumns(resp.GroupsSeries, 0), resp.GroupsSeries)
					case len(resp.Totals) > 0:
						rows := []map[string]any{resp.Totals}
						return p.PrintRows(bronto.EventColumns(rows, 0), rows)
					}
				}
				view := eventView{expand: expand}
				if len(selects) == 0 {
					view.teachRef = "<dataset>"
					if len(datasets) > 0 {
						view.teachRef = datasets[0]
					}
				}
				return printEvents(app, events, view)
			}
		},
	}
	f := cmd.Flags()
	f.StringVar(&saved, "saved", "", "run a saved search by name or id (explicit query/dataset/time flags override its stored values)")
	f.BoolVar(&printURL, "url", false, "print a web-UI link for this query instead of running it")
	f.BoolVar(&openURL, "open", false, "open this query in the web UI instead of running it")
	f.StringArrayVarP(&datasets, "dataset", "d", nil, "dataset name or UUID to search (repeatable)")
	f.StringVar(&fromExpr, "from-expr", "", "dataset selector expression, e.g. \"log_id = '<uuid>'\"")
	f.StringVar(&since, "since", "", "relative lookback: 30s, 15m, 1h, 2d, 1w, 1h30m")
	f.StringVar(&from, "from", "", "absolute start (RFC3339)")
	f.StringVar(&to, "to", "", "absolute end (RFC3339), requires --from")
	f.StringArrayVar(&selects, "select", nil, "column or aggregate to select (repeatable)")
	f.StringArrayVarP(&groups, "group-by", "g", nil, "group-by key (repeatable)")
	f.IntVar(&slices, "slices", 0, "timeseries buckets for aggregate queries (also sets --histogram resolution)")
	f.BoolVar(&histogram, "histogram", false, "print a time histogram of matching events instead of the events themselves")
	f.IntVarP(&limit, "limit", "n", 100, "maximum events to return (1-10000)")
	f.StringVar(&orderBy, "order-by", "", "SQL-style order, e.g. 'duration_ms DESC'")
	f.BoolVar(&oldestFirst, "oldest-first", false, "return oldest events first")
	f.BoolVar(&explainOnly, "explain-only", false, "return only the query plan and cost estimate")
	f.BoolVarP(&expand, "expand", "x", false, "print every field of every event, one field per line (table output only)")
	f.BoolVar(&showPatterns, "patterns", false, "group matching events into message templates with counts (Drain-style)")
	f.StringVar(&localPath, "local", "", "run the query offline against a local NDJSON or text file ('-' for stdin)")
	registerFilterFlags(f, &filters)
	f.BoolVar(&exactFields, "exact", false, "use filter-flag field names exactly as typed, without $-prefix or case matching")
	f.BoolVar(&showQuery, "show-query", false, "print the compiled WHERE expression (the query ANDed with the filter flags) and exit")
	// The positional is a WHERE expression, not a file — hint flags instead.
	// Flag-value completion (dataset/select/group-by/saved/filter flags) is
	// wired tree-wide by applyCompletions.
	cmd.ValidArgsFunction = defaultArgComplete
	return cmd
}

// hasGroupValues reports whether grouped rows are in the live shape
// (each with a stat and a value), which groupSummaryRows condenses.
func hasGroupValues(rows []map[string]any) bool {
	for _, r := range rows {
		if _, ok := r["value"]; !ok {
			return false
		}
	}
	return len(rows) > 0
}

// groupSummaryRows condenses grouped search rows for table and csv output:
// one row per group with its stat, its value over the range, the number
// of events, and (table only) a sparkline of the buckets. The JSON keeps
// the whole response: the per-bucket counts, values and timeseries.
//
// Live (EU, 2026-10-22): a grouped row is {group: "a, b", stat, value,
// count, counts, values, timeseries}, one row per group, and only the
// first --select comes back.
func groupSummaryRows(rows []map[string]any, groups []string, table bool) ([]string, []map[string]any) {
	out := make([]map[string]any, 0, len(rows))
	for _, r := range rows {
		_, label := groupIdentity(r, groups)
		value := toNumber(r["value"])
		// csv: plain decimal notation, not 4.93e+08.
		row := map[string]any{"group": label, "stat": r["stat"], "value": strconv.FormatFloat(value, 'f', -1, 64), "count": r["count"]}
		if table {
			row["value"] = formatAggValue(value)
			row["trend"] = sparkline(groupBuckets(r))
		}
		out = append(out, row)
	}
	cols := []string{"group", "stat", "value", "count"}
	if table {
		cols = append(cols, "trend")
	}
	return cols, out
}

// groupBuckets reads a grouped row's per-bucket values: its values array,
// or the values in its timeseries.
func groupBuckets(r map[string]any) []float64 {
	if vals, ok := r["values"].([]any); ok {
		out := make([]float64, 0, len(vals))
		for _, v := range vals {
			out = append(out, toNumber(v))
		}
		return out
	}
	return seriesPoints(r["timeseries"])
}

// eventView controls the human rendering of printEvents: expand switches
// to the vertical detail view; teachRef (the dataset ref as the user
// typed it, or "<dataset>") enables the discoverability footer for
// default, unprojected tables — empty disables it.
type eventView struct {
	expand   bool
	teachRef string
}

// printEvents renders event rows: streaming row-by-row for jsonl/raw,
// a capped-column table or full rows otherwise.
func printEvents(app *App, events []map[string]any, view eventView) error {
	rows := make([]map[string]any, 0, len(events))
	for _, e := range events {
		rows = append(rows, bronto.Flatten(e))
	}
	f, err := app.DetectFormat(true)
	if err != nil {
		return err
	}
	p, err := app.PrinterFor(f)
	if err != nil {
		return err
	}
	// Events carry their parsed fields flattened as message_kvs.<name>:
	// let --fields status find message_kvs.status (exact keys still win).
	p.SetFieldFallbackPrefix("message_kvs.")
	if f == output.FormatJSONL || f == output.FormatRaw {
		for _, r := range rows {
			if err := p.PrintRow(nil, r); err != nil {
				return err
			}
		}
		return nil
	}
	if f == output.FormatTable {
		if view.expand {
			return p.PrintExpanded(rows, bronto.PriorityEventKeys, app.Color)
		}
		if err := p.PrintRows(eventTableColumns(rows), rows); err != nil {
			return err
		}
		if view.teachRef != "" && !app.Quiet && app.StdoutIsTTY && len(rows) > 0 {
			ref := view.teachRef
			if strings.ContainsAny(ref, " \t'\"") {
				ref = fmt.Sprintf("%q", ref)
			}
			_, _ = fmt.Fprintf(app.Stderr,
				"%s. %s available — 'bronto fields -d %s' lists them; '--select <field>' picks a column (repeatable); '-x' expands a row.\n",
				countNoun(len(rows), "result"), countNoun(teachableFieldCount(rows), "field"), ref)
		}
		return nil
	}
	return p.PrintRows(bronto.EventColumns(rows, 0), rows)
}

// isPlumbingKey reports whether k is a bulky plumbing field (links,
// metadata.*) the default event table never promotes.
func isPlumbingKey(k string) bool {
	return k == "links" || strings.HasPrefix(k, "metadata.")
}

// teachableFieldCount is the union of flattened event keys, excluding the
// plumbing (links, metadata.*) the table never promotes.
func teachableFieldCount(rows []map[string]any) int {
	seen := map[string]struct{}{}
	for _, r := range rows {
		for k := range r {
			if isPlumbingKey(k) {
				continue
			}
			seen[k] = struct{}{}
		}
	}
	return len(seen)
}

func countNoun(n int, noun string) string {
	if n == 1 {
		return "1 " + noun
	}
	return fmt.Sprintf("%d %ss", n, noun)
}

// eventTableColumns picks the human table columns for event rows: the
// usual priority/discovery order, but with the bulky plumbing fields
// (links, metadata.*) excluded — they turned the default search table
// into hundreds of characters per row. json/jsonl/csv keep every field;
// --fields overrides this selection entirely.
func eventTableColumns(rows []map[string]any) []string {
	filtered := make([]map[string]any, 0, len(rows))
	for _, r := range rows {
		fr := make(map[string]any, len(r))
		for k, v := range r {
			if isPlumbingKey(k) {
				continue
			}
			fr[k] = v
		}
		filtered = append(filtered, fr)
	}
	return bronto.EventColumnsByFrequency(filtered, 8)
}

type savedSearchDetails struct {
	where string
	from  []string
}

// loadSavedSearch resolves a saved search by name/id and extracts its
// search_details as defaults for the search command: stored where, the
// colon-separated from log-ids, and the stored time_range (returned
// separately — it feeds the timerange spec only when no time flags are
// given).
func loadSavedSearch(ctx context.Context, app *App, ref string) (savedSearchDetails, string, error) {
	id, err := resolveKindRef(ctx, app, "saved-searches", ref)
	if err != nil {
		return savedSearchDetails{}, "", err
	}
	payload, err := doJSONRequest(ctx, app, http.MethodGet, "/saved-searches/"+url.PathEscape(id), nil)
	if err != nil {
		return savedSearchDetails{}, "", err
	}
	obj, _ := payload.(map[string]any)
	sd, _ := obj["search_details"].(map[string]any)
	if sd == nil {
		return savedSearchDetails{}, "", clierr.New("saved_search_invalid",
			"saved search has no search_details to run")
	}
	out := savedSearchDetails{}
	if w, _ := sd["where"].(string); w != "" {
		out.where = w
	}
	if f, _ := sd["from"].(string); f != "" {
		out.from = strings.Split(f, ":")
	}
	tr, _ := sd["time_range"].(string)
	return out, tr, nil
}

// searchWebURL renders the query + scope + timerange as a web-app deep
// link that matches the live UI's own /org/<id>/search route (verified
// against real links 2026-07-23). The app host derives from the region
// (app.<region>.bronto.io) unless app_url / BRONTO_APP_URL overrides it;
// the org id comes from org_id / BRONTO_ORG_ID, else the active org from
// GET /organizations.
func searchWebURL(ctx context.Context, app *App, ids []string, fromExpr, where string, spec timerange.Spec) (string, error) {
	base := ""
	if v, ok := app.Config.Get("app_url"); ok && v.Val != "" {
		base = strings.TrimRight(v.Val, "/")
	} else {
		region := "eu"
		if v, ok := app.Config.Get("region"); ok && v.Val != "" {
			region = v.Val
		}
		base = "https://app." + region + ".bronto.io"
	}
	orgID, err := resolveOrgID(ctx, app)
	if err != nil {
		return "", err
	}

	// Param names/shape match the UI: camelCase timeRange, plural logIds,
	// a default select and list-view display so the link lands like a
	// fresh search. where is always present (the UI keeps it, even empty).
	params := url.Values{}
	params.Set("display", "list")
	params.Set("groupsSort", "desc")
	params.Set("groupsSortBy", "value")
	params.Set("order", "newest")
	params.Set("select", "*,@raw")
	params.Set("where", where)
	if len(ids) > 0 {
		params.Set("logIds", strings.Join(ids, ","))
	}
	if fromExpr != "" {
		// The UI addresses datasets by id; a from-expr selector has no URL
		// form, so carry it in where-adjacent context isn't possible —
		// surface it so the link isn't silently narrower than intended.
		params.Set("fromExpr", fromExpr)
	}
	switch {
	case spec.TimeRange != "":
		params.Set("timeRange", spec.TimeRange)
	case spec.FromTs > 0 || spec.ToTs > 0:
		params.Set("fromTs", strconv.FormatInt(spec.FromTs, 10))
		params.Set("toTs", strconv.FormatInt(spec.ToTs, 10))
	}
	return base + "/org/" + orgID + "/search?" + params.Encode(), nil
}

// resolveOrgID returns the org id for deep links: the org_id config
// override if set, otherwise the active organization from
// GET /organizations (cached for the process).
func resolveOrgID(ctx context.Context, app *App) (string, error) {
	if v, ok := app.Config.Get("org_id"); ok && v.Val != "" {
		return v.Val, nil
	}
	payload, err := doJSONRequest(ctx, app, http.MethodGet, "/organizations", nil)
	if err != nil {
		return "", err
	}
	obj, _ := payload.(map[string]any)
	orgs, _ := obj["organisations"].([]any) // note: British spelling on the wire
	var first string
	for _, o := range orgs {
		m, _ := o.(map[string]any)
		id, _ := m["id"].(string)
		if id == "" {
			continue
		}
		if first == "" {
			first = id
		}
		if active, _ := m["active"].(bool); active {
			return id, nil
		}
	}
	if first != "" {
		return first, nil
	}
	return "", clierr.New("org_not_found",
		"could not determine the active organization for the deep link").
		WithHint("Set it explicitly with 'bronto config set org_id <uuid>' (find it in the web-app URL).")
}

// browserOpen launches the platform browser opener. Seam for tests.
var browserOpen = func(u string) error {
	name, args := browserCommand(runtime.GOOS, u)
	c := exec.Command(name, args...) // #nosec G204 -- fixed opener binary, URL built by us
	return c.Start()
}

// browserCommand picks the platform's opener for a URL. Windows uses
// rundll32 rather than `cmd /c start`: cmd would treat the & in the URL's
// query string as a command separator.
func browserCommand(goos, u string) (name string, args []string) {
	switch goos {
	case "darwin":
		return "open", []string{u}
	case "windows":
		return "rundll32", []string{"url.dll,FileProtocolHandler", u}
	default:
		return "xdg-open", []string{u}
	}
}

// printPatterns clusters the fetched events' messages into templates.
func printPatterns(app *App, events []map[string]any) error {
	lines := make([]string, 0, len(events))
	for _, ev := range events {
		if line := patternLine(ev); line != "" {
			lines = append(lines, line)
		}
	}
	clusters := patterns.Extract(lines)
	rows := make([]map[string]any, 0, len(clusters))
	for _, c := range clusters {
		rows = append(rows, map[string]any{
			"count":   c.Count,
			"pattern": c.Template,
			"example": c.Example,
		})
	}
	p, err := app.Printer(false)
	if err != nil {
		return err
	}
	if !app.Quiet && len(rows) > 0 {
		_, _ = fmt.Fprintf(app.Stderr, "%d pattern(s) from %d event(s)\n", len(rows), len(lines))
	}
	return p.PrintRows([]string{"count", "pattern"}, rows)
}

// patternLine is the text --patterns clusters for one event: the parsed
// message field when there is one, else the raw line. Clustering @raw of
// a JSON log groups by key layout and buries the message among ids and
// timestamps, so the message wins whenever the parser extracted one.
func patternLine(ev map[string]any) string {
	kvs, _ := ev["message_kvs"].(map[string]any)
	for _, v := range []any{kvs["message"], ev["message_kvs.message"], ev["message"], ev["@raw"]} {
		if v == nil {
			continue
		}
		if s := fmt.Sprint(v); s != "" {
			return s
		}
	}
	return ""
}

// enrichQueryError attaches a local parse diagnosis (caret included) to a
// server-side 400 when our parser also rejects the query. Advisory only:
// the local grammar is narrower than the server's, so parse failures
// never block a request — they just explain a rejection after the fact.
//
// It also names the one select mistake known to come back as a bare 500:
// percentile(x, 95). The percentile is a fraction, so the second argument
// is checked syntactically, never guessed from the error.
func enrichQueryError(err error, where string, selects []string) error {
	var ce *clierr.Error
	if !errors.As(err, &ce) {
		return err
	}
	if strings.HasPrefix(ce.Code, "api_") {
		if bad := percentileOverOne(selects); bad != "" {
			return ce.WithHint(fmt.Sprintf("%s: percentile takes a fraction between 0 and 1, "+
				"e.g. percentile(x, 0.95), or use the shorthand p95(x).", bad))
		}
	}
	if where == "" || ce.Code != "api_error" {
		return err
	}
	if _, perr := query.Parse(where); perr != nil {
		var pe *query.ParseError
		if errors.As(perr, &pe) {
			return ce.WithHint("Local query check: " + pe.Msg + "\n  " +
				strings.ReplaceAll(pe.Caret(where), "\n", "\n  "))
		}
	}
	return err
}

// percentileArgRe matches percentile(<field>, <number>) and captures the
// number.
var percentileArgRe = regexp.MustCompile(`(?i)\bpercentile\s*\(\s*[^,()]+,\s*([0-9]+(?:\.[0-9]+)?)\s*\)`)

// percentileOverOne returns the first percentile(x, n) call in selects
// whose n is above 1 (a percent, not a fraction), or "".
func percentileOverOne(selects []string) string {
	for _, sel := range selects {
		for _, m := range percentileArgRe.FindAllStringSubmatch(sel, -1) {
			if n, err := strconv.ParseFloat(m[1], 64); err == nil && n > 1 {
				return m[0]
			}
		}
	}
	return ""
}
