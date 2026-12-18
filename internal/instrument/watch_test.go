package instrument

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"
)

// fakeClock advances only when Watch waits on it, and lets a test act
// between polls.
type fakeClock struct {
	now    time.Time
	waits  []time.Duration
	onWait func(n int) // called before each wait returns
}

func (c *fakeClock) Now() time.Time { return c.now }

func (c *fakeClock) After(d time.Duration) <-chan time.Time {
	c.waits = append(c.waits, d)
	c.now = c.now.Add(d)
	if c.onWait != nil {
		c.onWait(len(c.waits))
	}
	ch := make(chan time.Time, 1)
	ch <- c.now
	return ch
}

func chatRow(svc, model string, in, out int, durNS float64) map[string]any {
	return map[string]any{
		"Resource:service.name":           svc,
		"Span:gen_ai.operation.name":      "chat",
		"Span:gen_ai.request.model":       model,
		"Span:gen_ai.usage.input_tokens":  in,
		"Span:gen_ai.usage.output_tokens": out,
		"Span:duration_nano":              durNS,
	}
}

func TestWatchStreamsEachServiceOnce(t *testing.T) {
	q := &fakeQuerier{}
	clk := &fakeClock{now: time.Unix(0, 0)}
	clk.onWait = func(n int) {
		switch n {
		case 1: // the first service's call arrives, plus an unrelated one
			q.rows = []map[string]any{chatRow("support-agent", "claude-sonnet-5-5", 700, 112, 1.2e9), chatRow("other", "m", 1, 1, 1)}
		case 3: // later, the second; the first calls again
			q.rows = append(q.rows, chatRow("research-agent", "gpt-5-mini", 400, 30, 0), chatRow("support-agent", "x", 1, 1, 1))
		}
	}
	var got []Arrival
	agents := []string{"support-agent", "research-agent"}
	res, err := Watch(context.Background(), q, WatchRequest{Services: agents, GenAIServices: agents, Poll: 5 * time.Second, Timeout: time.Minute}, clk,
		func(a Arrival) { got = append(got, a) })
	if err != nil {
		t.Fatal(err)
	}
	want := []Arrival{
		{Service: "support-agent", Operation: "chat", Model: "claude-sonnet-5-5", InputTokens: 700, OutputTokens: 112, Duration: 1200 * time.Millisecond},
		{Service: "research-agent", Operation: "chat", Model: "gpt-5-mini", InputTokens: 400, OutputTokens: 30},
	}
	if !reflect.DeepEqual(got, want) || !reflect.DeepEqual(res.Arrived, want) {
		t.Errorf("arrivals = %+v", got)
	}
	if res.Status != Healthy || len(res.Missing) != 0 || res.Interrupted {
		t.Errorf("result = %+v", res)
	}
	// One search per poll, each only for the services still pending, and
	// always for chat spans.
	if len(q.wheres) != 4 || len(clk.waits) != 3 {
		t.Fatalf("wheres = %q, waits = %v", q.wheres, clk.waits)
	}
	if q.wheres[0] != "(Resource:service.name = 'support-agent' OR Resource:service.name = 'research-agent') AND Span:gen_ai.operation.name = 'chat'" ||
		q.wheres[3] != "Resource:service.name = 'research-agent' AND Span:gen_ai.operation.name = 'chat'" {
		t.Errorf("wheres = %q", q.wheres)
	}
}

func TestWatchTimesOut(t *testing.T) {
	for name, tc := range map[string]struct {
		rows   []map[string]any
		genai  []string
		settle time.Duration
		status Health
		waits  []time.Duration
	}{
		"none": {nil, []string{"a", "b"}, 0, NoData, []time.Duration{4 * time.Second, 4 * time.Second, 2 * time.Second}},
		// b calls an LLM and sent no chat span: the wait runs out.
		"genai missing": {[]map[string]any{chatRow("a", "m", 1, 1, 1)}, []string{"a", "b"}, 0, NeedsAttention, []time.Duration{4 * time.Second, 4 * time.Second, 2 * time.Second}},
		// b doesn't call an LLM: a's span passes the wait at once, b's
		// silence is information.
		"traces": {[]map[string]any{chatRow("a", "m", 1, 1, 1)}, nil, 0, Healthy, nil},
		// With a settle time, it goes on waiting for b that long (the last
		// wait cut to it).
		"settle": {[]map[string]any{chatRow("a", "m", 1, 1, 1)}, []string{"a"}, 5 * time.Second, Healthy, []time.Duration{4 * time.Second, time.Second}},
	} {
		t.Run(name, func(t *testing.T) {
			q := &fakeQuerier{rows: tc.rows}
			clk := &fakeClock{now: time.Unix(0, 0)}
			res, err := Watch(context.Background(), q, WatchRequest{Services: []string{"a", "b"}, GenAIServices: tc.genai, Poll: 4 * time.Second, Timeout: 10 * time.Second, Settle: tc.settle}, clk, nil)
			if err != nil {
				t.Fatal(err)
			}
			if res.Status != tc.status || len(tc.rows) > 0 && !reflect.DeepEqual(res.Missing, []string{"b"}) {
				t.Errorf("result = %+v", res)
			}
			if !reflect.DeepEqual(clk.waits, tc.waits) {
				t.Errorf("waits = %v, want %v", clk.waits, tc.waits)
			}
		})
	}
}

// Without services or a run id, a watch would match any span in the
// organization: it refuses.
func TestWatchNothing(t *testing.T) {
	q := &fakeQuerier{}
	if _, err := Watch(context.Background(), q, WatchRequest{Timeout: time.Minute}, &fakeClock{}, nil); !errors.Is(err, ErrNothingToWatch) || len(q.wheres) != 0 {
		t.Errorf("err = %v, wheres = %q", err, q.wheres)
	}
}

func TestWatchAnyServiceAndRunID(t *testing.T) {
	q := &fakeQuerier{rows: []map[string]any{chatRow("x", "", 0, 0, 0)}, runID: "run-ci"}
	q.rows[0]["Span:gen_ai.response.model"] = "resp-model"
	res, err := Watch(context.Background(), q, WatchRequest{RunID: "run-ci", Timeout: time.Minute}, &fakeClock{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != Healthy || len(res.Arrived) != 1 || res.Arrived[0].Model != "resp-model" {
		t.Errorf("result = %+v", res)
	}
	if q.wheres[0] != "Resource:bronto.instrument.run_id = 'run-ci'" {
		t.Errorf("where = %q", q.wheres[0])
	}
}

// A service without an LLM client arrives with any span; one with an LLM
// client only with a chat span. Each poll searches both kinds pending.
func TestWatchTracesAndGenAI(t *testing.T) {
	q := &fakeQuerier{rows: []map[string]any{
		{"Resource:service.name": "web", "Span:name": "GET /checkout", "Span:duration_nano": 35e6},
		{"Resource:service.name": "agent", "Span:name": "POST /ask"},
	}}
	clk := &fakeClock{now: time.Unix(0, 0)}
	clk.onWait = func(n int) {
		if n == 1 {
			q.rows = append(q.rows, chatRow("agent", "m", 5, 5, 1e9))
		}
	}
	var got []Arrival
	res, err := Watch(context.Background(), q, WatchRequest{Services: []string{"web", "agent"}, GenAIServices: []string{"agent"}, Poll: time.Second, Timeout: time.Minute}, clk,
		func(a Arrival) { got = append(got, a) })
	if err != nil {
		t.Fatal(err)
	}
	want := []Arrival{
		{Service: "web", Span: "GET /checkout", Duration: 35 * time.Millisecond},
		{Service: "agent", Operation: "chat", Model: "m", InputTokens: 5, OutputTokens: 5, Duration: time.Second},
	}
	if res.Status != Healthy || !reflect.DeepEqual(got, want) {
		t.Errorf("arrivals = %+v, result %+v", got, res)
	}
	wantWheres := []string{
		"Resource:service.name = 'agent' AND Span:gen_ai.operation.name = 'chat'",
		"Resource:service.name = 'web'",
		"Resource:service.name = 'agent' AND Span:gen_ai.operation.name = 'chat'",
	}
	if !reflect.DeepEqual(q.wheres, wantWheres) {
		t.Errorf("wheres = %q", q.wheres)
	}
}

func TestWatchInterruptAndErrors(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	clk := &fakeClock{onWait: func(int) { cancel() }}
	// A fake clock's channel is ready at once; the cancelled context must
	// still win on the next search.
	q := &fakeQuerier{}
	res, err := Watch(ctx, ctxQuerier{q}, WatchRequest{Services: []string{"a"}, Poll: time.Second, Timeout: time.Hour}, clk, nil)
	if err != nil || !res.Interrupted || res.Status != NoData {
		t.Errorf("interrupt: %+v, %v", res, err)
	}
	q = &fakeQuerier{err: errors.New("boom")}
	if _, err := Watch(context.Background(), q, WatchRequest{Services: []string{"a"}, Timeout: time.Hour}, &fakeClock{}, nil); err == nil || !strings.Contains(err.Error(), "boom") {
		t.Errorf("search error = %v", err)
	}
}

// ctxQuerier fails searches once the context ends, as the HTTP client does.
type ctxQuerier struct{ *fakeQuerier }

func (c ctxQuerier) Spans(ctx context.Context, where string, fields []string, limit int) ([]map[string]any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return c.fakeQuerier.Spans(ctx, where, fields, limit)
}

// TraceIDs reads each arrival's trace id; without it the id stays empty.
func TestWatchTraceIDs(t *testing.T) {
	for _, want := range []bool{false, true} {
		row := chatRow("support-agent", "m", 1, 1, 1)
		row[FieldTraceID] = "t1"
		q := &fakeQuerier{rows: []map[string]any{row}}
		var got Arrival
		if _, err := Watch(context.Background(), q, WatchRequest{Services: []string{"support-agent"}, Timeout: time.Minute, TraceIDs: want}, &fakeClock{now: time.Unix(0, 0)},
			func(a Arrival) { got = a }); err != nil {
			t.Fatal(err)
		}
		if (got.TraceID == "t1") != want {
			t.Errorf("TraceIDs %v: trace id %q", want, got.TraceID)
		}
	}
}
