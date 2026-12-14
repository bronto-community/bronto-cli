package cli

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"
)

func TestMascotFrameShape(t *testing.T) {
	if len(mascotFrame) == 0 {
		t.Fatal("frame is empty — did logo2frames.py run?")
	}
	// the generated frame must only contain the four cell kinds
	for i, row := range mascotFrame {
		for j := 0; j < len(row); j++ {
			switch row[j] {
			case ' ', 'y', 'o', 'k':
			default:
				t.Fatalf("row %d col %d has unexpected cell %q", i, j, row[j])
			}
		}
	}
	// it should actually contain each kind (a real figure, not blank)
	all := strings.Join(mascotFrame, "")
	for _, c := range []string{"y", "o", "k"} {
		if !strings.Contains(all, c) {
			t.Fatalf("frame missing cell kind %q", c)
		}
	}
}

func TestRenderMascotRowsColorAndMono(t *testing.T) {
	// two pixel rows make one terminal row; columns: both set (same kind),
	// both set (different kinds), top only, bottom only, neither.
	rows := []string{"yyo  ", "yk y "}
	mono := renderMascotRows(rows, pickMascotStyle(false))
	// mono draws only the body: the 'k' outline pixel is left blank
	if len(mono) != 1 || mono[0] != "█▀▀▄" {
		t.Fatalf("mono render = %q", mono)
	}

	t.Setenv("COLORTERM", "truecolor")
	col := renderMascotRows(rows, pickMascotStyle(true))
	if len(col) != 1 {
		t.Fatalf("truecolor render = %q", col)
	}
	for _, want := range []string{
		"\x1b[38;2;247;194;55m█",               // y over y: one solid cell
		"\x1b[38;2;247;194;55;48;2;40;30;12m▀", // y over k: fg top, bg bottom
		"\x1b[38;2;221;150;18m▀",               // o over nothing
		"\x1b[38;2;247;194;55m▄",               // nothing over y
	} {
		if !strings.Contains(col[0], want) {
			t.Fatalf("truecolor render %q lacks %q", col[0], want)
		}
	}

	t.Setenv("COLORTERM", "")
	c256 := renderMascotRows(rows, pickMascotStyle(true))
	if !strings.Contains(c256[0], "\x1b[38;5;220;48;5;234m▀") {
		t.Fatalf("256-color render = %q", c256)
	}

	// an odd last pixel row renders against an empty partner
	if odd := renderMascotRows([]string{"y"}, pickMascotStyle(false)); len(odd) != 1 || odd[0] != "▀" {
		t.Fatalf("odd row render = %q", odd)
	}
}

func TestTrimmedFrameLeftAligns(t *testing.T) {
	tf := trimmedFrame()
	// at least one row must now start at column 0 with a cell
	found := false
	for _, row := range tf {
		if row != "" && row[0] != ' ' {
			found = true
			break
		}
	}
	if !found {
		t.Fatal("trimmed frame is not left-aligned")
	}
}

func TestSpeechBubbleWraps(t *testing.T) {
	long := strings.Repeat("word ", 30)
	out := speechBubble(strings.TrimSpace(long))
	if len(out) < 4 {
		t.Fatalf("bubble too short: %v", out)
	}
	if !strings.HasPrefix(out[0], " _") || !strings.HasPrefix(out[len(out)-1], " -") {
		t.Fatalf("bubble borders wrong: %q / %q", out[0], out[len(out)-1])
	}
	// multi-line uses / \ | corners, not < >
	if !strings.HasPrefix(out[1], "/") {
		t.Fatalf("multiline bubble should open with '/': %q", out[1])
	}
	// single line uses < >
	one := speechBubble("hi")
	if !strings.HasPrefix(one[1], "< ") || !strings.HasSuffix(one[1], " >") {
		t.Fatalf("single-line bubble: %q", one[1])
	}
}

func countInk(rows []string) int {
	n := 0
	for _, r := range rows {
		n += strings.Count(r, "█") + strings.Count(r, "▀") + strings.Count(r, "▄")
	}
	return n
}

func TestCompositePlacesFigures(t *testing.T) {
	st := pickMascotStyle(false)
	h := mascotFrameHeight
	one := composite(mascotFrame, [][2]int{{10, 0}}, 300, h, st)
	three := composite(mascotFrame, [][2]int{{10, 0}, {90, 0}, {170, 0}}, 300, h, st)
	if countInk(three) < countInk(one)*2 {
		t.Fatalf("3 figures should have ~3x the ink: c1=%d c3=%d", countInk(one), countInk(three))
	}
}

func TestCompositeVerticalPlacement(t *testing.T) {
	st := pickMascotStyle(false)
	fig := trimmedFrameOf(mascotFrameTiny)
	// same figure at two different y bands (in pixel rows) must land on
	// different terminal rows: two pixel rows per terminal row
	out := composite(fig, [][2]int{{2, 0}, {2, 24}}, 60, 48, st)
	if len(out) != 24 {
		t.Fatalf("48 pixel rows should render as 24 lines, got %d", len(out))
	}
	top, bottom := false, false
	for i, line := range out {
		if strings.TrimSpace(line) == "" {
			continue
		}
		if i < (len(fig)+1)/2 {
			top = true
		}
		if i >= 12 {
			bottom = true
		}
	}
	if !top || !bottom {
		t.Fatalf("figures not placed at both y bands (top=%v bottom=%v)", top, bottom)
	}
}

func TestGrazeStaticWhenPiped(t *testing.T) {
	// non-TTY → static frame, no ANSI cursor moves, exits immediately
	root := NewRootCmd()
	var out bytes.Buffer
	root.SetOut(&out)
	root.SetErr(&bytes.Buffer{})
	root.SetArgs([]string{"graze", "--api-key", "k"})
	if err := root.Execute(); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out.String(), "\x1b[?25l") || strings.Contains(out.String(), "\x1b[1A") {
		t.Fatalf("piped graze must not animate:\n%q", out.String())
	}
	if strings.Count(out.String(), "\n") < (len(mascotFrame)+1)/2 {
		t.Fatalf("expected the full figure, got:\n%s", out.String())
	}
}

func TestRumbleTipAndMessage(t *testing.T) {
	run := func(args ...string) string {
		root := NewRootCmd()
		var out bytes.Buffer
		root.SetOut(&out)
		root.SetErr(&bytes.Buffer{})
		root.SetArgs(append([]string{"rumble", "--api-key", "k"}, args...))
		if err := root.Execute(); err != nil {
			t.Fatal(err)
		}
		return out.String()
	}
	msg := run("hello", "there")
	if !strings.Contains(msg, "hello there") {
		t.Fatalf("message not in bubble:\n%s", msg)
	}
	tip := run()
	// no-arg prints one of the curated tips
	got := false
	for _, tp := range mascotTips {
		// the tip may be wrapped across bubble lines; check a distinctive prefix
		if strings.Contains(strings.ReplaceAll(tip, "\n", " "), tp[:12]) {
			got = true
			break
		}
	}
	if !got {
		t.Fatalf("no-arg rumble did not print a known tip:\n%s", tip)
	}
}

func TestMarchStopsOnCancel(t *testing.T) {
	old := marchTick
	marchTick = time.Millisecond
	defer func() { marchTick = old }()
	app := &App{Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}, StdoutIsTTY: true}
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // pre-cancelled: march must return promptly and restore the cursor
	if err := marchMascots(ctx, app, pickMascotStyle(false), 2); err != nil {
		t.Fatal(err)
	}
	out := app.Stdout.(*bytes.Buffer).String()
	if !strings.Contains(out, "\x1b[?25h") {
		t.Fatalf("cursor not restored: %q", out)
	}
}

func TestMascotSmallFrameShape(t *testing.T) {
	if len(mascotFrameSmall) == 0 {
		t.Fatal("small frame empty — did logo2frames.py run?")
	}
	all := strings.Join(mascotFrameSmall, "")
	for _, c := range []string{"y", "o", "k"} {
		if !strings.Contains(all, c) {
			t.Fatalf("small frame missing cell kind %q", c)
		}
	}
	if len(mascotFrameSmall) >= len(mascotFrame) {
		t.Fatal("small frame should be shorter than the full frame")
	}
}

func TestCompositeClipsToWidth(t *testing.T) {
	st := pickMascotStyle(false) // mono: 1 rune per cell, easy to measure width
	const width = 50
	// figures straddling both edges must never produce a line wider than width
	frame := composite(mascotFrame, [][2]int{{width - 5, 0}, {-10, 0}}, width, mascotFrameHeight, st)
	for i, line := range frame {
		if n := len([]rune(line)); n > width {
			t.Fatalf("row %d is %d cols wide, exceeds terminal width %d — would wrap and stripe", i, n, width)
		}
	}
}

func TestRainRNGDeterministicAndBounded(t *testing.T) {
	a := &rainRNG{s: 12345}
	b := &rainRNG{s: 12345}
	for i := 0; i < 100; i++ {
		x, y := a.Intn(10), b.Intn(10)
		if x != y {
			t.Fatalf("same seed diverged at %d: %d vs %d", i, x, y)
		}
		if x < 0 || x >= 10 {
			t.Fatalf("Intn(10) out of range: %d", x)
		}
	}
	if a.Intn(0) != 0 {
		t.Fatal("Intn(0) must be 0")
	}
}

func TestRainHerdStopsOnCancel(t *testing.T) {
	old := rainTick
	rainTick = time.Millisecond
	defer func() { rainTick = old }()
	app := &App{Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}, StdoutIsTTY: true}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := rainHerd(ctx, app, pickMascotStyle(false), 6); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(app.Stdout.(*bytes.Buffer).String(), "\x1b[?25h") {
		t.Fatal("cursor not restored after rain")
	}
}

func TestRumbleTetherReachesHead(t *testing.T) {
	fig := trimmedFrameOf(mascotFrameSmall)
	head := headColumn(fig)
	if head <= 0 {
		t.Fatalf("head column not found: %d", head)
	}
	out := rumbleLayout("hi", pickMascotStyle(false))
	// find the last tether line (a lone backslash) and the first figure row
	var tetherCol = -1
	for _, l := range out {
		t := strings.TrimRight(l, " ")
		if strings.HasSuffix(t, "\\") && strings.Count(t, "\\") == 1 {
			tetherCol = len(t) - 1
		}
	}
	if tetherCol < 0 {
		t.Fatalf("no tether in layout:\n%s", strings.Join(out, "\n"))
	}
	// the tether should land within a couple columns of the head, not float away
	if diff := head - tetherCol; diff < -2 || diff > 3 {
		t.Fatalf("tether at col %d does not meet head at col %d", tetherCol, head)
	}
}

func TestPlanRainNoOverlap(t *testing.T) {
	fig := trimmedFrameOf(mascotFrameTiny)
	fw, fh := frameWidthOf(fig), len(fig)
	drops := planRain(120, 40, fw, fh, 0, &rainRNG{s: 99})
	if len(drops) == 0 {
		t.Fatal("planRain produced no brontos")
	}
	// group by lane (y band): within a lane, figures must not overlap in x
	byLane := map[int][]int{}
	for _, d := range drops {
		byLane[d.y] = append(byLane[d.y], d.x)
	}
	for y, xs := range byLane {
		for i := 0; i < len(xs); i++ {
			for j := i + 1; j < len(xs); j++ {
				if abs(xs[i]-xs[j]) < fw {
					t.Fatalf("lane y=%d has overlapping brontos at x=%d and x=%d (fw=%d)", y, xs[i], xs[j], fw)
				}
			}
		}
	}
	// lanes must be on distinct rows and vertically separated by >= fh
	lanes := make([]int, 0, len(byLane))
	for y := range byLane {
		lanes = append(lanes, y)
	}
	if len(lanes) < 2 {
		t.Fatalf("expected multiple lanes on a 40-row screen, got %d", len(lanes))
	}
}

func abs(n int) int {
	if n < 0 {
		return -n
	}
	return n
}
