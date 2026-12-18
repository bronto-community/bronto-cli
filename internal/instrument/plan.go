package instrument

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/bronto-community/bronto-cli/internal/instrument/canitrace"
	"github.com/bronto-community/bronto-cli/internal/instrument/ollygarden"
)

// NewRunID returns a run id: run-<yyyymmddhhmmss>-<4 random hex bytes>.
func NewRunID(now time.Time) string {
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	return "run-" + now.UTC().Format("20060102150405") + "-" + hex.EncodeToString(b)
}

// DefaultPlanner plans every target kind.
type DefaultPlanner struct{}

// genAISpans are what the full tier must produce: one agent run as a trace.
func genAISpans(full bool) []SpanExpectation {
	return []SpanExpectation{
		{Operation: "invoke_agent", Min: 1, Required: full},
		{Operation: "chat", Min: 1, Required: true, Attributes: []string{"gen_ai.request.model", "gen_ai.usage.input_tokens", "gen_ai.usage.output_tokens"}},
		{Operation: "execute_tool", Min: 1, Required: false, Attributes: []string{"gen_ai.tool.name"}},
	}
}

// ErrNoNamespace: a cluster plan needs the Kubernetes namespaces to
// instrument (Options.Namespaces), or Options.AllNamespaces.
var ErrNoNamespace = errors.New("no Kubernetes namespace chosen: pass namespaces, or all namespaces")

// ErrNoWorkloads is a cluster plan for all namespaces when the scan found
// no workload to instrument outside the system namespaces.
var ErrNoWorkloads = errors.New("no workloads to instrument: the scan found no Deployment, StatefulSet or DaemonSet outside the system namespaces")

// expectations is what verify checks for services: spans from each, and
// GenAI spans from genai, those with an agent framework or LLM client.
// full: the agent loop is instrumented in code, so invoke_agent spans are
// required too.
func expectations(services, genai []string, runID string, full bool) VerifyExpectations {
	v := VerifyExpectations{Services: services, RunID: runID, Expect: []string{"traces"}}
	if len(genai) > 0 {
		v.GenAIServices = genai
		v.Expect = append(v.Expect, "genai")
		v.Spans = genAISpans(full)
	}
	return v
}

func (DefaultPlanner) Plan(_ context.Context, d Detection, o Options) (Plan, error) {
	if o.Tier == "" {
		o.Tier = TierAuto
	}
	if o.Endpoint == "" {
		return Plan{}, fmt.Errorf("no ingestion endpoint")
	}
	p := Plan{
		SchemaVersion: SchemaVersion, RunID: o.RunID, Target: d.Target, CaptureContent: o.CaptureContent,
		PR: o.PR, Detection: d, Steps: []Step{}, Files: []FileChange{},
		Existing: o.Existing, ExistingMode: o.ExistingMode,
	}
	var err error
	switch d.Target.Kind {
	case KindApp:
		err = planApp(&p, d, o)
	case KindCompose:
		err = planCompose(&p, d, o)
	case KindCluster:
		err = planCluster(&p, d, o)
	default:
		err = fmt.Errorf("unknown target kind %q", d.Target.Kind)
	}
	if err != nil {
		return Plan{}, err
	}
	existingSteps(&p, o.Existing, o.ExistingMode)
	if o.CaptureContent {
		p.Warnings = append(p.Warnings, "Message content (prompts, completions, tool arguments) will be sent to Bronto. It can hold personal or secret data.")
	} else {
		p.Verify.NoFields = []string{"gen_ai.input.messages", "gen_ai.output.messages"}
	}
	for i := range p.Steps {
		p.Steps[i].ID = fmt.Sprintf("%02d-%s", i+1, p.Steps[i].Kind)
	}
	return p, nil
}

func verifyCommand(v VerifyExpectations) string {
	cmd := "bronto setup verify"
	if v.RunID != "" {
		cmd += " --run " + v.RunID
	}
	switch {
	case v.Service != "":
		cmd += " --service " + v.Service
	case len(v.Services) > 0:
		cmd += " --service " + strings.Join(v.Services, ",")
	}
	// GenAI checks for some of the services only: --genai-service names
	// them (and implies --expect genai).
	subset := false
	for _, svc := range v.Services {
		subset = subset || len(v.GenAIServices) > 0 && !contains(v.GenAIServices, svc)
	}
	if subset {
		cmd += " --genai-service " + strings.Join(v.GenAIServices, ",")
	}
	for _, e := range v.Expect {
		if e != "traces" && (!subset || e != "genai") {
			cmd += " --expect " + e
		}
	}
	return cmd
}

func appServiceName(d Detection) string {
	loc := filepath.Clean(d.Target.Location)
	if abs, err := filepath.Abs(loc); err == nil && !d.Target.Remote {
		loc = abs // "." and "" name the current directory
	}
	base := filepath.Base(loc)
	if d.Target.Remote {
		base = filepath.Base(d.Target.Location)
	}
	if base == "." || base == "/" || base == "" {
		base = "app"
	}
	return strings.ToLower(base)
}

func planApp(p *Plan, d Detection, o Options) error {
	service := appServiceName(d)
	agentCode := d.HasCategory("agent-framework") || d.HasCategory("llm-client")
	skills := baseSkills(d)
	tier := o.Tier
	if tier == TierAuto {
		// Code instrumentation for every app in a language there is a
		// skill for, AI or not; GenAI goes on top where it's found.
		tier = TierBaseline
		if agentCode || len(skills) > 0 {
			tier = TierFull
		}
	}
	p.Tier = tier
	p.Export = NewExport(o.Endpoint, service, o.ServiceNamespace, o.RunID, o.CaptureContent)
	switch tier {
	case TierFull:
		if !agentCode && len(skills) == 0 {
			p.Warnings = append(p.Warnings, "No supported language (Python, Node.js, Go, Java, .NET, Ruby), agent framework or LLM client found; the full tier has nothing to follow. Check the detection, or use --tier baseline.")
		}
		if d.HasCategory("otel") {
			p.Warnings = append(p.Warnings, "OpenTelemetry is already set up in this code: add the Bronto exporter next to the existing one, never replace it.")
		}
		// The base layer first: the SDK, library instrumentation and logs
		// for the app's language. GenAI instrumentation goes on top.
		for i := range skills {
			sk := skills[i]
			summary := "Set up OpenTelemetry in the " + sk.Language + " code: traces, metrics and logs over OTLP/HTTP, and instrumentation for the libraries it uses"
			if hasOTel(d, sk.Language) {
				summary = "OpenTelemetry is already set up in the " + sk.Language + " code: send it to Bronto too and add what's missing, such as logs and library instrumentation"
			}
			p.Steps = append(p.Steps, Step{Kind: StepAgentEdit, Tier: TierFull, Service: service, Skill: &sk, Summary: summary})
		}
		frameworks := 0
		for _, c := range d.Components {
			if c.Category == "agent-framework" {
				frameworks++
			}
		}
		for _, c := range d.Components {
			// An LLM client under an agent framework is covered by the
			// framework's playbook (which says what to do about the
			// client's own spans, to avoid duplicates).
			if c.Category == "otel" || c.Category == "llm-client" && frameworks > 0 {
				continue
			}
			ref, err := recipeFor(o.Recipes, c)
			if err != nil {
				return err
			}
			p.Steps = append(p.Steps, Step{
				Kind: StepAgentEdit, Tier: TierFull, Service: service, Playbook: c.Playbook, Files: []string{c.Evidence}, Recipe: ref,
				Summary: "Instrument " + c.Name + " (" + c.Language + ") with GenAI semantic conventions; message content " + onOff(o.CaptureContent),
			})
		}
		p.Steps = append(p.Steps, Step{
			Kind: StepSetEnv, Tier: TierFull, Service: service, Env: p.Export.Env,
			Summary: "Export OTLP/HTTP to Bronto where the service runs; the key comes from " + IngestKeyEnv,
		})
		// invoke_agent spans are required only where an agent framework
		// runs the loop: a plain LLM client's calls are chat spans.
		p.Verify = expectations([]string{service}, aiOnly(service, agentCode), o.RunID, d.HasCategory("agent-framework"))
		p.Verify.Service = service
	case TierBaseline:
		related := []string{}
		for _, r := range d.Related {
			if r.Kind == KindCompose {
				related = append(related, "bronto setup compose "+filepath.ToSlash(filepath.Join(d.Target.Location, r.Location)))
			}
		}
		if len(related) > 0 {
			p.Steps = append(p.Steps, Step{
				Kind: StepRun, Tier: TierBaseline, Command: related[0],
				Summary: "The baseline tier runs OBI next to the services: plan it on the compose file",
			})
		} else {
			p.Warnings = append(p.Warnings, "The baseline tier needs a runtime to attach OBI to (a compose file or a cluster). Use bronto setup compose or bronto setup cluster, or --tier full for code instrumentation.")
		}
		p.Steps = append(p.Steps, Step{
			Kind: StepSetEnv, Tier: TierBaseline, Service: service, Env: p.Export.Env,
			Summary: "If the service already emits OpenTelemetry, point it at Bronto with these variables",
		})
		p.Verify = expectations([]string{service}, aiOnly(service, agentCode), o.RunID, false)
		p.Verify.Service = service
	}
	if o.RunID != "" {
		p.Steps = append(p.Steps, Step{
			Kind: StepRun, Tier: tier, Service: service, Env: []EnvVar{{"OTEL_RESOURCE_ATTRIBUTES", p.Export.SmokeResourceAttributes()}},
			Summary: "Run the service once (a smoke run) with the run id as a resource attribute, so verify finds this run",
		})
	} else {
		use := "Run the service and use it"
		if agentCode {
			use += ": make a request that reaches an LLM"
		}
		p.Steps = append(p.Steps, Step{Kind: StepRun, Tier: tier, Service: service, Summary: use})
	}
	p.Verify.Command = verifyCommand(p.Verify)
	wait := "Wait for the service's spans in Bronto"
	if agentCode {
		wait = "Wait for the service's spans in Bronto, GenAI spans included"
	}
	p.Steps = append(p.Steps, Step{Kind: StepVerify, Tier: tier, Command: p.Verify.Command, Automated: true, Summary: wait})
	return nil
}

// baseSkills are the OpenTelemetry skills for an app's languages, one per
// skill (JavaScript and TypeScript share otel-js), in language order.
func baseSkills(d Detection) []SkillRef {
	var out []SkillRef
	seen := map[string]bool{}
	for _, l := range d.Languages {
		name := ollygarden.SkillFor(l)
		if name == "" || seen[name] {
			continue
		}
		seen[name] = true
		out = append(out, SkillRef{Name: name, Language: l, Repo: ollygarden.Repo, Version: ollygarden.Version, Commit: ollygarden.Commit})
	}
	return out
}

// hasOTel reports whether detection found OpenTelemetry set up in code of
// lang's family.
func hasOTel(d Detection, lang string) bool {
	for _, c := range d.Components {
		if c.Category == "otel" && langFamily(c.Language) == langFamily(lang) {
			return true
		}
	}
	return false
}

// aiOnly is []string{service} when ai, else nil.
func aiOnly(service string, ai bool) []string {
	if ai {
		return []string{service}
	}
	return nil
}

// recipeFor is the canitrace recipe for a component: the first of its
// manifest packages the catalog has an in-process recipe for. nil when
// there is none, or no catalog.
func recipeFor(cat *canitrace.Catalog, c Component) (*canitrace.Ref, error) {
	eco := canitrace.Ecosystem(c.Language)
	if cat.Empty() || eco == "" {
		return nil, nil
	}
	for _, pkg := range c.Packages {
		ref, err := cat.Lookup(eco, pkg)
		if err != nil || ref != nil {
			return ref, err
		}
	}
	return nil, nil
}

// Instrumentable reports whether OBI should instrument a service: not
// telemetry infrastructure.
func (s Service) Instrumentable() bool {
	return !s.hasCategory("otel-collector") && !s.hasCategory("obi") && !IsOBIService(s.Name) && s.Name != CollectorName
}

// aiService reports whether detection found an agent framework or an LLM
// client in a service.
func (s Service) aiService() bool {
	return s.hasCategory("agent-framework") || s.hasCategory("llm-client")
}

// composeSidecars are the per-service OBI sidecars: one per instrumentable
// service, minus those skip names (full tier). Whether a service uses an
// LLM decides only what verify expects of it, not whether it is
// instrumented. A one-shot job gets none: it exits before OBI has much to
// see, and the wait would never hear from it.
func composeSidecars(d Detection, skip map[string]bool) []OBISidecar {
	var out []OBISidecar
	for _, s := range d.Services {
		if s.Instrumentable() && !s.OneShot && !skip[s.Name] {
			out = append(out, OBISidecar{Service: s.Name, Ports: s.Ports, Profiles: s.Profiles})
		}
	}
	return out
}

// genAIServices are the services among names that detection found an
// agent framework or LLM client in.
func genAIServices(d Detection, names []string) []string {
	var out []string
	for _, s := range d.Services {
		if s.aiService() && contains(names, s.Name) && !contains(out, s.Name) {
			out = append(out, s.Name)
		}
	}
	sort.Strings(out)
	return out
}

// composeContainers are OBI's container_name selectors for the compose
// services it should instrument.
func composeContainers(d Detection) []string {
	var out []string
	for _, s := range d.Services {
		if !s.Instrumentable() {
			continue
		}
		if s.ContainerName != "" {
			out = append(out, s.ContainerName)
		} else {
			out = append(out, ComposeContainerGlob(s.Name))
		}
	}
	return out
}

// collectorNetworks are the compose networks the collector joins: every
// network a sender is on, plus default when a sender (or the shared OBI)
// is on the default network. Nil when that is the default network alone,
// where a service without networks is anyway. A service with its own
// network_mode is left out: it shares another network stack (the plan
// warns about it).
func collectorNetworks(d Detection, senders map[string]bool, shared bool) []string {
	set := map[string]bool{}
	if shared {
		set["default"] = true
	}
	for _, s := range d.Services {
		if !senders[s.Name] || s.NetworkMode != "" {
			continue
		}
		if len(s.Networks) == 0 {
			set["default"] = true
		}
		for _, n := range s.Networks {
			set[n] = true
		}
	}
	if len(set) == 0 || (len(set) == 1 && set["default"]) {
		return nil
	}
	out := make([]string, 0, len(set))
	for n := range set {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

func serviceNames(d Detection) []string {
	var out []string
	for _, s := range d.Services {
		if s.Instrumentable() {
			out = append(out, s.Name)
		}
	}
	return out
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

func (s Service) hasCategory(c string) bool {
	for _, x := range s.Components {
		if x.Category == c {
			return true
		}
	}
	return false
}

// fullTierServices are the services auto puts on the full tier: built
// from local code with an agent framework in it.
func fullTierServices(d Detection) []Service {
	var out []Service
	for _, s := range d.Services {
		if s.Build == "" {
			continue
		}
		for _, c := range s.Components {
			if c.Category == "agent-framework" {
				out = append(out, s)
				break
			}
		}
	}
	return out
}

func baselineWarnings(p *Plan, d Detection) {
	if p.ExistingMode != "" {
		return // the mode's steps and warnings say what happens to them
	}
	for _, s := range d.Services {
		if IsOBIService(s.Name) || s.Name == CollectorName {
			continue // ours, from an earlier run: replaced
		}
		if s.hasCategory("obi") {
			p.Warnings = append(p.Warnings, "Service "+s.Name+" already runs OBI (or Beyla): two eBPF instrumenters double every span. Remove one.")
		}
		if s.hasCategory("otel-collector") {
			p.Warnings = append(p.Warnings, "Service "+s.Name+" is an OpenTelemetry Collector already: consider adding the Bronto exporter to it instead of running a second collector.")
		}
	}
	if p.CaptureContent {
		p.Warnings = append(p.Warnings, "OBI's content attribute selection (attributes.select.traces.include) is unconfirmed against OBI 1.0; check that content arrives.")
	}
}

func planCompose(p *Plan, d Detection, o Options) error {
	// Auto is the baseline: setup compose's job is zero-code
	// instrumentation that works as soon as the stack runs. --tier full
	// moves services built from local code with an agent framework to code
	// changes instead.
	tier := o.Tier
	full := fullTierServices(d)
	if tier == TierAuto {
		tier = TierBaseline
	}
	p.Tier = tier
	p.Export = NewExport(o.Endpoint, "", o.ServiceNamespace, o.RunID, o.CaptureContent)
	b := NewBaseline(p.Export, nil, ComposeCollectorEndpoint())
	// Full-tier services are instrumented in code; an OBI sidecar next to
	// them would record their LLM calls twice.
	skip := map[string]bool{}
	if tier == TierFull {
		for _, s := range full {
			skip[s.Name] = true
		}
	}
	var obiSummary, cfgSummary string
	// The services the CLI waits for after applying: those OBI covers (a
	// sidecar each, or the shared OBI). With --tier full, also the services
	// the code changes cover.
	// A service behind a compose profile starts only when its profile is
	// active, which a plain docker compose up doesn't do: it gets a
	// sidecar with the same profiles, but setup doesn't wait for it.
	picked := composeSidecars(d, skip)
	profiled := map[string]bool{}
	for _, s := range d.Services {
		if len(s.Profiles) > 0 {
			profiled[s.Name] = true
		}
	}
	watched := make([]string, 0, len(picked))
	for _, sc := range picked {
		if !profiled[sc.Service] {
			watched = append(watched, sc.Service)
		}
	}
	nPicked := len(watched)
	for name := range skip {
		if !profiled[name] {
			watched = append(watched, name)
		}
	}
	sort.Strings(watched[nPicked:])
	// --existing amend keeps a foreign OBI (it gets a step to send to the
	// collector) instead of adding a second one; replace takes it out.
	foreignOBI := foreignServices(o.Existing, ExistingOBI)
	if o.ExistingMode == ExistingReplace {
		b.Remove = foreignOBI
	}
	switch {
	case o.ExistingMode == ExistingAmend && len(foreignOBI) > 0:
		obiSummary = "add " + CollectorName + " (the existing OBI " + strings.Join(foreignOBI, ", ") + " is kept and sends to it)"
		cfgSummary = "OBI configuration (GenAI capture on), for reference: the existing OBI is kept"
	case o.SharedOBI:
		b.Shared = true
		b.OBI.Containers = composeContainers(d)
		obiSummary = "add " + OBIName + " (privileged, host PID namespace, mounts the Docker socket) and " + CollectorName
		cfgSummary = "OBI configuration (GenAI capture on): the containers of " + strings.Join(serviceNames(d), ", ")
		p.Warnings = append(p.Warnings, "--shared-obi: "+OBIName+" mounts the Docker socket (/var/run/docker.sock), which gives it full control of Docker on this host, and runs privileged in the host's PID namespace. Without --shared-obi each service gets its own OBI sidecar that needs neither.")
	default:
		sidecars := picked
		b.Sidecars = sidecars
		names := make([]string, 0, len(sidecars))
		for _, sc := range sidecars {
			names = append(names, OBISidecarName(sc.Service))
		}
		if len(names) == 0 {
			obiSummary = "add " + CollectorName
		} else {
			obiSummary = "add " + strings.Join(names, ", ") + " (privileged, in their service's PID and network namespace, no Docker socket) and " + CollectorName
		}
		cfgSummary = "OBI configuration (GenAI capture on), shared by the sidecars"
		for _, sc := range sidecars {
			for _, s := range d.Services {
				if s.Name == sc.Service && s.NetworkMode != "" {
					p.Warnings = append(p.Warnings, "Service "+s.Name+" uses network_mode "+s.NetworkMode+": its OBI sidecar shares that network and may not reach "+CollectorName+" by name. Use --shared-obi, or put "+s.Name+" on the compose network.")
				}
			}
		}
	}
	// Whatever sends to the collector must reach it by name: the sidecars
	// (in their service's network namespace), the services instrumented in
	// code, and a kept foreign OBI.
	senders := map[string]bool{}
	for _, sc := range b.Sidecars {
		senders[sc.Service] = true
	}
	for name := range skip {
		senders[name] = true
	}
	if o.ExistingMode == ExistingAmend {
		for _, name := range foreignOBI {
			senders[name] = true
		}
	}
	b.CollectorNetworks = collectorNetworks(d, senders, b.Shared)
	if len(b.CollectorNetworks) > 0 {
		obiSummary += " (on networks " + strings.Join(b.CollectorNetworks, ", ") + ")"
	}
	if len(b.Remove) > 0 {
		obiSummary += "; remove " + strings.Join(b.Remove, ", ") + " (--existing replace)"
	}
	composeFile := filepath.Base(d.Target.Location)
	files, err := b.RenderCompose(composeFile, d.Source)
	if err != nil {
		return err
	}
	var paths []string
	for _, f := range files {
		fc := FileChange{Path: f.Path, Action: FileCreate, Content: f.Content}
		switch f.Path {
		case composeFile:
			fc.Action = FileModify
			fc.Summary = obiSummary
		case ComposeOBIFile:
			fc.Summary = cfgSummary
		case ComposeCollectorCfg:
			fc.Summary = "collector configuration (exports to Bronto)"
		}
		p.Files = append(p.Files, fc)
		paths = append(paths, f.Path)
	}
	baselineWarnings(p, d)
	p.Steps = append(p.Steps,
		Step{Kind: StepWriteFile, Tier: TierBaseline, Files: paths, Automated: true, Summary: "Add OBI and the collector to the compose file, and write their configuration"},
		Step{Kind: StepSetEnv, Tier: TierBaseline, Service: CollectorName, Env: []EnvVar{{IngestKeyEnv, "<ingestion key>"}},
			Summary: "Put the ingestion key in the shell or in .env next to the compose file (never in the compose file)"},
	)
	if tier == TierFull {
		for _, s := range full {
			for _, c := range s.Components {
				if c.Category != "agent-framework" {
					continue
				}
				ref, err := recipeFor(o.Recipes, c)
				if err != nil {
					return err
				}
				p.Steps = append(p.Steps, Step{
					Kind: StepAgentEdit, Tier: TierFull, Service: s.Name, Playbook: c.Playbook, Files: []string{c.Evidence}, Recipe: ref,
					Summary: "Instrument " + c.Name + " in service " + s.Name + " (full tier); send to " + CollectorName + " or straight to Bronto",
				})
			}
			if o.SharedOBI {
				p.Warnings = append(p.Warnings, "Service "+s.Name+" moves to the full tier: exclude it from OBI's GenAI capture, or its LLM calls show up twice.")
			} else {
				p.Warnings = append(p.Warnings, "Service "+s.Name+" moves to the full tier: it gets no OBI sidecar, so its LLM calls aren't recorded twice.")
			}
		}
	}
	up := ShellJoin(ComposeUpArgs(o.ComposeFiles))
	if o.RunID != "" {
		p.Steps = append(p.Steps, Step{
			Kind: StepRun, Tier: TierBaseline, Command: RunIDEnv + "=" + o.RunID + " " + up, Env: []EnvVar{{RunIDEnv, o.RunID}}, Automated: true,
			Summary: "Start the stack with the run id set, so the collector tags this run",
		})
	} else {
		p.Steps = append(p.Steps, Step{Kind: StepRun, Tier: TierBaseline, Command: up, Automated: true, Summary: "Start the stack (bronto setup compose offers to, unless --no-up)"})
	}
	p.Verify = expectations(watched, genAIServices(d, watched), o.RunID, tier == TierFull)
	use, wait := "Use the app: make some requests", "Wait for each service's first spans in Bronto"
	if len(p.Verify.GenAIServices) > 0 {
		use = "Use the app: make requests, some that reach an LLM"
		wait += ", and GenAI spans from " + strings.Join(p.Verify.GenAIServices, ", ")
	}
	p.Steps = append(p.Steps, Step{Kind: StepRun, Tier: TierBaseline, Summary: use})
	p.Verify.Command = verifyCommand(p.Verify)
	p.Steps = append(p.Steps, Step{Kind: StepVerify, Tier: tier, Command: p.Verify.Command, Automated: true, Summary: wait})
	if o.RunID != "" {
		p.Steps = append(p.Steps, Step{Kind: StepRun, Tier: TierBaseline, Command: up, Summary: "Recreate the collector without " + RunIDEnv + ", so later telemetry isn't tagged with the run id"})
	}
	return nil
}

// foreignServices are the names of what was found of kind that an
// earlier bronto setup didn't add.
func foreignServices(found []Existing, kind ExistingKind) []string {
	var out []string
	for _, e := range found {
		if e.Kind == kind && !e.Ours {
			out = append(out, e.Name)
		}
	}
	return out
}

// ComposeUpArgs starts a compose stack from its directory, with -f for
// each of files. Without files docker compose picks them as for the
// user's own docker compose up: the default file and its override
// (docker-compose.override.yml), or COMPOSE_FILE.
func ComposeUpArgs(files []string) []string {
	argv := []string{"docker", "compose"}
	for _, f := range files {
		argv = append(argv, "-f", f)
	}
	return append(argv, "up", "-d")
}

func planCluster(p *Plan, d Detection, o Options) error {
	p.Tier = TierBaseline
	if o.Tier == TierFull {
		p.Warnings = append(p.Warnings, "The full tier changes code, which a cluster doesn't hold: run bronto setup app on each agent service's repository. Planning the baseline here.")
	}
	if !o.AllNamespaces && len(o.Namespaces) == 0 {
		return ErrNoNamespace
	}
	p.Export = NewExport(o.Endpoint, "", o.ServiceNamespace, o.RunID, o.CaptureContent)
	b := NewBaseline(p.Export, nil, HelmCollectorEndpoint())
	b.OBI.Kube = true
	if !o.AllNamespaces {
		for _, ns := range o.Namespaces {
			if !contains(b.OBI.KubeNamespaces, ns) {
				b.OBI.KubeNamespaces = append(b.OBI.KubeNamespaces, ns)
			}
		}
		sort.Strings(b.OBI.KubeNamespaces)
	}
	// Every workload in the chosen namespaces is instrumented and watched
	// (detection already left out the system namespaces).
	var watched, seen []string
	for _, s := range d.Services {
		if s.Instrumentable() && (o.AllNamespaces || contains(b.OBI.KubeNamespaces, s.Namespace)) && !contains(watched, s.Name) {
			watched = append(watched, s.Name)
		}
		if s.Instrumentable() {
			seen = append(seen, s.Namespace)
		}
	}
	if o.AllNamespaces && len(watched) == 0 {
		return ErrNoWorkloads
	}
	// A namespace the scan found nothing in may still be right: one a
	// GitOps pull request deploys to, or workloads of a kind the scan
	// doesn't read (it reads Deployments, StatefulSets and DaemonSets).
	for _, ns := range b.OBI.KubeNamespaces {
		if !contains(seen, ns) {
			p.Warnings = append(p.Warnings, "The scan found no workloads in namespace "+ns+" (it reads Deployments, StatefulSets and DaemonSets). OBI instruments what runs there once it's deployed, but setup won't wait for its data: check it with bronto setup verify --service <name>.")
		}
	}
	files, err := b.RenderHelm()
	if err != nil {
		return err
	}
	// --existing amend keeps the cluster's own OBI (it gets a step to turn
	// on GenAI capture and send to the collector) instead of installing a
	// second one. replace and add install Bronto's next to it: the CLI never
	// removes someone else's workloads from a cluster.
	foreignOBI := foreignServices(o.Existing, ExistingOBI)
	keepOBI := o.ExistingMode == ExistingAmend && len(foreignOBI) > 0
	if keepOBI {
		files = slices.DeleteFunc(files, func(f RenderedFile) bool { return f.Path == HelmOBIValues })
	}
	if o.ExistingMode == ExistingReplace && len(foreignOBI) > 0 {
		p.Warnings = append(p.Warnings, "--existing replace: until you remove "+strings.Join(foreignOBI, ", ")+" (see the steps), it and Bronto's OBI both instrument the same processes, which doubles every span.")
	}
	var paths []string
	for _, f := range files {
		p.Files = append(p.Files, FileChange{Path: f.Path, Action: FileCreate, Content: f.Content, Summary: map[string]string{
			HelmOBIValues:       "Helm values: OBI DaemonSet (GenAI capture on)",
			HelmCollectorValues: "Helm values: collector (exports to Bronto)",
		}[f.Path]})
		paths = append(paths, f.Path)
	}
	baselineWarnings(p, d)
	kctx := d.Target.Location
	write := "Write the Helm values for OBI and the collector (into --out; in a git repository, as a commit on a new local branch with a pull request description)"
	if o.PRRepo != "" {
		pr := &PullRequestPlan{Repo: o.PRRepo, Branch: PRBranch(kctx), Title: PRTitle, Prefix: o.PRPrefix}
		for _, path := range paths {
			pr.Files = append(pr.Files, pathInRepo(o.PRPrefix, path))
		}
		p.PullRequest = pr
		write = "Commit the Helm values for OBI and the collector to branch " + pr.Branch + " of " + pr.Repo + " and open a pull request (or update the open one)"
	}
	p.Steps = append(p.Steps,
		Step{Kind: StepWriteFile, Tier: TierBaseline, Files: paths, Automated: true, Summary: write},
		Step{Kind: StepRun, Tier: TierBaseline, Command: SecretCommand(kctx), Automated: o.Install,
			Summary: "Store the ingestion key as secret " + HelmNamespace + "/" + HelmSecretName},
	)
	for _, r := range PlanReleases(*p) {
		p.Steps = append(p.Steps, Step{Kind: StepRun, Tier: TierBaseline, Command: ShellJoin(HelmInstallArgs(r, kctx, r.Values)), Automated: o.Install,
			Summary: "Install " + r.Name + " (chart " + r.Chart + " " + r.Version + "), or merge the values into the GitOps repository that defines the cluster"})
	}
	if o.RunID != "" {
		p.Steps = append(p.Steps, Step{Kind: StepRun, Tier: TierBaseline, Command: ShellJoin(SetRunIDArgs(kctx, o.RunID)), Automated: o.Install,
			Summary: "Tag telemetry with the run id for the verify run"})
	}
	p.Verify = expectations(watched, genAIServices(d, watched), o.RunID, false)
	use, wait := "Use the apps after OBI has started on the nodes", "Wait for the workloads' spans in Bronto"
	if len(p.Verify.GenAIServices) > 0 {
		use += ": make requests, some that reach an LLM"
		wait += ", and GenAI spans from " + strings.Join(p.Verify.GenAIServices, ", ")
	}
	p.Steps = append(p.Steps, Step{Kind: StepRun, Tier: TierBaseline, Summary: use})
	p.Verify.Command = verifyCommand(p.Verify)
	p.Steps = append(p.Steps, Step{Kind: StepVerify, Tier: TierBaseline, Command: p.Verify.Command, Automated: true, Summary: wait})
	if o.RunID != "" {
		p.Steps = append(p.Steps, Step{Kind: StepRun, Tier: TierBaseline, Command: ShellJoin(SetRunIDArgs(kctx, "")), Summary: "Stop tagging telemetry with the run id"})
	}
	return nil
}

// ClusterNamespace is a Kubernetes namespace with workloads setup cluster
// can instrument.
type ClusterNamespace struct {
	Name      string `json:"name"`
	Workloads int    `json:"workloads"`
	// AI: detection found an LLM client in one of its workloads.
	AI bool `json:"ai,omitempty"`
}

// ClusterNamespaces are the namespaces of a cluster detection's
// instrumentable workloads, by name. The system namespaces aren't among
// them: detection leaves them out.
func ClusterNamespaces(d Detection) []ClusterNamespace {
	index := map[string]int{}
	var out []ClusterNamespace
	for _, s := range d.Services {
		if !s.Instrumentable() || s.Namespace == "" {
			continue
		}
		i, ok := index[s.Namespace]
		if !ok {
			i = len(out)
			index[s.Namespace] = i
			out = append(out, ClusterNamespace{Name: s.Namespace})
		}
		out[i].Workloads++
		out[i].AI = out[i].AI || s.aiService()
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// pathInRepo is a plan file's path in the pull request's repository.
func pathInRepo(prefix, path string) string {
	if prefix == "" || prefix == "." {
		return path
	}
	return strings.TrimSuffix(filepath.ToSlash(prefix), "/") + "/" + path
}
