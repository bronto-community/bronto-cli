package cli

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/bronto-community/bronto-cli/internal/instrument"
	"github.com/bronto-community/bronto-cli/internal/instrument/agent"
	"github.com/bronto-community/bronto-cli/internal/termsafe"
	"golang.org/x/term"
	"golang.org/x/text/width"
)

// The animated renderer draws inline, in the normal scrollback: finished
// lines are printed once and stay; below them a small live region (a
// spinner, the thinking or pacing mascot, a trace building up) is redrawn
// in place on every tick, and erased before the next finished line. The
// cursor is hidden only while a live region is up.

// SGR styles.
const (
	sgrBold   = "\x1b[1m"
	sgrDim    = "\x1b[2m"
	sgrRed    = "\x1b[31m"
	sgrGreen  = "\x1b[32m"
	sgrYellow = "\x1b[33m"
	sgrCyan   = "\x1b[36m"
)

func paint(sgr, s string) string {
	if s == "" {
		return s
	}
	return sgr + s + mascotReset
}

// osc8 is text as a terminal hyperlink to url.
func osc8(url, text string) string {
	return "\x1b]8;;" + url + "\x1b\\" + text + "\x1b]8;;\x1b\\"
}

// Animation timing.
var (
	uiTick        = 80 * time.Millisecond  // redraw interval
	detectStagger = 60 * time.Millisecond  // between detected rows, at most
	revealRowStep = 90 * time.Millisecond  // between trace rows
	revealCountUp = 600 * time.Millisecond // tokens counting up
	celebrateStep = 110 * time.Millisecond // per hop frame
	// traceRootRetry is the wait before fetching a trace again when its
	// root span isn't searchable yet. Tests set it to 0.
	traceRootRetry = 3 * time.Second
)

// narrowWidth: below it, no mascot beside the text.
const narrowWidth = 60

var spinnerGlyphs = []rune("⠋⠙⠹⠸⠼⠴⠦⠧⠇⠏")

// uiClock is the animation's time source; tests pass a fake.
type uiClock interface {
	Now() time.Time
	Sleep(d time.Duration)
	// Ticker ticks every d until stop is called.
	Ticker(d time.Duration) (ticks <-chan time.Time, stop func())
}

type realUIClock struct{}

func (realUIClock) Now() time.Time        { return time.Now() }
func (realUIClock) Sleep(d time.Duration) { time.Sleep(d) }

// SleepCtx is Sleep that ends early when ctx does.
func (realUIClock) SleepCtx(ctx context.Context, d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
	case <-ctx.Done():
	}
}
func (realUIClock) Ticker(d time.Duration) (<-chan time.Time, func()) {
	t := time.NewTicker(d)
	return t.C, t.Stop
}

// terminalWidth is the terminal's size (0, 0 when unknown).
func terminalWidth() (int, int) {
	w, h, err := term.GetSize(int(os.Stdout.Fd()))
	if err != nil {
		return 0, 0
	}
	return w, h
}

// liveFunc draws the live region at a moment, for a terminal width wide.
type liveFunc func(now time.Time, width int) []string

type animUI struct {
	mu             sync.Mutex
	stdout, stderr io.Writer
	st             mascotStyle
	clk            uiClock
	size           func() (int, int)
	ctx            context.Context // ends the animation's pauses; nil: never

	live   liveFunc
	liveW  io.Writer
	drawn  int // lines of the live region on screen
	hidden bool
	quit   chan struct{} // closes to stop the ticker goroutine

	step      string // the step's label
	stepStart time.Time

	agentDir, agentStatus string
	agentStart            time.Time
	agentEdits            []agentEdit // one per file, in first-edit order; kept live until the agent ends

	waitLeft  []string
	waitAny   bool // waiting for any service, not named ones
	waitStart time.Time
	reveal    *traceReveal

	out *liveWriter
}

func newAnimUI(stdout, stderr io.Writer, st mascotStyle, clk uiClock, size func() (int, int)) *animUI {
	u := &animUI{stdout: stdout, stderr: stderr, st: st, clk: clk, size: size}
	u.out = &liveWriter{u: u, w: stderr}
	return u
}

func (u *animUI) Animated() bool { return true }

// bindContext makes the animation's pauses end when ctx does (Ctrl-C).
func (u *animUI) bindContext(ctx context.Context) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.ctx = ctx
}

// sleep pauses for d, or less when the bound context ends. Callers don't
// hold mu.
func (u *animUI) sleep(d time.Duration) {
	u.mu.Lock()
	ctx := u.ctx
	u.mu.Unlock()
	if ctx == nil {
		u.clk.Sleep(d)
		return
	}
	if ctx.Err() != nil {
		return
	}
	if c, ok := u.clk.(interface {
		SleepCtx(context.Context, time.Duration)
	}); ok {
		c.SleepCtx(ctx, d)
		return
	}
	u.clk.Sleep(d)
}

// width is the terminal width, 80 when unknown.
func (u *animUI) width() int {
	if w, _ := u.size(); w > 0 {
		return w
	}
	return 80
}

func (u *animUI) wide() bool { return u.width() >= narrowWidth }

// --- the live region; callers hold mu ---

// erase removes the live region from the screen, leaving the cursor
// where its first line was.
func (u *animUI) erase() {
	if u.drawn == 0 {
		return
	}
	seq := "\r"
	if u.drawn > 1 {
		seq += fmt.Sprintf("\x1b[%dA", u.drawn-1)
	}
	_, _ = io.WriteString(u.liveW, seq+"\x1b[J")
	u.drawn = 0
}

// draw draws the live region. Lines are cut to the terminal width so none
// wraps (a wrapped line would throw off the next erase).
func (u *animUI) draw() {
	if u.live == nil {
		return
	}
	w := u.width()
	lines := u.live(u.clk.Now(), w)
	// A live region taller than the screen can't be erased (the lines
	// that scrolled off stay): show its last lines only.
	if _, h := u.size(); h > 1 && len(lines) > h-1 {
		lines = lines[len(lines)-(h-1):]
	}
	for i, l := range lines {
		lines[i] = fitWidth(l, w-1)
	}
	if len(lines) == 0 {
		return
	}
	_, _ = io.WriteString(u.liveW, strings.Join(lines, "\n"))
	u.drawn = len(lines)
}

func (u *animUI) redraw() {
	u.erase()
	u.draw()
}

// setLive shows f as the live region on w and keeps it animating.
func (u *animUI) setLive(w io.Writer, f liveFunc) {
	u.flushEdits()
	u.erase()
	u.live, u.liveW = f, w
	if !u.hidden {
		_, _ = io.WriteString(w, ansiHideCursor)
		u.hidden = true
	}
	u.draw()
	if u.quit == nil {
		u.quit = make(chan struct{})
		go u.tick(u.quit)
	}
}

// clearLive removes the live region and shows the cursor again.
func (u *animUI) clearLive() {
	u.out.flush()
	u.flushEdits()
	u.erase()
	u.live = nil
	if u.quit != nil {
		close(u.quit)
		u.quit = nil
	}
	if u.hidden {
		_, _ = io.WriteString(u.liveW, ansiShowCursor)
		u.hidden = false
	}
}

// tick redraws the live region on every tick until quit closes.
func (u *animUI) tick(quit chan struct{}) {
	ticks, stop := u.clk.Ticker(uiTick)
	defer stop()
	defer func() {
		// A panic here would kill the process with the cursor hidden.
		if r := recover(); r != nil {
			_, _ = io.WriteString(u.stderr, ansiShowCursor)
			panic(r)
		}
	}()
	for {
		select {
		case <-quit:
			return
		case <-ticks:
		}
		stopped := false
		u.locked(func() {
			select {
			case <-quit:
				stopped = true
			default:
				u.redraw()
			}
		})
		if stopped {
			return
		}
	}
}

// print writes finished text to w above the live region. Text without a
// final newline (a prompt) is written as is when nothing is live.
func (u *animUI) print(w io.Writer, text string) {
	u.erase()
	if u.live != nil && !strings.HasSuffix(text, "\n") {
		text += "\n"
	}
	_, _ = io.WriteString(w, text)
	u.draw()
}

// --- events ---

func (u *animUI) Intro(t instrument.Target) {
	u.mu.Lock()
	defer u.mu.Unlock()
	where := t.Location
	switch {
	case t.Kind == instrument.KindCluster && where == "":
		where = "the current context"
	case t.Kind != instrument.KindCluster && !strings.HasPrefix(where, "~"):
		if abs, err := filepath.Abs(where); err == nil {
			where = tildePath(abs)
		}
	}
	title := paint(sgrBold, "bronto setup "+string(t.Kind)) + paint(sgrDim, " · ") + termsafe.Line(where)
	tagline := paint(sgrDim, "GenAI telemetry → Bronto")
	if !u.wide() {
		u.print(u.stderr, title+"\n")
		return
	}
	art := paintMini(mascotMini, u.st)
	u.print(u.stderr, art[0]+"\n"+art[1]+"   "+title+"\n"+art[2]+"   "+tagline+"\n\n")
}

func (u *animUI) Detected(p instrument.Plan) {
	rows := detectRows(p)
	if len(rows) == 0 {
		return
	}
	gap := detectStagger
	if n := time.Duration(len(rows)); n*gap > 500*time.Millisecond {
		gap = 500 * time.Millisecond / n
	}
	for i, line := range renderDetectRows(rows) {
		if i > 0 {
			u.sleep(gap)
		}
		u.locked(func() { u.print(u.stderr, line+"\n") })
	}
}

func (u *animUI) Style(text string) string { return styleNotice(stylePlan(text)) }

// AgentSummary is the agent's closing summary, its Markdown rendered for
// the terminal and cut to a few lines. The full text is in the --json
// output only, so the cut says how many lines it left out.
func (u *animUI) AgentSummary(md string) string {
	return strings.Join(agentSummaryLines(md, u.width(), summaryMaxLines), "\n")
}

func (u *animUI) Note(format string, args ...any) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.print(u.stderr, styleNotice(fmt.Sprintf(format, args...)))
}

func (u *animUI) Start(label, _ string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.step, u.stepStart = label, u.clk.Now()
	u.setLive(u.stderr, u.spinnerLive)
}

func (u *animUI) spinnerLive(now time.Time, _ int) []string {
	return []string{spinner(now.Sub(u.stepStart)) + " " + u.step + elapsedText(now.Sub(u.stepStart))}
}

func (u *animUI) Done(label string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.clearLive()
	u.print(u.stderr, paint(sgrGreen, "✔ ")+label+"\n")
}

func (u *animUI) Fail(label string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.clearLive()
	u.print(u.stderr, paint(sgrRed, "✘ ")+label+"\n")
}

func (u *animUI) Stop() {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.clearLive()
}

func (u *animUI) Output() io.Writer { return u.out }

// AgentStart shows the agent at work in dir until Fail or Stop.
func (u *animUI) AgentStart(dir, _ string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.agentDir, u.agentStatus, u.agentStart, u.agentEdits = dir, "is starting", u.clk.Now(), nil
	u.setLive(u.stderr, u.agentLive)
}

func (u *animUI) agentLive(now time.Time, width int) []string {
	el := now.Sub(u.agentStart)
	edits := ""
	if n := len(u.agentEdits); n > 0 {
		edits = fmt.Sprintf(" · %d %s edited", n, plural(n, "file", "files"))
	}
	status := spinner(el) + " " + paint(sgrBold, "Claude Code") + " " + u.agentStatus + paint(sgrDim, edits) + elapsedText(el)
	// The edit list stays live, one line per file with its counts summed,
	// and goes to the scrollback when the agent ends.
	var lines []string
	shown := u.agentEdits
	if len(shown) > liveEditLines {
		lines = append(lines, paint(sgrDim, fmt.Sprintf("  … %d more", len(shown)-liveEditLines)))
		shown = shown[len(shown)-liveEditLines:]
	}
	for _, e := range shown {
		lines = append(lines, e.line())
	}
	if width < narrowWidth {
		return append(lines, status)
	}
	art := paintMini(miniThinking(int(el/uiTick)), u.st)
	return append(lines, art[0], art[1]+"   "+status, art[2])
}

// liveEditLines is how many edited files the live region lists.
const liveEditLines = 8

// agentEdit is one file the agent changed, its edits summed.
type agentEdit struct {
	path           string
	created        bool
	added, removed int
}

func (e agentEdit) line() string {
	return editLine(e.path, agent.Event{Created: e.created, Added: e.added, Removed: e.removed})
}

// noteEdit adds an edit to its file's line.
func (u *animUI) noteEdit(path string, e agent.Event) {
	for i := range u.agentEdits {
		if u.agentEdits[i].path == path {
			a := &u.agentEdits[i]
			a.created = a.created || e.Created
			a.added += e.Added
			a.removed += e.Removed
			return
		}
	}
	u.agentEdits = append(u.agentEdits, agentEdit{path: path, created: e.Created, added: e.Added, removed: e.Removed})
}

// flushEdits moves the edit list from the live region to the scrollback.
// It leaves the cursor below the list, with no live region drawn.
func (u *animUI) flushEdits() {
	if len(u.agentEdits) == 0 {
		return
	}
	u.erase()
	for _, e := range u.agentEdits {
		_, _ = io.WriteString(u.stderr, e.line()+"\n")
	}
	u.agentEdits = nil
}

func (u *animUI) AgentEvent(e agent.Event) {
	u.mu.Lock()
	defer u.mu.Unlock()
	switch e.Kind {
	case agent.EventTool:
		u.agentStatus = toolVerb(e.Tool) + " " + termsafe.Line(u.rel(e.Detail))
	case agent.EventToolDone:
		u.agentStatus = "is thinking"
	case agent.EventEdit:
		u.noteEdit(u.rel(e.Path), e)
	}
	if u.live != nil {
		u.redraw()
	}
}

// rel is path relative to the agent's directory when it is inside it.
func (u *animUI) rel(path string) string {
	if u.agentDir != "" && filepath.IsAbs(path) {
		if r, err := filepath.Rel(u.agentDir, path); err == nil && !strings.HasPrefix(r, "..") {
			return r
		}
	}
	return path
}

func (u *animUI) Waiting(w io.Writer, line string, services []string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if head, rest, ok := strings.Cut(line, " ("); ok {
		line = head + paint(sgrDim, " ("+rest)
	}
	u.print(w, line+"\n")
	u.waitLeft, u.waitAny, u.waitStart = append([]string{}, services...), len(services) == 0, u.clk.Now()
	u.setLive(w, u.waitLive)
}

func (u *animUI) waitLive(now time.Time, width int) []string {
	var lines []string
	if r := u.reveal; r != nil {
		lines = r.lines(now)
	}
	el := now.Sub(u.waitStart)
	var status string
	switch {
	case len(u.waitLeft) > 0:
		left := make([]string, len(u.waitLeft))
		for i, name := range u.waitLeft {
			left[i] = termsafe.Line(name)
		}
		status = spinner(el) + " waiting for " + strings.Join(left, ", ") + elapsedText(el)
	case u.waitAny:
		status = spinner(el) + " waiting for the first span" + elapsedText(el)
	default:
		status = paint(sgrGreen, "✔") + " every service sent data"
	}
	if width < narrowWidth {
		return append(lines, "  "+status)
	}
	track := min(24, width-narrowWidth+20)
	x, pose := pacePose(int(el/(2*uiTick)), track)
	art := paintMini(pose, u.st)
	pad, rest := strings.Repeat(" ", x), strings.Repeat(" ", track-miniWidth-x+2)
	return append(lines, pad+art[0], pad+art[1]+rest+status, pad+art[2])
}

func (u *animUI) Arrival(w io.Writer, a instrument.Arrival, width int, fetch traceFetcher) {
	u.locked(func() {
		for i, s := range u.waitLeft {
			if s == a.Service {
				u.waitLeft = append(u.waitLeft[:i:i], u.waitLeft[i+1:]...)
				break
			}
		}
	})
	var tr *genaiTrace
	if fetch != nil && a.TraceID != "" && a.Operation == "chat" {
		var err error
		if tr, err = fetch(a.TraceID); err == nil && tr != nil && tr.rootMissing {
			// The root's parent isn't searchable yet: once more, then
			// show what there is.
			u.sleep(traceRootRetry)
			if again, err := fetch(a.TraceID); err == nil && again != nil {
				tr = again
			}
		}
		if err != nil {
			tr = nil
		}
	}
	if tr == nil || len(tr.rows) == 0 {
		u.locked(func() {
			u.print(w, styleNotice(arrivalLine(a, width))+"\n") // the line says it all
		})
		return
	}
	animate := false
	u.locked(func() {
		u.print(w, "  "+paint(sgrGreen, "✔")+" "+termsafe.Line(a.Service)+"\n") // the tree is the detail
		if animate = u.live != nil; animate {
			u.reveal = &traceReveal{tr: tr, start: u.clk.Now()}
			u.redraw()
		}
	})
	if animate {
		u.sleep(tr.revealTime())
	}
	u.locked(func() {
		u.reveal = nil
		u.print(w, strings.Join(tr.render(1), "\n")+"\n")
	})
}

// locked runs f holding mu, released even if f panics.
func (u *animUI) locked(f func()) {
	u.mu.Lock()
	defer u.mu.Unlock()
	f()
}

func (u *animUI) Finish(w io.Writer, _, link, next string) {
	u.locked(u.clearLive)
	if link == "" {
		return
	}
	shown := osc8(link, "Open in Bronto ↗")
	nextLine := ""
	if next != "" {
		nextLine = paint(sgrDim, "  Next: ") + next + "\n"
	}
	w2, h := u.size()
	if w2 == 0 {
		w2 = 80
	}
	if w2 < narrowWidth {
		u.locked(func() {
			u.print(w, paint(sgrGreen, "✔ ")+paint(sgrBold, "Data is in Bronto")+" → "+shown+"\n"+nextLine)
		})
		return
	}
	const msg = "Data is in Bronto!"
	final := celebrateFrame(msg, 0, u.st)
	if h == 0 || h > len(final)+2 { // room to hop in place
		lifts := []int{1, 2, 1, 0, 1, 0}
		start := u.clk.Now()
		u.locked(func() {
			u.setLive(w, func(now time.Time, _ int) []string {
				i := min(int(now.Sub(start)/celebrateStep), len(lifts)-1)
				return celebrateFrame(msg, lifts[i], u.st)
			})
		})
		u.sleep(time.Duration(len(lifts)) * celebrateStep)
		u.locked(u.clearLive)
	}
	u.locked(func() {
		u.print(w, strings.Join(final, "\n")+"\n\n"+paint(sgrGreen, "✔ ")+paint(sgrBold, "Data is in Bronto")+" → "+shown+"\n"+nextLine)
	})
}

func (u *animUI) Close() {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.clearLive()
}

// liveWriter passes a child process's output through above the live
// region, a line at a time.
type liveWriter struct {
	u   *animUI
	w   io.Writer
	buf []byte
}

func (l *liveWriter) Write(p []byte) (int, error) {
	l.u.mu.Lock()
	defer l.u.mu.Unlock()
	l.buf = append(l.buf, p...)
	for {
		i := strings.IndexByte(string(l.buf), '\n')
		if i < 0 {
			break
		}
		l.emit(string(l.buf[:i]))
		l.buf = l.buf[i+1:]
	}
	return len(p), nil
}

// flush writes a last partial line; callers hold mu.
func (l *liveWriter) flush() {
	if len(l.buf) > 0 {
		l.emit(string(l.buf))
		l.buf = nil
	}
}

func (l *liveWriter) emit(line string) {
	if i := strings.LastIndexByte(line, '\r'); i >= 0 { // a progress bar's last state
		line = line[i+1:]
	}
	l.u.print(l.w, paint(sgrDim, "  │ ")+termsafe.Line(line)+"\n")
}

// --- text ---

func spinner(el time.Duration) string {
	return paint(sgrYellow, string(spinnerGlyphs[int(el/uiTick)%len(spinnerGlyphs)]))
}

// elapsedText is a dim " · 0:12", from the second second on.
func elapsedText(d time.Duration) string {
	if d < time.Second {
		return ""
	}
	s := int(d / time.Second)
	return paint(sgrDim, fmt.Sprintf(" · %d:%02d", s/60, s%60))
}

func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}

// toolVerb is what the agent is doing with a tool.
func toolVerb(tool string) string {
	switch tool {
	case "Read":
		return "is reading"
	case "Edit", "MultiEdit", "Write":
		return "is editing"
	case "Bash":
		return "is running"
	}
	return "is using " + tool
}

// editLine is one of the agent's edits: + new.py (42 lines), ~ old.py (+5 −1).
func editLine(path string, e agent.Event) string {
	path = termsafe.Line(path)
	if e.Created {
		return "  " + paint(sgrGreen, "+ ") + path + paint(sgrDim, fmt.Sprintf(" (%d %s)", e.Added, plural(e.Added, "line", "lines")))
	}
	return "  " + paint(sgrYellow, "~ ") + path + " " + paint(sgrDim, "(") + paint(sgrGreen, fmt.Sprintf("+%d", e.Added)) + " " + paint(sgrRed, fmt.Sprintf("−%d", e.Removed)) + paint(sgrDim, ")")
}

// styleNotice colors the marks of setup's notices: ✓ green (as ✔),
// ✗ red (as ✘), ! yellow.
func styleNotice(s string) string {
	lines := strings.SplitAfter(s, "\n")
	for i, l := range lines {
		body := strings.TrimLeft(l, " ")
		indent := l[:len(l)-len(body)]
		switch {
		case strings.HasPrefix(body, "✓ "):
			lines[i] = indent + paint(sgrGreen, "✔") + body[len("✓"):]
		case strings.HasPrefix(body, "✗ "):
			lines[i] = indent + paint(sgrRed, "✘") + body[len("✗"):]
		case strings.HasPrefix(body, "! "):
			lines[i] = indent + paint(sgrYellow, "!") + body[1:]
		}
	}
	return strings.Join(lines, "")
}

// stylePlan styles planText's lines; the words stay the same.
func stylePlan(text string) string {
	lines := strings.Split(text, "\n")
	for i, l := range lines {
		body := strings.TrimLeft(l, " ")
		indent := l[:len(l)-len(body)]
		word, rest, _ := strings.Cut(body, " ")
		switch {
		case i == 0 && strings.HasPrefix(l, "Plan: "):
			lines[i] = paint(sgrYellow+sgrBold, "Plan:") + " " + paint(sgrBold, strings.TrimPrefix(l, "Plan: "))
		case i == len(lines)-1 && strings.HasPrefix(body, "Message content"):
			lines[i] = indent + paint(sgrDim, body)
		case word == "create" || word == "add":
			lines[i] = indent + paint(sgrGreen, word) + " " + rest
		case word == "modify" || word == "update":
			lines[i] = indent + paint(sgrYellow, word) + " " + rest
		case word == "remove" || word == "delete":
			lines[i] = indent + paint(sgrRed, word) + " " + rest
		case word == "key" || word == "found":
			lines[i] = indent + paint(sgrCyan, word) + " " + rest
		case word == "!":
			lines[i] = indent + paint(sgrYellow, "!") + " " + rest
		case word == "$":
			lines[i] = indent + paint(sgrDim, "$") + " " + paint(sgrBold, rest)
		}
	}
	return strings.Join(lines, "\n")
}

// fitWidth cuts s to n visible cells, keeping its escape sequences.
func fitWidth(s string, n int) string {
	if n < 1 {
		return ""
	}
	var b strings.Builder
	cells, cut := 0, false
	rs := []rune(s)
	for i := 0; i < len(rs); i++ {
		r := rs[i]
		if r == '\x1b' { // copy the escape sequence whole
			j := escapeEnd(rs, i)
			b.WriteString(string(rs[i:j]))
			i = j - 1
			continue
		}
		rw := runeCells(r)
		if cut || cells+rw > n {
			cut = true
			continue
		}
		b.WriteRune(r)
		cells += rw
	}
	if cut {
		b.WriteString(mascotReset)
	}
	return b.String()
}

// runeCells is how many terminal cells r takes: 0 for control characters
// and combining or joining marks, 2 for East Asian wide and fullwidth
// characters (which include emoji presented as pictures), else 1.
func runeCells(r rune) int {
	switch {
	case r < 0x20, r >= 0x7f && r < 0xa0:
		return 0
	case unicode.In(r, unicode.Mn, unicode.Me, unicode.Cf):
		return 0
	}
	switch width.LookupRune(r).Kind() {
	case width.EastAsianWide, width.EastAsianFullwidth:
		return 2
	}
	return 1
}

// escapeEnd is the index after the escape sequence at rs[i]: CSI ends at
// its final byte, OSC at ST (ESC \) or BEL.
func escapeEnd(rs []rune, i int) int {
	if i+1 >= len(rs) {
		return i + 1
	}
	switch rs[i+1] {
	case '[':
		for j := i + 2; j < len(rs); j++ {
			if rs[j] >= '@' && rs[j] <= '~' {
				return j + 1
			}
		}
	case ']':
		for j := i + 2; j < len(rs); j++ {
			if rs[j] == '\a' {
				return j + 1
			}
			if rs[j] == '\x1b' && j+1 < len(rs) && rs[j+1] == '\\' {
				return j + 2
			}
		}
	default:
		return i + 2
	}
	return len(rs)
}
