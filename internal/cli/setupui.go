package cli

import (
	"fmt"
	"io"
	"os"
	"runtime"

	"github.com/bronto-community/bronto-cli/internal/instrument"
	"github.com/bronto-community/bronto-cli/internal/instrument/agent"
	"github.com/mattn/go-isatty"
)

// bronto setup app|compose|cluster report what they do through a
// setupUI: one set of events (detect, plan, step start/done, agent edit,
// waiting, arrival, finish) with two renderers. The plain renderer is the
// output scripts, logs and pipes have always had, byte for byte. The
// animated one (setupui_anim.go) draws the same run for a person at a
// terminal: spinners, the agent's edits as they land, the first trace as
// a tree, and the mascot. Animation only ever reflects real events, and
// both renderers write to the same streams.

// animationOptOutEnv turns the animated renderer off when set to
// anything.
const animationOptOutEnv = "BRONTO_NO_ANIMATION"

// setupUI is what setup's flows report to.
type setupUI interface {
	// Intro says what setup is about to work on (animated only).
	Intro(t instrument.Target)
	// Detected shows what detection found and the tier each part gets
	// (animated only).
	Detected(p instrument.Plan)
	// Style is a plan or report text as this renderer shows it.
	Style(text string) string
	// Note prints a notice to stderr, like App.Notef.
	Note(format string, args ...any)
	// Start begins a step. plain, when set, is what the plain renderer
	// prints for it (a notice, as is); the animated one shows a spinner
	// with label until Fail or Stop. The step's result is a notice after.
	Start(label, plain string)
	// Done ends the step: the animated renderer marks it done with label
	// (the plain one prints nothing).
	Done(label string)
	// Fail ends the step as failed: the animated renderer marks it; the
	// error itself is the caller's to return.
	Fail(label string)
	// Stop ends any step or wait display without a line.
	Stop()
	// Output is where a child process's output goes (stderr).
	Output() io.Writer
	// AgentStart begins the coding agent's run in dir, a step that
	// AgentEvent reports on; plain is the plain renderer's notice.
	AgentStart(dir, plain string)
	// AgentEvent is something the coding agent did.
	AgentEvent(e agent.Event)
	// Waiting starts the wait for services' first GenAI calls: line is
	// the wait's notice, written to w.
	Waiting(w io.Writer, line string, services []string)
	// Arrival is a service's first GenAI call. fetch, when not nil, may
	// fetch its trace to show (the animated renderer does, once).
	Arrival(w io.Writer, a instrument.Arrival, width int, fetch traceFetcher)
	// Finish is the end of a successful run: plain (if set) is the plain
	// renderer's line; link and next are what the animated one shows.
	Finish(w io.Writer, plain, link, next string)
	// Animated reports whether this is the animated renderer.
	Animated() bool
	// Close ends any display and restores the terminal (the cursor).
	Close()
}

// traceFetcher fetches the GenAI spans of a trace.
type traceFetcher func(traceID string) (*genaiTrace, error)

// newSetupUI picks the renderer for app; a var for tests.
var newSetupUI = func(app *App) setupUI {
	if useAnimation(app, os.Getenv) {
		return animateFor(app, newAnimUI(app.Stdout, app.Stderr, pickMascotStyle(true), realUIClock{}, terminalWidth))
	}
	return &plainUI{app: app}
}

// animateFor routes app's notices through u, so they land above its
// live region.
func animateFor(app *App, u *animUI) *animUI {
	app.notes = u
	return u
}

// useAnimation: a person at a color terminal (stdout, stderr and stdin)
// and text output, unless animationAllowed says no.
func useAnimation(app *App, getenv func(string) string) bool {
	return interactive(app) && animationAllowed(app, getenv) && isTerminal(app.Stdout) && isTerminal(app.Stderr)
}

// animationAllowed: color, not --quiet, --debug (its API traffic would
// garble the live region) or --fields, and no opt-out (NO_COLOR and
// --no-color turn color off; TERM=dumb; BRONTO_NO_ANIMATION; CI set).
func animationAllowed(app *App, getenv func(string) string) bool {
	if !app.Color || app.Quiet || app.Debug || len(app.FieldFilter) > 0 || app.ListFieldsOnly {
		return false
	}
	if getenv("TERM") == "dumb" || getenv(animationOptOutEnv) != "" {
		return false
	}
	// CI logs aren't a screen: CI=true (anything but empty, false or 0).
	if ci := getenv("CI"); ci != "" && ci != "false" && ci != "0" {
		return false
	}
	// The classic Windows console doesn't take cursor movement.
	return runtime.GOOS != "windows" || getenv("WT_SESSION") != "" || getenv("TERM") != ""
}

// isTerminal reports whether w is a terminal.
func isTerminal(w io.Writer) bool {
	f, ok := w.(*os.File)
	return ok && (isatty.IsTerminal(f.Fd()) || isatty.IsCygwinTerminal(f.Fd()))
}

// noteWriter is where notices go: stderr, or nowhere with --quiet.
func noteWriter(app *App) io.Writer {
	if app.Quiet {
		return io.Discard
	}
	return app.Stderr
}

// plainUI is setup's output as it has always been.
type plainUI struct{ app *App }

func (*plainUI) Intro(instrument.Target)  {}
func (*plainUI) Detected(instrument.Plan) {}
func (*plainUI) Style(text string) string { return text }
func (u *plainUI) Note(format string, args ...any) {
	u.app.Notef(format, args...)
}

func (u *plainUI) Start(_, plain string) {
	if plain != "" {
		u.app.Notef("%s", plain)
	}
}

func (*plainUI) Fail(string)                  {}
func (*plainUI) Done(string)                  {}
func (*plainUI) Stop()                        {}
func (u *plainUI) Output() io.Writer          { return u.app.Stderr }
func (*plainUI) AgentEvent(agent.Event)       {}
func (u *plainUI) AgentStart(_, plain string) { u.app.Notef("%s", plain) }

func (*plainUI) Waiting(w io.Writer, line string, _ []string) {
	_, _ = fmt.Fprintln(w, line)
}

func (*plainUI) Arrival(w io.Writer, a instrument.Arrival, width int, _ traceFetcher) {
	_, _ = fmt.Fprintln(w, arrivalLine(a, width))
}

func (*plainUI) Finish(w io.Writer, plain, _, _ string) {
	if plain != "" {
		_, _ = fmt.Fprintln(w, plain)
	}
}

func (*plainUI) Animated() bool { return false }
func (*plainUI) Close()         {}
