package cli

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bronto-community/bronto-cli/internal/clierr"
	"github.com/bronto-community/bronto-cli/internal/instrument"
)

// namespacesKube answers detection's kubectl calls with workloads in shop
// (one with an LLM client), batch and observability (a collector only).
func namespacesKube(t *testing.T) {
	t.Helper()
	old := instrumentKubectl
	t.Cleanup(func() { instrumentKubectl = old })
	const workloads = `{"items":[
 {"kind":"Deployment","metadata":{"name":"chat-api","namespace":"shop"},"spec":{"template":{"spec":{"containers":[{"image":"chat:2","env":[{"name":"OPENAI_API_KEY"}]}]}}}},
 {"kind":"Deployment","metadata":{"name":"web","namespace":"shop"},"spec":{"template":{"spec":{"containers":[{"image":"web:1"}]}}}},
 {"kind":"Deployment","metadata":{"name":"worker","namespace":"batch"},"spec":{"template":{"spec":{"containers":[{"image":"worker:1"}]}}}},
 {"kind":"Deployment","metadata":{"name":"otel","namespace":"observability"},"spec":{"template":{"spec":{"containers":[{"image":"otel/opentelemetry-collector-contrib:0.130.0"}]}}}}
]}`
	instrumentKubectl = func(_ context.Context, args ...string) ([]byte, error) {
		switch {
		case slices.Contains(args, "api-versions"):
			return []byte("v1\n"), nil
		case slices.Contains(args, "nodes"):
			return []byte(`{"items":[{"metadata":{"name":"kind-dev-control-plane"}}]}`), nil
		case slices.Contains(args, "crd"):
			return nil, nil
		}
		return []byte(workloads), nil
	}
}

// Without -n or --all-namespaces, scripts and agents get an error that
// lists the namespaces with workloads; never a default.
func TestSetupClusterNamespaceRequired(t *testing.T) {
	namespacesKube(t)
	_, err := runInstrumentCmd(t, "http://127.0.0.1:1", "setup", "cluster", "kind-dev", "--dry-run", "-o", "json")
	if codeOf(err) != "usage_namespace_required" || clierr.ExitCode(err) != 2 {
		t.Fatalf("err = %v (%s)", err, codeOf(err))
	}
	if h := hintOf(err); !strings.Contains(h, "Namespaces with workloads: batch, shop (AI).") || !strings.Contains(h, "-n <namespace>") || !strings.Contains(h, "--all-namespaces") || strings.Contains(h, "observability") {
		t.Errorf("hint = %q", h)
	}
	// --yes on a terminal doesn't ask either.
	if _, _, err := setupRun(t, "http://127.0.0.1:1", "1\n", true, "setup", "cluster", "kind-dev", "--yes"); codeOf(err) != "usage_namespace_required" {
		t.Errorf("--yes: %v", err)
	}
}

func TestSetupClusterNamespaceFlags(t *testing.T) {
	namespacesKube(t)
	if _, err := runInstrumentCmd(t, "http://127.0.0.1:1", "setup", "cluster", "kind-dev", "-n", "shop", "--all-namespaces", "--dry-run"); codeOf(err) != "usage_conflicting_flags" {
		t.Errorf("-n with --all-namespaces: %v", err)
	}
	// A namespace the scan found nothing in is planned with a warning: a
	// GitOps pull request may deploy to it.
	nope, err := runInstrumentCmd(t, "http://127.0.0.1:1", "setup", "cluster", "kind-dev", "-n", "shop,nope", "--dry-run", "-o", "json")
	var np instrument.Plan
	if err != nil || json.Unmarshal([]byte(nope), &np) != nil || !strings.Contains(strings.Join(np.Warnings, " "), "no workloads in namespace nope") {
		t.Errorf("unknown namespace: %v\n%s", err, nope)
	}
	if _, err := runInstrumentCmd(t, "http://127.0.0.1:1", "setup", "cluster", "kind-dev", "-n", "kube-system", "--dry-run"); codeOf(err) != "usage_system_namespace" || !strings.Contains(hintOf(err), "batch, shop (AI)") {
		t.Errorf("system namespace: %v", err)
	}
	// -n shop: every workload in shop, GenAI checks for chat-api alone.
	out, err := runInstrumentCmd(t, "http://127.0.0.1:1", "setup", "cluster", "kind-dev", "-n", "shop", "--dry-run", "-o", "json")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	var p instrument.Plan
	if err := json.Unmarshal([]byte(out), &p); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(p.Verify.Services, []string{"chat-api", "web"}) || !slices.Equal(p.Verify.GenAIServices, []string{"chat-api"}) {
		t.Errorf("verify = %+v", p.Verify)
	}
	if c := p.Files[0].Content; !strings.Contains(c, "k8s_namespace: shop") || strings.Contains(c, "batch") {
		t.Errorf("OBI values:\n%s", c)
	}
	// --all-namespaces: batch too, nothing to choose.
	out, err = runInstrumentCmd(t, "http://127.0.0.1:1", "setup", "cluster", "kind-dev", "--all-namespaces", "--dry-run", "-o", "json", "--jq", ".verify.services | join(\",\")")
	if err != nil || out != "\"worker,chat-api,web\"\n" {
		t.Errorf("--all-namespaces: %v %q", err, out)
	}
}

// On a terminal, setup cluster lists the namespaces (AI ones marked,
// nothing preselected) and plans the ones picked, by number or name.
func TestSetupClusterNamespacePicker(t *testing.T) {
	namespacesKube(t)
	out, notes, err := setupRun(t, "http://127.0.0.1:1", "2\n", true, "setup", "cluster", "kind-dev", "--dry-run")
	if err != nil {
		t.Fatalf("%v\n%s\n%s", err, out, notes)
	}
	for _, want := range []string{"  1. batch  1 workload\n", "  2. shop   2 workloads  (AI)\n", "Instrument which? Numbers or names, comma-separated (Enter to stop): "} {
		if !strings.Contains(notes, want) {
			t.Errorf("stderr lacks %q:\n%s", want, notes)
		}
	}
	if !strings.Contains(out, "OBI DaemonSet (namespace shop)") {
		t.Errorf("plan:\n%s", out)
	}
	out, _, err = setupRun(t, "http://127.0.0.1:1", "batch, 2\n", true, "setup", "cluster", "kind-dev", "--dry-run")
	if err != nil || !strings.Contains(out, "OBI DaemonSet (namespaces batch, shop)") {
		t.Errorf("two picked: %v\n%s", err, out)
	}
	out, notes, err = setupRun(t, "http://127.0.0.1:1", "\n", true, "setup", "cluster", "kind-dev", "--dry-run")
	if err != nil || out != "" || !strings.Contains(notes, "Nothing changed.") {
		t.Errorf("none picked: %v\n%s\n%s", err, out, notes)
	}
	if _, _, err := setupRun(t, "http://127.0.0.1:1", "7\n", true, "setup", "cluster", "kind-dev", "--dry-run"); codeOf(err) != "usage_unknown_namespace" {
		t.Errorf("out of range: %v", err)
	}
}

// The pick's list is part of its question: --quiet doesn't hide it.
func TestSetupClusterNamespacePickerQuiet(t *testing.T) {
	namespacesKube(t)
	_, notes, err := setupRun(t, "http://127.0.0.1:1", "2\n", true, "setup", "cluster", "kind-dev", "--dry-run", "--quiet")
	if err != nil || !strings.Contains(notes, "  2. shop   2 workloads  (AI)\n") {
		t.Errorf("%v\n%s", err, notes)
	}
}

// --all-namespaces on a cluster with nothing to instrument stops: a wait
// with no services would match any span in the org.
func TestSetupClusterNoWorkloads(t *testing.T) {
	namespacesKube(t)
	inner := instrumentKubectl
	instrumentKubectl = func(ctx context.Context, args ...string) ([]byte, error) {
		if slices.Contains(args, "api-versions") || slices.Contains(args, "nodes") || slices.Contains(args, "crd") {
			return inner(ctx, args...)
		}
		return []byte(`{"items":[]}`), nil
	}
	if _, err := runInstrumentCmd(t, "http://127.0.0.1:1", "setup", "cluster", "kind-dev", "--all-namespaces", "--dry-run"); codeOf(err) != "instrument_no_workloads" {
		t.Errorf("err = %v", err)
	}
}

// Ctrl-C at a prompt ends the read at once with the context's error
// (exit 130), though the terminal never sends a line.
func TestReadLineContextInterrupted(t *testing.T) {
	r, w := io.Pipe()
	defer func() { _ = w.Close() }()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := readLineContext(ctx, r)
		done <- err
	}()
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("err = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the read ignored the interrupt")
	}
	if line, err := readLineContext(context.Background(), strings.NewReader("shop\nmore")); line != "shop" || err != nil {
		t.Errorf("line = %q, %v", line, err)
	}
}
