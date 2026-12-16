package cli

import (
	"context"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"golang.org/x/term"
)

// The mascot commands (graze / herd / rumble) are hidden easter eggs. The
// rendered figure is the Bronto logo, a trademark used with permission —
// see TRADEMARK.md; it is NOT covered by the repo's MIT license. The frame
// data in mascot_frames.go is generated from assets/logomark.png by
// scripts/logo2frames.py.
//
// Naming is deliberately paleontology-safe: sauropods almost certainly
// didn't roar (no syrinx; likely low-frequency resonance) and a 15-tonne
// animal doesn't stampede — but trackways are real evidence of herd
// movement. Hence graze / herd / rumble, not stampede / roar.

// mascotReset ends any color a mascot cell started.
const mascotReset = "\x1b[0m"

// Cursor visibility, for animations.
const (
	ansiHideCursor = "\x1b[?25l"
	ansiShowCursor = "\x1b[?25h"
)

// Pixel colors as SGR color parameters (after "38;" or "48;"): truecolor
// sampled from the logo, plus 256-color approximations for terminals
// without truecolor.
var (
	mascotColorsTC  = map[byte]string{'y': "2;247;194;55", 'o': "2;221;150;18", 'k': "2;40;30;12"}
	mascotColors256 = map[byte]string{'y': "5;220", 'o': "5;172", 'k': "5;234"}
)

// mascotStyle says how to draw pixels: colors maps a pixel kind to its
// SGR color parameters; nil means monochrome.
type mascotStyle struct {
	colors map[byte]string
}

// pickMascotStyle chooses colored vs monochrome. Monochrome draws the
// figure's body as a solid silhouette, which reads on light and dark
// terminals alike. Colored prefers truecolor and falls back to 256 colors when
// COLORTERM doesn't advertise 24-bit.
func pickMascotStyle(color bool) mascotStyle {
	if !color {
		return mascotStyle{}
	}
	if trueColor() {
		return mascotStyle{colors: mascotColorsTC}
	}
	return mascotStyle{colors: mascotColors256}
}

// trueColor reports whether the terminal advertises 24-bit color.
func trueColor() bool {
	ct := os.Getenv("COLORTERM")
	return ct == "truecolor" || ct == "24bit"
}

// pixelAt returns the pixel kind at column i of a frame row, ' ' past its end.
func pixelAt(row string, i int) byte {
	if i < len(row) {
		return row[i]
	}
	return ' '
}

// renderMascotCell draws one terminal cell from two stacked pixels with
// half-block glyphs: the upper pixel in the foreground color of ▀ and the
// lower one in its background, so every cell holds both exactly.
func renderMascotCell(sb *strings.Builder, top, bottom byte, st mascotStyle) {
	if st.colors == nil {
		// Monochrome: only the body is ink. The outline is left blank, so it
		// shows as the gaps between the legs and along the facet lines.
		t, b := top == 'y' || top == 'o', bottom == 'y' || bottom == 'o'
		switch {
		case t && b:
			sb.WriteRune('█')
		case t:
			sb.WriteRune('▀')
		case b:
			sb.WriteRune('▄')
		default:
			sb.WriteByte(' ')
		}
		return
	}
	t, b := top != ' ', bottom != ' '
	switch {
	case t && b && top == bottom:
		sb.WriteString("\x1b[38;" + st.colors[top] + "m█" + mascotReset)
	case t && b:
		sb.WriteString("\x1b[38;" + st.colors[top] + ";48;" + st.colors[bottom] + "m▀" + mascotReset)
	case t:
		sb.WriteString("\x1b[38;" + st.colors[top] + "m▀" + mascotReset)
	case b:
		sb.WriteString("\x1b[38;" + st.colors[bottom] + "m▄" + mascotReset)
	default:
		sb.WriteByte(' ')
	}
}

// renderMascotRows turns pixel rows into terminal lines, two pixel rows
// per line (an odd last row gets an empty partner).
func renderMascotRows(rows []string, st mascotStyle) []string {
	out := make([]string, 0, (len(rows)+1)/2)
	for y := 0; y < len(rows); y += 2 {
		top, bottom := rows[y], ""
		if y+1 < len(rows) {
			bottom = rows[y+1]
		}
		w := max(len(top), len(bottom))
		var sb strings.Builder
		for i := 0; i < w; i++ {
			renderMascotCell(&sb, pixelAt(top, i), pixelAt(bottom, i), st)
		}
		out = append(out, strings.TrimRight(sb.String(), " "))
	}
	return out
}

// renderMascot returns the full figure as terminal lines, each shifted
// right by pad columns.
func renderMascot(frame []string, st mascotStyle, pad int) []string {
	prefix := strings.Repeat(" ", pad)
	out := renderMascotRows(frame, st)
	for i, line := range out {
		if line != "" {
			out[i] = prefix + line
		}
	}
	return out
}

// commonIndent is the smallest leading-space count across non-empty rows;
// stripping it left-aligns the figure for static / bubble views without
// distorting its internal shape.
func commonIndent(frame []string) int {
	min := -1
	for _, row := range frame {
		if strings.TrimSpace(row) == "" {
			continue
		}
		n := len(row) - len(strings.TrimLeft(row, " "))
		if min == -1 || n < min {
			min = n
		}
	}
	if min < 0 {
		return 0
	}
	return min
}

// trimmedFrameOf left-aligns a figure by removing its common indent.
func trimmedFrameOf(frame []string) []string {
	ci := commonIndent(frame)
	out := make([]string, len(frame))
	for i, row := range frame {
		if len(row) >= ci {
			out[i] = row[ci:]
		} else {
			out[i] = ""
		}
	}
	return out
}

func trimmedFrame() []string { return trimmedFrameOf(mascotFrame) }

func newGrazeCmd() *cobra.Command {
	var noAnim bool
	cmd := &cobra.Command{
		Use:    "graze",
		Short:  "🦕",
		Hidden: true,
		Args:   cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			app, err := newApp(cmd, appOptions{noCredentials: true})
			if err != nil {
				return err
			}
			st := pickMascotStyle(app.Color)
			if noAnim || !app.StdoutIsTTY {
				printMascotStatic(app, st, 0)
				return nil
			}
			return marchMascots(cmd.Context(), app, st, 1)
		},
	}
	cmd.Flags().BoolVar(&noAnim, "no-anim", false, "print a single static frame instead of animating")
	return cmd
}

func newHerdCmd() *cobra.Command {
	var noAnim bool
	var count int
	cmd := &cobra.Command{
		Use:    "herd",
		Short:  "🦕🦕🦕",
		Hidden: true,
		Args:   cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			app, err := newApp(cmd, appOptions{noCredentials: true})
			if err != nil {
				return err
			}
			if count > 200 {
				count = 200
			}
			st := pickMascotStyle(app.Color)
			if noAnim || !app.StdoutIsTTY {
				printMascotStatic(app, st, 0)
				return nil
			}
			return rainHerd(cmd.Context(), app, st, count)
		},
	}
	cmd.Flags().BoolVar(&noAnim, "no-anim", false, "print a single static frame instead of animating")
	cmd.Flags().IntVar(&count, "count", 0, "brontos on screen at once (0 = scale to the terminal)")
	return cmd
}

func newRumbleCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:    "rumble [message]",
		Short:  "💬🦕",
		Hidden: true,
		Args:   cobra.ArbitraryArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			app, err := newApp(cmd, appOptions{noCredentials: true})
			if err != nil {
				return err
			}
			msg := strings.TrimSpace(strings.Join(args, " "))
			if msg == "" {
				msg = randomTip(cmd)
			}
			st := pickMascotStyle(app.Color)
			for _, line := range rumbleLayout(msg, st) {
				_, _ = fmt.Fprintln(app.Stdout, line)
			}
			return nil
		},
	}
	return cmd
}

// rumbleLayout assembles the speech bubble, a tether, and the compact
// figure. The bronto faces right (its head is top-right), so — unlike a
// left-headed cow — the bubble is right-anchored above the head and the
// tether steps down-right to reach it.
func rumbleLayout(msg string, st mascotStyle) []string {
	fig := trimmedFrameOf(mascotFrameSmall)
	return append(bubbleOver(fig, msg), renderMascot(fig, st, 0)...)
}

// bubbleOver is the speech bubble with msg and its tether, placed for
// the figure fig drawn below it.
func bubbleOver(fig []string, msg string) []string {
	head := headColumn(fig)

	bubble := speechBubble(msg)
	bw := 0
	for _, l := range bubble {
		if len(l) > bw {
			bw = len(l)
		}
	}
	// place the bubble so its right edge lands a couple of columns left of
	// the head; clamp so short bubbles don't run off the left.
	indent := head - bw + 2
	if indent < 0 {
		indent = 0
	}
	pad := strings.Repeat(" ", indent)

	out := make([]string, 0, len(bubble)+2)
	for _, l := range bubble {
		out = append(out, pad+l)
	}
	// two-step tether from the bubble's right area down toward the head
	out = append(out, strings.Repeat(" ", head-2)+"\\")
	out = append(out, strings.Repeat(" ", head-1)+"\\")
	return out
}

// headColumn is the column of the topmost ink — the tip of the snout.
func headColumn(frame []string) int {
	for _, row := range frame {
		if t := strings.TrimLeft(row, " "); t != "" {
			return len(row) - len(t)
		}
	}
	return 0
}

// printMascotStatic draws the figure once (non-TTY / --no-anim path).
func printMascotStatic(app *App, st mascotStyle, pad int) {
	for _, line := range renderMascot(trimmedFrame(), st, pad) {
		_, _ = fmt.Fprintln(app.Stdout, line)
	}
}

// mascotFrameHeight is the figure's height in pixel rows (two per
// terminal row).
var mascotFrameHeight = len(mascotFrame)

// mascotFrameWidth is the widest grid row (before color escapes).
func mascotFrameWidth() int {
	w := 0
	for _, r := range mascotFrame {
		if len(r) > w {
			w = len(r)
		}
	}
	return w
}

// march animation tuning; vars so tests can shrink them.
var (
	marchTick  = 90 * time.Millisecond
	marchStep  = 3   // columns per tick
	marchWidth = 100 // assumed terminal width when not detectable
)

// marchMascots walks `count` brontos right-to-left across the terminal,
// redrawing in place, until they exit or the context is cancelled. The
// cursor is hidden during the walk and always restored.
func marchMascots(ctx context.Context, app *App, st mascotStyle, count int) error {
	width := marchWidth
	if w, _, err := term.GetSize(int(os.Stdout.Fd())); err == nil && w > 0 {
		width = w
	}
	fw := mascotFrameWidth()
	h := mascotFrameHeight

	_, _ = fmt.Fprint(app.Stdout, ansiHideCursor)
	defer func() { _, _ = fmt.Fprint(app.Stdout, ansiShowCursor+mascotReset) }() // restore on any exit

	// each herd member trails the one ahead by ~1.5 body widths
	gap := fw*3/2 + 4
	drawn := false
	// brontos face right, so they walk LEFT→RIGHT (head first). Start with
	// the lead bronto just off the left edge so it appears immediately;
	// trailing herd members begin further left and enter behind it.
	for x := -fw; x < width+gap*(count-1); x += marchStep {
		if ctx.Err() != nil {
			break
		}
		if drawn {
			_, _ = fmt.Fprintf(app.Stdout, "\x1b[%dA", (h+1)/2) // cursor up one figure
		}
		placements := make([][2]int, count)
		for n := 0; n < count; n++ {
			placements[n] = [2]int{x - n*gap, 0}
		}
		for _, line := range composite(mascotFrame, placements, width, h, st) {
			_, _ = fmt.Fprintf(app.Stdout, "\x1b[2K%s\n", line) // clear line + draw
		}
		drawn = true
		select {
		case <-ctx.Done():
		case <-time.After(marchTick):
		}
	}
	return nil
}

// composite stamps `frame` at each (x, y) placement onto a canvas width
// columns wide and height pixel rows tall, and returns the rendered
// terminal lines (two pixel rows each). The canvas is exactly the
// terminal width so no line ever soft-wraps onto a second physical row
// (which would desync the cursor-up redraw).
func composite(frame []string, placements [][2]int, width, height int, st mascotStyle) []string {
	if width < 1 {
		width = 1
	}
	rows := make([][]rune, height)
	for i := range rows {
		rows[i] = []rune(strings.Repeat(" ", width))
	}
	for _, p := range placements {
		blitAt(rows, frame, p[0], p[1])
	}
	lines := make([]string, height)
	for i, r := range rows {
		lines[i] = string(trimRightRunes(r))
	}
	return renderMascotRows(lines, st)
}

// blitAt stamps a classified frame onto the rune canvas at (x, y), in
// pixels. Pixels off the canvas are clipped; ' ' pixels are transparent.
func blitAt(rows [][]rune, frame []string, x, y int) {
	for i, row := range frame {
		ry := y + i
		if ry < 0 || ry >= len(rows) {
			continue
		}
		for j := 0; j < len(row); j++ {
			c := row[j]
			if c == ' ' {
				continue
			}
			col := x + j
			if col < 0 || col >= len(rows[ry]) {
				continue
			}
			rows[ry][col] = rune(c)
		}
	}
}

// rainRNG is a tiny xorshift PRNG — enough for scattering an easter egg,
// and avoids pulling in math/rand (and its gosec warning) for the job.
type rainRNG struct{ s uint64 }

func newRainRNG() *rainRNG { return &rainRNG{s: uint64(time.Now().UnixNano()) | 1} }

func (r *rainRNG) Intn(n int) int {
	r.s ^= r.s << 13
	r.s ^= r.s >> 7
	r.s ^= r.s << 17
	if n <= 0 {
		return 0
	}
	return int(r.s % uint64(n)) //nolint:gosec // modulus is < n, an int, so it always fits
}

// rainDrop is one drifting bronto in the herd rain. track is the lane's
// wrap length: x increases each tick and wraps by track, which keeps the
// even spacing (and thus the no-overlap guarantee) forever.
type rainDrop struct {
	x, y, speed, track int
}

// rain animation tuning; vars so tests can shrink them.
var (
	rainTick    = 120 * time.Millisecond
	rainDefault = 100 // fallback width×height when the terminal isn't sized
)

// frameWidthOf / frameHeightOf measure a frame.
func frameWidthOf(frame []string) int {
	w := 0
	for _, r := range frame {
		if len(r) > w {
			w = len(r)
		}
	}
	return w
}

// rainHerd drifts many tiny brontos across the whole screen at varied
// heights and speeds (asciiquarium-style), respawning on the right as
// they exit left, until the context is cancelled.
func rainHerd(ctx context.Context, app *App, st mascotStyle, count int) error {
	width, height := rainDefault, 24
	if w, hgt, err := term.GetSize(int(os.Stdout.Fd())); err == nil && w > 0 && hgt > 0 {
		width, height = w, hgt-1
	}
	height *= 2 // the canvas is in pixel rows, two per terminal row
	fig := trimmedFrameOf(mascotFrameTiny)
	fw, fh := frameWidthOf(fig), len(fig)
	if height < fh+1 {
		height = fh + 1
	}
	drops := planRain(width, height, fw, fh, count, newRainRNG())

	_, _ = fmt.Fprint(app.Stdout, ansiHideCursor)
	defer func() { _, _ = fmt.Fprint(app.Stdout, ansiShowCursor+mascotReset) }()

	drawn := false
	for {
		if ctx.Err() != nil {
			return nil
		}
		placements := make([][2]int, len(drops))
		for i, d := range drops {
			placements[i] = [2]int{d.x, d.y}
		}
		if drawn {
			_, _ = fmt.Fprintf(app.Stdout, "\x1b[%dA", height/2)
		}
		for _, line := range composite(fig, placements, width, height, st) {
			_, _ = fmt.Fprintf(app.Stdout, "\x1b[2K%s\n", line)
		}
		drawn = true

		for i := range drops {
			// brontos face right, so they walk LEFT→RIGHT (head first);
			// wrap by the lane's track length to preserve even spacing.
			drops[i].x += drops[i].speed
			if drops[i].x >= drops[i].track-fw {
				drops[i].x -= drops[i].track
			}
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(rainTick):
		}
	}
}

// planRain lays the herd out in horizontal lanes: one speed per lane
// (parallax between lanes), figures evenly spaced along a wrap track so
// they never overlap — within a lane the spacing is fixed, and lanes sit
// on distinct rows. count<=0 auto-scales to the screen; an explicit count
// is honored up to what fits without overlap.
func planRain(width, height, fw, fh, count int, rng *rainRNG) []rainDrop {
	vgap := 1
	lanes := height / (fh + vgap)
	if lanes < 1 {
		lanes = 1
	}
	track := width + fw + 6
	maxPerLane := track / (fw + 4) // keep ≥4 cols between figures
	if maxPerLane < 1 {
		maxPerLane = 1
	}
	perLane := 3
	if count > 0 {
		perLane = (count + lanes - 1) / lanes
	}
	if perLane > maxPerLane {
		perLane = maxPerLane
	}
	if perLane < 1 {
		perLane = 1
	}

	var drops []rainDrop
	for l := 0; l < lanes; l++ {
		y := l*(fh+vgap) + rng.Intn(2) // tiny jitter so lanes don't look ruled
		speed := 1 + (l % 3)           // 1..3, varied per lane
		phase := rng.Intn(track)       // stagger lanes so they don't align
		for k := 0; k < perLane; k++ {
			x := (k*track/perLane + phase) % track
			drops = append(drops, rainDrop{x: x - fw, y: y, speed: speed, track: track})
		}
	}
	return drops
}

func trimRightRunes(r []rune) []rune {
	n := len(r)
	for n > 0 && r[n-1] == ' ' {
		n--
	}
	return r[:n]
}

// speechBubble wraps msg into a cowsay-style rounded box.
func speechBubble(msg string) []string {
	const width = 44
	words := strings.Fields(msg)
	var lines []string
	cur := ""
	for _, w := range words {
		switch {
		case cur == "":
			cur = w
		case len(cur)+1+len(w) <= width:
			cur += " " + w
		default:
			lines = append(lines, cur)
			cur = w
		}
	}
	if cur != "" {
		lines = append(lines, cur)
	}
	if len(lines) == 0 {
		lines = []string{""}
	}
	inner := 0
	for _, l := range lines {
		if len(l) > inner {
			inner = len(l)
		}
	}
	out := make([]string, 0, len(lines)+2)
	out = append(out, " "+strings.Repeat("_", inner+2))
	for i, l := range lines {
		left, right := "<", ">"
		if len(lines) > 1 {
			switch i {
			case 0:
				left, right = "/", "\\"
			case len(lines) - 1:
				left, right = "\\", "/"
			default:
				left, right = "|", "|"
			}
		}
		out = append(out, fmt.Sprintf("%s %-*s %s", left, inner, l, right))
	}
	out = append(out, " "+strings.Repeat("-", inner+2))
	return out
}

// mascotTips are the real one-liners rumble teaches when given no message.
var mascotTips = []string{
	"did you know: 'bronto fields -d <dataset>' lists the columns you can query",
	"tip: --fields '?' prints available field names instead of data",
	"tip: pipe any command and it emits JSONL — no flag needed",
	"tip: 'bronto search -x' expands one event across full, untruncated lines",
	"tip: 'bronto repl' is a psql-style prompt for iterative queries",
	"tip: everything that takes an id also takes a unique name",
	"tip: --dry-run prints a mutating call as a plan instead of running it",
}

// randomTip picks a tip without Math.rand (unavailable determinism aside,
// keep it simple): derive an index from the process's monotonic clock.
func randomTip(cmd *cobra.Command) string {
	idx := int(time.Now().UnixNano()) % len(mascotTips)
	if idx < 0 {
		idx += len(mascotTips)
	}
	_ = cmd
	return mascotTips[idx]
}
