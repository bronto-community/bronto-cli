package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bronto-community/bronto-cli/internal/instrument"
)

// fakeDocker replaces the command runner for docker compose up and
// records the runs; git (cluster) fails as outside a repository.
func fakeDocker(t *testing.T) *[]instrument.Cmd {
	t.Helper()
	old := instrumentExec
	t.Cleanup(func() { instrumentExec = old })
	var runs []instrument.Cmd
	instrumentExec = func(_ context.Context, c instrument.Cmd) ([]byte, error) {
		if c.Argv[0] != "docker" {
			return nil, errors.New("unexpected " + c.Argv[0])
		}
		runs = append(runs, c)
		return nil, nil
	}
	return &runs
}

// setupRun runs a command with stdin, returning stdout and stderr. The
// config dir (where the last-setup record goes) is a temp dir; tty makes
// stdout and stdin look like a terminal.
func setupRun(t *testing.T, baseURL, stdin string, tty bool, args ...string) (string, string, error) {
	t.Helper()
	for _, e := range os.Environ() {
		if k, _, _ := strings.Cut(e, "="); strings.HasPrefix(k, "OTEL_") {
			t.Setenv(k, "")
			_ = os.Unsetenv(k)
		}
	}
	for k, v := range map[string]string{
		"BRONTO_BASE_URL": baseURL, "BRONTO_API_KEY": "test", "BRONTO_REGION": "eu", "BRONTO_ORG_ID": "org-1",
		"BRONTO_INGEST_URL": "", "BRONTO_INSTRUMENT_RUN_ID": "",
	} {
		t.Setenv(k, v)
	}
	if os.Getenv("BRONTO_CONFIG_DIR") == "" || !strings.HasPrefix(os.Getenv("BRONTO_CONFIG_DIR"), os.TempDir()) {
		t.Setenv("BRONTO_CONFIG_DIR", t.TempDir())
	}
	oldOut, oldIn, oldPoll := stdoutIsTTY, stdinIsTTY, verifyPoll
	t.Cleanup(func() { stdoutIsTTY, stdinIsTTY, verifyPoll = oldOut, oldIn, oldPoll })
	stdoutIsTTY = func() bool { return tty }
	stdinIsTTY = func() bool { return tty }
	verifyPoll = 10 * time.Millisecond
	var out, errOut bytes.Buffer
	root := NewRootCmd()
	root.SetOut(&out)
	root.SetErr(&errOut)
	root.SetIn(strings.NewReader(stdin))
	root.SetArgs(args)
	err := root.Execute()
	return out.String(), errOut.String(), err
}

func composeCopy(t *testing.T) string {
	t.Helper()
	src, err := os.ReadFile(instrumentFixtures + "/compose/docker-compose.yml")
	if err != nil {
		t.Fatal(err)
	}
	// The tests edit the file by exact text: keep it LF even where git checked it out as CRLF.
	src = bytes.ReplaceAll(src, []byte("\r\n"), []byte("\n"))
	compose := filepath.Join(t.TempDir(), "docker-compose.yml")
	if err := os.WriteFile(compose, src, 0o600); err != nil {
		t.Fatal(err)
	}
	return compose
}

func chatSpan(svc, model string) map[string]any {
	return map[string]any{
		"Resource:service.name": svc, "Span:gen_ai.operation.name": "chat", "Span:name": "chat",
		"Span:gen_ai.request.model": model, "Span:gen_ai.usage.input_tokens": "700", "Span:gen_ai.usage.output_tokens": "112.0",
		"Span:duration_nano": 1.2e9,
	}
}

// traceSpan is a span without GenAI attributes.
func traceSpan(svc, name string) map[string]any {
	return map[string]any{"Resource:service.name": svc, "Span:name": name, "Span:duration_nano": 2e6}
}

// The interactive flow: plan, Apply?, Start the stack?, then each
// service's first span (a GenAI call from those that call an LLM) as it
// arrives, and a link.
func TestSetupComposeInteractive(t *testing.T) {
	ups := fakeDocker(t)
	t.Setenv(instrument.IngestKeyEnv, "")
	compose := composeCopy(t)
	var wheres []string
	rows := []map[string]any{chatSpan("agent", "claude-sonnet-5-5"), chatSpan("api", "gpt-5-mini"), traceSpan("redis", "SET")}
	keys := newFakeKeys(t, spanSearchHandler(t, &rows, nil, &wheres))
	srv := keys.server(t)
	out, notes, err := setupRun(t, srv.URL, "y\n\n", true, "setup", "compose", compose, "--tier", "baseline")
	if err != nil {
		t.Fatalf("%v\n%s\n%s", err, out, notes)
	}
	for _, want := range []string{
		"Plan: OBI sidecar for agent, api, redis + collector → Bronto (eu)",
		"Waiting for traces and GenAI calls… use your app (Ctrl-C to stop; check later with `bronto setup verify`)",
		"  ✓ agent  chat claude-sonnet-5-5      812 tokens  1.2 s",
		"  ✓ api    chat gpt-5-mini             812 tokens  1.2 s",
		"  ✓ redis  span SET   2 ms",
		"Data is in Bronto → https://app.eu.bronto.io/org/org-1/search?",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("stdout lacks %q:\n%s", want, out)
		}
	}
	for _, want := range []string{"Apply? [y/N]: ", "docker-compose.yml updated", "Start the stack now (docker compose up -d)? [Y/n]: ", "✓ stack started"} {
		if !strings.Contains(notes, want) {
			t.Errorf("stderr lacks %q:\n%s", want, notes)
		}
	}
	if strings.Contains(out+notes, "run") && strings.Contains(out+notes, "run id") {
		t.Errorf("run ids are internal:\n%s\n%s", out, notes)
	}
	// The new key goes to .env and, so a key in the shell can't win, to
	// docker compose up.
	secret := keys.secret(0)
	if len(*ups) != 1 || !slices.Equal((*ups)[0].Env, []string{instrument.IngestKeyEnv + "=" + secret}) {
		t.Errorf("docker runs = %+v", *ups)
	}
	if env, _ := os.ReadFile(filepath.Join(filepath.Dir(compose), ".env")); string(env) != instrument.IngestKeyEnv+"="+secret+"\n" {
		t.Errorf(".env = %q", env)
	}
	if !strings.Contains(notes, "✓ created ingestion key bronto-ingest-compose-") || strings.Contains(out+notes, secret) {
		t.Errorf("key creation:\n%s\n%s", out, notes)
	}
	if len(wheres) != 2 || !strings.HasSuffix(wheres[0], "AND Span:gen_ai.operation.name = 'chat'") || wheres[1] != "Resource:service.name = 'redis'" {
		t.Errorf("searches = %q", wheres)
	}
	// The record bronto setup verify reads.
	rec, err := readLastSetup()
	if err != nil || rec == nil {
		t.Fatalf("record: %v, %v", rec, err)
	}
	abs, _ := filepath.Abs(compose)
	if rec.Kind != instrument.KindCompose || rec.Target != abs || !slices.Equal(rec.Services, []string{"agent", "api", "redis"}) || !slices.Equal(rec.GenAIServices, []string{"agent", "api"}) || rec.Region != "eu" || rec.RunID != "" || time.Since(rec.AppliedAt) > time.Minute {
		t.Errorf("record = %+v", rec)
	}
	b, _ := os.ReadFile(filepath.Join(os.Getenv("BRONTO_CONFIG_DIR"), "bronto", "last-setup.json"))
	if strings.Contains(string(b), secret) || strings.Contains(string(b), "test") {
		t.Errorf("no secrets in the record:\n%s", b)
	}
}

// Scripts and agents: no wait unless --wait; with it, the exit code says
// how the wait ended, and stdout stays the plan JSON.
func TestSetupComposeWaitExitCodes(t *testing.T) {
	fakeDocker(t)
	t.Setenv(instrument.IngestKeyEnv, "k")
	for name, tc := range map[string]struct {
		rows []map[string]any
		args []string
		code int
	}{
		"no wait by default": {nil, nil, 0},
		"no data":            {nil, []string{"--wait", "50ms"}, 6},
		"some services":      {[]map[string]any{chatSpan("api", "m")}, []string{"--wait", "50ms"}, 7},
		// redis doesn't call an LLM: its silence doesn't fail the wait.
		"genai services": {[]map[string]any{chatSpan("api", "m"), chatSpan("agent", "m")}, []string{"--wait", "50ms"}, 0},
		"all services":   {[]map[string]any{chatSpan("api", "m"), chatSpan("agent", "m"), traceSpan("redis", "SET")}, []string{"--wait", "1m"}, 0},
	} {
		t.Run(name, func(t *testing.T) {
			srv, wheres := fakeSpanSearch(t, tc.rows, nil)
			args := append([]string{"setup", "compose", composeCopy(t), "--yes", "--tier", "baseline", "--key-from-env", "-o", "json"}, tc.args...)
			out, notes, err := setupRun(t, srv.URL, "", false, args...)
			code := 0
			var st *StatusExit
			if errors.As(err, &st) {
				code = st.Code
			} else if err != nil {
				t.Fatalf("%v\n%s", err, notes)
			}
			if code != tc.code {
				t.Errorf("exit %d, want %d\n%s", code, tc.code, notes)
			}
			var p instrument.Plan
			if err := json.Unmarshal([]byte(out), &p); err != nil {
				t.Errorf("stdout must stay the plan JSON: %v\n%s", err, out)
			}
			if tc.args == nil && (len(*wheres) != 0 || !strings.Contains(notes, "Check that data arrives: bronto setup verify")) {
				t.Errorf("waited without --wait: %q\n%s", *wheres, notes)
			}
			if tc.code == 7 && (!strings.Contains(notes, "✗ agent  no GenAI call yet") || !strings.Contains(notes, "! redis  no spans yet")) {
				t.Errorf("missing service not named:\n%s", notes)
			}
		})
	}
}

func TestSetupComposeUpChoices(t *testing.T) {
	t.Run("--no-up", func(t *testing.T) {
		ups := fakeDocker(t)
		t.Setenv(instrument.IngestKeyEnv, "k")
		_, notes, err := setupRun(t, "http://127.0.0.1:1", "", false, "setup", "compose", composeCopy(t), "--yes", "--tier", "baseline", "--no-up", "--key-from-env")
		if err != nil || len(*ups) != 0 || !strings.Contains(notes, "$ docker compose up -d") {
			t.Errorf("%v, runs %+v\n%s", err, *ups, notes)
		}
	})
	t.Run("--key-from-env without a key", func(t *testing.T) {
		ups := fakeDocker(t)
		t.Setenv(instrument.IngestKeyEnv, "")
		_, notes, err := setupRun(t, "http://127.0.0.1:1", "", false, "setup", "compose", composeCopy(t), "--yes", "--tier", "baseline", "--key-from-env")
		if codeOf(err) != "usage_missing_ingest_key" || len(*ups) != 0 {
			t.Errorf("%v, runs %+v\n%s", err, *ups, notes)
		}
	})
	t.Run("key in .env, declined", func(t *testing.T) {
		ups := fakeDocker(t)
		t.Setenv(instrument.IngestKeyEnv, "")
		compose := composeCopy(t)
		if err := os.WriteFile(filepath.Join(filepath.Dir(compose), ".env"), []byte("# key\nBRONTO_INGEST_KEY='k'\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		out, notes, err := setupRun(t, "http://127.0.0.1:1", "y\nn\n", true, "setup", "compose", compose, "--tier", "baseline")
		if err != nil || len(*ups) != 0 || strings.Contains(out, "Waiting") || !strings.Contains(notes, "$ docker compose up -d") {
			t.Errorf("%v, runs %+v\n%s\n%s", err, *ups, out, notes)
		}
	})
}

// bronto setup verify without flags checks the last setup's services.
func TestSetupVerifyLastSetup(t *testing.T) {
	t.Setenv("BRONTO_CONFIG_DIR", t.TempDir())
	if _, _, err := setupRun(t, "http://127.0.0.1:1", "", false, "setup", "verify"); codeOf(err) != "usage_invalid_args" {
		t.Fatalf("no record: %v", err)
	}
	applied := time.Now().Add(-5 * time.Minute).UTC().Truncate(time.Second)
	if err := writeLastSetup(lastSetup{Kind: instrument.KindCompose, Target: "/src/shop/compose.yaml", Services: []string{"agent", "api"}, GenAIServices: []string{"agent"}, AppliedAt: applied, Region: "eu"}); err != nil {
		t.Fatal(err)
	}
	srv, wheres := fakeSpanSearch(t, []map[string]any{chatSpan("agent", "m")}, []string{"agent"})
	out, _, err := setupRun(t, srv.URL, "", false, "setup", "verify", "-o", "json")
	var st *StatusExit
	if err != nil {
		t.Fatalf("agent's chat span passes; api's silence is information: %v\n%s", err, out)
	}
	var rep instrument.Report
	if err := json.Unmarshal([]byte(out), &rep); err != nil {
		t.Fatal(err)
	}
	checks := map[string]bool{}
	for _, c := range rep.Checks {
		checks[c.Check] = c.OK
	}
	if rep.Target != "compose /src/shop/compose.yaml" || !slices.Equal(rep.ExpectedServices, []string{"agent", "api"}) || !slices.Equal(rep.GenAIServices, []string{"agent"}) ||
		!checks["service:agent"] || checks["service:api"] || !checks["genai:chat"] {
		t.Errorf("report = %+v", rep)
	}
	if !strings.HasPrefix((*wheres)[0], "(Resource:service.name = 'agent' OR Resource:service.name = 'api')") {
		t.Errorf("searches = %q", *wheres)
	}
	// No chat span from agent, which calls an LLM: needs attention.
	srv2, _ := fakeSpanSearch(t, []map[string]any{traceSpan("api", "GET /")}, []string{"api"})
	if out, _, err := setupRun(t, srv2.URL, "", false, "setup", "verify", "-o", "json"); !errors.As(err, &st) || st.Code != 7 {
		t.Errorf("agent sent no chat span: %v\n%s", err, out)
	}
	// Flags still win over the record.
	if out, _, err := setupRun(t, srv.URL, "", false, "setup", "verify", "--service", "agent", "-o", "json"); err != nil || !strings.Contains(out, `"service": "agent"`) {
		t.Errorf("--service: %v\n%s", err, out)
	}
	// A setup without an LLM client: spans are enough, no GenAI checks.
	if err := writeLastSetup(lastSetup{Kind: instrument.KindCompose, Target: "/src/web/compose.yaml", Services: []string{"web", "db"}, AppliedAt: applied, Region: "eu"}); err != nil {
		t.Fatal(err)
	}
	srv, _ = fakeSpanSearch(t, []map[string]any{traceSpan("web", "GET /"), traceSpan("db", "SELECT")}, nil)
	out, _, err = setupRun(t, srv.URL, "", false, "setup", "verify", "-o", "json")
	if err != nil || strings.Contains(out, `"genai:`) {
		t.Errorf("traces only: %v\n%s", err, out)
	}
}

// --genai-service limits the GenAI checks to some of the --service
// services, implies --expect genai, and must name one of them.
func TestSetupVerifyGenAIService(t *testing.T) {
	t.Setenv("BRONTO_CONFIG_DIR", t.TempDir())
	srv, _ := fakeSpanSearch(t, []map[string]any{chatSpan("agent", "m"), traceSpan("web", "GET /")}, nil)
	out, _, err := setupRun(t, srv.URL, "", false, "setup", "verify", "--service", "agent,web", "--genai-service", "agent", "-o", "json")
	if err != nil {
		t.Fatalf("web needs no chat span: %v\n%s", err, out)
	}
	if !strings.Contains(out, `"genai:chat"`) || !strings.Contains(out, `"genai_services": [`) {
		t.Errorf("GenAI checks for agent:\n%s", out)
	}
	if _, _, err := setupRun(t, srv.URL, "", false, "setup", "verify", "--service", "web", "--genai-service", "agent"); codeOf(err) != "usage_invalid_flags" {
		t.Errorf("--genai-service outside --service: %v", err)
	}
}

func TestFinishWatchInterrupted(t *testing.T) {
	var b bytes.Buffer
	err := finishWatch(nil, nil, &plainUI{}, &b, lastSetup{}, time.Minute, instrument.WatchResult{Interrupted: true, Status: instrument.NoData}, 0)
	if err != nil || !strings.Contains(b.String(), "Stopped waiting. Check later with: bronto setup verify") {
		t.Errorf("%v: %q", err, b.String())
	}
}

func TestHumanDuration(t *testing.T) {
	for d, want := range map[time.Duration]string{10 * time.Minute: "10m", 90 * time.Second: "1m30s", time.Hour: "1h", 3 * time.Second: "3s"} {
		if got := humanDuration(d); got != want {
			t.Errorf("%s: %q", d, got)
		}
	}
}
