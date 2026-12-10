package instrument

import (
	"context"
	"sort"
	"strconv"
	"strings"
)

// Health is the outcome of a telemetry check, and its exit code.
type Health string

const (
	Healthy        Health = "healthy"         // exit 0
	NeedsAttention Health = "needs_attention" // exit 1
	NoData         Health = "no_data"         // exit 6
)

// ExitNoData is verify's exit code while no data has arrived yet. Not 2:
// that is the CLI-wide usage error, and 3 to 5 are taken too (auth, not
// found, rate limited); see docs/cli/reference/exit-codes.mdx.
const ExitNoData = 6

// ExitCode maps a health to the process exit code bronto setup verify
// uses in check mode.
func (h Health) ExitCode() int {
	switch h {
	case Healthy:
		return 0
	case NoData:
		return ExitNoData
	}
	return 1
}

// Querier counts and samples telemetry in Bronto. The cli package
// implements it over the search API; tests fake it.
//
// Where clauses use Bronto's span search syntax: Resource:<key> for
// resource attributes, Span:<key> for span attributes and fields, never
// an "attributes." prefix and never a quoted full key.
type Querier interface {
	// CountSpans counts spans in .traces matching where.
	CountSpans(ctx context.Context, where string) (int, error)
	// SpanServices lists the service.name values of spans matching where.
	SpanServices(ctx context.Context, where string) ([]string, error)
	// CountLogs counts log records (outside .traces) for a service that
	// match where, written with $<key> for attributes.
	CountLogs(ctx context.Context, service, where string) (int, error)
}

// CheckRequest is what to check.
type CheckRequest struct {
	Service string
	RunID   string
	Expect  []string // genai
	// NoFields must be absent (content capture off), e.g. gen_ai.input.messages.
	NoFields []string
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
	Status   Health   `json:"status"`
	ExitCode int      `json:"exit_code"`
	Service  string   `json:"service,omitempty"`
	RunID    string   `json:"run_id,omitempty"`
	Since    string   `json:"since"`
	Services []string `json:"services"`
	Checks   []Check  `json:"checks"`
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

// BaseWhere is the span filter for a service and/or a run id.
func BaseWhere(service, runID string) string {
	var svc, run string
	if service != "" {
		svc = "Resource:service.name = " + quote(service)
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
	if r.Service != "" {
		parts = append(parts, "Check that OTEL_SERVICE_NAME is "+r.Service+".")
	}
	if r.RunID != "" {
		parts = append(parts, "Check that the run set OTEL_RESOURCE_ATTRIBUTES="+RunIDAttribute+"="+r.RunID+" (for baseline runs: start the collector with "+RunIDEnv+"="+r.RunID+" for the smoke run).")
	}
	parts = append(parts, "Spans can take a minute to become searchable: rerun with --wait 2m.")
	return strings.Join(parts, " ")
}

// RunChecks queries Bronto and builds the report. An error is a failed
// query, not an unhealthy result.
func RunChecks(ctx context.Context, q Querier, r CheckRequest, since string) (Report, error) {
	rep := Report{Service: r.Service, RunID: r.RunID, Since: since, Services: []string{}, Checks: []Check{}}
	base := BaseWhere(r.Service, r.RunID)
	n, err := q.CountSpans(ctx, base)
	if err != nil {
		return rep, err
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
	services, err := q.SpanServices(ctx, base)
	if err != nil {
		return rep, err
	}
	sort.Strings(services)
	rep.Services = services

	// Logs are informational: an app may log through another route, and
	// OBI sends none.
	for _, svc := range services {
		where := ""
		if r.RunID != "" {
			where = "$" + RunIDAttribute + " = " + quote(r.RunID)
		}
		ln, err := q.CountLogs(ctx, svc, where)
		if err != nil {
			return rep, err
		}
		c := Check{Check: "logs:" + svc, OK: ln > 0, Count: &ln, Query: where}
		if ln > 0 {
			c.Detail = plural(ln, "log record") + " found"
		} else {
			c.Detail = "no logs found (fine for OBI, which sends none)"
			c.Fix = "To correlate logs with traces, add the OpenTelemetry logs exporter (or log bridge) to the service, with the same export settings."
		}
		rep.Checks = append(rep.Checks, c)
	}

	for _, e := range r.Expect {
		if e != "genai" {
			continue
		}
		cs, err := genAIChecks(ctx, q, base)
		if err != nil {
			return rep, err
		}
		rep.Checks = append(rep.Checks, cs...)
	}
	for _, f := range r.NoFields {
		where := and(base, hasAttr(f))
		cn, err := q.CountSpans(ctx, where)
		if err != nil {
			return rep, err
		}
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

func (r *Report) finish(h Health) {
	r.Status, r.ExitCode = h, h.ExitCode()
}

type genAICheck struct {
	name, where, fix string
	required         bool
}

var genAIDefs = []genAICheck{
	{"genai:invoke_agent", "Span:gen_ai.operation.name = 'invoke_agent'",
		"No agent spans. The baseline tier (OBI) sees LLM calls only; agent-loop spans need the full tier: instrument the agent framework (bronto setup app).", false},
	{"genai:chat", "Span:gen_ai.operation.name = 'chat'",
		"No LLM-call spans with gen_ai.operation.name=chat. Enable the framework's GenAI instrumentation, set OTEL_SEMCONV_STABILITY_OPT_IN=" + GenAISemconvOptIn + " where honoured, and for OBI turn on ebpf.payload_extraction.http.genai for the provider.", true},
	{"genai:execute_tool", "Span:gen_ai.operation.name = 'execute_tool'",
		"No tool spans. Fine if the run called no tool; otherwise instrument tool execution (most framework playbooks cover it).", false},
	{"genai:gen_ai.request.model", hasAttr("gen_ai.request.model"),
		"No span carries gen_ai.request.model: the instrumentation predates the GenAI conventions or isn't on. Update it, or set OTEL_SEMCONV_STABILITY_OPT_IN=" + GenAISemconvOptIn + ".", true},
	{"genai:gen_ai.usage.input_tokens", hasAttr("gen_ai.usage.input_tokens"),
		"No token usage. Streaming responses report usage only when the provider sends a usage chunk (OpenAI: stream_options.include_usage).", true},
	{"genai:gen_ai.usage.output_tokens", hasAttr("gen_ai.usage.output_tokens"),
		"No token usage. Streaming responses report usage only when the provider sends a usage chunk (OpenAI: stream_options.include_usage).", true},
}

func genAIChecks(ctx context.Context, q Querier, base string) ([]Check, error) {
	out := make([]Check, 0, len(genAIDefs))
	for _, d := range genAIDefs {
		where := and(base, d.where)
		n, err := q.CountSpans(ctx, where)
		if err != nil {
			return nil, err
		}
		c := Check{Check: d.name, Required: d.required, Count: &n, Query: where, OK: n > 0}
		if n > 0 {
			c.Detail = plural(n, "span") + " match"
		} else {
			c.Detail = "none found"
			c.Fix = d.fix
		}
		out = append(out, c)
	}
	return out, nil
}

func plural(n int, noun string) string {
	if n == 1 {
		return "1 " + noun
	}
	return strconv.Itoa(n) + " " + noun + "s"
}
