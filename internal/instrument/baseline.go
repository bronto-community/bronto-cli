package instrument

import (
	"bytes"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

// The baseline tier: OBI (OpenTelemetry eBPF Instrumentation) with GenAI
// capture, sending to an OpenTelemetry Collector (contrib) that exports to
// Bronto. This is the route Bronto's OBI docs take, plus GenAI. Keys follow
// OBI's v1 configuration reference (devdocs/config/CONFIG.md in
// open-telemetry/opentelemetry-ebpf-instrumentation), which OBI 1.0 still
// reads.

// Pinned images. Bump them deliberately: the golden files show the change.
const (
	OBIImage           = "otel/ebpf-instrument:v1.0.0"
	CollectorImageRepo = "otel/opentelemetry-collector-contrib"
	CollectorImageTag  = "0.166.0"
	CollectorImage     = CollectorImageRepo + ":" + CollectorImageTag

	// Names of what the renderers create.
	CollectorName   = "bronto-collector"
	OBIName         = "bronto-obi"
	HelmNamespace   = "bronto"
	HelmSecretName  = "bronto-ingest"
	HelmSecretKey   = "api-key"
	exporterName    = "otlp_http/bronto" // "otlphttp" is a deprecated alias since 0.16x
	runIDProcessor  = "transform/bronto_run_id"
	obiConfigPath   = "/etc/obi/obi.yaml"
	collectorConfig = "/etc/otelcol-contrib/config.yaml"
)

// DefaultGenAIProviders are the OBI GenAI payload parsers turned on: the
// providers OBI documents, plus MCP. Each defaults to off in OBI.
var DefaultGenAIProviders = []string{"anthropic", "bedrock", "gemini", "mcp", "ollama", "openai", "openai_compatible", "qwen"}

// contentAttributes are the GenAI attributes that carry prompts,
// completions and tool definitions. OBI's own GenAI test config selects
// them explicitly, so they are only selected with content capture on.
var contentAttributes = []string{"gen_ai.input.messages", "gen_ai.output.messages", "gen_ai.system_instructions", "gen_ai.tool.definitions"}

// Baseline is the whole zero-code setup for one target.
type Baseline struct {
	Export    Export
	OBI       OBIConfig
	Collector CollectorConfig
	// Sidecars are the compose services that each get their own OBI (the
	// default for compose; none when every service is on the full tier).
	Sidecars []OBISidecar
	// Shared: compose gets one shared OBI that sees every container
	// (--shared-obi) instead of the sidecars.
	Shared bool
	// Remove are compose services to take out of the file (a foreign OBI,
	// with --existing replace).
	Remove []string
	// CollectorNetworks are the compose networks the collector joins, so
	// every service that sends to it (and its OBI sidecar) can reach it by
	// name. Empty: the default network only.
	CollectorNetworks []string
}

// OBISidecar is one OBI container next to a compose service, sharing its
// PID and network namespaces, as OBI's own GenAI tests run it. It sees only
// that service's processes, so it needs neither the host's PID namespace
// nor the Docker socket.
type OBISidecar struct {
	// Service is the compose service OBI attaches to. It is also the
	// service.name of what OBI records.
	Service string
	// Ports select the service's process by the ports it listens on
	// (OTEL_EBPF_OPEN_PORT). Without ports OBI instruments every process
	// in the service's container.
	Ports []int
	// Profiles are the service's compose profiles: the sidecar gets the
	// same ones, so it starts exactly when its service does.
	Profiles []string
}

// OBISidecarName is the compose service name of service's OBI sidecar.
func OBISidecarName(service string) string { return OBIName + "-" + service }

// IsOBIService reports whether a compose service name is one setup compose
// adds for OBI: the shared bronto-obi or a bronto-obi-<service> sidecar.
func IsOBIService(name string) bool {
	return name == OBIName || strings.HasPrefix(name, OBIName+"-")
}

// OBIConfig is OBI's configuration file, as a model.
type OBIConfig struct {
	// Containers limits instrumentation to containers whose name matches
	// one of these globs (OBI's discovery.instrument container_name; OBI
	// reads container names from the Docker socket). It wins over
	// OpenPorts.
	Containers []string
	// Kube: OBI runs in Kubernetes and selects workloads by namespace
	// (discovery.instrument k8s_namespace globs). KubeNamespaces are the
	// namespaces to instrument; empty is every namespace but the system ones.
	Kube           bool
	KubeNamespaces []string
	// OpenPorts limits instrumentation to processes listening on these
	// ports (OBI's discovery.instrument open_ports); empty instruments every
	// process OBI can see.
	OpenPorts []int
	// GenAIProviders are the payload parsers to turn on.
	GenAIProviders []string
	// CaptureContent also selects the message-content attributes.
	CaptureContent bool
	// CollectorEndpoint is where OBI sends OTLP/HTTP (the collector).
	CollectorEndpoint string
}

// CollectorConfig is the collector's pipeline, as a model.
type CollectorConfig struct {
	Endpoint         string // Bronto ingestion base URL
	ServiceNamespace string // inserted when a resource has none
	// TagRunID adds the run-id plumbing (CI and tests, the hidden --run-id
	// flag): a processor that sets bronto.instrument.run_id while the
	// collector's RunIDEnv variable is set. The run id itself is never in
	// the file. Off, the config has no trace of run ids.
	TagRunID bool
}

// NewBaseline builds the model from an export and the services found.
func NewBaseline(e Export, ports []int, collectorEndpoint string) Baseline {
	return Baseline{
		Export: e,
		OBI: OBIConfig{
			OpenPorts: ports, GenAIProviders: DefaultGenAIProviders,
			CaptureContent: e.CaptureContent, CollectorEndpoint: collectorEndpoint,
		},
		Collector: CollectorConfig{Endpoint: e.Endpoint, ServiceNamespace: e.ServiceNamespace, TagRunID: e.RunID != ""},
	}
}

// m is an ordered YAML mapping: yaml.v3 sorts Go maps, and generated files
// read better in a fixed, meaningful order.
type m []kv

type kv struct {
	k string
	v any
}

// note is a value with a comment above its key.
type note struct {
	comment string
	v       any
}

func (o m) MarshalYAML() (any, error) {
	n := &yaml.Node{Kind: yaml.MappingNode}
	for _, e := range o {
		key := &yaml.Node{Kind: yaml.ScalarNode, Value: e.k}
		v := e.v
		if nt, ok := v.(note); ok {
			key.HeadComment, v = nt.comment, nt.v
		}
		var val yaml.Node
		if err := val.Encode(v); err != nil {
			return nil, err
		}
		n.Content = append(n.Content, key, &val)
	}
	return n, nil
}

// OBIDocument is OBI's configuration file content as an ordered mapping.
func (c OBIConfig) document() m {
	var doc m
	switch {
	case c.Kube:
		doc = append(doc, kv{"discovery", c.kubeDiscovery()})
	case len(c.Containers) > 0:
		sel := make([]m, 0, len(c.Containers))
		for _, g := range c.Containers {
			sel = append(sel, m{{"container_name", g}})
		}
		doc = append(doc, kv{"discovery", m{{"instrument", sel}}})
	case len(c.OpenPorts) > 0:
		doc = append(doc, kv{"discovery", m{{"instrument", []m{{{"open_ports", portList(c.OpenPorts)}}}}}})
	}
	doc = append(doc,
		kv{"otel_traces_export", m{
			{"endpoint", c.CollectorEndpoint},
			{"protocol", Protocol},
			{"instrumentations", []string{"http", "grpc", "sql", "redis", "kafka", "genai"}},
		}},
		kv{"otel_metrics_export", m{
			{"endpoint", c.CollectorEndpoint},
			{"protocol", Protocol},
			{"instrumentations", []string{"*"}},
		}},
	)
	providers := make(m, 0, len(c.GenAIProviders))
	for _, p := range c.GenAIProviders {
		providers = append(providers, kv{p, m{{"enabled", true}}})
	}
	doc = append(doc, kv{"ebpf", m{
		// Cross-service traces: Bronto's OBI docs ask for all.
		{"context_propagation", "all"},
		// Payload parsing needs a buffer; OBI's default is 0.
		{"buffer_sizes", m{{"http", 65536}}},
		{"payload_extraction", m{{"http", m{{"genai", providers}}}}},
	}})
	if c.CaptureContent {
		doc = append(doc, kv{"attributes", m{{"select", m{{"traces", m{{"include", contentAttributes}}}}}}})
	}
	return doc
}

// KubeSystemNamespaces are never instrumented when OBI covers every
// namespace: the cluster's own workloads.
var KubeSystemNamespaces = []string{"kube-system", "kube-public", "kube-node-lease", "local-path-storage"}

// kubeDiscovery selects the namespaces with AI workloads (or every one
// but the system namespaces), and never OBI or a collector itself. It
// replaces the chart's default discovery (every namespace).
func (c OBIConfig) kubeDiscovery() m {
	self := m{{"exe_path", "{*ebpf-instrument*,*/obi,*otelcol*}"}}
	if len(c.KubeNamespaces) == 0 {
		return m{
			{"instrument", []m{{{"k8s_namespace", "*"}}}},
			{"exclude_instrument", []m{self, {{"k8s_namespace", "{" + strings.Join(append(append([]string{}, KubeSystemNamespaces...), HelmNamespace), ",") + "}"}}}},
		}
	}
	sel := make([]m, 0, len(c.KubeNamespaces))
	for _, ns := range c.KubeNamespaces {
		sel = append(sel, m{{"k8s_namespace", ns}})
	}
	return m{{"instrument", sel}, {"exclude_instrument", []m{self}}}
}

// RenderOBIConfig is OBI's YAML configuration file.
func (c OBIConfig) Render() (string, error) {
	return encode("OBI configuration, generated by bronto setup. GenAI capture on; message content "+onOff(c.CaptureContent)+".", c.document())
}

func (c CollectorConfig) document() m {
	var resource []m
	if c.ServiceNamespace != "" {
		resource = append(resource, m{{"key", "service.namespace"}, {"value", c.ServiceNamespace}, {"action", "insert"}})
	}
	processors := m{}
	pre := []string{}
	if len(resource) > 0 {
		processors = append(processors, kv{"resource/bronto", m{{"attributes", resource}}})
		pre = append(pre, "resource/bronto")
	}
	if c.TagRunID {
		// Tag telemetry with the run id only while RunIDEnv is set: start
		// the collector with it for the verify run, then without it.
		runID := "${env:" + RunIDEnv + ":-}"
		tag := []string{`set(resource.attributes["` + RunIDAttribute + `"], "` + runID + `") where "` + runID + `" != ""`}
		processors = append(processors, kv{runIDProcessor, m{
			{"error_mode", "ignore"},
			{"trace_statements", tag},
			{"metric_statements", tag},
			{"log_statements", tag},
		}})
		pre = append(pre, runIDProcessor)
	}
	processors = append(processors,
		kv{"cumulative_to_delta", m{}},
		kv{"batch", m{}},
	)
	pipeline := func(extra ...string) m {
		procs := append(append(append([]string{}, pre...), extra...), "batch")
		return m{{"receivers", []string{"otlp"}}, {"processors", procs}, {"exporters", []string{exporterName}}}
	}
	return m{
		{"receivers", m{{"otlp", m{{"protocols", m{
			{"grpc", m{{"endpoint", "0.0.0.0:4317"}}},
			{"http", m{{"endpoint", "0.0.0.0:4318"}}},
		}}}}}},
		{"processors", processors},
		{"exporters", m{{exporterName, m{
			{"endpoint", strings.TrimRight(c.Endpoint, "/")},
			{"headers", m{{HeaderAPIKey, KeyPlaceholderCollector}}},
		}}}},
		{"service", m{{"pipelines", m{
			{"traces", pipeline()},
			// Bronto recommends delta temporality.
			{"metrics", pipeline("cumulative_to_delta")},
			{"logs", pipeline()},
		}}}},
	}
}

// Render is the collector's YAML configuration file.
func (c CollectorConfig) Render() (string, error) {
	return encode("OpenTelemetry Collector (contrib) configuration, generated by bronto setup. Exports OTLP/HTTP to Bronto; the key comes from "+IngestKeyEnv+".", c.document())
}

// RenderedFile is a generated file, by path relative to the target dir.
type RenderedFile struct {
	Path    string
	Content string
}

// Compose output paths, relative to the compose file's directory.
const (
	ComposeOBIFile      = "bronto/obi.yaml"
	ComposeCollectorCfg = "bronto/collector.yaml"
)

// ComposeContainerGlob is the OBI container_name selector for a compose
// service: Compose names containers <project>-<service>-<n>.
func ComposeContainerGlob(service string) string { return "*-" + service + "-[0-9]*" }

// composeServices are the services the baseline adds to a compose file:
// the OBI sidecars (or the shared OBI) and the collector.
func (b Baseline) composeServices() []composeService {
	var out []composeService
	if !b.Shared {
		for _, sc := range b.Sidecars {
			out = append(out, composeService{OBISidecarName(sc.Service), b.sidecarBody(sc)})
		}
	} else {
		out = append(out, composeService{OBIName, m{
			{"image", OBIImage},
			// eBPF needs the host's PID namespace and privileges. On Docker
			// Desktop the "host" is its Linux VM.
			{"pid", "host"},
			{"privileged", true},
			{"volumes", []string{
				"./" + ComposeOBIFile + ":" + obiConfigPath + ":ro",
				// Container names for discovery, and compose service names
				// as service.name.
				"/var/run/docker.sock:/var/run/docker.sock:ro",
			}},
			{"environment", m{{"OTEL_EBPF_CONFIG_PATH", obiConfigPath}}},
			{"depends_on", []string{CollectorName}},
			{"restart", "unless-stopped"},
		}})
	}
	env := m{
		// From the shell or the .env file next to the compose file; never
		// written into this file.
		{IngestKeyEnv, "${" + IngestKeyEnv + ":?set " + IngestKeyEnv + " (shell or .env) to a Bronto ingestion key}"},
	}
	if b.Collector.TagRunID {
		// Set only for a verify run: tags telemetry with the run id.
		env = append(env, kv{RunIDEnv, "${" + RunIDEnv + ":-}"})
	}
	col := m{
		{"image", CollectorImage},
		{"command", []string{"--config=" + collectorConfig}},
		{"volumes", []string{"./" + ComposeCollectorCfg + ":" + collectorConfig + ":ro"}},
		{"environment", env},
	}
	if len(b.CollectorNetworks) > 0 {
		col = append(col, kv{"networks", note{"On every network a service that sends to it is on, so each OBI sidecar reaches it by name.", b.CollectorNetworks}})
	}
	col = append(col, kv{"restart", "unless-stopped"})
	return append(out, composeService{CollectorName, col})
}

// sidecarBody is one OBI sidecar: in the service's PID and network
// namespaces, so it sees only that service's processes and reaches the
// collector by name over the service's network.
func (b Baseline) sidecarBody(sc OBISidecar) m {
	env := m{
		{"OTEL_EBPF_CONFIG_PATH", obiConfigPath},
		{"OTEL_SERVICE_NAME", sc.Service},
	}
	if len(sc.Ports) > 0 {
		env = append(env, kv{"OTEL_EBPF_OPEN_PORT", portList(sc.Ports)})
	} else {
		// Every process in the service's container (OBI skips itself).
		env = append(env, kv{"OTEL_EBPF_AUTO_TARGET_EXE", "*"})
	}
	body := m{
		{"image", OBIImage},
		{"pid", note{"Shares this service's PID and network namespaces: OBI sees only its processes,\nneeds no Docker socket, and reaches " + CollectorName + " over the service's network.", "service:" + sc.Service}},
		{"network_mode", "service:" + sc.Service},
		{"privileged", note{"eBPF needs privileges. Where the kernel allows it, privileged: false with\ncap_add: [SYS_ADMIN] (or OBI's finer-grained capabilities) works too.", true}},
		{"volumes", []string{"./" + ComposeOBIFile + ":" + obiConfigPath + ":ro"}},
		{"environment", env},
		{"depends_on", []string{sc.Service, CollectorName}},
		{"restart", "unless-stopped"},
	}
	if len(sc.Profiles) > 0 {
		body = append(body, kv{"profiles", note{"The profiles of " + sc.Service + ": the sidecar starts only with it.", sc.Profiles}})
	}
	return body
}

// RenderCompose renders the baseline for Docker Compose: composeFile (its
// path relative to the compose directory) patched with src's content to
// add OBI (a sidecar per service in Sidecars, or one shared OBI) and the
// collector, plus the OBI and collector configuration files those services
// mount. Services an earlier run added and this one doesn't are removed. The ingestion key stays a reference
// (${BRONTO_INGEST_KEY}) in every file.
func (b Baseline) RenderCompose(composeFile string, src []byte) ([]RenderedFile, error) {
	obi, err := b.OBI.Render()
	if err != nil {
		return nil, err
	}
	col, err := b.Collector.Render()
	if err != nil {
		return nil, err
	}
	patched, err := patchCompose(src, b.composeServices(), b.Remove)
	if err != nil {
		return nil, err
	}
	return []RenderedFile{
		{composeFile, patched},
		{ComposeOBIFile, obi},
		{ComposeCollectorCfg, col},
	}, nil
}

// Helm output paths.
const (
	HelmOBIValues       = "bronto/obi-values.yaml"
	HelmCollectorValues = "bronto/collector-values.yaml"
)

// The upstream charts, pinned. Bump them deliberately.
const (
	HelmRepoURL           = "https://open-telemetry.github.io/opentelemetry-helm-charts"
	CollectorChart        = "opentelemetry-collector"
	CollectorChartVersion = "0.184.3"
	OBIChart              = "opentelemetry-ebpf-instrumentation"
	OBIChartVersion       = "0.16.7"
)

// HelmRelease is one chart the cluster baseline installs.
type HelmRelease struct {
	Name, Chart, Version string
	Values               string // values file, relative to the output directory
}

// HelmReleases are the releases in install order: the collector first, so
// OBI has somewhere to send.
func HelmReleases() []HelmRelease {
	return []HelmRelease{
		{CollectorName, CollectorChart, CollectorChartVersion, HelmCollectorValues},
		{OBIName, OBIChart, OBIChartVersion, HelmOBIValues},
	}
}

// PlanReleases are the releases of HelmReleases whose values file the
// plan generates: --existing amend leaves out Bronto's OBI when the
// cluster runs one of its own.
func PlanReleases(p Plan) []HelmRelease {
	var out []HelmRelease
	for _, r := range HelmReleases() {
		for _, f := range p.Files {
			if f.Path == r.Values {
				out = append(out, r)
				break
			}
		}
	}
	return out
}

// HelmInstallArgs is the helm command line that installs r with values
// from valuesPath. --repo avoids changing the user's helm repositories.
func HelmInstallArgs(r HelmRelease, kubeContext, valuesPath string) []string {
	args := []string{"helm", "upgrade", "--install", r.Name, r.Chart, "--repo", HelmRepoURL, "--version", r.Version,
		"-n", HelmNamespace, "--create-namespace", "-f", valuesPath, "--wait", "--timeout", "5m"}
	if kubeContext != "" {
		args = append(args, "--kube-context", kubeContext)
	}
	return args
}

// KubectlArgs is a kubectl command line for kubeContext ("" is the
// current context).
func KubectlArgs(kubeContext string, args ...string) []string {
	out := []string{"kubectl"}
	if kubeContext != "" {
		out = append(out, "--context", kubeContext)
	}
	return append(out, args...)
}

// SetRunIDArgs sets RunIDEnv on the collector, so it tags telemetry with
// runID; an empty runID removes it again.
func SetRunIDArgs(kubeContext, runID string) []string {
	v := RunIDEnv + "-"
	if runID != "" {
		v = RunIDEnv + "=" + runID
	}
	return KubectlArgs(kubeContext, "-n", HelmNamespace, "set", "env", "deployment/"+CollectorName, v)
}

// SecretCommand is how a user stores the key as the collector's secret
// without putting it on a command line.
func SecretCommand(kubeContext string) string {
	return ShellJoin(KubectlArgs(kubeContext, "create", "namespace", HelmNamespace)) + ` && printf %s "$` + IngestKeyEnv + `" | ` + ShellJoin(KubectlArgs(kubeContext, "create", "secret", "generic", HelmSecretName,
		"-n", HelmNamespace, "--from-file="+HelmSecretKey+"=/dev/stdin"))
}

// ManagedByLabel marks what bronto setup cluster creates itself (the
// namespace and the key's secret), so a rerun and --undo find it.
const (
	ManagedByLabel = "app.kubernetes.io/managed-by"
	ManagedByValue = "bronto-setup"
)

// SecretManifest is the namespace and the Secret holding the ingestion key,
// for kubectl apply -f - (the key goes over stdin, never on a command line).
func SecretManifest(key string) ([]byte, error) {
	labels := m{{ManagedByLabel, ManagedByValue}}
	ns := m{{"apiVersion", "v1"}, {"kind", "Namespace"}, {"metadata", m{{"name", HelmNamespace}, {"labels", labels}}}}
	sec := m{{"apiVersion", "v1"}, {"kind", "Secret"}, {"type", "Opaque"},
		{"metadata", m{{"name", HelmSecretName}, {"namespace", HelmNamespace}, {"labels", labels}}},
		{"stringData", m{{HelmSecretKey, key}}}}
	var b bytes.Buffer
	for i, doc := range []m{ns, sec} {
		if i > 0 {
			b.WriteString("---\n")
		}
		out, err := yaml.Marshal(doc)
		if err != nil {
			return nil, err
		}
		b.Write(out)
	}
	return b.Bytes(), nil
}

// ShellJoin renders argv for a shell, quoting what needs it.
func ShellJoin(argv []string) string {
	out := make([]string, len(argv))
	for i, a := range argv {
		if a == "" || strings.ContainsAny(a, " \t\n'\"$`\\*?[]{}()<>|&;#~!") {
			a = "'" + strings.ReplaceAll(a, "'", `'\''`) + "'"
		}
		out[i] = a
	}
	return strings.Join(out, " ")
}

// RenderHelm renders the baseline for Kubernetes as values for the
// upstream charts open-telemetry/opentelemetry-ebpf-instrumentation and
// open-telemetry/opentelemetry-collector, in namespace HelmNamespace.
func (b Baseline) RenderHelm() ([]RenderedFile, error) {
	rel := HelmReleases()
	obiValues := m{
		{"privileged", true},
		{"contextPropagation", m{{"enabled", true}}},
		{"config", m{{"data", b.OBI.document()}}},
	}
	obi, err := encode("Values for open-telemetry/"+OBIChart+" "+OBIChartVersion+", generated by bronto setup cluster.\n"+
		ShellJoin(HelmInstallArgs(rel[1], "", HelmOBIValues)), obiValues)
	if err != nil {
		return nil, err
	}
	colValues := m{
		{"mode", "deployment"},
		// The service is then bronto-collector.<namespace>, as OBI expects.
		{"fullnameOverride", CollectorName},
		{"image", m{{"repository", CollectorImageRepo}, {"tag", CollectorImageTag}}},
		{"command", m{{"name", "otelcol-contrib"}}},
		{"extraEnvs", []m{{
			{"name", IngestKeyEnv},
			{"valueFrom", m{{"secretKeyRef", m{{"name", HelmSecretName}, {"key", HelmSecretKey}}}}},
		}}},
		{"config", b.Collector.document()},
	}
	header := "Values for open-telemetry/" + CollectorChart + " " + CollectorChartVersion + ", generated by bronto setup cluster.\n" +
		SecretCommand("") + "\n" +
		ShellJoin(HelmInstallArgs(rel[0], "", HelmCollectorValues))
	if b.Collector.TagRunID {
		header += "\nThe collector tags telemetry with " + RunIDAttribute + " only while " + RunIDEnv + " is set (bronto setup verify runs)."
	}
	col, err := encode(header, colValues)
	if err != nil {
		return nil, err
	}
	return []RenderedFile{{HelmOBIValues, obi}, {HelmCollectorValues, col}}, nil
}

// HelmCollectorEndpoint is the in-cluster OTLP/HTTP URL of the collector
// RenderHelm installs.
func HelmCollectorEndpoint() string {
	return "http://" + CollectorName + "." + HelmNamespace + ".svc.cluster.local:4318"
}

// ComposeCollectorEndpoint is the collector's URL on the compose network.
func ComposeCollectorEndpoint() string { return "http://" + CollectorName + ":4318" }

func encode(header string, doc any) (string, error) {
	var buf bytes.Buffer
	for _, line := range strings.Split(header, "\n") {
		buf.WriteString("# " + line + "\n")
	}
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(doc); err != nil {
		return "", fmt.Errorf("render yaml: %w", err)
	}
	if err := enc.Close(); err != nil {
		return "", err
	}
	return buf.String(), nil
}

// portList renders ports as OBI's open_ports value: "8000,8080".
func portList(ports []int) string {
	ps := append([]int{}, ports...)
	sort.Ints(ps)
	out := make([]string, 0, len(ps))
	for i, p := range ps {
		if i > 0 && p == ps[i-1] {
			continue
		}
		out = append(out, strconv.Itoa(p))
	}
	return strings.Join(out, ",")
}

func onOff(b bool) string {
	if b {
		return "on"
	}
	return "off"
}
