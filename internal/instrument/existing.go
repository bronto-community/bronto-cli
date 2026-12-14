package instrument

import (
	"errors"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
)

// Something already there. Before setup app, compose or cluster changes a
// target, it looks for telemetry that is already set up: an OpenTelemetry
// Collector, OBI (or Beyla), the OpenTelemetry Operator, OpenTelemetry SDK
// wiring in code, or what an earlier bronto setup added. Unless the earlier
// setup is the one recorded on this machine (a rerun, which updates it in
// place), it stops and asks how to proceed: --existing amend, replace or
// add.

// ExistingKind is what was found.
type ExistingKind string

const (
	ExistingCollector ExistingKind = "collector"     // an OpenTelemetry Collector
	ExistingOBI       ExistingKind = "obi"           // OBI or Beyla (eBPF)
	ExistingOperator  ExistingKind = "otel-operator" // the OpenTelemetry Operator (CRDs or its deployment)
	ExistingSDK       ExistingKind = "otel-sdk"      // OpenTelemetry SDK wiring in the code
	ExistingBronto    ExistingKind = "bronto-setup"  // what an earlier bronto setup added (its markers)
)

// Existing is one thing found.
type Existing struct {
	Kind      ExistingKind `json:"kind"`
	Name      string       `json:"name"`
	Namespace string       `json:"namespace,omitempty"`
	Evidence  string       `json:"evidence"`
	// Ours: an earlier bronto setup added it.
	Ours bool `json:"ours,omitempty"`
	// Recorded: it is in this machine's setup record for the target, so a
	// rerun updates it in place without asking.
	Recorded bool `json:"recorded,omitempty"`
}

// ExistingMode is how to proceed when something is already there.
type ExistingMode string

const (
	// ExistingAmend changes what is there instead of adding a parallel
	// setup: an earlier bronto setup is updated in place, and a foreign
	// collector, OBI, Operator or SDK setup is kept and gets a step to send
	// to Bronto as well. Bronto's own OBI isn't added next to a foreign one.
	ExistingAmend ExistingMode = "amend"
	// ExistingReplace puts Bronto's setup in place of what is there: compose
	// removes a foreign OBI from the file; everything else of someone else's
	// gets a step to remove it, never removed by the CLI.
	ExistingReplace ExistingMode = "replace"
	// ExistingAdd adds Bronto's setup next to what is there, unchanged.
	ExistingAdd ExistingMode = "add"
)

// ParseExistingMode accepts amend, replace or add.
func ParseExistingMode(s string) (ExistingMode, error) {
	switch m := ExistingMode(s); m {
	case ExistingAmend, ExistingReplace, ExistingAdd:
		return m, nil
	}
	return "", errors.New("must be amend, replace or add")
}

// NeedsDecision reports whether anything found needs the user's choice:
// everything except an earlier setup recorded on this machine.
func NeedsDecision(found []Existing) bool {
	for _, e := range found {
		if !e.Recorded {
			return true
		}
	}
	return false
}

// Label is one line for a terminal: "collector otel (compose service)".
func (e Existing) Label() string {
	name := e.Name
	if e.Namespace != "" {
		name = e.Namespace + "/" + name
	}
	what := map[ExistingKind]string{
		ExistingCollector: "OpenTelemetry Collector", ExistingOBI: "OBI (eBPF instrumentation)",
		ExistingOperator: "OpenTelemetry Operator", ExistingSDK: "OpenTelemetry SDK setup",
		ExistingBronto: "an earlier bronto setup",
	}[e.Kind]
	return what + ": " + name + " (" + e.Evidence + ")"
}

// FindExisting lists what detection shows is already there. The cluster's
// Operator CRDs and this machine's record are the caller's to add.
func FindExisting(d Detection) []Existing {
	var out []Existing
	switch d.Target.Kind {
	case KindApp:
		for _, c := range d.Components {
			if c.Category == "otel" {
				out = append(out, Existing{Kind: ExistingSDK, Name: c.Name, Evidence: c.Evidence})
			}
		}
	case KindCompose:
		for _, name := range ComposeMarkedServices(d.Source) {
			out = append(out, Existing{Kind: ExistingBronto, Name: name, Evidence: "compose service " + composeMarker, Ours: true})
		}
		for _, s := range d.Services {
			out = append(out, foreignPieces(s, "compose service")...)
		}
	case KindCluster:
		for _, s := range d.Services {
			if s.Namespace == HelmNamespace && strings.HasPrefix(s.Name, "bronto-") {
				out = append(out, Existing{Kind: ExistingBronto, Name: s.Name, Namespace: s.Namespace, Evidence: s.Kind + " in namespace " + HelmNamespace, Ours: true})
				continue
			}
			if strings.Contains(strings.ToLower(s.Image), "opentelemetry-operator") {
				out = append(out, Existing{Kind: ExistingOperator, Name: s.Name, Namespace: s.Namespace, Evidence: "image " + s.Image})
				continue
			}
			out = append(out, foreignPieces(s, s.Kind)...)
		}
	}
	return out
}

func foreignPieces(s Service, what string) []Existing {
	var out []Existing
	for _, c := range s.Components {
		kind := map[string]ExistingKind{"otel-collector": ExistingCollector, "obi": ExistingOBI}[c.Category]
		if kind != "" {
			out = append(out, Existing{Kind: kind, Name: s.Name, Namespace: s.Namespace, Evidence: strings.TrimSpace(what + ", " + c.Evidence)})
		}
	}
	return out
}

// ComposeMarkedServices are the services an earlier bronto setup compose
// added: by name, or by the marker comment on their key.
func ComposeMarkedServices(src []byte) []string {
	var doc yaml.Node
	if len(src) == 0 || yaml.Unmarshal(src, &doc) != nil || len(doc.Content) == 0 {
		return nil
	}
	root := doc.Content[0]
	var out []string
	for i := 0; i+1 < len(root.Content); i += 2 {
		if root.Content[i].Value != "services" {
			continue
		}
		svcs := root.Content[i+1]
		for j := 0; j+1 < len(svcs.Content); j += 2 {
			k := svcs.Content[j]
			if IsOBIService(k.Value) || k.Value == CollectorName || strings.Contains(k.LineComment, composeMarker) {
				out = append(out, k.Value)
			}
		}
	}
	sort.Strings(out)
	return out
}

// StripCompose returns src without the services an earlier bronto setup
// compose added (found by name or marker), every other byte unchanged.
func StripCompose(src []byte) (string, error) {
	return patchCompose(src, nil, nil)
}

// existingSteps are the steps a mode adds for what was found: the parts
// the CLI doesn't change itself. They go before the verify step.
func existingSteps(p *Plan, found []Existing, mode ExistingMode) {
	if mode == "" {
		return
	}
	var steps []Step
	endpoint := p.Export.Endpoint
	collector := ComposeCollectorEndpoint()
	if p.Target.Kind == KindCluster {
		collector = HelmCollectorEndpoint()
	}
	for _, e := range found {
		if e.Ours {
			continue
		}
		name := e.Name
		if e.Namespace != "" {
			name = e.Namespace + "/" + e.Name
		}
		var summary string
		switch mode {
		case ExistingAmend:
			switch e.Kind {
			case ExistingCollector:
				summary = "Add Bronto's OTLP/HTTP exporter (" + endpoint + ", header x-bronto-api-key from " + IngestKeyEnv + ") to the existing collector " + name + " and its pipelines; keep its other exporters"
			case ExistingOBI:
				summary = "Turn on GenAI capture in the existing OBI " + name + " and send its traces to " + CollectorName + " (" + collector + ") too; Bronto's OBI isn't added next to it"
			case ExistingOperator:
				summary = "Add Bronto's OTLP/HTTP exporter (" + endpoint + ") to the collectors the OpenTelemetry Operator " + name + " manages; keep its other exporters"
			case ExistingSDK:
				summary = "Add Bronto's exporter next to the existing OpenTelemetry setup (" + e.Evidence + "); never replace the existing exporter"
			}
		case ExistingReplace:
			switch {
			case p.Target.Kind == KindCompose && e.Kind == ExistingOBI:
				continue // removed from the compose file by the CLI
			case e.Kind == ExistingSDK:
				summary = "Replace the existing OpenTelemetry exporter setup (" + e.Evidence + ") with Bronto's"
			default:
				summary = "Remove the existing " + string(e.Kind) + " " + name + " once Bronto's setup sends data (the CLI never removes it)"
			}
		case ExistingAdd:
			if e.Kind == ExistingOBI {
				p.Warnings = append(p.Warnings, "--existing add: "+name+" and Bronto's OBI both instrument the same processes, which doubles every span.")
			}
		}
		if summary != "" {
			// For the user or their agent: a change to someone else's setup.
			steps = append(steps, Step{Kind: StepAgentEdit, Tier: p.Tier, Service: e.Name, Summary: summary})
		}
	}
	if len(steps) == 0 {
		return
	}
	at := len(p.Steps)
	for i, s := range p.Steps {
		if s.Kind == StepVerify {
			at = i
			break
		}
	}
	p.Steps = append(p.Steps[:at], append(steps, p.Steps[at:]...)...)
}
