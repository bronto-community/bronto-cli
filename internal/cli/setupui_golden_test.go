package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"testing"
	"time"

	"github.com/bronto-community/bronto-cli/internal/instrument"
	"github.com/bronto-community/bronto-cli/internal/instrument/agent"
)

// updateSetupGolden regenerates testdata/setupui/*.golden:
// go test ./internal/cli/ -run TestSetupPlainOutputGolden -update-setup-golden
var updateSetupGolden = flag.Bool("update-setup-golden", false, "update the setup output golden files")

// The plain renderer is what scripts, CI logs, pipes and NO_COLOR users
// see: these goldens pin setup's whole stdout and stderr, byte for byte,
// over representative flows. They were recorded before the animated
// renderer existed, so a change here is a change to the plain output.
func TestSetupPlainOutputGolden(t *testing.T) {
	t.Setenv("NO_COLOR", "")
	t.Setenv("BRONTO_NO_ANIMATION", "")
	for _, tc := range []struct {
		name string
		run  func(t *testing.T) (stdout, stderr string, err error)
	}{
		{"compose-interactive", goldenComposeInteractive},
		{"compose-yes-json-wait", goldenComposeYesJSON},
		{"compose-no-data-text", goldenComposeNoData},
		{"cluster-apply", goldenClusterApply},
		{"app-plan-wait", goldenAppPlanWait},
		{"app-agent", goldenAppAgent},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, notes, err := tc.run(t)
			got := normalizeSetupOutput(fmt.Sprintf("== exit: %s\n== stdout:\n%s\n== stderr:\n%s", exitOf(err), out, notes))
			assertSetupGolden(t, tc.name, got)
		})
	}
}

func exitOf(err error) string {
	var st *StatusExit
	switch {
	case err == nil:
		return "0"
	case errors.As(err, &st):
		return fmt.Sprintf("%d %s", st.Code, st.Status)
	case codeOf(err) != "":
		return codeOf(err)
	}
	return err.Error()
}

var (
	goldenLinkRe   = regexp.MustCompile(`https://app\.eu\.bronto\.io/org/org-1/search\?\S+`)
	goldenKeyRe    = regexp.MustCompile(`bronto-ingest-compose-[A-Za-z0-9_-]+`)
	goldenTmpRe    = regexp.MustCompile(`(/private)?` + regexp.QuoteMeta(filepath.Clean(os.TempDir())) + `/[^\s:'")]*`)
	goldenCommitRe = regexp.MustCompile(`\b[0-9a-f]{12}\b`)
)

// normalizeSetupOutput replaces what differs between runs: temp paths,
// key names made from them, the search link's time range.
func normalizeSetupOutput(s string) string {
	s = goldenLinkRe.ReplaceAllString(s, "<LINK>")
	s = goldenKeyRe.ReplaceAllString(s, "bronto-ingest-compose-<PROJECT>")
	s = goldenTmpRe.ReplaceAllStringFunc(s, func(p string) string { return "<TMP>/" + filepath.Base(p) })
	return goldenCommitRe.ReplaceAllString(s, "<SHA>")
}

func assertSetupGolden(t *testing.T, name, got string) {
	t.Helper()
	path := filepath.Join("testdata", "setupui", name+".golden")
	if *updateSetupGolden {
		if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(got), 0o600); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(path) // #nosec G304 -- a test golden
	if err != nil {
		t.Fatalf("reading golden %s: %v (run with -update-setup-golden)", path, err)
	}
	if got != string(want) {
		t.Fatalf("setup output does not match %s:\n--- got ---\n%s\n--- want ---\n%s", path, got, want)
	}
}

func goldenComposeInteractive(t *testing.T) (string, string, error) {
	fakeDocker(t)
	t.Setenv(instrument.IngestKeyEnv, "")
	var wheres []string
	rows := []map[string]any{chatSpan("agent", "claude-sonnet-5-5"), chatSpan("api", "gpt-5-mini")}
	srv := newFakeKeys(t, spanSearchHandler(t, &rows, nil, &wheres)).server(t)
	return setupRun(t, srv.URL, "y\n\n", true, "setup", "compose", composeCopy(t), "--tier", "baseline")
}

func goldenComposeYesJSON(t *testing.T) (string, string, error) {
	fakeDocker(t)
	t.Setenv(instrument.IngestKeyEnv, "k")
	srv, _ := fakeSpanSearch(t, []map[string]any{chatSpan("api", "m"), chatSpan("agent", "m")}, nil)
	return setupRun(t, srv.URL, "", false, "setup", "compose", composeCopy(t), "--yes", "--tier", "baseline", "--key-from-env", "-o", "json", "--jq", ".tier", "--wait", "1m")
}

func goldenComposeNoData(t *testing.T) (string, string, error) {
	fakeDocker(t)
	t.Setenv(instrument.IngestKeyEnv, "k")
	srv, _ := fakeSpanSearch(t, nil, nil)
	return setupRun(t, srv.URL, "", false, "setup", "compose", composeCopy(t), "--yes", "--tier", "baseline", "--key-from-env", "-o", "table", "--wait", "30ms")
}

func goldenClusterApply(t *testing.T) (string, string, error) {
	oldK, oldE := instrumentKubectl, instrumentExec
	t.Cleanup(func() { instrumentKubectl, instrumentExec = oldK, oldE })
	instrumentKubectl = func(context.Context, ...string) ([]byte, error) {
		return os.ReadFile(instrumentFixtures + "/cluster.json")
	}
	instrumentExec = func(_ context.Context, c instrument.Cmd) ([]byte, error) {
		if c.Argv[0] == "git" {
			return nil, errors.New("not a git repository")
		}
		return nil, nil
	}
	t.Setenv(instrument.IngestKeyEnv, "k")
	return setupRun(t, "http://127.0.0.1:1", "", false, "setup", "cluster", "kind-dev", "--out", t.TempDir(), "--apply", "--yes", "--key-from-env", "--existing", "add", "-o", "table", "--no-wait")
}

// appCopy copies the pydantic-ai sample app into a directory named
// app-pydantic (its service name).
func appCopy(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "app-pydantic")
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	src := instrumentFixtures + "/app-pydantic"
	entries, err := os.ReadDir(src)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		b, err := os.ReadFile(filepath.Join(src, e.Name())) // #nosec G304 -- test fixture
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, e.Name()), b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func goldenAppPlanWait(t *testing.T) (string, string, error) {
	srv, _ := fakeSpanSearch(t, []map[string]any{chatSpan("app-pydantic", "claude-sonnet-5-5")}, nil)
	return setupRun(t, srv.URL, "", true, "setup", "app", appCopy(t), "--tier", "full")
}

func goldenAppAgent(t *testing.T) (string, string, error) {
	fakeDocker(t)
	dir := appCopy(t)
	t.Setenv(instrument.IngestKeyEnv, "k")
	old := runAgent
	t.Cleanup(func() { runAgent = old })
	runAgent = func(_ context.Context, o agent.ClaudeOptions, _ string, progress, _ io.Writer) (agent.Result, error) {
		_, _ = fmt.Fprintf(progress, "  agent: tries Read %s\n", filepath.Join(o.Dir, "pyproject.toml"))
		_, _ = fmt.Fprintf(progress, "  agent: tries Edit %s\n", filepath.Join(o.Dir, "telemetry.py"))
		if err := os.WriteFile(filepath.Join(o.Dir, "telemetry.py"), []byte("import logfire\n\nlogfire.configure()\n"), 0o600); err != nil {
			return agent.Result{}, err
		}
		return agent.Result{Subtype: "success", Turns: 4, ToolCalls: 2, CostUSD: 0.12, InputTokens: 10, OutputTokens: 20, Summary: "Added telemetry.py.", Wall: 42 * time.Second}, nil
	}
	srv, _ := fakeSpanSearch(t, []map[string]any{chatSpan("app-pydantic", "claude-sonnet-5-5")}, []string{"app-pydantic"})
	return setupRun(t, srv.URL, "y\n", true, "setup", "app", dir, "--agent", "claude", "--smoke", "true", "--wait", "1m")
}
