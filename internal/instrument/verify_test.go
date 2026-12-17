package instrument

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"reflect"
	"regexp"
	"strings"
	"testing"
)

// recordedRun is the span projection setup verify read live from a compose
// run (OBI sidecars in front of three agent apps and a mock LLM; run id
// run-20261210095533-1940625e), trimmed to the selected fields. Absent
// attributes come back as "" from Bronto.
const recordedRun = "testdata/verify/obi-compose-run.json"

func loadRows(t *testing.T, path string) []map[string]any {
	t.Helper()
	b, err := os.ReadFile(path) // #nosec G304 -- test fixture
	if err != nil {
		t.Fatal(err)
	}
	var rows []map[string]any
	if err := json.Unmarshal(b, &rows); err != nil {
		t.Fatal(err)
	}
	return rows
}

// fakeQuerier serves rows the way the search API does: filtered by the
// service and run id equalities and the IS NOT NULL clauses in where.
type fakeQuerier struct {
	rows   []map[string]any
	runID  string // the run id every row carries
	logs   int
	err    error
	wheres []string
	spans  int // Spans calls
	counts int // CountSpans calls
}

var (
	serviceEq = regexp.MustCompile(`Resource:service\.name = '([^']*)'`)
	runEq     = regexp.MustCompile(`Resource:bronto\.instrument\.run_id = '([^']*)'`)
	notNull   = regexp.MustCompile(`(Span:\S+) IS NOT NULL`)
	opEq      = regexp.MustCompile(`Span:gen_ai\.operation\.name = '([^']*)'`)
)

func (f *fakeQuerier) match(where string) []map[string]any {
	if m := runEq.FindStringSubmatch(where); m != nil && m[1] != f.runID {
		return nil
	}
	var out []map[string]any
	services := map[string]bool{}
	for _, m := range serviceEq.FindAllStringSubmatch(where, -1) {
		services[m[1]] = true
	}
	op := opEq.FindStringSubmatch(where)
	for _, row := range f.rows {
		if svc, _ := row["Resource:service.name"].(string); len(services) > 0 && !services[svc] {
			continue
		}
		if op != nil && row["Span:gen_ai.operation.name"] != op[1] {
			continue
		}
		ok := true
		for _, m := range notNull.FindAllStringSubmatch(where, -1) {
			if v, _ := row[m[1]].(string); v == "" {
				ok = false
			}
		}
		if ok {
			out = append(out, row)
		}
	}
	return out
}

func (f *fakeQuerier) Spans(_ context.Context, where string, fields []string, limit int) ([]map[string]any, error) {
	f.wheres = append(f.wheres, where)
	f.spans++
	if f.err != nil {
		return nil, f.err
	}
	rows := f.match(where)
	if len(rows) > limit {
		rows = rows[:limit]
	}
	out := make([]map[string]any, 0, len(rows))
	for _, row := range rows {
		proj := map[string]any{}
		for _, k := range fields {
			v, ok := row[k]
			if !ok {
				v = "" // Bronto projects a missing field as ""
			}
			proj[k] = v
		}
		out = append(out, proj)
	}
	return out, nil
}

func (f *fakeQuerier) CountSpans(_ context.Context, where string) (int, error) {
	f.wheres = append(f.wheres, where)
	f.counts++
	return len(f.match(where)), f.err
}

func (f *fakeQuerier) CountLogs(_ context.Context, _, where string) (int, error) {
	f.wheres = append(f.wheres, where)
	return f.logs, nil
}

func checksByName(r Report) map[string]Check {
	out := map[string]Check{}
	for _, c := range r.Checks {
		out[c.Check] = c
	}
	return out
}

func TestRunChecksNoData(t *testing.T) {
	q := &fakeQuerier{}
	r, err := RunChecks(context.Background(), q, CheckRequest{RunID: "run-1", Expect: []string{"genai"}}, "Last 1 hour")
	if err != nil {
		t.Fatal(err)
	}
	if r.Status != NoData || r.ExitCode != 6 || len(r.Checks) != 1 {
		t.Fatalf("report = %+v", r)
	}
	if !strings.Contains(r.Checks[0].Fix, "bronto.instrument.run_id=run-1") {
		t.Errorf("fix = %q", r.Checks[0].Fix)
	}
	if len(q.wheres) != 1 || q.wheres[0] != "Resource:bronto.instrument.run_id = 'run-1'" {
		t.Errorf("wheres = %q", q.wheres)
	}
}

// One request reads the whole run; every check comes from it.
func TestRunChecksRecordedRunOneQuery(t *testing.T) {
	const run = "run-20261210095533-1940625e"
	q := &fakeQuerier{rows: loadRows(t, recordedRun), runID: run}
	r, err := RunChecks(context.Background(), q, CheckRequest{RunID: run, Expect: []string{"genai"}, NoFields: []string{"gen_ai.input.messages"}}, "Last 1 hour")
	if err != nil {
		t.Fatal(err)
	}
	if q.spans != 1 || q.counts != 0 {
		t.Errorf("span requests: %d reads, %d counts; want 1 read", q.spans, q.counts)
	}
	if r.Status != Healthy || r.ExitCode != 0 {
		t.Fatalf("status %s: %+v", r.Status, r.Checks)
	}
	want := []string{"cli-test-instrument-langgraph", "cli-test-instrument-pydantic-ai", "cli-test-instrument-vercel-ai-sdk", "mock-llm"}
	if strings.Join(r.Services, ",") != strings.Join(want, ",") {
		t.Errorf("services = %v", r.Services)
	}
	c := checksByName(r)
	if *c["spans"].Count != 64 || *c["genai:chat"].Count != 12 || *c["genai:gen_ai.usage.input_tokens"].Count != 12 {
		t.Errorf("counts: spans %d, chat %d, input tokens %d", *c["spans"].Count, *c["genai:chat"].Count, *c["genai:gen_ai.usage.input_tokens"].Count)
	}
	if d := c["genai:gen_ai.request.model"].Detail; d != "12 spans match (claude-sonnet-5-5, gpt-5-mini)" {
		t.Errorf("model detail = %q", d)
	}
	// OBI sees LLM calls only: no agent or tool spans, as warnings.
	if c["genai:invoke_agent"].OK || c["genai:invoke_agent"].Required || c["genai:execute_tool"].OK {
		t.Errorf("agent/tool checks = %+v %+v", c["genai:invoke_agent"], c["genai:execute_tool"])
	}
	if !c["absent:gen_ai.input.messages"].OK {
		t.Errorf("content check = %+v", c["absent:gen_ai.input.messages"])
	}
	// Each check still names the where clause that finds its spans by hand.
	if c["genai:chat"].Query != "Resource:bronto.instrument.run_id = '"+run+"' AND Span:gen_ai.operation.name = 'chat'" ||
		c["genai:gen_ai.usage.output_tokens"].Query != "Resource:bronto.instrument.run_id = '"+run+"' AND Span:gen_ai.usage.output_tokens IS NOT NULL" {
		t.Errorf("queries = %q, %q", c["genai:chat"].Query, c["genai:gen_ai.usage.output_tokens"].Query)
	}
	for _, w := range q.wheres {
		if strings.Contains(w, "attributes.") || strings.Contains(w, `"`) {
			t.Errorf("where uses a form Bronto search doesn't match: %q", w)
		}
	}

	// Per service: the same single read, filtered.
	q = &fakeQuerier{rows: loadRows(t, recordedRun), runID: run, logs: 3}
	r, err = RunChecks(context.Background(), q, CheckRequest{Services: []string{"cli-test-instrument-langgraph"}, RunID: run, Expect: []string{"genai"}}, "Last 1 hour")
	if err != nil {
		t.Fatal(err)
	}
	if q.spans != 1 || r.Status != Healthy || len(r.Services) != 1 || *checksByName(r)["genai:chat"].Count != 4 {
		t.Errorf("per service: %d reads, %s, %v, %+v", q.spans, r.Status, r.Services, r.Checks)
	}
	if q.wheres[0] != "Resource:service.name = 'cli-test-instrument-langgraph' AND Resource:bronto.instrument.run_id = '"+run+"'" {
		t.Errorf("where = %q", q.wheres[0])
	}
	if !checksByName(r)["logs:cli-test-instrument-langgraph"].OK {
		t.Error("logs check")
	}
}

func TestRunChecksNeedsAttention(t *testing.T) {
	// Chat spans with a model but no usage, no agent spans.
	rows := []map[string]any{
		{"Resource:service.name": "api", "Span:gen_ai.operation.name": "chat", "Span:gen_ai.request.model": "m"},
		{"Resource:service.name": "api", "Span:name": "GET /"},
	}
	q := &fakeQuerier{rows: rows}
	r, err := RunChecks(context.Background(), q, CheckRequest{Services: []string{"api"}, Expect: []string{"genai"}}, "Last 1 hour")
	if err != nil {
		t.Fatal(err)
	}
	if r.Status != NeedsAttention || r.ExitCode != 7 {
		t.Fatalf("status = %s", r.Status)
	}
	failed := map[string]bool{}
	for _, c := range r.Checks {
		if !c.OK {
			failed[c.Check] = c.Required
			if c.Fix == "" {
				t.Errorf("%s failed without a fix hint", c.Check)
			}
		}
	}
	if failed["genai:invoke_agent"] || !failed["genai:gen_ai.usage.input_tokens"] {
		t.Errorf("failed = %v", failed)
	}
}

func TestRunChecksResponseModelOnly(t *testing.T) {
	q := &fakeQuerier{rows: []map[string]any{{"Resource:service.name": "api", "Span:gen_ai.operation.name": "chat", "Span:gen_ai.response.model": "m"}}}
	r, _ := RunChecks(context.Background(), q, CheckRequest{Services: []string{"api"}, Expect: []string{"genai"}}, "Last 1 hour")
	if d := checksByName(r)["genai:gen_ai.request.model"].Detail; d != "none found (gen_ai.response.model is set on 1 span)" {
		t.Errorf("detail = %q", d)
	}
}

func TestRunChecksContentPresent(t *testing.T) {
	q := &fakeQuerier{rows: []map[string]any{{"Resource:service.name": "api", "Span:gen_ai.operation.name": "chat", "Span:gen_ai.output.messages": "[...]"}}}
	r, _ := RunChecks(context.Background(), q, CheckRequest{Services: []string{"api"}, NoFields: []string{"gen_ai.output.messages"}}, "Last 1 hour")
	c := checksByName(r)["absent:gen_ai.output.messages"]
	if c.OK || r.Status != NeedsAttention || *c.Count != 1 {
		t.Errorf("content check = %+v (status %s)", c, r.Status)
	}
}

// Past SpanLimit spans, verify counts them and reads the GenAI spans apart:
// three span requests, still independent of the number of checks.
func TestRunChecksPastTheLimit(t *testing.T) {
	var rows []map[string]any
	for i := 0; i < SpanLimit+50; i++ {
		rows = append(rows, map[string]any{"Resource:service.name": "busy", "Span:name": "GET /"})
	}
	rows = append(rows, map[string]any{"Resource:service.name": "busy", "Span:gen_ai.operation.name": "chat", "Span:gen_ai.request.model": "m",
		"Span:gen_ai.usage.input_tokens": "1", "Span:gen_ai.usage.output_tokens": "2"})
	q := &fakeQuerier{rows: rows}
	r, err := RunChecks(context.Background(), q, CheckRequest{Services: []string{"busy"}, Expect: []string{"genai"}}, "Last 1 hour")
	if err != nil {
		t.Fatal(err)
	}
	if q.spans != 2 || q.counts != 1 {
		t.Errorf("%d reads, %d counts", q.spans, q.counts)
	}
	c := checksByName(r)
	if r.Status != Healthy || *c["spans"].Count != SpanLimit+51 || *c["genai:chat"].Count != 1 {
		t.Errorf("status %s, spans %d, chat %d", r.Status, *c["spans"].Count, *c["genai:chat"].Count)
	}
	if !strings.HasSuffix(q.wheres[2], "AND Span:gen_ai.operation.name IS NOT NULL") {
		t.Errorf("GenAI read where = %q", q.wheres[2])
	}
}

func TestRunChecksQueryError(t *testing.T) {
	q := &fakeQuerier{err: errors.New("boom")}
	if _, err := RunChecks(context.Background(), q, CheckRequest{Services: []string{"x"}}, "Last 1 hour"); err == nil {
		t.Error("a failed query must be an error")
	}
}

func TestHealthExitCodes(t *testing.T) {
	if Healthy.ExitCode() != 0 || NeedsAttention.ExitCode() != 7 || NoData.ExitCode() != 6 {
		t.Error("exit codes")
	}
}

// Several services: one search for all of them, and a check per service.
// With --expect genai for all of them, each check is required, so one
// silent service makes the report need attention.
func TestRunChecksSeveralServices(t *testing.T) {
	q := &fakeQuerier{rows: []map[string]any{
		chatRow("a", "m", 1, 1, 1),
		{"Resource:service.name": "b", "Span:name": "GET /"},
	}}
	r, err := RunChecks(context.Background(), q, CheckRequest{Services: []string{"a", "b", "c"}, Expect: []string{"genai"}}, "since 10:00")
	if err != nil {
		t.Fatal(err)
	}
	c := map[string]Check{}
	for _, ch := range r.Checks {
		c[ch.Check] = ch
	}
	if c["service:a"].Detail != "1 span, 1 chat span" || !c["service:a"].OK || c["service:b"].OK || c["service:c"].OK || !strings.Contains(c["service:b"].Detail, "no chat span") || c["service:c"].Detail != "no spans yet" {
		t.Errorf("service checks = %+v", r.Checks)
	}
	if r.Status != NeedsAttention || r.Service != "" || !reflect.DeepEqual(r.ExpectedServices, []string{"a", "b", "c"}) {
		t.Errorf("report = %+v", r)
	}
	if q.spans != 1 || !strings.HasPrefix(q.wheres[0], "(Resource:service.name = 'a' OR ") {
		t.Errorf("wheres = %q", q.wheres)
	}
}

// A service that isn't expected to call an LLM and sent nothing is
// information, not a failure: the report passes on the GenAI service's
// chat span. A silent GenAI service fails it.
func TestRunChecksQuietServiceIsInformation(t *testing.T) {
	check := func(rows []map[string]any) Report {
		t.Helper()
		r, err := RunChecks(context.Background(), &fakeQuerier{rows: rows}, CheckRequest{Services: []string{"agent", "web", "migrate"}, GenAIServices: []string{"agent"}, Expect: []string{"traces", "genai"}}, "since 10:00")
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	r := check([]map[string]any{chatRow("agent", "m", 1, 1, 1)})
	for _, c := range r.Checks {
		if c.Check == "service:web" && (c.OK || c.Required || c.Detail != "no spans yet") {
			t.Errorf("web: %+v", c)
		}
	}
	if r.Status != Healthy {
		t.Errorf("agent's chat span passes: %+v", r)
	}
	if r := check([]map[string]any{{"Resource:service.name": "web", "Span:name": "GET /"}}); r.Status != NeedsAttention {
		t.Errorf("no chat span from agent: %+v", r)
	}
}

// Missing logs read differently for OBI, which sends none, and for a
// service instrumented in code, which should.
func TestRunChecksNoLogsWording(t *testing.T) {
	const run = "6b4f2ac3"
	for _, tc := range []struct {
		code      bool
		want, fix string
		notWant   string
	}{
		{false, "fine for OBI", "logs exporter", ""},
		{true, "code-instrumented service sends none yet", "log bridge", "OBI"},
	} {
		q := &fakeQuerier{rows: loadRows(t, recordedRun), runID: run}
		r, err := RunChecks(context.Background(), q, CheckRequest{Services: []string{"cli-test-instrument-langgraph"}, RunID: run, Code: tc.code}, "Last 1 hour")
		if err != nil {
			t.Fatal(err)
		}
		c := checksByName(r)["logs:cli-test-instrument-langgraph"]
		if c.OK || !strings.Contains(c.Detail, tc.want) || !strings.Contains(c.Fix, tc.fix) || (tc.notWant != "" && strings.Contains(c.Detail, tc.notWant)) {
			t.Errorf("code=%v: %+v", tc.code, c)
		}
	}
}
