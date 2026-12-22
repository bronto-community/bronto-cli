package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bronto-community/bronto-cli/internal/instrument"
	"github.com/bronto-community/bronto-cli/internal/instrument/agent"
)

// fakeUIClock is a clock that moves only when told to (Sleep moves it
// too) and never ticks: tests redraw by hand.
type fakeUIClock struct {
	mu    sync.Mutex
	now   time.Time
	ticks chan time.Time // nil: never ticks
}

func newFakeUIClock() *fakeUIClock {
	return &fakeUIClock{now: time.Date(2026, 12, 15, 9, 0, 0, 0, time.UTC)}
}

func (c *fakeUIClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeUIClock) Sleep(d time.Duration) { c.advance(d) }

func (c *fakeUIClock) advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

func (c *fakeUIClock) Ticker(time.Duration) (<-chan time.Time, func()) { return c.ticks, func() {} }

// syncBuffer is a terminal's input: stdout and stderr both write to it.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

var (
	csiRe = regexp.MustCompile(`^\x1b\[([?0-9;]*)([@-~])`)
	oscRe = regexp.MustCompile(`^\x1b\][^\x1b\a]*(\x1b\\|\a)`)
)

// screen replays raw terminal output (the escapes the renderer uses)
// and returns the text on screen, and whether the cursor ends visible.
func screen(raw string) (string, bool) {
	lines := [][]rune{{}}
	row, col, visible := 0, 0, true
	grow := func() {
		for len(lines) <= row {
			lines = append(lines, []rune{})
		}
	}
	for i := 0; i < len(raw); {
		if raw[i] == '\x1b' {
			if m := csiRe.FindStringSubmatch(raw[i:]); m != nil {
				n, _ := strconv.Atoi(m[1])
				switch {
				case m[2] == "A":
					row = max(0, row-max(1, n))
				case m[2] == "J":
					grow()
					lines[row] = lines[row][:min(col, len(lines[row]))]
					lines = lines[:row+1]
				case m[1] == "?25" && m[2] == "l":
					visible = false
				case m[1] == "?25" && m[2] == "h":
					visible = true
				}
				i += len(m[0])
				continue
			}
			if m := oscRe.FindString(raw[i:]); m != "" {
				i += len(m)
				continue
			}
		}
		r := []rune(raw[i:])[0]
		i += len(string(r))
		switch r {
		case '\r':
			col = 0
		case '\n':
			row, col = row+1, 0
			grow()
		default:
			grow()
			for len(lines[row]) < col {
				lines[row] = append(lines[row], ' ')
			}
			if col < len(lines[row]) {
				lines[row][col] = r
			} else {
				lines[row] = append(lines[row], r)
			}
			col++
		}
	}
	out := make([]string, len(lines))
	for i, l := range lines {
		out[i] = strings.TrimRight(string(l), " ")
	}
	return strings.TrimRight(strings.Join(out, "\n"), "\n"), visible
}

func testAnimUI(width int) (*animUI, *syncBuffer, *fakeUIClock) {
	var term syncBuffer
	clk := newFakeUIClock()
	u := newAnimUI(&term, &term, mascotStyle{colors: mascotColors256}, clk, func() (int, int) { return width, 40 })
	return u, &term, clk
}

// frame redraws the live region at the clock's time, as a tick would.
func frame(u *animUI) {
	u.mu.Lock()
	u.redraw()
	u.mu.Unlock()
}

func TestAnimUIAgentRun(t *testing.T) {
	u, term, clk := testAnimUI(100)
	u.Intro(instrument.Target{Kind: instrument.KindApp, Location: "~/code/support-agent"})
	u.Start("Looking at what's there…", "")
	clk.advance(1500 * time.Millisecond)
	frame(u)
	if s, visible := screen(term.String()); !strings.HasSuffix(s, "Looking at what's there… · 0:01") || visible {
		t.Errorf("spinner frame (cursor visible %v):\n%s", visible, s)
	}
	u.Stop()

	w := t.TempDir()
	u.AgentStart(w, "plain")
	u.AgentEvent(agent.Event{Kind: agent.EventTool, Tool: "Read", Detail: filepath.Join(w, "agent.py")})
	if s, _ := screen(term.String()); !strings.Contains(s, "Claude Code is reading agent.py") || !strings.Contains(s, "█▀") {
		t.Errorf("agent frame:\n%s", s)
	}
	u.AgentEvent(agent.Event{Kind: agent.EventEdit, Tool: "Edit", Path: filepath.Join(w, "telemetry.py"), Created: true, Added: 38})
	u.AgentEvent(agent.Event{Kind: agent.EventEdit, Tool: "Edit", Path: filepath.Join(w, "agent.py"), Added: 4, Removed: 1})
	u.AgentEvent(agent.Event{Kind: agent.EventEdit, Tool: "Edit", Path: filepath.Join(w, "agent.py"), Added: 2, Removed: 0})
	u.AgentEvent(agent.Event{Kind: agent.EventEdit, Tool: "Edit", Path: filepath.Join(w, "telemetry.py"), Added: 1, Removed: 0})
	u.AgentEvent(agent.Event{Kind: agent.EventToolDone, Tool: "Edit"})
	if s, _ := screen(term.String()); !strings.Contains(s, "Claude Code is thinking · 2 files edited") || !strings.Contains(s, "+ telemetry.py (39 lines)") || !strings.Contains(s, "~ agent.py (+6 −1)") {
		t.Errorf("agent status after edits:\n%s", s)
	}
	u.Done("Claude Code finished")

	u.Waiting(term, "Waiting for GenAI calls… use your app (Ctrl-C to stop)", []string{"support-agent"})
	clk.advance(2 * time.Second)
	frame(u)
	if s, _ := screen(term.String()); !strings.Contains(s, "waiting for support-agent · 0:02") {
		t.Errorf("waiting frame:\n%s", s)
	}
	fetches := 0
	u.Arrival(term, instrument.Arrival{Service: "support-agent", Operation: "chat", Model: "claude-sonnet", InputTokens: 712, OutputTokens: 100, Duration: 1200 * time.Millisecond, TraceID: "t1"},
		13, func(id string) (*genaiTrace, error) { fetches++; return demoTrace(id) })
	u.Stop()
	u.Finish(term, "plain", "https://bronto.example/x", "bronto traces show t1")
	u.Close()

	s, visible := screen(term.String())
	if !visible {
		t.Error("the cursor must end visible")
	}
	if fetches != 1 {
		t.Errorf("trace fetched %d times, want once", fetches)
	}
	want := []string{
		" ▄███    bronto setup app · ~/code/support-agent",
		"  + telemetry.py (39 lines)\n  ~ agent.py (+6 −1)\n✔ Claude Code finished\nWaiting for GenAI calls… use your app (Ctrl-C to stop)\n",
		"  ✔ support-agent\n      invoke_agent support-agent",
		"      ├─ chat claude-sonnet          812 tokens  1.2 s\n      ├─ execute_tool lookup_order               42 ms\n      └─ chat claude-sonnet          985 tokens  1.1 s\n",
		"< Data is in Bronto! >",
		"✔ Data is in Bronto → Open in Bronto ↗\n  Next: bronto traces show t1",
	}
	for _, w := range want {
		if !strings.Contains(s, w) {
			t.Errorf("final screen lacks %q:\n%s", w, s)
		}
	}
	for _, gone := range []string{"Looking at", "is thinking", "waiting for"} {
		if strings.Contains(s, gone) {
			t.Errorf("live text %q left on screen:\n%s", gone, s)
		}
	}
	if !strings.Contains(term.String(), "\x1b]8;;https://bronto.example/x\x1b\\Open in Bronto ↗\x1b]8;;\x1b\\") {
		t.Error("the link isn't an OSC 8 hyperlink with a short label")
	}
}

// The ticker redraws while events arrive (run with -race).
func TestAnimUITicks(t *testing.T) {
	u, term, clk := testAnimUI(100)
	clk.ticks = make(chan time.Time)
	u.Start("Starting the stack…", "")
	for i := range 3 {
		clk.advance(uiTick)
		clk.ticks <- clk.Now()
		u.Note("✓ step %d\n", i)
	}
	u.Stop()
	u.Close()
	if s, visible := screen(term.String()); s != "✔ step 0\n✔ step 1\n✔ step 2" || !visible {
		t.Errorf("screen (cursor visible %v):\n%s", visible, s)
	}
}

// Ctrl-C mid-step: the flow returns, Close erases the spinner and shows
// the cursor.
func TestAnimUICloseRestoresCursor(t *testing.T) {
	u, term, _ := testAnimUI(100)
	u.Start("Starting the stack…", "")
	u.Close()
	s, visible := screen(term.String())
	if !visible || s != "" {
		t.Errorf("after Close: visible %v, screen %q", visible, s)
	}
	if !strings.HasSuffix(term.String(), ansiShowCursor) {
		t.Errorf("output doesn't end by showing the cursor: %q", term.String())
	}
	u.Close() // twice is fine
}

func TestAnimUINarrowHasNoMascot(t *testing.T) {
	u, term, _ := testAnimUI(50)
	u.Intro(instrument.Target{Kind: instrument.KindCluster, Location: "kind-dev"})
	u.Waiting(term, "Waiting for GenAI calls…", nil)
	u.Finish(term, "", "https://bronto.example/x", "")
	u.Close()
	s, _ := screen(term.String())
	if strings.ContainsAny(s, "█▀▄") {
		t.Errorf("mascot on a narrow terminal:\n%s", s)
	}
	if want := "bronto setup cluster · kind-dev\nWaiting for GenAI calls…\n✔ Data is in Bronto → Open in Bronto ↗"; s != want {
		t.Errorf("screen:\n%s\nwant:\n%s", s, want)
	}
}

// Child output passes through above the live region, a line at a time,
// with terminal controls escaped.
func TestAnimUIOutputPassesThrough(t *testing.T) {
	u, term, _ := testAnimUI(100)
	u.Start("Smoke run…", "")
	_, _ = u.Output().Write([]byte("one\ntw"))
	_, _ = u.Output().Write([]byte("o\x1b[2J\nthree"))
	u.Fail("smoke run")
	u.Close()
	s, _ := screen(term.String())
	if want := "  │ one\n  │ two\\x1b[2J\n  │ three\n✘ smoke run"; s != want {
		t.Errorf("screen:\n%s\nwant:\n%s", s, want)
	}
}

func TestAnimationAllowed(t *testing.T) {
	env := func(kv ...string) func(string) string {
		return func(k string) string {
			for i := 0; i+1 < len(kv); i += 2 {
				if kv[i] == k {
					return kv[i+1]
				}
			}
			return ""
		}
	}
	color := &App{Color: true}
	for name, tc := range map[string]struct {
		app  *App
		env  func(string) string
		want bool
	}{
		"color terminal":      {color, env("TERM", "xterm-256color"), true},
		"no color (NO_COLOR)": {&App{}, env("TERM", "xterm-256color"), false},
		"TERM=dumb":           {color, env("TERM", "dumb"), false},
		"opt-out":             {color, env("TERM", "xterm", animationOptOutEnv, "1"), false},
		"quiet":               {&App{Color: true, Quiet: true}, env("TERM", "xterm"), false},
		"--fields":            {&App{Color: true, FieldFilter: []string{"x"}}, env("TERM", "xterm"), false},
		"--debug":             {&App{Color: true, Debug: true}, env("TERM", "xterm"), false},
		"CI=true":             {color, env("TERM", "xterm", "CI", "true"), false},
		"CI=1":                {color, env("TERM", "xterm", "CI", "1"), false},
		"CI=false":            {color, env("TERM", "xterm", "CI", "false"), true},
		"CI=0":                {color, env("TERM", "xterm", "CI", "0"), true},
	} {
		if got := animationAllowed(tc.app, tc.env); got != tc.want {
			t.Errorf("%s: %v, want %v", name, got, tc.want)
		}
	}
	// Buffers (tests, pipes) are never animated.
	if useAnimation(&App{Color: true, Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}, StdoutIsTTY: true}, env("TERM", "xterm")) {
		t.Error("animated into a buffer")
	}
}

func TestBuildGenAITrace(t *testing.T) {
	span := func(id, parent, name, op string, start int64, attrs ...string) map[string]any {
		r := map[string]any{"Span:span_id": id, "Span:parent_span_id": parent, "Span:name": name, "Span:start_time_unix_nano": start, "Span:duration_nano": 1e6}
		if op != "" {
			r["Span:gen_ai.operation.name"] = op
		}
		for i := 0; i+1 < len(attrs); i += 2 {
			r[attrs[i]] = attrs[i+1]
		}
		return r
	}
	tr := buildGenAITrace([]map[string]any{
		span("http", "", "POST /chat", "", 0),
		span("agent", "http", "invoke_agent", "invoke_agent", 1, "Span:gen_ai.agent.name", "support"),
		span("tool", "agent", "execute_tool", "execute_tool", 5, "Span:gen_ai.tool.name", "lookup_order"),
		span("client", "agent", "POST api.anthropic.com", "", 2),
		span("chat", "client", "chat", "chat", 3, "Span:gen_ai.request.model", "claude-sonnet", "Span:gen_ai.usage.input_tokens", "700.0", "Span:gen_ai.usage.output_tokens", "112"),
		span("orphan", "missing", "chat gpt-5", "chat", 9),
	})
	var got []string
	for _, r := range tr.rows {
		got = append(got, r.prefix+r.label+" "+strconv.Itoa(r.tokens))
	}
	want := []string{"invoke_agent support 0", "├─ chat claude-sonnet 812", "└─ execute_tool lookup_order 0", "chat gpt-5 0"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("rows:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if buildGenAITrace([]map[string]any{span("http", "", "GET /", "", 0)}) != nil {
		t.Error("a trace without GenAI spans gives a tree")
	}
	var many []map[string]any
	for i := range 11 {
		many = append(many, span(strconv.Itoa(i), "", "chat", "chat", int64(i)))
	}
	if tr := buildGenAITrace(many); len(tr.rows) != maxTraceRows || tr.more != 3 || !strings.Contains(strings.Join(tr.render(1), "\n"), "… 3 more GenAI spans") {
		t.Errorf("cap: %d rows, %d more", len(tr.rows), tr.more)
	}
}

func TestTraceRevealCountsUp(t *testing.T) {
	tr, _ := demoTrace("")
	start := time.Now()
	r := traceReveal{tr: tr, start: start}
	if got := r.lines(start); len(got) != 1 {
		t.Errorf("at the start: %d rows", len(got))
	}
	mid := strings.Join(r.lines(start.Add(time.Duration(len(tr.rows))*revealRowStep+revealCountUp/2)), "\n")
	if !strings.Contains(mid, "406 tokens") {
		t.Errorf("halfway, tokens aren't at half:\n%s", mid)
	}
	end := strings.Join(r.lines(start.Add(tr.revealTime())), "\n")
	if end != strings.Join(tr.render(1), "\n") {
		t.Errorf("at the end:\n%s", end)
	}
}

var sgrRe = regexp.MustCompile(`\x1b\[[0-9;]*m`)

// Styling adds color only: the words stay the plain renderer's.
func TestStylingKeepsTheText(t *testing.T) {
	text := "Plan: x → Bronto (eu)\n  modify  a.yml  b\n  create  c  d\n  key     k\n  ! careful\n       $ docker compose up -d\n✓ done\n  ✗ api  no GenAI call yet\n  Message content off · baseline tier"
	styled := styleNotice(stylePlan(text))
	if styled == text {
		t.Error("nothing styled")
	}
	plain := strings.NewReplacer("✔", "✓", "✘", "✗").Replace(sgrRe.ReplaceAllString(styled, ""))
	if plain != text {
		t.Errorf("styling changed the text:\n%s", plain)
	}
}

func TestFitWidth(t *testing.T) {
	s := "\x1b[33m⠋\x1b[0m waiting for agent"
	if got := sgrRe.ReplaceAllString(fitWidth(s, 9), ""); got != "⠋ waiting" {
		t.Errorf("fitWidth = %q", got)
	}
	if got := fitWidth("short", 9); got != "short" {
		t.Errorf("fitWidth = %q", got)
	}
	link := osc8("https://x", "https://x")
	if got := fitWidth(link, 40); got != link {
		t.Errorf("an OSC 8 link counts only its text: %q", got)
	}
}

func TestMiniMascotPoses(t *testing.T) {
	if got := mirrorMini(mascotMini); strings.Join(got, "|") != "▀█    | ███▄ | ▀ ▀ ▀" {
		t.Errorf("mirror = %q", got)
	}
	for n := range 60 {
		x, pose := pacePose(n, 24)
		if x < 0 || x > 24-miniWidth || len(pose) != 3 {
			t.Fatalf("pace %d: x %d", n, x)
		}
	}
}

// The demo replays through both renderers (no pauses: the fake clock).
func TestSetupDemo(t *testing.T) {
	for _, flow := range []string{"app", "compose"} {
		t.Run(flow+" plain", func(t *testing.T) {
			var out, errOut bytes.Buffer
			app := &App{Stdout: &out, Stderr: &errOut}
			d := setupDemo{app: app, ui: &plainUI{app: app}, sleep: func(time.Duration) {}}
			if flow == "app" {
				d.appFlow()
			} else {
				d.composeFlow()
			}
			if all := out.String() + errOut.String(); !strings.Contains(all, demoLink) || strings.Contains(all, "\x1b") {
				t.Errorf("plain demo:\n%s", all)
			}
		})
		t.Run(flow+" animated", func(t *testing.T) {
			u, term, clk := testAnimUI(100)
			app := &App{Stdout: term, Stderr: term}
			animateFor(app, u)
			d := setupDemo{app: app, ui: u, sleep: clk.Sleep}
			if flow == "app" {
				d.appFlow()
			} else {
				d.composeFlow()
			}
			u.Close()
			s, visible := screen(term.String())
			if !visible || !strings.Contains(s, "✔ Data is in Bronto → Open in Bronto ↗") || !strings.Contains(s, "└─ chat claude-sonnet          985 tokens") {
				t.Errorf("animated demo (cursor visible %v):\n%s", visible, s)
			}
		})
	}
}

// Notices go through the animated renderer, so they land above its live
// region; the plain renderer leaves Notef alone.
func TestNotefHook(t *testing.T) {
	u, term, _ := testAnimUI(100)
	app := &App{Stderr: term}
	animateFor(app, u)
	u.Start("Writing the files…", "")
	app.Notef("✓ %s created\n", "a.yaml")
	u.Stop()
	if s, _ := screen(term.String()); s != "✔ a.yaml created" {
		t.Errorf("screen %q", s)
	}
	var b bytes.Buffer
	(&App{Stderr: &b}).Notef("✓ x\n")
	if b.String() != "✓ x\n" {
		t.Errorf("plain Notef = %q", b.String())
	}
}

// The animated renderer wired into setup compose: styled notices, one
// trace search per service, the tree and the finale; the plain output's
// facts are all there.
func TestSetupComposeAnimated(t *testing.T) {
	fakeDocker(t)
	t.Setenv(instrument.IngestKeyEnv, "k")
	clk := newFakeUIClock()
	old := newSetupUI
	t.Cleanup(func() { newSetupUI = old })
	newSetupUI = func(app *App) setupUI {
		return animateFor(app, newAnimUI(app.Stdout, app.Stderr, mascotStyle{colors: mascotColors256}, clk, func() (int, int) { return 100, 0 }))
	}
	agentRow, apiRow := chatSpan("agent", "claude-sonnet-5-5"), chatSpan("api", "gpt-5-mini")
	agentRow["Span:trace_id"], agentRow["Span:span_id"] = "trace-agent", "s1"
	apiRow["Span:trace_id"], apiRow["Span:span_id"] = "trace-api", "s2"
	var wheres []string
	rows := []map[string]any{agentRow, apiRow, traceSpan("redis", "SET")}
	srv := newFakeKeys(t, spanSearchHandler(t, &rows, nil, &wheres)).server(t)
	out, notes, err := setupRun(t, srv.URL, "y\n\n", true, "setup", "compose", composeCopy(t), "--tier", "baseline", "--key-from-env")
	if err != nil {
		t.Fatalf("%v\n%s\n%s", err, out, notes)
	}
	o, _ := screen(out)
	n, _ := screen(notes)
	for _, want := range []string{"Plan: OBI sidecar for agent, api, redis + collector → Bronto (eu)", "  ✔ agent\n      chat claude-sonnet-5-5",
		"      chat claude-sonnet-5-5", "< Data is in Bronto! >", "✔ Data is in Bronto → Open in Bronto ↗", "Next: bronto traces show trace-agent"} {
		if !strings.Contains(o, want) {
			t.Errorf("stdout lacks %q:\n%s", want, o)
		}
	}
	for _, want := range []string{"bronto setup compose · ", "✔ agent  anthropic · OBI · no code changes", "✔ stack started"} {
		if !strings.Contains(n, want) {
			t.Errorf("stderr lacks %q:\n%s", want, n)
		}
	}
	traceSearches := 0
	for _, w := range wheres {
		if strings.HasPrefix(w, "Span:trace_id = ") {
			traceSearches++
		}
	}
	if traceSearches != 2 || len(wheres) != 4 {
		t.Errorf("searches = %q: want one watch poll per kind and one trace per GenAI service", wheres)
	}
	if all := out + notes; strings.Count(all, ansiHideCursor) != strings.Count(all, ansiShowCursor) || strings.Count(all, ansiHideCursor) == 0 {
		t.Error("the cursor isn't restored after every live region")
	}
}

// The animated renderer wired into setup app --agent: the agent's edits
// as they land, the smoke run, the wait and the finale.
func TestSetupAppAgentAnimated(t *testing.T) {
	fakeDocker(t)
	dir := appCopy(t)
	t.Setenv(instrument.IngestKeyEnv, "k")
	clk := newFakeUIClock()
	oldUI, oldAgent := newSetupUI, runAgent
	t.Cleanup(func() { newSetupUI, runAgent = oldUI, oldAgent })
	newSetupUI = func(app *App) setupUI {
		return animateFor(app, newAnimUI(app.Stdout, app.Stderr, mascotStyle{colors: mascotColors256}, clk, func() (int, int) { return 100, 0 }))
	}
	runAgent = func(_ context.Context, o agent.ClaudeOptions, _ string, progress, _ io.Writer) (agent.Result, error) {
		_, _ = fmt.Fprintln(progress, "  agent: tries Edit telemetry.py") // discarded: the live view shows it
		o.OnEvent(agent.Event{Kind: agent.EventTool, Tool: "Edit", Detail: filepath.Join(o.Dir, "telemetry.py")})
		if err := os.WriteFile(filepath.Join(o.Dir, "telemetry.py"), []byte("a\nb\nc\n"), 0o600); err != nil {
			return agent.Result{}, err
		}
		o.OnEvent(agent.Event{Kind: agent.EventEdit, Tool: "Edit", Path: filepath.Join(o.Dir, "telemetry.py"), Created: true, Added: 3})
		return agent.Result{Subtype: "success", Turns: 4, Wall: 42 * time.Second}, nil
	}
	srv, _ := fakeSpanSearch(t, []map[string]any{chatSpan("app-pydantic", "claude-sonnet-5-5")}, []string{"app-pydantic"})
	out, notes, err := setupRun(t, srv.URL, "y\n", true, "setup", "app", dir, "--agent", "claude", "--smoke", "echo hello from the app", "--wait", "1m")
	if err != nil {
		t.Fatalf("%v\n%s\n%s", err, out, notes)
	}
	n, _ := screen(notes)
	for _, want := range []string{"  ✔ app-pydantic  python · pydantic-ai · anthropic · full tier · code", "  + telemetry.py (3 lines)\n✔ Claude Code finished · 4 turns · 42s · $0.00",
		"  │ hello from the app\n✔ smoke run ok", "  ✔ app-pydantic  chat claude-sonnet-5-5      812 tokens  1.2 s"} {
		if !strings.Contains(n, want) {
			t.Errorf("stderr lacks %q:\n%s", want, n)
		}
	}
	if strings.Contains(n, "agent: tries") {
		t.Errorf("progress lines under the live view:\n%s", n)
	}
	o, _ := screen(out)
	if strings.Contains(o, "Open in Bronto:") || !strings.Contains(o, "✔ Data is in Bronto → Open in Bronto ↗") || !strings.Contains(o, "Smoke run: ok") {
		t.Errorf("stdout:\n%s", o)
	}
}

func TestArrivalHeaderReplacesRowAndRetriesMissingRoot(t *testing.T) {
	u, term, _ := testAnimUI(100)
	a := instrument.Arrival{Service: "support-agent", Operation: "chat", Model: "claude-sonnet", InputTokens: 712, OutputTokens: 100, Duration: 1200 * time.Millisecond, TraceID: "t1"}
	span := func(id, parent, op string) map[string]any {
		return map[string]any{"Span:span_id": id, "Span:parent_span_id": parent, "Span:name": op, "Span:gen_ai.operation.name": op}
	}
	calls := 0
	u.Arrival(term, a, 13, func(string) (*genaiTrace, error) {
		calls++
		if calls == 1 { // the root isn't searchable yet
			return buildGenAITrace([]map[string]any{span("b", "a", "chat")}), nil
		}
		return buildGenAITrace([]map[string]any{span("a", "", "invoke_agent"), span("b", "a", "chat")}), nil
	})
	u.Stop()
	s, _ := screen(term.String())
	if calls != 2 {
		t.Errorf("fetched %d times, want 2", calls)
	}
	if strings.Contains(s, "tokens") && strings.Contains(s, "chat claude-sonnet  ") || !strings.Contains(s, "  ✔ support-agent\n      invoke_agent") {
		t.Errorf("want a header and the full tree:\n%s", s)
	}

	// Still no root after the retry: render what is there, no third fetch.
	u, term, _ = testAnimUI(100)
	calls = 0
	u.Arrival(term, a, 13, func(string) (*genaiTrace, error) {
		calls++
		return buildGenAITrace([]map[string]any{span("b", "a", "chat")}), nil
	})
	u.Stop()
	if s, _ = screen(term.String()); calls != 2 || !strings.Contains(s, "✔ support-agent\n") || !strings.Contains(s, "chat") {
		t.Errorf("calls %d:\n%s", calls, s)
	}

	// A complete trace is fetched once; a failed fetch keeps the arrival row.
	u, term, _ = testAnimUI(100)
	calls = 0
	u.Arrival(term, a, 13, func(string) (*genaiTrace, error) { calls++; return demoTrace("") })
	u.Stop()
	if calls != 1 {
		t.Errorf("complete trace fetched %d times", calls)
	}
	u, term, _ = testAnimUI(100)
	u.Arrival(term, a, 13, func(string) (*genaiTrace, error) { return nil, errors.New("boom") })
	u.Stop()
	if s, _ = screen(term.String()); !strings.Contains(s, "✔ support-agent  chat claude-sonnet") {
		t.Errorf("arrival row missing after a failed fetch:\n%s", s)
	}
}

func TestCommitLines(t *testing.T) {
	head, hint, ok := commitLines(appCommit{Repo: "r", Branch: "bronto/x", Base: "main", Commit: "0123456789abcdef"})
	if !ok || head != "Committed on bronto/x (0123456789ab)" || hint != "  review: git diff main...bronto/x · undo: bronto setup app --undo" {
		t.Errorf("%q %q %v", head, hint, ok)
	}
	if _, _, ok := commitLines(appCommit{Repo: "r", Err: "x"}); ok {
		t.Error("a failed commit has no lines")
	}
}

func TestFitWidthCountsCells(t *testing.T) {
	for _, tc := range []struct {
		in   string
		n    int
		want string
	}{
		{"日本語のテキスト", 5, "日本"},                          // wide characters take two cells
		{"日本語", 6, "日本語"},                              // exactly fits
		{"ab😀cd", 3, "ab"},                             // an emoji that doesn't fit is dropped whole
		{"ab😀cd", 4, "ab😀"},                            //
		{"e\u0301e\u0301e\u0301", 2, "e\u0301e\u0301"}, // combining marks take none
		{"a\u200db", 2, "a\u200db"},                    // zero-width joiner
	} {
		if got := sgrRe.ReplaceAllString(fitWidth(tc.in, tc.n), ""); got != tc.want {
			t.Errorf("fitWidth(%q, %d) = %q, want %q", tc.in, tc.n, got, tc.want)
		}
	}
}

// A live region taller than the screen is cut to its last height-1 lines,
// so every line can be erased again.
func TestAnimUILiveRegionFitsTheScreen(t *testing.T) {
	var term syncBuffer
	u := newAnimUI(&term, &term, mascotStyle{colors: mascotColors256}, newFakeUIClock(), func() (int, int) { return 100, 4 })
	u.mu.Lock()
	u.setLive(&term, func(time.Time, int) []string { return []string{"1", "2", "3", "4", "5"} })
	drawn := u.drawn
	u.mu.Unlock()
	if drawn != 3 {
		t.Errorf("drew %d lines on a 4-line screen, want 3", drawn)
	}
	u.Close()
	if s, _ := screen(term.String()); s != "" {
		t.Errorf("not erased:\n%s", s)
	}
	// Height unknown: no cap.
	u2 := newAnimUI(&term, &term, mascotStyle{colors: mascotColors256}, newFakeUIClock(), func() (int, int) { return 100, 0 })
	u2.mu.Lock()
	u2.setLive(&term, func(time.Time, int) []string { return []string{"1", "2", "3", "4", "5"} })
	drawn = u2.drawn
	u2.mu.Unlock()
	u2.Close()
	if drawn != 5 {
		t.Errorf("unknown height: drew %d lines, want 5", drawn)
	}
}

// A panic while drawing must not leave mu locked (the deferred Close would
// deadlock) and must restore the cursor.
func TestAnimUIPanicLeavesNoLockAndShowsCursor(t *testing.T) {
	u, term, clk := testAnimUI(100)
	clk.ticks = make(chan time.Time, 1)
	// Set the live region up by hand: setLive would also start its own
	// ticker goroutine, which could take the tick below and panic outside
	// this test's recover.
	u.mu.Lock()
	u.live, u.liveW = func(time.Time, int) []string { panic("boom") }, term
	u.hidden = true
	u.mu.Unlock()
	quit := make(chan struct{})
	clk.ticks <- clk.Now()
	var recovered any
	func() {
		defer func() { recovered = recover() }()
		u.tick(quit)
	}()
	if recovered != "boom" {
		t.Fatalf("recovered %v, want the panic re-raised", recovered)
	}
	if !strings.HasSuffix(term.String(), ansiShowCursor) {
		t.Errorf("cursor not restored: %q", term.String())
	}
	done := make(chan struct{})
	go func() { u.Close(); close(done) }()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Close deadlocked: mu left locked")
	}
}

func TestAnimUILockedReleasesOnPanic(t *testing.T) {
	u, _, _ := testAnimUI(100)
	func() {
		defer func() { _ = recover() }()
		u.locked(func() { panic("x") })
	}()
	if !u.mu.TryLock() {
		t.Fatal("mu still locked after a panic")
	}
	u.mu.Unlock()
}

// Cancelling the context cuts the animation's pauses short.
func TestAnimUISleepEndsWithContext(t *testing.T) {
	u, _, clk := testAnimUI(100)
	ctx, cancel := context.WithCancel(context.Background())
	u.bindContext(ctx)
	start := clk.Now()
	u.sleep(time.Second)
	if clk.Now().Sub(start) != time.Second {
		t.Errorf("a live context should sleep")
	}
	cancel()
	u.sleep(time.Hour)
	if clk.Now().Sub(start) != time.Second {
		t.Errorf("slept after cancel")
	}
	// The real clock returns at once on cancel.
	u2 := newAnimUI(io.Discard, io.Discard, mascotStyle{}, realUIClock{}, func() (int, int) { return 100, 0 })
	ctx2, cancel2 := context.WithCancel(context.Background())
	u2.bindContext(ctx2)
	time.AfterFunc(20*time.Millisecond, cancel2)
	t0 := time.Now()
	u2.sleep(time.Hour)
	if time.Since(t0) > 5*time.Second {
		t.Errorf("sleep ignored the context")
	}
}

func TestSleepCtxAndDemoCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	t0 := time.Now()
	sleepCtx(ctx, time.Hour)
	if time.Since(t0) > 5*time.Second {
		t.Error("sleepCtx ignored a cancelled context")
	}
}

func TestSetupDemoBadFlowIsUsageError(t *testing.T) {
	_, _, err := runCLI(t, "setup", "demo", "--flow", "nope", "--plain")
	_ = wantCLIErr(t, err, "usage_invalid_flags", 2)
}

func TestArrivalLineSanitisesLabels(t *testing.T) {
	got := arrivalLine(instrument.Arrival{Service: "svc\x1b[2J", Operation: "chat", Model: "m\x07"}, 3)
	if strings.ContainsAny(got, "\x1b\x07") {
		t.Errorf("control characters survive: %q", got)
	}
	// A span that isn't a GenAI call: its name, sanitised too.
	if got := arrivalLine(instrument.Arrival{Service: "web", Span: "GET /\x1b[2J", Duration: 35 * time.Millisecond}, 3); got != `  ✓ web  span GET /\x1b[2J   35 ms` {
		t.Errorf("span line = %q", got)
	}
}

// Warnings raised while the App is built go through its notes sink.
func TestNoticeWriterUsesNotes(t *testing.T) {
	var direct bytes.Buffer
	var app *App
	nw := &noticeWriter{w: &direct, app: &app}
	_, _ = nw.Write([]byte("early\n"))
	u, term, _ := testAnimUI(100)
	app = &App{Stderr: term}
	animateFor(app, u)
	_, _ = nw.Write([]byte("Warning: later\n"))
	if direct.String() != "early\n" || !strings.Contains(term.String(), "Warning: later") {
		t.Errorf("direct %q, term %q", direct.String(), term.String())
	}
}

// A smoke command that leaves a background process holding its output
// open must not hang setup.
func TestRunSmokeDoesNotWaitForBackgroundProcess(t *testing.T) {
	dir := t.TempDir()
	var out bytes.Buffer
	pr, pw := io.Pipe() // not an *os.File, like the animated renderer's writer
	go func() { _, _ = io.Copy(&out, pr) }()
	defer func() { _ = pw.Close() }()
	t0 := time.Now()
	if err := runSmoke(context.Background(), dir, "sleep 30 & echo started", os.Environ(), time.Minute, pw); err != nil {
		t.Fatal(err)
	}
	if d := time.Since(t0); d > 15*time.Second {
		t.Errorf("runSmoke took %s", d)
	}
}

func TestAnimUIEditsOneLinePerFile(t *testing.T) {
	u, term, _ := testAnimUI(100)
	w := t.TempDir()
	u.AgentStart(w, "plain")
	for _, e := range []agent.Event{
		{Path: filepath.Join(w, "main.py"), Added: 6, Removed: 2},
		{Path: filepath.Join(w, "other.py"), Added: 1},
		{Path: filepath.Join(w, "main.py"), Added: 2},
	} {
		e.Kind, e.Tool = agent.EventEdit, "Edit"
		u.AgentEvent(e)
	}
	u.Done("Claude Code finished")
	s, _ := screen(term.String())
	if strings.Count(s, "main.py") != 1 || !strings.Contains(s, "~ main.py (+8 −2)\n  ~ other.py (+1 −0)\n✔ Claude Code finished") {
		t.Errorf("edit lines:\n%s", s)
	}
}

func TestAgentSummaryLines(t *testing.T) {
	md := "Done with **pydantic-ai** and `code`.\n\n**Changes:**\n- `a.py`: one __two__\n* second item that is long enough to wrap around the narrow terminal width we use here\n## Heading\n"
	got := strings.Join(agentSummaryLines(md, 40, 12), "\n")
	plain := regexp.MustCompile("\x1b\\[[0-9;]*m").ReplaceAllString(got, "")
	for _, bad := range []string{"**", "__", "`", "##", "- ", "* "} {
		if strings.Contains(plain, bad) {
			t.Errorf("%q left in:\n%s", bad, plain)
		}
	}
	for _, want := range []string{"  Done with pydantic-ai and code.", "  Changes:", "  • a.py: one two", "  • second item", "    ", "  Heading"} {
		if !strings.Contains(plain, want) {
			t.Errorf("missing %q in:\n%s", want, plain)
		}
	}
	for _, l := range strings.Split(plain, "\n") {
		if len([]rune(l)) > 40 {
			t.Errorf("line over width: %q", l)
		}
	}
	if !strings.Contains(got, sgrBold+"pydantic-ai") {
		t.Errorf("emphasis not bold: %q", got)
	}

	long := strings.Repeat("- item\n", 20)
	lines := agentSummaryLines(long, 80, 12)
	if len(lines) != 12 || !strings.Contains(lines[11], "… 9 more lines") {
		t.Errorf("cap: %d lines, last %q", len(lines), lines[len(lines)-1])
	}
}
