package instrument

import (
	"context"
	"strconv"
	"time"
)

// Watch is what bronto setup does after applying a plan: it polls Bronto
// for each service's first GenAI call (a chat span) and reports each one
// as it arrives, until every service has arrived, the timeout passes, or
// the context ends (Ctrl-C).

// Arrival is a service's first GenAI call that Watch saw.
type Arrival struct {
	Service      string        `json:"service"`
	Model        string        `json:"model,omitempty"`
	InputTokens  int           `json:"input_tokens,omitempty"`
	OutputTokens int           `json:"output_tokens,omitempty"`
	Duration     time.Duration `json:"duration_ns,omitempty"`
	// TraceID is the span's trace, read only with WatchRequest.TraceIDs.
	TraceID string `json:"-"`
}

// Tokens is the call's input plus output tokens.
func (a Arrival) Tokens() int { return a.InputTokens + a.OutputTokens }

// WatchRequest is what to wait for.
type WatchRequest struct {
	// Services to wait for, each once. Empty: any service; Watch ends after
	// the first poll that finds one.
	Services []string
	RunID    string
	Poll     time.Duration
	Timeout  time.Duration
	// TraceIDs: also read each arrival's trace id (for showing its trace).
	TraceIDs bool
}

// WatchResult is how a watch ended.
type WatchResult struct {
	Arrived []Arrival `json:"arrived"`
	Missing []string  `json:"missing,omitempty"`
	// Status: healthy when every service arrived, needs_attention when
	// some did, no_data when none did.
	Status Health `json:"status"`
	// Interrupted: the context ended first (Ctrl-C).
	Interrupted bool `json:"interrupted,omitempty"`
}

// Clock is the time source Watch polls with; tests pass a fake.
type Clock interface {
	Now() time.Time
	After(d time.Duration) <-chan time.Time
}

// RealClock is the wall clock.
type RealClock struct{}

func (RealClock) Now() time.Time                         { return time.Now() }
func (RealClock) After(d time.Duration) <-chan time.Time { return time.After(d) }

const fieldDuration = "Span:duration_nano"

// FieldTraceID is a span's trace id.
const FieldTraceID = "Span:trace_id"

// ChatWhere is the span filter Watch polls with: chat spans of services
// (any of them) and the run id.
func ChatWhere(services []string, runID string) string {
	return and(BaseWhere(services, runID), "Span:gen_ai.operation.name = 'chat'")
}

// Watch polls q until each service in r has sent a chat span, calling
// onArrival once per service as it arrives. Each poll is one search, and
// it asks only for services that haven't arrived yet. An error is a failed
// search; an ended context is a result with Interrupted set.
func Watch(ctx context.Context, q Querier, r WatchRequest, clk Clock, onArrival func(Arrival)) (WatchResult, error) {
	res := WatchResult{Arrived: []Arrival{}}
	pending := append([]string{}, r.Services...)
	fields := []string{fieldService, fieldRequestModel, fieldResponseModel, fieldInputTokens, fieldOutputTokens, fieldDuration}
	if r.TraceIDs {
		fields = append(fields, FieldTraceID)
	}
	deadline := clk.Now().Add(r.Timeout)
	finish := func() (WatchResult, error) {
		res.Missing = pending
		switch {
		case len(res.Arrived) == 0:
			res.Status = NoData
		case len(pending) > 0:
			res.Status = NeedsAttention
		default:
			res.Status = Healthy
		}
		return res, nil
	}
	for {
		rows, err := q.Spans(ctx, ChatWhere(pending, r.RunID), fields, SpanLimit)
		if err != nil {
			if ctx.Err() != nil {
				res.Interrupted = true
				return finish()
			}
			return res, err
		}
		for _, a := range firstArrivals(rows, pending, len(r.Services) == 0) {
			res.Arrived = append(res.Arrived, a)
			pending = remove(pending, a.Service)
			if onArrival != nil {
				onArrival(a)
			}
		}
		if len(pending) == 0 && len(res.Arrived) > 0 {
			return finish()
		}
		left := deadline.Sub(clk.Now())
		if left <= 0 {
			return finish()
		}
		wait := r.Poll
		if wait <= 0 || wait > left {
			wait = left
		}
		select {
		case <-ctx.Done():
			res.Interrupted = true
			return finish()
		case <-clk.After(wait):
		}
	}
}

// firstArrivals picks one span per service in rows: for the services
// pending, or for any service when anyService. It prefers a span with
// token usage, and keeps the services in the order rows name them.
func firstArrivals(rows []map[string]any, pending []string, anyService bool) []Arrival {
	want := map[string]bool{}
	for _, s := range pending {
		want[s] = true
	}
	best := map[string]Arrival{}
	var order []string
	for _, row := range rows {
		svc := value(row, fieldService)
		if svc == "" || !anyService && !want[svc] {
			continue
		}
		a := Arrival{Service: svc, Model: value(row, fieldRequestModel),
			InputTokens: number(value(row, fieldInputTokens)), OutputTokens: number(value(row, fieldOutputTokens)),
			Duration: time.Duration(number(value(row, fieldDuration))), TraceID: value(row, FieldTraceID)}
		if a.Model == "" {
			a.Model = value(row, fieldResponseModel)
		}
		prev, seen := best[svc]
		if !seen {
			order = append(order, svc)
		}
		if !seen || prev.Tokens() == 0 && a.Tokens() > 0 {
			best[svc] = a
		}
	}
	out := make([]Arrival, 0, len(order))
	for _, s := range order {
		out = append(out, best[s])
	}
	return out
}

// number reads a field value as an integer: Bronto returns numbers as
// JSON numbers or strings ("812", "812.0"); anything else is 0.
func number(v string) int {
	f, err := strconv.ParseFloat(v, 64)
	if err != nil {
		return 0
	}
	return int(f)
}

func remove(list []string, s string) []string {
	out := list[:0:0]
	for _, x := range list {
		if x != s {
			out = append(out, x)
		}
	}
	return out
}
