package instrument

import (
	"strings"
	"testing"
)

func TestFindExisting(t *testing.T) {
	cluster := Detection{Target: Target{Kind: KindCluster}, Services: []Service{
		{Name: "bronto-collector", Namespace: HelmNamespace, Kind: "Deployment", Image: CollectorImage, Components: []Component{{Name: "opentelemetry-collector", Category: "otel-collector", Evidence: "image x"}}},
		{Name: "otel-operator", Namespace: "ops", Kind: "Deployment", Image: "ghcr.io/open-telemetry/opentelemetry-operator/opentelemetry-operator:0.120.0"},
		{Name: "beyla", Namespace: "obs", Kind: "DaemonSet", Components: []Component{{Name: "obi", Category: "obi", Evidence: "image grafana/beyla:2"}}},
		{Name: "shop", Namespace: "shop", Kind: "Deployment"},
	}}
	var got []string
	for _, e := range FindExisting(cluster) {
		got = append(got, string(e.Kind)+":"+e.Namespace+"/"+e.Name+":"+map[bool]string{true: "ours", false: "theirs"}[e.Ours])
	}
	if strings.Join(got, " ") != "bronto-setup:bronto/bronto-collector:ours otel-operator:ops/otel-operator:theirs obi:obs/beyla:theirs" {
		t.Errorf("cluster: %v", got)
	}
	app := Detection{Target: Target{Kind: KindApp}, Components: []Component{{Name: "opentelemetry-sdk", Category: "otel", Evidence: "requirements.txt"}, {Name: "openai", Category: "llm-client"}}}
	if f := FindExisting(app); len(f) != 1 || f[0].Kind != ExistingSDK || !NeedsDecision(f) {
		t.Errorf("app: %+v", f)
	}
	compose := Detection{Target: Target{Kind: KindCompose}, Source: []byte("services:\n  app:\n    image: a\n  bronto-collector: " + composeMarker + "\n    image: c\n")}
	f := FindExisting(compose)
	if len(f) != 1 || !f[0].Ours {
		t.Fatalf("compose: %+v", f)
	}
	f[0].Recorded = true
	if NeedsDecision(f) {
		t.Error("a recorded earlier setup is a rerun")
	}
	if _, err := ParseExistingMode("merge"); err == nil {
		t.Error("merge isn't a mode")
	}
}

func TestExistingStepsGoBeforeVerify(t *testing.T) {
	p := Plan{Target: Target{Kind: KindCompose}, Export: Export{Endpoint: "https://ingestion.eu.bronto.io"}, Steps: []Step{{Kind: StepWriteFile}, {Kind: StepVerify}}}
	found := []Existing{{Kind: ExistingCollector, Name: "otel"}, {Kind: ExistingBronto, Name: CollectorName, Ours: true}}
	existingSteps(&p, found, ExistingAmend)
	if len(p.Steps) != 3 || p.Steps[1].Kind != StepAgentEdit || !strings.Contains(p.Steps[1].Summary, "existing collector otel") || p.Steps[2].Kind != StepVerify {
		t.Errorf("steps = %+v", p.Steps)
	}
}
