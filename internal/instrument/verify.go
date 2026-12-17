package instrument

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"strings"
)

// Health is the outcome of a telemetry check, and its exit code.
type Health string

const (
	Healthy        Health = "healthy"         // exit 0
	NeedsAttention Health = "needs_attention" // exit 7
	NoData         Health = "no_data"         // exit 6
)

// ExitNoData is verify's exit code while no data has arrived yet, and
// ExitNeedsAttention its code when some checks or services failed. Not 1
// (unexpected errors) or 2 (the CLI-wide usage error), and 3 to 5 are
// taken too (auth, not found, rate limited); see
// docs/cli/reference/exit-codes.mdx.
const (
	ExitNoData         = 6
	ExitNeedsAttention = 7
)

// ExitCode maps a health to the process exit code bronto setup verify
// uses in check mode.
func (h Health) ExitCode() int {
	switch h {
	case Healthy:
		return 0
	case NoData:
		return ExitNoData
	}
	return ExitNeedsAttention
}

// Querier reads telemetry in Bronto. The cli package implements it over
// the search API; tests fake it.
//
// Where clauses use Bronto's span search syntax: Resource:<key> for
// resource attributes, Span:<key> for span attributes and fields, never
// an "attributes." prefix and never a quoted full key. String values take
// single quotes (double quotes name a field).
type Querier interface {
	// Spans returns up to limit spans in .traces matching where, newest
	// first, as rows keyed by the fields asked for. A field the span lacks
	// comes back empty (Bronto's projection), missing or null.
	Spans(ctx context.Context, where string, fields []string, limit int) ([]map[string]any, error)
	// CountSpans counts spans in .traces matching where. Verify needs it
	// only when Spans hits its limit.
	CountSpans(ctx context.Context, where string) (int, error)
	// CountLogs counts log records (outside .traces) for a service that
	// match where, written with $<key> for attributes.
	CountLogs(ctx context.Context, service, where string) (int, error)
}

// SpanLimit is how many spans verify reads in one request. A smoke run
// has far fewer (OBI's for three services: about 60); past it, verify
// counts the spans and reads the GenAI spans apart. Each result row is
// large (Bronto adds a context link naming every dataset), so it stays
// small.
const SpanLimit = 200

// Span fields verify reads.
const (
	fieldService       = "Resource:service.name"
	fieldName          = "Span:name"
	fieldOperation     = "Span:gen_ai.operation.name"
	fieldRequestModel  = "Span:gen_ai.request.model"
	fieldResponseModel = "Span:gen_ai.response.model"
	fieldInputTokens   = "Span:gen_ai.usage.input_tokens"  // #nosec G101 -- a field name, not a credential
	fieldOutputTokens  = "Span:gen_ai.usage.output_tokens" // #nosec G101 -- a field name, not a credential
)

// CheckRequest is what to check.
type CheckRequest struct {
	// Services are the service.name values to check (empty: any). With
	// more than one, each also gets a required service:<name> check.
	Services []string
	RunID    string
	Expect   []string // genai
	// GenAIServices, with Expect genai, are the services the GenAI checks
	// are for: those with an agent framework or LLM client. The other
	// services only need spans. Empty: every service.
	GenAIServices []string
	// NoFields must be absent (content capture off), e.g. gen_ai.input.messages.
	NoFields []string
	// Code is set when the services were instrumented in code (setup app),
	// not by OBI or a baseline collector: they are expected to send logs.
	Code bool
}

// Check is one line of the report.
type Check struct {
	Check    string `json:"check"`
	OK       bool   `json:"ok"`
	Required bool   `json:"required"`
	Count    *int   `json:"count,omitempty"`
	Detail   string `json:"detail"`
	Fix      string `json:"fix,omitempty"`
	Query    string `json:"query,omitempty"` // the where clause, to rerun by hand
}

// Report is bronto setup verify's check-mode output.
type Report struct {
	Status   Health `json:"status"`
	ExitCode int    `json:"exit_code"`
	// Target is what the last bronto setup instrumented, when verify
	// checks that ("compose /path/compose.yaml").
	Target  string `json:"target,omitempty"`
	Service string `json:"service,omitempty"` // with exactly one service
	// ExpectedServices: with more than one service, those checked.
	ExpectedServices []string `json:"expected_services,omitempty"`
	// GenAIServices: when the GenAI checks are for some services only,
	// those.
	GenAIServices []string `json:"genai_services,omitempty"`
	RunID         string   `json:"run_id,omitempty"`
	Since         string   `json:"since"`
	Services      []string `json:"services"`
	Checks        []Check  `json:"checks"`
}

func quote(v string) string { return "'" + strings.ReplaceAll(v, "'", "''") + "'" }

func and(clauses ...string) string {
	var out []string
	for _, c := range clauses {
		if c != "" {
			out = append(out, c)
		}
	}
	return strings.Join(out, " AND ")
}

// hasAttr matches spans that carry a span attribute. Bronto's EXISTS
// matches no span attribute (checked live 2026-12-10); IS NOT NULL does.
func hasAttr(key string) string { return "Span:" + key + " IS NOT NULL" }

// BaseWhere is the span filter for services (any of them) and/or a run
// id.
func BaseWhere(services []string, runID string) string {
	var svc, run string
	switch len(services) {
	case 0:
	case 1:
		svc = "Resource:service.name = " + quote(services[0])
	default:
		parts := make([]string, 0, len(services))
		for _, s := range services {
			parts = append(parts, "Resource:service.name = "+quote(s))
		}
		svc = "(" + strings.Join(parts, " OR ") + ")"
	}
	if runID != "" {
		run = "Resource:" + RunIDAttribute + " = " + quote(runID)
	}
	return and(svc, run)
}

// noDataFix is the hint when nothing at all arrived.
func noDataFix(r CheckRequest) string {
	parts := []string{
		"Make sure the service ran after the change and exports OTLP/HTTP (" + Protocol + ") to the region's ingestion endpoint with the " + HeaderAPIKey + " header.",
	}
	if len(r.Services) > 0 {
		parts = append(parts, "Check that the service.name (OTEL_SERVICE_NAME, or the compose service OBI names it after) is "+strings.Join(r.Services, " or ")+".")
	}
	if r.RunID != "" {
		parts = append(parts, "Check that the run set OTEL_RESOURCE_ATTRIBUTES="+RunIDAttribute+"="+r.RunID+" (for baseline runs: start the collector with "+RunIDEnv+"="+r.RunID+" for the smoke run).")
	}
	parts = append(parts, "Spans can take a minute to become searchable, and only calls made after the change are recorded: use the app, then rerun with --wait 2m.")
	return strings.Join(parts, " ")
}

// RunChecks queries Bronto and builds the report. An error is a failed
// query, not an unhealthy result.
//
// It reads the run's spans in one request (the fields every check needs)
// and evaluates the checks on them; only past SpanLimit spans does it
// count them and read the GenAI spans in two more. Logs, which live in
// other datasets, cost a dataset listing and a count per service that has
// a log dataset.
func RunChecks(ctx context.Context, q Querier, r CheckRequest, since string) (Report, error) {
	rep := Report{RunID: r.RunID, Since: since, Services: []string{}, Checks: []Check{}}
	if len(r.Services) == 1 {
		rep.Service = r.Services[0]
	} else if len(r.Services) > 1 {
		rep.ExpectedServices = append([]string{}, r.Services...)
	}
	if wantsGenAI(r) && len(r.GenAIServices) > 0 {
		rep.GenAIServices = append([]string{}, r.GenAIServices...)
	}
	base := BaseWhere(r.Services, r.RunID)
	fields := make([]string, 0, 7+len(r.NoFields))
	fields = append(fields, fieldService, fieldName, fieldOperation, fieldRequestModel, fieldResponseModel, fieldInputTokens, fieldOutputTokens)
	for _, f := range r.NoFields {
		fields = append(fields, "Span:"+f)
	}
	rows, err := q.Spans(ctx, base, fields, SpanLimit)
	if err != nil {
		return rep, err
	}
	n := len(rows)
	genai := rows
	if n >= SpanLimit {
		if n, err = q.CountSpans(ctx, base); err != nil {
			return rep, err
		}
		if wantsGenAI(r) {
			if genai, err = q.Spans(ctx, and(base, hasAttr("gen_ai.operation.name")), fields, SpanLimit); err != nil {
				return rep, err
			}
		}
	}
	spans := Check{Check: "spans", Required: true, Count: &n, Query: base, OK: n > 0}
	if n > 0 {
		spans.Detail = plural(n, "span") + " found"
	} else {
		spans.Detail = "no spans found in " + since
		spans.Fix = noDataFix(r)
	}
	rep.Checks = append(rep.Checks, spans)
	if n == 0 {
		rep.finish(NoData)
		return rep, nil
	}
	seen := map[string]bool{}
	for _, row := range append(rows, genai...) {
		if s := value(row, fieldService); s != "" && !seen[s] {
			seen[s] = true
			rep.Services = append(rep.Services, s)
		}
	}
	sort.Strings(rep.Services)

	// Logs are informational: an app may log through another route, and
	// OBI sends none.
	for _, svc := range rep.Services {
		where := ""
		if r.RunID != "" {
			where = "$" + RunIDAttribute + " = " + quote(r.RunID)
		}
		ln, err := q.CountLogs(ctx, svc, where)
		if err != nil {
			return rep, err
		}
		c := Check{Check: "logs:" + svc, OK: ln > 0, Count: &ln, Query: where}
		switch {
		case ln > 0:
			c.Detail = plural(ln, "log record") + " found"
		case r.Code:
			c.Detail = "no logs found (the code-instrumented service sends none yet)"
			c.Fix = "Add the OpenTelemetry log bridge for the app's logging library and the logs exporter, with the same export settings, to correlate logs with traces."
		default:
			c.Detail = "no logs found (fine for OBI, which sends none)"
			c.Fix = "To correlate logs with traces, add the OpenTelemetry logs exporter (or log bridge) to the service, with the same export settings."
		}
		rep.Checks = append(rep.Checks, c)
	}

	if len(r.Services) > 1 {
		seen := rows // genai is rows itself unless the read was capped
		if n >= SpanLimit {
			seen = append(append([]map[string]any{}, rows...), genai...)
		}
		cs, err := serviceChecks(ctx, q, r, seen, n >= SpanLimit)
		if err != nil {
			return rep, err
		}
		rep.Checks = append(rep.Checks, cs...)
	}
	for _, e := range r.Expect {
		if e == "genai" {
			// Only the services that call an LLM are expected to send
			// GenAI spans.
			gbase, grows := base, genai
			if len(r.GenAIServices) > 0 {
				gbase = BaseWhere(r.GenAIServices, r.RunID)
				grows = filterRows(genai, func(row map[string]any) bool { return contains(r.GenAIServices, value(row, fieldService)) })
			}
			rep.Checks = append(rep.Checks, genAIChecks(grows, gbase)...)
		}
	}
	for _, f := range r.NoFields {
		where := and(base, hasAttr(f))
		cn := countRows(genai, func(row map[string]any) bool { return value(row, "Span:"+f) != "" })
		c := Check{Check: "absent:" + f, Required: true, Count: &cn, Query: where, OK: cn == 0}
		if cn == 0 {
			c.Detail = f + " absent (content capture off)"
		} else {
			c.Detail = plural(cn, "span") + " carry " + f + " although content capture is off"
			c.Fix = "Turn message content off in the instrumentation (e.g. " + ContentCaptureEnv + "=false, or the framework's include_content option). Some frameworks still send the message structure without text; check the values."
		}
		rep.Checks = append(rep.Checks, c)
	}
	status := Healthy
	for _, c := range rep.Checks {
		if c.Required && !c.OK {
			status = NeedsAttention
		}
	}
	rep.finish(status)
	return rep, nil
}

// serviceChecks are the per-service checks when several services are
// expected. Those the GenAI checks are for (genAIService) must have sent a
// chat span: required checks. For the others the check is information: a
// one-shot job or a cache may send nothing while the app works, so the
// spans check (at least one span from any of them) is what's required.
// When the span read was capped, a service missing from it is counted.
func serviceChecks(ctx context.Context, q Querier, r CheckRequest, rows []map[string]any, capped bool) ([]Check, error) {
	out := make([]Check, 0, len(r.Services))
	for _, svc := range r.Services {
		genai := genAIService(r, svc)
		mine := func(row map[string]any) bool { return value(row, fieldService) == svc }
		where := BaseWhere([]string{svc}, r.RunID)
		n := countRows(rows, mine)
		chat := countRows(rows, func(row map[string]any) bool { return mine(row) && value(row, fieldOperation) == "chat" })
		if n == 0 && capped {
			var err error
			if n, err = q.CountSpans(ctx, where); err != nil {
				return nil, err
			}
		}
		c := Check{Check: "service:" + svc, Required: genai, Count: &n, Query: where}
		switch {
		case n == 0:
			c.Detail = "no spans yet"
			c.Fix = "Use this service, then rerun. If it did, check that its instrumentation is running (for OBI: docker compose ps, or the bronto-obi pods)."
			if genai {
				c.Fix = "Use this service so it calls an LLM, then rerun. If it did, check that its instrumentation is running (for OBI: docker compose ps, or the bronto-obi pods)."
			}
		case genai && chat == 0 && !capped:
			c.Detail = plural(n, "span") + ", no chat span yet"
			c.Fix = "Make a request that reaches an LLM through this service, then rerun."
		default:
			c.OK = true
			c.Detail = plural(n, "span")
			if chat > 0 {
				c.Detail += ", " + plural(chat, "chat span")
			}
		}
		out = append(out, c)
	}
	return out, nil
}

// genAIService reports whether the GenAI checks are for svc.
func genAIService(r CheckRequest, svc string) bool {
	if !wantsGenAI(r) {
		return false
	}
	return len(r.GenAIServices) == 0 || contains(r.GenAIServices, svc)
}

func filterRows(rows []map[string]any, match func(map[string]any) bool) []map[string]any {
	var out []map[string]any
	for _, row := range rows {
		if match(row) {
			out = append(out, row)
		}
	}
	return out
}

func wantsGenAI(r CheckRequest) bool {
	for _, e := range r.Expect {
		if e == "genai" {
			return true
		}
	}
	return len(r.NoFields) > 0
}

// value is a row's field as text: "" when the span lacks it.
func value(row map[string]any, field string) string {
	v, ok := row[field]
	if !ok || v == nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return s
	}
	return fmt.Sprint(v)
}

func countRows(rows []map[string]any, match func(map[string]any) bool) int {
	n := 0
	for _, row := range rows {
		if match(row) {
			n++
		}
	}
	return n
}

// distinct lists a field's values in rows, sorted.
func distinct(rows []map[string]any, field string) []string {
	seen := map[string]bool{}
	var out []string
	for _, row := range rows {
		if v := value(row, field); v != "" && !seen[v] {
			seen[v] = true
			out = append(out, v)
		}
	}
	sort.Strings(out)
	return out
}

func (r *Report) finish(h Health) {
	r.Status, r.ExitCode = h, h.ExitCode()
}

type genAICheck struct {
	name, where, fix string
	required         bool
	match            func(map[string]any) bool
}

func opIs(op string) func(map[string]any) bool {
	return func(row map[string]any) bool { return value(row, fieldOperation) == op }
}

func has(field string) func(map[string]any) bool {
	return func(row map[string]any) bool { return value(row, field) != "" }
}

var genAIDefs = []genAICheck{
	{"genai:invoke_agent", "Span:gen_ai.operation.name = 'invoke_agent'",
		"No agent spans. The baseline tier (OBI) sees LLM calls only; agent-loop spans need the full tier: instrument the agent framework (bronto setup app).", false, opIs("invoke_agent")},
	{"genai:chat", "Span:gen_ai.operation.name = 'chat'",
		"No LLM-call spans with gen_ai.operation.name=chat. Enable the framework's GenAI instrumentation, set OTEL_SEMCONV_STABILITY_OPT_IN=" + GenAISemconvOptIn + " where honoured, and for OBI turn on ebpf.payload_extraction.http.genai for the provider.", true, opIs("chat")},
	{"genai:execute_tool", "Span:gen_ai.operation.name = 'execute_tool'",
		"No tool spans. Fine if the run called no tool; otherwise instrument tool execution (most framework playbooks cover it).", false, opIs("execute_tool")},
	{"genai:gen_ai.request.model", hasAttr("gen_ai.request.model"),
		"No span carries gen_ai.request.model: the instrumentation predates the GenAI conventions or isn't on. Update it, or set OTEL_SEMCONV_STABILITY_OPT_IN=" + GenAISemconvOptIn + ".", true, has(fieldRequestModel)},
	{"genai:gen_ai.usage.input_tokens", hasAttr("gen_ai.usage.input_tokens"),
		"No token usage. Streaming responses report usage only when the provider sends a usage chunk (OpenAI: stream_options.include_usage).", true, has(fieldInputTokens)},
	{"genai:gen_ai.usage.output_tokens", hasAttr("gen_ai.usage.output_tokens"),
		"No token usage. Streaming responses report usage only when the provider sends a usage chunk (OpenAI: stream_options.include_usage).", true, has(fieldOutputTokens)},
}

// genAIChecks evaluates the GenAI checks on spans already read. Each
// check's query is the where clause that finds its spans by hand.
func genAIChecks(rows []map[string]any, base string) []Check {
	out := make([]Check, 0, len(genAIDefs))
	for _, d := range genAIDefs {
		var matched []map[string]any
		for _, row := range rows {
			if d.match(row) {
				matched = append(matched, row)
			}
		}
		n := len(matched)
		c := Check{Check: d.name, Required: d.required, Count: &n, Query: and(base, d.where), OK: n > 0}
		switch {
		case n > 0 && d.name == "genai:gen_ai.request.model":
			c.Detail = plural(n, "span") + " match (" + strings.Join(distinct(matched, fieldRequestModel), ", ") + ")"
		case n > 0:
			c.Detail = plural(n, "span") + " match"
		case d.name == "genai:gen_ai.request.model" && countRows(rows, has(fieldResponseModel)) > 0:
			c.Detail = "none found (gen_ai.response.model is set on " + plural(countRows(rows, has(fieldResponseModel)), "span") + ")"
			c.Fix = d.fix
		default:
			c.Detail = "none found"
			c.Fix = d.fix
		}
		out = append(out, c)
	}
	return out
}

func plural(n int, noun string) string {
	if n == 1 {
		return "1 " + noun
	}
	return strconv.Itoa(n) + " " + noun + "s"
}
