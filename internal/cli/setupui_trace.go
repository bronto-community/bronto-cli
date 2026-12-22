package cli

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/bronto-community/bronto-cli/internal/coerce"
	"github.com/bronto-community/bronto-cli/internal/instrument"
	"github.com/bronto-community/bronto-cli/internal/termsafe"
	"github.com/bronto-community/bronto-cli/internal/traces"
)

// When a service's first GenAI call arrives, the animated renderer shows
// its trace as a tree of GenAI spans (invoke_agent → chat → execute_tool),
// built up row by row. It costs one search per service: the trace's spans
// by trace id. If that fails, the arrival line is all there is.

// traceSpanLimit caps the spans read for one trace.
const traceSpanLimit = 500

// maxTraceRows is the most tree rows shown; the rest are counted.
const maxTraceRows = 8

var genaiTraceFields = append(slices.Clone(traces.SpanFields),
	"Span:gen_ai.operation.name", "Span:gen_ai.request.model", "Span:gen_ai.response.model",
	"Span:gen_ai.usage.input_tokens", "Span:gen_ai.usage.output_tokens",
	"Span:gen_ai.tool.name", "Span:gen_ai.agent.name")

// spanReader reads spans (brontoQuerier).
type spanReader interface {
	Spans(ctx context.Context, where string, fields []string, limit int) ([]map[string]any, error)
}

// genaiTraceFetcher fetches traces through q.
func genaiTraceFetcher(ctx context.Context, q spanReader) traceFetcher {
	return func(traceID string) (*genaiTrace, error) {
		rows, err := q.Spans(ctx, instrument.FieldTraceID+" = "+traces.Quote(traceID), genaiTraceFields, traceSpanLimit)
		if err != nil {
			return nil, err
		}
		return buildGenAITrace(rows), nil
	}
}

// traceRow is one span in the tree.
type traceRow struct {
	prefix   string // tree glyphs
	label    string
	tokens   int
	duration time.Duration
	failed   bool
}

// genaiTrace is a trace's GenAI spans as tree rows.
type genaiTrace struct {
	rows []traceRow
	more int // GenAI spans not shown
	// rootMissing: no invoke_agent span, yet some span's parent isn't in
	// the rows, so the root probably isn't searchable yet.
	rootMissing bool
}

type genaiSpan struct {
	traces.Span
	op, label string
	tokens    int
	children  []*genaiSpan
}

// buildGenAITrace makes the tree of a trace's GenAI spans: each hangs
// under its closest GenAI ancestor, siblings in start order. nil when the
// trace has none.
func buildGenAITrace(rows []map[string]any) *genaiTrace {
	all := map[string]traces.Span{}
	var genai []*genaiSpan
	hasAgent := false
	for _, r := range rows {
		s := traces.RowToSpan(r)
		all[s.SpanID] = s
		op := field(r, "Span:gen_ai.operation.name")
		hasAgent = hasAgent || op == "invoke_agent"
		if op == "" {
			continue
		}
		genai = append(genai, &genaiSpan{Span: s, op: op, label: spanLabel(s.Name, op, r),
			tokens: tokenCount(r["Span:gen_ai.usage.input_tokens"]) + tokenCount(r["Span:gen_ai.usage.output_tokens"])})
	}
	if len(genai) == 0 {
		return nil
	}
	byID := map[string]*genaiSpan{}
	for _, g := range genai {
		byID[g.SpanID] = g
	}
	var roots []*genaiSpan
	for _, g := range genai {
		if p := genaiParent(g.Span, all, byID); p != nil {
			p.children = append(p.children, g)
		} else {
			roots = append(roots, g)
		}
	}
	t := &genaiTrace{}
	if !hasAgent {
		for _, s := range all {
			if _, ok := all[s.ParentSpanID]; s.ParentSpanID != "" && !ok {
				t.rootMissing = true
				break
			}
		}
	}
	var walk func(list []*genaiSpan, indent string, depth int)
	walk = func(list []*genaiSpan, indent string, depth int) {
		sortSpans(list)
		for i, g := range list {
			if len(t.rows) == maxTraceRows {
				t.more++
			} else {
				branch, next := "", ""
				if depth > 0 {
					branch, next = "├─ ", "│  "
					if i == len(list)-1 {
						branch, next = "└─ ", "   "
					}
				}
				t.rows = append(t.rows, traceRow{prefix: indent + branch, label: g.label, tokens: g.tokens,
					duration: time.Duration(g.DurationNS), failed: g.IsError()})
				walk(g.children, indent+next, depth+1)
				continue
			}
			walk(g.children, indent, depth+1)
		}
	}
	walk(roots, "", 0)
	return t
}

// genaiParent is the closest GenAI ancestor of s.
func genaiParent(s traces.Span, all map[string]traces.Span, genai map[string]*genaiSpan) *genaiSpan {
	seen := map[string]bool{}
	for id := s.ParentSpanID; id != "" && !seen[id]; {
		seen[id] = true
		if g, ok := genai[id]; ok {
			return g
		}
		p, ok := all[id]
		if !ok {
			return nil
		}
		id = p.ParentSpanID
	}
	return nil
}

func sortSpans(list []*genaiSpan) {
	slices.SortStableFunc(list, func(a, b *genaiSpan) int {
		switch {
		case a.StartNS < b.StartNS:
			return -1
		case a.StartNS > b.StartNS:
			return 1
		}
		return 0
	})
}

// spanLabel is a span's name, completed with the model, tool or agent
// when the name is only the operation.
func spanLabel(name, op string, r map[string]any) string {
	detail := ""
	switch op {
	case "chat", "text_completion", "generate_content", "embeddings":
		if detail = field(r, "Span:gen_ai.request.model"); detail == "" {
			detail = field(r, "Span:gen_ai.response.model")
		}
	case "execute_tool":
		detail = field(r, "Span:gen_ai.tool.name")
	case "invoke_agent", "create_agent":
		detail = field(r, "Span:gen_ai.agent.name")
	}
	if name == "" {
		name = op
	}
	if detail != "" && !strings.Contains(name, detail) {
		name += " " + detail
	}
	return termsafe.Line(name)
}

// tokenCount reads a token count: a number, or a string like "812.0".
func tokenCount(v any) int {
	f, _ := coerce.NumberOrParse(v)
	return int(f)
}

func field(r map[string]any, k string) string {
	switch v := r[k].(type) {
	case nil:
		return ""
	case string:
		return v
	default:
		return fmt.Sprint(v)
	}
}

// revealTime is how long the tree takes to build up.
func (t *genaiTrace) revealTime() time.Duration {
	return time.Duration(len(t.rows))*revealRowStep + revealCountUp
}

// render draws the tree with tokens at the fraction f (0..1) of their
// value, indented under the arrival line.
func (t *genaiTrace) render(f float64) []string {
	w := 0
	for _, r := range t.rows {
		w = max(w, len([]rune(r.prefix+r.label)))
	}
	w = min(w, 48)
	out := make([]string, 0, len(t.rows)+1)
	for _, r := range t.rows {
		label := r.label
		if n := w - len([]rune(r.prefix)); len([]rune(label)) > n {
			label = string([]rune(label)[:max(1, n-1)]) + "…"
		}
		pad := strings.Repeat(" ", max(0, w-len([]rune(r.prefix+label))))
		if r.failed {
			label = paint(sgrRed, label+" ✘")
			pad = strings.TrimSuffix(pad, "  ")
		}
		tokens := ""
		if r.tokens > 0 {
			tokens = fmt.Sprintf("%d tokens", int(float64(r.tokens)*f+0.5))
		}
		out = append(out, "      "+paint(sgrDim, r.prefix)+label+pad+"  "+paint(sgrYellow, fmt.Sprintf("%11s", tokens))+"  "+paint(sgrDim, humanSpan(r.duration)))
	}
	if t.more > 0 {
		out = append(out, "      "+paint(sgrDim, fmt.Sprintf("… %d more GenAI %s", t.more, plural(t.more, "span", "spans"))))
	}
	return out
}

// traceReveal is a tree being built up, from start.
type traceReveal struct {
	tr    *genaiTrace
	start time.Time
}

// lines are the tree at now: rows appear one by one, then tokens count up.
func (r *traceReveal) lines(now time.Time) []string {
	el := now.Sub(r.start)
	n := min(len(r.tr.rows), 1+int(el/revealRowStep))
	f := 1.0
	if count := el - time.Duration(len(r.tr.rows))*revealRowStep; count < revealCountUp {
		f = max(0, float64(count)) / float64(revealCountUp)
	}
	return r.tr.render(f)[:n]
}
