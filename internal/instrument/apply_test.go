package instrument

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// realExec runs commands for real. Git runs with an empty global config,
// so a developer's signing or hooks never apply to the throwaway test
// repositories.
func realExec(t *testing.T) Exec {
	t.Helper()
	empty := filepath.Join(t.TempDir(), "gitconfig")
	if err := os.WriteFile(empty, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	return func(ctx context.Context, c Cmd) ([]byte, error) {
		cmd := exec.CommandContext(ctx, c.Argv[0], c.Argv[1:]...) // #nosec G204 -- test helper
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL="+empty, "GIT_CONFIG_NOSYSTEM=1",
			"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com")
		cmd.Env = append(cmd.Env, c.Env...)
		cmd.Stdin = bytes.NewReader(c.Stdin)
		return cmd.Output()
	}
}

func clusterPlan(t *testing.T, install bool) Plan {
	t.Helper()
	d, err := ClusterDetector{Kubectl: fakeKubectl(t)}.Detect(context.Background(), Target{Kind: KindCluster, Location: "kind-dev"})
	if err != nil {
		t.Fatal(err)
	}
	p, err := DefaultPlanner{}.Plan(context.Background(), d, Options{Endpoint: testEndpoint, RunID: "run-1", Install: install, Namespaces: []string{"shop"}})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestFileApplierWritesComposeFiles(t *testing.T) {
	dir := t.TempDir()
	src, _ := os.ReadFile("testdata/compose/docker-compose.yml")
	compose := filepath.Join(dir, "docker-compose.yml")
	if err := os.WriteFile(compose, src, 0o640); err != nil {
		t.Fatal(err)
	}
	d, err := ComposeDetector{}.Detect(context.Background(), Target{Kind: KindCompose, Location: compose})
	if err != nil {
		t.Fatal(err)
	}
	p, err := DefaultPlanner{}.Plan(context.Background(), d, Options{Endpoint: testEndpoint, RunID: "run-1", Tier: TierBaseline})
	if err != nil {
		t.Fatal(err)
	}
	res, err := FileApplier{Dir: dir}.Apply(context.Background(), p)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Written) != 3 {
		t.Fatalf("written = %v", res.Written)
	}
	got, _ := os.ReadFile(compose)
	if !strings.HasPrefix(string(got), string(src)) || !strings.Contains(string(got), "bronto-collector: # added") {
		t.Errorf("compose file:\n%s", got)
	}
	if info, _ := os.Stat(compose); info.Mode().Perm() != 0o640 {
		t.Errorf("mode = %v, want the original 0640", info.Mode().Perm())
	}
	for _, f := range []string{ComposeOBIFile, ComposeCollectorCfg} {
		if _, err := os.Stat(filepath.Join(dir, f)); err != nil {
			t.Error(err)
		}
	}
	// Planning again from the patched file and applying changes nothing.
	d2, _ := ComposeDetector{}.Detect(context.Background(), Target{Kind: KindCompose, Location: compose})
	p2, _ := DefaultPlanner{}.Plan(context.Background(), d2, Options{Endpoint: testEndpoint, RunID: "run-2", Tier: TierBaseline})
	if _, err := (FileApplier{Dir: dir}).Apply(context.Background(), p2); err != nil {
		t.Fatal(err)
	}
	if again, _ := os.ReadFile(compose); string(again) != string(got) {
		t.Errorf("second apply changed the compose file:\n%s", again)
	}
	if strings.Contains(string(got), "run-1") {
		t.Error("the run id must not be written into the compose file")
	}
}

func TestWriteUnderRefusesEscapes(t *testing.T) {
	if _, err := writeUnder(t.TempDir(), FileChange{Path: "../x", Content: "x"}); err == nil {
		t.Error("want an error for a path outside the directory")
	}
}

func TestClusterApplierWritesPlainDirectory(t *testing.T) {
	out := t.TempDir()
	res, err := ClusterApplier{Out: out, Exec: realExec(t)}.Apply(context.Background(), clusterPlan(t, false))
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Written) != 2 || res.Branch != "" {
		t.Fatalf("res = %+v", res)
	}
	if _, err := os.Stat(filepath.Join(out, HelmCollectorValues)); err != nil {
		t.Error(err)
	}
}

// In a git repository the values go to a new branch; the working tree
// and the checked-out branch stay as they were, and nothing is pushed.
func TestClusterApplierCommitsToLocalBranch(t *testing.T) {
	ex := realExec(t)
	repo := t.TempDir()
	git := func(args ...string) string {
		out, err := ex(context.Background(), Cmd{Argv: append([]string{"git", "-C", repo}, args...)})
		if err != nil {
			t.Fatalf("git %v: %v", args, err)
		}
		return strings.TrimSpace(string(out))
	}
	git("init", "-q", "-b", "main")
	if err := os.MkdirAll(filepath.Join(repo, "clusters", "dev"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("gitops\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	git("add", "README.md")
	git("commit", "-q", "-m", "init")
	head := git("rev-parse", "HEAD")

	res, err := ClusterApplier{Out: filepath.Join(repo, "clusters", "dev"), Exec: ex}.Apply(context.Background(), clusterPlan(t, false))
	if err != nil {
		t.Fatal(err)
	}
	if res.Branch != "bronto/instrument-cluster-run-1" || res.PRDescription == "" {
		t.Fatalf("res = %+v", res)
	}
	if git("rev-parse", "HEAD") != head || git("branch", "--show-current") != "main" || git("status", "--porcelain") != "" {
		t.Error("the working tree, HEAD and current branch must stay untouched")
	}
	files := git("diff", "--name-only", "main", res.Branch)
	if files != "clusters/dev/bronto/collector-values.yaml\nclusters/dev/bronto/obi-values.yaml" {
		t.Errorf("branch files = %q", files)
	}
	if git("log", "-1", "--format=%s", res.Branch) != "Send cluster telemetry to Bronto (OBI with GenAI capture + collector)" {
		t.Error("commit subject")
	}
	desc, err := os.ReadFile(res.PRDescription)
	if err != nil || !strings.Contains(string(desc), "bronto setup verify --run run-1") {
		t.Errorf("PR description: %v\n%s", err, desc)
	}
	if git("remote") != "" {
		t.Error("no remote should appear")
	}
	if _, err := (ClusterApplier{Out: repo, Exec: ex}).Apply(context.Background(), clusterPlan(t, false)); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Errorf("a second apply with the same run id: %v", err)
	}
}

func TestClusterApplierInstall(t *testing.T) {
	var ran []Cmd
	fake := func(_ context.Context, c Cmd) ([]byte, error) {
		ran = append(ran, c)
		if c.Argv[0] == "helm" {
			// The values file must exist while helm runs.
			for i, a := range c.Argv {
				if a == "-f" {
					if _, err := os.Stat(c.Argv[i+1]); err != nil {
						return nil, err
					}
				}
			}
		}
		return nil, nil
	}
	p := clusterPlan(t, true)
	res, err := ClusterApplier{Install: true, IngestKey: "secret-key", Exec: fake, TempDir: t.TempDir()}.Apply(context.Background(), p)
	if err != nil {
		t.Fatal(err)
	}
	var lines []string
	for _, c := range ran {
		lines = append(lines, strings.Join(c.Argv[:min(len(c.Argv), 6)], " "))
		if strings.Contains(strings.Join(c.Argv, " "), "secret-key") {
			t.Errorf("the key must never be on a command line: %v", c.Argv)
		}
	}
	want := "kubectl --context kind-dev apply -f -\nhelm upgrade --install bronto-collector opentelemetry-collector --repo\nhelm upgrade --install bronto-obi opentelemetry-ebpf-instrumentation --repo\nkubectl --context kind-dev -n bronto set\nkubectl --context kind-dev -n bronto rollout"
	if strings.Join(lines, "\n") != want {
		t.Errorf("ran:\n%s", strings.Join(lines, "\n"))
	}
	if !bytes.Contains(ran[0].Stdin, []byte("api-key: secret-key")) {
		t.Errorf("secret manifest:\n%s", ran[0].Stdin)
	}
	if !strings.Contains(res.Ran[3], "BRONTO_INSTRUMENT_RUN_ID=run-1") {
		t.Errorf("run id step = %q", res.Ran[3])
	}
	if _, err := (ClusterApplier{Install: true, Exec: fake}).Apply(context.Background(), p); err == nil {
		t.Error("install without a key must fail")
	}
	boom := func(context.Context, Cmd) ([]byte, error) { return []byte("no cluster"), errors.New("exit 1") }
	if _, err := (ClusterApplier{Install: true, IngestKey: "k", Exec: boom}).Apply(context.Background(), p); err == nil || !strings.Contains(err.Error(), "no cluster") {
		t.Errorf("err = %v", err)
	}
}
