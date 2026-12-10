package instrument

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// fakeQuerier answers by substring of the where clause.
type fakeQuerier struct {
	spans    map[string]int // where-substring -> count; "" is the base count
	services []string
	logs     int
	err      error
	wheres   []string
}

func (f *fakeQuerier) CountSpans(_ context.Context, where string) (int, error) {
	f.wheres = append(f.wheres, where)
	if f.err != nil {
		return 0, f.err
	}
	best, n := -1, 0
	for k, v := range f.spans {
		// "" is the base count: only for wheres without a span condition.
		if k == "" && strings.Contains(where, "Span:") {
			continue
		}
		if strings.Contains(where, k) && len(k) > best {
			best, n = len(k), v
		}
	}
	return n, nil
}

func (f *fakeQuerier) SpanServices(context.Context, string) ([]string, error) { return f.services, nil }

func (f *fakeQuerier) CountLogs(_ context.Context, _, where string) (int, error) {
	f.wheres = append(f.wheres, where)
	return f.logs, nil
}

func TestRunChecksNoData(t *testing.T) {
	q := &fakeQuerier{spans: map[string]int{"": 0}}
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
	if q.wheres[0] != "Resource:bronto.instrument.run_id = 'run-1'" {
		t.Errorf("where = %q", q.wheres[0])
	}
}

func TestRunChecksHealthyGenAI(t *testing.T) {
	q := &fakeQuerier{
		spans: map[string]int{
			"": 7, "'invoke_agent'": 1, "'chat'": 2, "'execute_tool'": 1,
			"gen_ai.request.model": 2, "gen_ai.usage.input_tokens": 2, "gen_ai.usage.output_tokens": 2,
			"gen_ai.input.messages": 0, "gen_ai.output.messages": 0,
		},
		services: []string{"svc-b", "svc-a"}, logs: 3,
	}
	r, err := RunChecks(context.Background(), q, CheckRequest{Service: "svc-a", RunID: "r", Expect: []string{"genai"}, NoFields: []string{"gen_ai.input.messages", "gen_ai.output.messages"}}, "Last 1 hour")
	if err != nil {
		t.Fatal(err)
	}
	if r.Status != Healthy || r.ExitCode != 0 {
		t.Fatalf("status %s: %+v", r.Status, r.Checks)
	}
	if r.Services[0] != "svc-a" {
		t.Errorf("services not sorted: %v", r.Services)
	}
	// spans + 2 logs + 6 genai + 2 absent
	if len(r.Checks) != 11 {
		t.Errorf("%d checks", len(r.Checks))
	}
	for _, w := range q.wheres {
		if strings.Contains(w, "attributes.") || strings.Contains(w, `"`) {
			t.Errorf("where uses a form Bronto search doesn't match: %q", w)
		}
	}
	if q.wheres[len(q.wheres)-1] != "Resource:service.name = 'svc-a' AND Resource:bronto.instrument.run_id = 'r' AND Span:gen_ai.output.messages IS NOT NULL" {
		t.Errorf("last where = %q", q.wheres[len(q.wheres)-1])
	}
}

func TestRunChecksNeedsAttention(t *testing.T) {
	// OBI baseline: chat spans with a model but no usage, no agent spans.
	q := &fakeQuerier{spans: map[string]int{"": 4, "'chat'": 4, "gen_ai.request.model": 4}, services: []string{"api"}}
	r, err := RunChecks(context.Background(), q, CheckRequest{Service: "api", Expect: []string{"genai"}}, "Last 1 hour")
	if err != nil {
		t.Fatal(err)
	}
	if r.Status != NeedsAttention || r.ExitCode != 1 {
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

func TestRunChecksRecommendedOnlyStaysHealthy(t *testing.T) {
	q := &fakeQuerier{spans: map[string]int{"": 4, "'chat'": 4, "gen_ai.request.model": 4, "gen_ai.usage": 4}, services: []string{"api"}}
	r, _ := RunChecks(context.Background(), q, CheckRequest{Service: "api", Expect: []string{"genai"}}, "Last 1 hour")
	if r.Status != Healthy {
		t.Errorf("missing agent and tool spans are warnings, got %s", r.Status)
	}
}

func TestRunChecksQueryError(t *testing.T) {
	q := &fakeQuerier{err: errors.New("boom")}
	if _, err := RunChecks(context.Background(), q, CheckRequest{Service: "x"}, "Last 1 hour"); err == nil {
		t.Error("a failed query must be an error")
	}
}

func TestHealthExitCodes(t *testing.T) {
	if Healthy.ExitCode() != 0 || NeedsAttention.ExitCode() != 1 || NoData.ExitCode() != 6 {
		t.Error("exit codes")
	}
}
