package cli

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/bronto-community/bronto-cli/internal/instrument"
)

func agentTestPlan() instrument.Plan {
	p, err := instrument.DefaultPlanner{}.Plan(context.Background(), instrument.Detection{
		Target:     instrument.Target{Kind: instrument.KindApp, Location: "svc"},
		Components: []instrument.Component{{Name: "pydantic-ai", Category: "agent-framework", Language: "python", Evidence: "requirements.txt", Playbook: "pydantic-ai"}},
	}, instrument.Options{Tier: instrument.TierAuto, RunID: "run-plan", Endpoint: "https://ingestion.eu.bronto.io"})
	if err != nil {
		panic(err)
	}
	return p
}

func TestRenameService(t *testing.T) {
	p := agentTestPlan()
	renameService(&p, "cli-test-x")
	if p.Export.ServiceName != "cli-test-x" || p.Verify.Service != "cli-test-x" {
		t.Errorf("export %q, verify %q", p.Export.ServiceName, p.Verify.Service)
	}
	if !strings.Contains(p.Verify.Command, "--service cli-test-x") {
		t.Errorf("verify command %q", p.Verify.Command)
	}
	for _, s := range p.Steps {
		if strings.Contains(s.Command, "--service svc") || s.Service == "svc" {
			t.Errorf("step %s still names the old service", s.ID)
		}
	}
}

func TestSmokeEnv(t *testing.T) {
	t.Setenv("BRONTO_API_KEY", "mgmt-secret")
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "http://elsewhere")
	env := smokeEnv(agentTestPlan(), "ingest-secret", "run-smoke")
	for _, kv := range env {
		if strings.Contains(kv, "mgmt-secret") || kv == "OTEL_EXPORTER_OTLP_ENDPOINT=http://elsewhere" {
			t.Errorf("leaked %q", kv)
		}
	}
	for _, want := range []string{
		"OTEL_EXPORTER_OTLP_ENDPOINT=https://ingestion.eu.bronto.io",
		"OTEL_EXPORTER_OTLP_HEADERS=x-bronto-api-key=ingest-secret",
		"OTEL_RESOURCE_ATTRIBUTES=bronto.instrument.run_id=run-smoke",
		"OTEL_SERVICE_NAME=svc",
		"RUN_ID=run-smoke",
	} {
		if !slices.Contains(env, want) {
			t.Errorf("env lacks %q", want)
		}
	}
}
