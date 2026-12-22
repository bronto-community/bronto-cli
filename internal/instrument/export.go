package instrument

import (
	"sort"
	"strings"
)

// Bronto's export rules, in one place. Everything that generates export
// settings (SDK environment, collector exporters, OBI) reads them from here.
// The agent setup (bronto setup <agent>, setup headers) predates this file
// and uses the same values; export_test.go and the cli package's tests keep
// them in step.
const (
	// HeaderAPIKey carries the ingestion key on every OTLP request.
	HeaderAPIKey = "x-bronto-api-key" // #nosec G101 -- a header name, not a credential
	// HeaderCollection overrides service.namespace as the log collection.
	HeaderCollection = "x-bronto-collection"
	// Protocol: Bronto documents OTLP over HTTP only (no gRPC).
	Protocol = "http/protobuf"
	// GenAISemconvOptIn selects the latest GenAI semantic conventions in the
	// OpenTelemetry instrumentations that honour OTEL_SEMCONV_STABILITY_OPT_IN.
	GenAISemconvOptIn = "gen_ai_latest_experimental"
	// MetricsTemporality: Bronto recommends delta; exponential histograms
	// are unsupported.
	MetricsTemporality = "delta"
	// RunIDAttribute is the resource attribute a smoke run is tagged with,
	// so bronto setup verify --run finds this run's telemetry.
	RunIDAttribute = "bronto.instrument.run_id"
	// RunIDEnv is the variable the generated collector reads the run id
	// from. While it is set, the collector tags all telemetry with
	// RunIDAttribute; set it for the verify run only.
	RunIDEnv = "BRONTO_INSTRUMENT_RUN_ID"
	// IngestKeyEnv is the environment variable generated configs read the
	// ingestion key from. Not BRONTO_API_KEY: that is the CLI's own
	// (management) key, which must never end up in a workload.
	IngestKeyEnv = "BRONTO_INGEST_KEY"
	// ContentCaptureEnv turns message content on in the OpenTelemetry GenAI
	// instrumentations (Python openai-v2, and others that follow it).
	ContentCaptureEnv = "OTEL_INSTRUMENTATION_GENAI_CAPTURE_MESSAGE_CONTENT"
)

// Signals Bronto ingests over OTLP.
var Signals = []string{"traces", "metrics", "logs"}

// IngestionEndpoint is the OTLP base URL for a region (eu, us). An
// ingest_url from the configuration wins over it; callers pass that in
// instead when it is set.
func IngestionEndpoint(region string) string {
	return "https://ingestion." + region + ".bronto.io"
}

// SignalEndpoint is base + /v1/<signal>.
func SignalEndpoint(base, signal string) string {
	return strings.TrimRight(base, "/") + "/v1/" + signal
}

// Headers are the OTLP headers for a key and, when not empty, a log
// collection (which overrides service.namespace).
func Headers(key, collection string) map[string]string {
	h := map[string]string{HeaderAPIKey: key}
	if collection != "" {
		h[HeaderCollection] = collection
	}
	return h
}

// KeyPlaceholder is how generated files refer to the key: never the key
// itself. Collector configs expand ${env:BRONTO_INGEST_KEY}; shell and
// compose expand ${BRONTO_INGEST_KEY}.
const (
	KeyPlaceholderShell     = "${" + IngestKeyEnv + "}"
	KeyPlaceholderCollector = "${env:" + IngestKeyEnv + "}"
)

// EnvVar is one environment variable.
type EnvVar struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// Export is how a service sends to Bronto. The key is always a
// placeholder.
type Export struct {
	Endpoint         string            `json:"endpoint"`
	Protocol         string            `json:"protocol"`
	Headers          map[string]string `json:"headers"`
	KeyEnv           string            `json:"key_env"`
	ServiceName      string            `json:"service_name,omitempty"`
	ServiceNamespace string            `json:"service_namespace,omitempty"`
	RunID            string            `json:"run_id,omitempty"`
	CaptureContent   bool              `json:"capture_content"`
	// Env is what an SDK-instrumented process needs, in a stable order.
	Env []EnvVar `json:"env"`
}

// NewExport fills an Export from the rules above.
func NewExport(endpoint, service, namespace, runID string, captureContent bool) Export {
	e := Export{
		Endpoint: strings.TrimRight(endpoint, "/"), Protocol: Protocol,
		Headers: Headers(KeyPlaceholderShell, ""), KeyEnv: IngestKeyEnv,
		ServiceName: service, ServiceNamespace: namespace, RunID: runID, CaptureContent: captureContent,
	}
	e.Env = e.SDKEnv()
	return e
}

// ResourceAttributes is the permanent OTEL_RESOURCE_ATTRIBUTES: the
// namespace. service.name goes in OTEL_SERVICE_NAME.
func (e Export) ResourceAttributes() string { return e.resourceAttributes(false) }

// SmokeResourceAttributes adds the run id, for the one tagged smoke run.
func (e Export) SmokeResourceAttributes() string { return e.resourceAttributes(true) }

func (e Export) resourceAttributes(run bool) string {
	attrs := map[string]string{}
	if e.ServiceNamespace != "" {
		attrs["service.namespace"] = e.ServiceNamespace
	}
	if run && e.RunID != "" {
		attrs[RunIDAttribute] = e.RunID
	}
	keys := make([]string, 0, len(attrs))
	for k := range attrs {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	pairs := make([]string, 0, len(keys))
	for _, k := range keys {
		pairs = append(pairs, k+"="+attrs[k])
	}
	return strings.Join(pairs, ",")
}

// SDKEnv is the standard OpenTelemetry environment for a process that
// exports straight to Bronto.
func (e Export) SDKEnv() []EnvVar {
	env := []EnvVar{
		{"OTEL_EXPORTER_OTLP_ENDPOINT", e.Endpoint},
		{"OTEL_EXPORTER_OTLP_PROTOCOL", Protocol},
		{"OTEL_EXPORTER_OTLP_HEADERS", HeaderAPIKey + "=" + KeyPlaceholderShell},
		{"OTEL_EXPORTER_OTLP_METRICS_TEMPORALITY_PREFERENCE", MetricsTemporality},
		{"OTEL_SEMCONV_STABILITY_OPT_IN", GenAISemconvOptIn},
	}
	if e.ServiceName != "" {
		env = append(env, EnvVar{"OTEL_SERVICE_NAME", e.ServiceName})
	}
	if ra := e.ResourceAttributes(); ra != "" {
		env = append(env, EnvVar{"OTEL_RESOURCE_ATTRIBUTES", ra})
	}
	env = append(env, EnvVar{ContentCaptureEnv, map[bool]string{true: "true", false: "false"}[e.CaptureContent]})
	return env
}

// EnvLines renders env as NAME=value lines (a .env file, or a shell
// export block with "export " prepended).
func EnvLines(env []EnvVar) string {
	var b strings.Builder
	for _, v := range env {
		b.WriteString(v.Name + "=" + v.Value + "\n")
	}
	return b.String()
}
