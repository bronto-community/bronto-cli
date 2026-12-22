package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bronto-community/bronto-cli/internal/instrument"
)

// fakeKeys is the API key part of the Bronto API, in memory: setup's key
// tests never touch a real org. Other requests go to next.
type fakeKeys struct {
	t       *testing.T
	mu      sync.Mutex
	next    http.Handler
	keys    []map[string]any
	posts   []map[string]any
	deletes []string
	secrets []string
}

func newFakeKeys(t *testing.T, next http.Handler) *fakeKeys {
	return &fakeKeys{t: t, next: next}
}

func (f *fakeKeys) server(t *testing.T) *httptest.Server {
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	return srv
}

func (f *fakeKeys) secret(i int) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if i >= len(f.secrets) {
		f.t.Fatalf("no key %d created (posts %v)", i, f.posts)
	}
	return f.secrets[i]
}

func (f *fakeKeys) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case r.URL.Path == "/roles":
		_ = json.NewEncoder(w).Encode(map[string]any{"roles": []map[string]any{
			{"role_id": "AdminApi", "display_name": "Admin Api", "role_type": "API"},
			{"role_id": "IngestionApi", "display_name": "Ingestion Api", "role_type": "API"},
		}})
	case r.URL.Path == "/api-keys" && r.Method == http.MethodGet:
		_ = json.NewEncoder(w).Encode(map[string]any{"api_keys": f.keys})
	case r.URL.Path == "/api-keys" && r.Method == http.MethodPost:
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		f.posts = append(f.posts, body)
		n := len(f.posts)
		secret := fmt.Sprintf("bronto-fake-secret-%d-0123456789", n)
		f.secrets = append(f.secrets, secret)
		row := map[string]any{"id": fmt.Sprintf("key-%d", n), "name": body["name"], "roles": body["roles"], "api_key": secret}
		if ttl, ok := body["ttl"].(float64); ok {
			row["expires_at"] = (time.Now().Unix() + int64(ttl)) * 1000 // the API answers in ms
		}
		f.keys = append(f.keys, map[string]any{"id": row["id"], "name": row["name"], "roles": row["roles"], "api_key": secret[:8]})
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(row)
	case strings.HasPrefix(r.URL.Path, "/api-keys/") && r.Method == http.MethodDelete:
		id := strings.TrimPrefix(r.URL.Path, "/api-keys/")
		f.deletes = append(f.deletes, id)
		w.WriteHeader(http.StatusNoContent)
	case f.next != nil:
		f.next.ServeHTTP(w, r)
	default:
		f.t.Errorf("unexpected %s %s", r.Method, r.URL)
		w.WriteHeader(http.StatusNotFound)
	}
}

// gitExec runs git for real (in a temp repository, with no global or
// system config, so nothing signs) and fakes docker, kubectl and helm,
// recording those runs.
func gitExec(t *testing.T) *[]instrument.Cmd {
	t.Helper()
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_AUTHOR_NAME", "t")
	t.Setenv("GIT_AUTHOR_EMAIL", "t@example.com")
	t.Setenv("GIT_COMMITTER_NAME", "t")
	t.Setenv("GIT_COMMITTER_EMAIL", "t@example.com")
	old := instrumentExec
	t.Cleanup(func() { instrumentExec = old })
	var runs []instrument.Cmd
	instrumentExec = func(ctx context.Context, c instrument.Cmd) ([]byte, error) {
		if c.Argv[0] == "git" {
			return runCmd(ctx, c)
		}
		runs = append(runs, c)
		return nil, nil
	}
	return &runs
}

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// The compose key's whole life: created without expiry into .env (git
// ignores it), reused on a rerun, rotated (new key rolled out, then the
// old one revoked), and revoked by --undo, which puts every file back.
func TestSetupComposeKeyLifecycle(t *testing.T) {
	runs := gitExec(t)
	t.Setenv(instrument.IngestKeyEnv, "")
	t.Setenv("BRONTO_CONFIG_DIR", t.TempDir())
	compose := composeCopy(t)
	dir := filepath.Dir(compose)
	git(t, dir, "init", "-q")
	orig := readFile(t, compose)
	keys := newFakeKeys(t, nil)
	srv := keys.server(t)
	run := func(args ...string) (string, error) {
		t.Helper()
		_, notes, err := setupRun(t, srv.URL, "", false, append([]string{"setup", "compose", compose, "--tier", "baseline", "--no-wait"}, args...)...)
		return notes, err
	}

	notes, err := run("--yes")
	if err != nil {
		t.Fatalf("%v\n%s", err, notes)
	}
	if len(keys.posts) != 1 || keys.posts[0]["ttl"] != nil || keys.posts[0]["name"] != "bronto-ingest-compose-"+keyNamePart(filepath.Base(dir)) || !slices.Equal(keys.posts[0]["roles"].([]any), []any{"IngestionApi"}) {
		t.Fatalf("create: %v", keys.posts)
	}
	envFile := filepath.Join(dir, ".env")
	if info, err := os.Stat(envFile); err != nil || (runtime.GOOS != "windows" && info.Mode().Perm() != 0o600) || readFile(t, envFile) != instrument.IngestKeyEnv+"="+keys.secret(0)+"\n" {
		t.Fatalf(".env: %v %v", info, err)
	}
	if readFile(t, filepath.Join(dir, ".gitignore")) != ".env\n" {
		t.Error(".env must be git-ignored")
	}
	if !strings.Contains(notes, "(no expiry)") {
		t.Errorf("notes:\n%s", notes)
	}

	// A rerun reuses the key: nothing created, nothing revoked.
	if notes, err := run("--yes"); err != nil || len(keys.posts) != 1 || len(keys.deletes) != 0 {
		t.Fatalf("rerun: %v posts %d\n%s", err, len(keys.posts), notes)
	}
	if strings.Count(readFile(t, compose), "bronto-collector: # added") != 1 {
		t.Error("a rerun must not duplicate services")
	}

	// --rotate-key with a lifetime: create, roll out (compose up with the
	// new key), then revoke the old one.
	*runs = nil
	if notes, err := run("--yes", "--rotate-key", "--key-ttl", "90d"); err != nil {
		t.Fatalf("%v\n%s", err, notes)
	}
	if len(keys.posts) != 2 || keys.posts[1]["ttl"] != float64(90*24*3600) || !slices.Equal(keys.deletes, []string{"key-1"}) {
		t.Fatalf("rotate: posts %v deletes %v", keys.posts, keys.deletes)
	}
	if len(*runs) != 1 || !slices.Contains((*runs)[0].Env, instrument.IngestKeyEnv+"="+keys.secret(1)) {
		t.Errorf("roll-out: %+v", *runs)
	}
	if dotenvValue(envFile, instrument.IngestKeyEnv) != keys.secret(1) {
		t.Error(".env must hold the new key")
	}
	man, _ := readManifest(instrument.KindCompose, compose)
	if man == nil || len(man.Keys) != 1 || man.Keys[0].ID != "key-2" || man.Keys[0].ExpiresAt == 0 {
		t.Fatalf("manifest = %+v", man)
	}

	// --undo --dry-run lists, changes nothing.
	out, _, err := setupRun(t, srv.URL, "", false, "setup", "compose", compose, "--undo", "--dry-run")
	if err != nil || !strings.Contains(out, "revoke") || !strings.Contains(out, "restore") || readFile(t, compose) == orig {
		t.Fatalf("undo dry run: %v\n%s", err, out)
	}
	// --undo: containers, files, lines, key.
	*runs = nil
	if _, notes, err := setupRun(t, srv.URL, "", false, "setup", "compose", compose, "--undo", "--yes"); err != nil {
		t.Fatalf("%v\n%s", err, notes)
	}
	if readFile(t, compose) != orig {
		t.Errorf("compose file not restored:\n%s", readFile(t, compose))
	}
	for _, gone := range []string{".env", ".gitignore", "bronto"} {
		if _, err := os.Stat(filepath.Join(dir, gone)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s left behind", gone)
		}
	}
	if !slices.Equal(keys.deletes, []string{"key-1", "key-2"}) {
		t.Errorf("deletes = %v", keys.deletes)
	}
	if len(*runs) != 1 || !strings.Contains(strings.Join((*runs)[0].Argv, " "), "docker compose rm -s -f bronto-collector bronto-obi-agent bronto-obi-api") {
		t.Errorf("runs = %+v", *runs)
	}
	if man, _ := readManifest(instrument.KindCompose, compose); man != nil {
		t.Errorf("manifest left: %+v", man)
	}
	if _, _, err := setupRun(t, srv.URL, "", false, "setup", "compose", compose, "--undo", "--yes"); codeOf(err) != "usage_invalid_args" {
		t.Errorf("second undo: %v", err)
	}
}

// --undo stops when a file changed since setup; --force keeps the user's
// changes in the compose file and removes only setup's services.
func TestSetupComposeUndoChangedFile(t *testing.T) {
	gitExec(t)
	t.Setenv(instrument.IngestKeyEnv, "k")
	t.Setenv("BRONTO_CONFIG_DIR", t.TempDir())
	compose := composeCopy(t)
	orig := readFile(t, compose)
	if _, notes, err := setupRun(t, "http://127.0.0.1:1", "", false, "setup", "compose", compose, "--yes", "--tier", "baseline", "--no-up", "--key-from-env"); err != nil {
		t.Fatalf("%v\n%s", err, notes)
	}
	// --key-from-env stores nothing.
	if _, err := os.Stat(filepath.Join(filepath.Dir(compose), ".env")); !errors.Is(err, os.ErrNotExist) {
		t.Error("--key-from-env wrote .env")
	}
	edited := strings.Replace(readFile(t, compose), "  redis:\n", "  redis:\n    restart: always\n", 1)
	if err := os.WriteFile(compose, []byte(edited), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := setupRun(t, "http://127.0.0.1:1", "", false, "setup", "compose", compose, "--undo", "--yes"); codeOf(err) != "config_changed" {
		t.Fatalf("err = %v", err)
	}
	if _, notes, err := setupRun(t, "http://127.0.0.1:1", "", false, "setup", "compose", compose, "--undo", "--yes", "--force"); err != nil {
		t.Fatalf("%v\n%s", err, notes)
	}
	if got := readFile(t, compose); got != strings.Replace(orig, "  redis:\n", "  redis:\n    restart: always\n", 1) {
		t.Errorf("compose file:\n%s", got)
	}
}

// --undo after an apply that left a compose file docker compose can't read:
// the stop step finds setup's containers by their compose labels instead.
// When docker can't do that either, the files are still restored, the
// record keeps the services to stop, and a rerun of --undo stops them,
// though the restored file no longer lists them.
func TestSetupComposeUndoStopRetries(t *testing.T) {
	gitExec(t)
	t.Setenv(instrument.IngestKeyEnv, "k")
	t.Setenv("BRONTO_CONFIG_DIR", t.TempDir())
	compose := composeCopy(t)
	orig := readFile(t, compose)
	project := composeProjectLabel(compose, []byte(orig))
	apply := func() {
		t.Helper()
		if _, notes, err := setupRun(t, "http://127.0.0.1:1", "", false, "setup", "compose", compose, "--yes", "--tier", "baseline", "--no-up", "--key-from-env"); err != nil {
			t.Fatalf("%v\n%s", err, notes)
		}
	}
	// docker: compose always fails (the file is invalid); plain docker
	// fails while daemonDown, else lists ps.
	daemonDown, ps := false, ""
	var runs []string
	old := instrumentExec
	t.Cleanup(func() { instrumentExec = old })
	instrumentExec = func(ctx context.Context, c instrument.Cmd) ([]byte, error) {
		if c.Argv[0] == "git" {
			return runCmd(ctx, c)
		}
		line := strings.Join(c.Argv, " ")
		runs = append(runs, line)
		switch {
		case len(c.Argv) > 1 && c.Argv[1] == "compose":
			return []byte("service bronto-obi-seed depends on undefined service seed"), errors.New("exit status 15")
		case daemonDown:
			return []byte("Cannot connect to the Docker daemon"), errors.New("exit status 1")
		case c.Argv[1] == "ps":
			return []byte(ps), nil
		}
		return nil, nil
	}
	undo := func() error {
		t.Helper()
		_, _, err := setupRun(t, "http://127.0.0.1:1", "", false, "setup", "compose", compose, "--undo", "--yes")
		return err
	}

	// Compose can't read the file and no container of setup's exists
	// (its up failed): undone in one go.
	apply()
	if err := undo(); err != nil {
		t.Fatalf("undo: %v\nruns %v", err, runs)
	}
	wantPS := "docker ps -a --filter label=com.docker.compose.project=" + project
	if len(runs) != 2 || !strings.Contains(runs[0], "docker compose") || !strings.HasPrefix(runs[1], wantPS) {
		t.Errorf("runs = %v", runs)
	}
	if readFile(t, compose) != orig {
		t.Error("compose file not restored")
	}
	if man, _ := readManifest(instrument.KindCompose, compose); man != nil {
		t.Errorf("record left: %+v", man)
	}

	// Docker is down too: files restored, exit instrument_undo_failed, the
	// record keeps the services; the rerun stops them by label.
	apply()
	daemonDown, runs = true, nil
	if err := undo(); codeOf(err) != "instrument_undo_failed" {
		t.Fatalf("undo: %v", err)
	}
	if readFile(t, compose) != orig {
		t.Error("compose file not restored")
	}
	man, _ := readManifest(instrument.KindCompose, compose)
	if man == nil || !slices.Equal(man.Stop, []string{"bronto-collector", "bronto-obi-agent", "bronto-obi-api", "bronto-obi-redis"}) || len(man.Files) != 0 {
		t.Fatalf("record = %+v", man)
	}
	out, _, err := setupRun(t, "http://127.0.0.1:1", "", false, "setup", "compose", compose, "--undo", "--dry-run")
	if err != nil || !strings.Contains(out, "stop") || !strings.Contains(out, "bronto-collector") {
		t.Fatalf("rerun dry run: %v\n%s", err, out)
	}
	daemonDown, runs = false, nil
	ps = "c1 bronto-collector\nc2 api\nc3 bronto-obi-api\n"
	if err := undo(); err != nil {
		t.Fatalf("rerun: %v\nruns %v", err, runs)
	}
	if len(runs) != 2 || !strings.HasPrefix(runs[0], wantPS) || runs[1] != "docker rm -f c1 c3" {
		t.Errorf("runs = %v", runs)
	}
	if man, _ := readManifest(instrument.KindCompose, compose); man != nil {
		t.Errorf("record left: %+v", man)
	}
}

// Something already there: a foreign OBI stops --yes; amend keeps it (no
// OBI of Bronto's next to it); replace takes it out, and --undo brings it
// back.
func TestSetupComposeExisting(t *testing.T) {
	gitExec(t)
	t.Setenv(instrument.IngestKeyEnv, "k")
	t.Setenv("BRONTO_CONFIG_DIR", t.TempDir())
	compose := composeCopy(t)
	src := readFile(t, compose) + "  beyla:\n    image: grafana/beyla:2\n    pid: host\n"
	if err := os.WriteFile(compose, []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}
	base := []string{"setup", "compose", compose, "--tier", "baseline", "--no-up", "--key-from-env"}
	if _, _, err := setupRun(t, "http://127.0.0.1:1", "", false, append(base, "--yes")...); codeOf(err) != "usage_existing_setup" {
		t.Fatalf("err = %v", err)
	}
	// Without a terminal and without --yes, the same.
	if _, _, err := setupRun(t, "http://127.0.0.1:1", "", false, base...); codeOf(err) != "usage_existing_setup" {
		t.Fatalf("err = %v", err)
	}
	// --dry-run shows it.
	out, _, err := setupRun(t, "http://127.0.0.1:1", "", false, append(base, "--dry-run", "-o", "json", "--jq", ".existing[0].kind + \" \" + .existing[0].name")...)
	if err != nil || strings.TrimSpace(out) != `"obi beyla"` {
		t.Fatalf("%v: %q", err, out)
	}
	// amend: Bronto's OBI isn't added; a step says how to wire beyla.
	out, notes, err := setupRun(t, "http://127.0.0.1:1", "", false, append(base, "--dry-run", "--existing", "amend", "-o", "json")...)
	if err != nil {
		t.Fatalf("%v\n%s", err, notes)
	}
	var p instrument.Plan
	if err := json.Unmarshal([]byte(out), &p); err != nil {
		t.Fatal(err)
	}
	if p.ExistingMode != instrument.ExistingAmend || strings.Contains(p.Files[0].Content, "bronto-obi") || !strings.Contains(out, "Turn on GenAI capture in the existing OBI beyla") {
		t.Errorf("amend plan:\n%s", out)
	}
	// A terminal asks.
	_, notes, err = setupRun(t, "http://127.0.0.1:1", "\n", true, base...)
	if err != nil || !strings.Contains(notes, "OBI (eBPF instrumentation): beyla") || !strings.Contains(notes, "Nothing changed.") {
		t.Errorf("%v\n%s", err, notes)
	}
	// replace: beyla goes; --undo puts it back.
	if _, notes, err := setupRun(t, "http://127.0.0.1:1", "", false, append(base, "--yes", "--existing", "replace")...); err != nil {
		t.Fatalf("%v\n%s", err, notes)
	}
	if got := readFile(t, compose); strings.Contains(got, "beyla") || !strings.Contains(got, "bronto-obi-agent") {
		t.Errorf("replaced:\n%s", got)
	}
	// A rerun recorded here updates in place without asking.
	if _, notes, err := setupRun(t, "http://127.0.0.1:1", "", false, append(base, "--yes")...); err != nil {
		t.Fatalf("rerun: %v\n%s", err, notes)
	}
	if _, notes, err := setupRun(t, "http://127.0.0.1:1", "", false, "setup", "compose", compose, "--undo", "--yes"); err != nil {
		t.Fatalf("%v\n%s", err, notes)
	}
	if readFile(t, compose) != src {
		t.Errorf("undo:\n%s", readFile(t, compose))
	}
}

// setup cluster --apply creates the key into the secret (labelled as
// bronto setup's), reuses it on a rerun, and --undo uninstalls, deletes
// and revokes exactly what it recorded.
func TestSetupClusterKeyAndUndo(t *testing.T) {
	runs := gitExec(t)
	t.Setenv(instrument.IngestKeyEnv, "")
	t.Setenv("BRONTO_CONFIG_DIR", t.TempDir())
	oldK := instrumentKubectl
	t.Cleanup(func() { instrumentKubectl = oldK })
	fixture, _ := os.ReadFile(instrumentFixtures + "/cluster.json")
	secretThere := false
	instrumentKubectl = func(_ context.Context, args ...string) ([]byte, error) {
		switch {
		case slices.Contains(args, "deployments,statefulsets,daemonsets"):
			return fixture, nil
		case slices.Contains(args, "secret"):
			if secretThere {
				return []byte("secret/bronto-ingest"), nil
			}
		}
		return nil, errors.New("not found")
	}
	keys := newFakeKeys(t, nil)
	srv := keys.server(t)
	out := t.TempDir()
	args := []string{"setup", "cluster", "kind-dev", "-n", "shop", "--out", out, "--apply", "--yes", "--existing", "add", "--no-wait"}
	if _, notes, err := setupRun(t, srv.URL, "", false, args...); err != nil {
		t.Fatalf("%v\n%s", err, notes)
	}
	if len(keys.posts) != 1 || keys.posts[0]["name"] != "bronto-ingest-cluster-kind-dev" || keys.posts[0]["ttl"] != nil {
		t.Fatalf("posts = %v", keys.posts)
	}
	apply := (*runs)[0]
	if strings.Join(apply.Argv, " ") != "kubectl --context kind-dev apply -f -" || !strings.Contains(string(apply.Stdin), keys.secret(0)) || !strings.Contains(string(apply.Stdin), "app.kubernetes.io/managed-by: bronto-setup") {
		t.Fatalf("secret: %v\n%s", apply.Argv, apply.Stdin)
	}
	// A rerun: the secret holds the recorded key, so nothing is created
	// and the secret isn't touched.
	secretThere = true
	*runs = nil
	if _, notes, err := setupRun(t, srv.URL, "", false, args...); err != nil {
		t.Fatalf("%v\n%s", err, notes)
	}
	if len(keys.posts) != 1 || (*runs)[0].Argv[0] != "helm" {
		t.Fatalf("rerun: posts %d, runs %v", len(keys.posts), (*runs)[0].Argv)
	}
	*runs = nil
	if _, notes, err := setupRun(t, srv.URL, "", false, "setup", "cluster", "kind-dev", "--undo", "--yes"); err != nil {
		t.Fatalf("%v\n%s", err, notes)
	}
	var ran []string
	for _, r := range *runs {
		ran = append(ran, strings.Join(r.Argv, " "))
	}
	want := []string{
		"helm uninstall bronto-obi -n bronto --kube-context kind-dev",
		"helm uninstall bronto-collector -n bronto --kube-context kind-dev",
		"kubectl --context kind-dev delete secret bronto-ingest --ignore-not-found -n bronto",
		"kubectl --context kind-dev delete namespace bronto --ignore-not-found",
	}
	if !slices.Equal(ran, want) || !slices.Equal(keys.deletes, []string{"key-1"}) {
		t.Errorf("undo ran %q, deletes %v", ran, keys.deletes)
	}
	for _, f := range []string{instrument.HelmOBIValues, instrument.HelmCollectorValues} {
		if _, err := os.Stat(filepath.Join(out, f)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s left behind", f)
		}
	}
	// Without --apply nothing is created: the key is the user's step.
	o, _, err := setupRun(t, srv.URL, "", false, "setup", "cluster", "kind-dev", "-n", "shop", "--dry-run", "--existing", "add", "-o", "json", "--jq", ".key.source")
	if err != nil || strings.TrimSpace(o) != `"manual"` {
		t.Errorf("%v %q", err, o)
	}
}

// setup app --agent commits the agent's changes on their own branch with
// the user's git config; --undo switches back and deletes it.
func TestAppAgentCommitAndUndo(t *testing.T) {
	gitExec(t)
	t.Setenv("BRONTO_CONFIG_DIR", t.TempDir())
	dir := t.TempDir()
	git(t, dir, "init", "-q", "-b", "main")
	if err := os.WriteFile(filepath.Join(dir, "main.py"), []byte("print('hi')\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	git(t, dir, "add", ".")
	git(t, dir, "commit", "-q", "-m", "init")
	before := map[string]string{"main.py": sha256Hex([]byte("print('hi')\n"))}
	// The agent's edits, and an unrelated file of the user's.
	for name, body := range map[string]string{"main.py": "import otel\nprint('hi')\n", "telemetry.py": "setup()\n", "notes.txt": "mine\n"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	after := map[string]string{"main.py": sha256Hex([]byte("import otel\nprint('hi')\n")), "telemetry.py": sha256Hex([]byte("setup()\n"))}
	p := instrument.Plan{Export: instrument.Export{ServiceName: "svc"}}
	c := commitAgentChanges(t.Context(), dir, []string{"main.py", "telemetry.py"}, p)
	if c.Err != "" || c.Branch != appBranch || c.Base != "main" || git(t, dir, "symbolic-ref", "--short", "HEAD") != appBranch {
		t.Fatalf("commit = %+v", c)
	}
	if files := git(t, dir, "show", "--name-only", "--format=", "HEAD"); files != "main.py\ntelemetry.py" {
		t.Errorf("committed %q", files)
	}
	abs, _ := filepath.Abs(dir)
	app := &App{Stderr: &strings.Builder{}}
	recordAgentChanges(app, abs, dir, before, after, []string{"main.py", "telemetry.py"}, c)
	if _, notes, err := setupRun(t, "http://127.0.0.1:1", "", false, "setup", "app", dir, "--undo", "--yes"); err != nil {
		t.Fatalf("%v\n%s", err, notes)
	}
	if git(t, dir, "symbolic-ref", "--short", "HEAD") != "main" || readFile(t, filepath.Join(dir, "main.py")) != "print('hi')\n" || readFile(t, filepath.Join(dir, "notes.txt")) != "mine\n" {
		t.Error("undo didn't switch back")
	}
	if _, err := os.Stat(filepath.Join(dir, "telemetry.py")); !errors.Is(err, os.ErrNotExist) {
		t.Error("telemetry.py left behind")
	}
	if out, err := exec.Command("git", "-C", dir, "rev-parse", "--verify", "--quiet", "refs/heads/"+appBranch).Output(); err == nil {
		t.Errorf("branch left: %s", out)
	}
	// A failing commit (a hook that refuses) leaves the changes uncommitted
	// on the branch that was checked out.
	if err := os.WriteFile(filepath.Join(dir, "main.py"), []byte("changed\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	hook := filepath.Join(dir, ".git", "hooks", "pre-commit")
	if err := os.WriteFile(hook, []byte("#!/bin/sh\nexit 1\n"), 0o700); err != nil { // #nosec G306 -- a test hook must be executable
		t.Fatal(err)
	}
	c = commitAgentChanges(t.Context(), dir, []string{"main.py"}, p)
	if c.Err == "" || c.Commit != "" || git(t, dir, "symbolic-ref", "--short", "HEAD") != "main" || readFile(t, filepath.Join(dir, "main.py")) != "changed\n" {
		t.Errorf("failed commit = %+v", c)
	}
	if !strings.Contains(commitText(c), "uncommitted") {
		t.Errorf("text = %q", commitText(c))
	}
}

func TestParseKeyTTL(t *testing.T) {
	for in, want := range map[string]time.Duration{"90d": 90 * 24 * time.Hour, "720h": 720 * time.Hour, "1h": time.Hour, "810d": 810 * 24 * time.Hour} {
		if got, err := parseKeyTTL(in); err != nil || got != want {
			t.Errorf("%s: %v %v", in, got, err)
		}
	}
	for _, bad := range []string{"0d", "-1h", "30m", "811d", "soon", "d"} {
		if _, err := parseKeyTTL(bad); codeOf(err) != "usage_invalid_flags" {
			t.Errorf("%s: %v", bad, err)
		}
	}
}

func TestDotenvEdits(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".env")
	if err := os.WriteFile(path, []byte("# keys\nA=1\nexport BRONTO_INGEST_KEY='old'\nB=2"), 0o640); err != nil {
		t.Fatal(err)
	}
	if dotenvValue(path, "BRONTO_INGEST_KEY") != "old" {
		t.Error("quoted export not read")
	}
	if created, err := setDotenv(path, "BRONTO_INGEST_KEY", "new"); err != nil || created {
		t.Fatal(err)
	}
	if got := readFile(t, path); got != "# keys\nA=1\nBRONTO_INGEST_KEY=new\nB=2\n" {
		t.Errorf("set: %q", got)
	}
	// Windows has no Unix permission bits: Stat reports 0666 for every writable file.
	if info, _ := os.Stat(path); runtime.GOOS != "windows" && info.Mode().Perm() != 0o640 {
		t.Errorf("mode %v", info.Mode())
	}
	if n, err := removeLines(path, true, lineToDrop{Var: "BRONTO_INGEST_KEY"}); err != nil || n != 1 {
		t.Fatal(n, err)
	}
	if got := readFile(t, path); got != "# keys\nA=1\nB=2\n" {
		t.Errorf("removed: %q", got)
	}
}

func TestComposeProjectName(t *testing.T) {
	t.Setenv("COMPOSE_PROJECT_NAME", "")
	if got := composeProject("/src/My Shop/compose.yaml", nil); got != "my-shop" {
		t.Errorf("dir: %s", got)
	}
	if got := composeProject("/src/x/compose.yaml", []byte("name: Shop_1\nservices: {}\n")); got != "shop_1" {
		t.Errorf("name: %s", got)
	}
	t.Setenv("COMPOSE_PROJECT_NAME", "ci")
	if got := composeProject("/src/x/compose.yaml", nil); got != "ci" {
		t.Errorf("env: %s", got)
	}
}

// setDotenv and removeLines keep the file's line endings.
func TestDotenvKeepsCRLF(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".env")
	if err := os.WriteFile(path, []byte("A=1\r\nBRONTO_INGEST_KEY=old\r\nB=2\r\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := setDotenv(path, "BRONTO_INGEST_KEY", "new"); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, path); got != "A=1\r\nBRONTO_INGEST_KEY=new\r\nB=2\r\n" {
		t.Errorf("set: %q", got)
	}
	if _, err := removeLines(path, false, lineToDrop{Var: "BRONTO_INGEST_KEY"}); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, path); got != "A=1\r\nB=2\r\n" {
		t.Errorf("removed: %q", got)
	}
}

// Manifest entries are found whatever separators the path was written with.
func TestManifestPathSeparators(t *testing.T) {
	p := filepath.Join(t.TempDir(), "sub", "docker-compose.yml")
	m := &setupManifest{}
	m.putFile(manifestFile{Path: filepath.ToSlash(p), Action: "modified"})
	if m.file(p) == nil || m.file(filepath.Join(filepath.Dir(p), ".", "docker-compose.yml")) == nil {
		t.Errorf("entry for %s not found", p)
	}
	m.putFile(manifestFile{Path: p, Action: "created"})
	if len(m.Files) != 1 {
		t.Errorf("duplicate entries: %+v", m.Files)
	}
}

// The compose project label is the name as docker compose normalizes it,
// not as a key name: unsafe characters go rather than turn into "-".
func TestComposeProjectLabel(t *testing.T) {
	t.Setenv("COMPOSE_PROJECT_NAME", "")
	for _, c := range []struct{ file, src, want string }{
		{"/x/My App/compose.yaml", "services: {}\n", "myapp"},
		{"/x/voting-app/compose.yaml", "services: {}\n", "voting-app"},
		{"/x/y/compose.yaml", "name: _Shop.Front\nservices: {}\n", "shopfront"},
	} {
		if got := composeProjectLabel(c.file, []byte(c.src)); got != c.want {
			t.Errorf("composeProjectLabel(%q) = %q, want %q", c.file, got, c.want)
		}
	}
	t.Setenv("COMPOSE_PROJECT_NAME", "Stack_1")
	if got := composeProjectLabel("/x/y/compose.yaml", nil); got != "stack_1" {
		t.Errorf("with COMPOSE_PROJECT_NAME: %q", got)
	}
}
