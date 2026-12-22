package cli

import (
	"bytes"
	"context"
	"errors"
	"math/rand/v2"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/bronto-community/bronto-cli/internal/clierr"
)

func newTestTrot(seed uint64) *trotGame {
	return newTrotGame(76, 0, rand.New(rand.NewPCG(seed, seed)))
}

// trotBot jumps when the next cactus is close enough to clear it.
func trotBot(g *trotGame) {
	for _, o := range g.obstacles {
		if o.x+float64(trotWidth(o.pix)) >= trotBX {
			if o.x-(trotBX+5) < g.speed*3+1 {
				g.jump()
			}
			return
		}
	}
}

func TestTrotSpritesComeFromTheMiniMascot(t *testing.T) {
	body := []string{"....##", "....#.", "..###.", ".####."}
	for _, tc := range []struct {
		name string
		got  []trotPt
		feet string
	}{
		{"stand", trotStand, "#.#.#."},
		{"run1", trotRun1, "#.#..."},
		{"run2", trotRun2, "#...#."},
	} {
		want := trotSprite(append(append([]string(nil), body...), tc.feet)...)
		if !samePixels(tc.got, want) {
			t.Errorf("%s = %v, want %v", tc.name, tc.got, want)
		}
	}
}

func samePixels(a, b []trotPt) bool {
	set := func(s []trotPt) map[trotPt]bool {
		m := map[trotPt]bool{}
		for _, p := range s {
			m[p] = true
		}
		return m
	}
	return reflect.DeepEqual(set(a), set(b))
}

func TestTrotBotRunsTheWholeRetention(t *testing.T) {
	for _, seed := range []uint64{1, 2, 3, 7, 42} {
		g := newTestTrot(seed)
		g.jump()
		for f := 0; f < 6000 || g.score() < trotRetentionDays; f++ {
			trotBot(g)
			g.step()
			if g.state == trotOver {
				t.Fatalf("seed %d: crashed at frame %d, day %d, speed %.2f", seed, f, g.score(), g.speed)
			}
			if f > 20000 {
				t.Fatalf("seed %d: still at day %d after %d frames", seed, g.score(), f)
			}
		}
		if g.speed != trotSpeedMax {
			t.Errorf("seed %d: speed %.2f at day %d, want top speed %.2f", seed, g.speed, g.score(), trotSpeedMax)
		}
	}
}

func TestTrotFirstCactusComesSoon(t *testing.T) {
	for _, seed := range []uint64{1, 2, 3, 7, 42} {
		g := newTestTrot(seed)
		g.jump() // the first press starts the run with a jump
		f := 0
		for ; g.state != trotOver && f <= 70; f++ {
			g.step()
		}
		if g.state != trotOver {
			t.Errorf("seed %d: still running after %d frames without jumping", seed, f)
		}
	}
}

func TestTrotClustersFitOneJump(t *testing.T) {
	for _, seed := range []uint64{1, 2, 3} {
		g := newTestTrot(seed)
		for _, speed := range []float64{trotSpeed0, 0.6, 0.8, 1.0, trotSpeedMax} {
			g.speed = speed
			room := max(speed*22-5, 5)
			for range 500 {
				pix := g.cluster()
				if len(pix) == 0 {
					t.Fatalf("empty cluster at speed %.2f", speed)
				}
				if w := trotWidth(pix); float64(w) > room {
					t.Fatalf("cluster %d wide at speed %.2f, room %.1f", w, speed, room)
				}
				for _, p := range pix {
					if p.y > 0 {
						t.Fatalf("cluster pixel %v below the ground", p)
					}
				}
			}
		}
	}
}

func trotText(g *trotGame) string { return strings.Join(g.lines(false), "\n") }

func TestTrotStory(t *testing.T) {
	n := strconv.Itoa(trotRetentionDays)
	g := newTestTrot(1)
	text := trotText(g)
	for _, want := range []string{"The retention run", "Press space to run", "for " + n + " days", "DAY 000 / " + n, "BEST 000"} {
		if !strings.Contains(text, want) {
			t.Errorf("ready screen lacks %q:\n%s", want, text)
		}
	}

	g.state, g.dist = trotOver, trotDayCols // one day
	text = trotText(g)
	if !strings.Contains(text, "Your logs made it 1 day. Bronto keeps them "+n+".") {
		t.Errorf("one day isn't singular:\n%s", text)
	}
	if !strings.Contains(text, "Game over — press space to run again") {
		t.Errorf("no game-over hint:\n%s", text)
	}

	g.dist = 2 * trotDayCols
	if text = trotText(g); !strings.Contains(text, "made it 2 days.") {
		t.Errorf("two days isn't plural:\n%s", text)
	}

	g.state, g.dist = trotRunning, float64(trotRetentionDays*trotDayCols)
	text = trotText(g)
	if !strings.Contains(text, n+" days: as long as Bronto keeps your logs. Keep going.") {
		t.Errorf("no milestone message:\n%s", text)
	}
	if strings.Contains(text, "/ "+n) {
		t.Errorf("the goal is still shown past it:\n%s", text)
	}

	g.state, g.dist = trotOver, float64((trotRetentionDays+3)*trotDayCols)
	if text = trotText(g); !strings.Contains(text, "made it "+strconv.Itoa(trotRetentionDays+3)+" days: longer than Bronto keeps them.") {
		t.Errorf("no beyond-retention message:\n%s", text)
	}
}

// TestTrotRetentionIsOneConstant keeps every mention of the retention
// derived from trotRetentionDays, so changing it changes all the text.
func TestTrotRetentionIsOneConstant(t *testing.T) {
	n := strconv.Itoa(trotRetentionDays)
	files, err := filepath.Glob("trot*.go")
	if err != nil {
		t.Fatal(err)
	}
	count := 0
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		b, err := os.ReadFile(f) // #nosec G304 -- this package's sources
		if err != nil {
			t.Fatal(err)
		}
		src := string(b)
		count += strings.Count(src, n)
		if strings.Contains(strings.ToLower(src), "year") {
			t.Errorf("%s mentions a year: derive it from trotRetentionDays", f)
		}
	}
	if count != 1 {
		t.Errorf("%s appears %d times in the trot sources, want once (the constant)", n, count)
	}
	g := newTestTrot(1)
	for _, st := range []trotState{trotReady, trotRunning, trotOver} {
		g.state = st
		if text := strings.ToLower(trotText(g)); strings.Contains(text, "year") {
			t.Errorf("rendered text mentions a year:\n%s", text)
		}
	}
}

func TestTrotRender(t *testing.T) {
	g := newTestTrot(3)
	g.jump()
	for range 40 {
		g.step()
	}
	plain := g.lines(false)
	if strings.Contains(strings.Join(plain, ""), "\x1b") {
		t.Fatalf("color-off render has escapes:\n%q", plain)
	}
	// Status, blank, the game area, floor, dots, blank, then the story.
	if len(plain) != 2+trotPH/2+3+len(trotStory(g)) {
		t.Fatalf("got %d lines", len(plain))
	}
	floor := plain[2+trotPH/2]
	if floor != trotIndent+strings.Repeat("▔", g.w) {
		t.Errorf("floor = %q", floor)
	}
	for i, l := range plain[:2+trotPH/2+2] {
		if n := len([]rune(l)); i != 1 && n != g.w+len(trotIndent) {
			t.Errorf("line %d is %d wide, want %d: %q", i, n, g.w+len(trotIndent), l)
		}
	}
	colored := strings.Join(g.lines(true), "\n")
	for _, sgr := range []string{trotBrontoSGR, trotCactusSGR, trotFloorSGR, trotDotsSGR} {
		if !strings.Contains(colored, sgr) {
			t.Errorf("color render lacks %q", sgr)
		}
	}
	// Narrow playfields never pad negatively.
	narrow := newTrotGame(trotMinCols, 0, rand.New(rand.NewPCG(1, 1)))
	narrow.state = trotOver
	_ = narrow.lines(false)
}

func TestTrotRestartWaits(t *testing.T) {
	g := newTestTrot(1)
	g.jump()
	for g.state != trotOver {
		g.step()
	}
	g.jump()
	if g.state != trotOver {
		t.Fatal("restarted the moment it crashed")
	}
	for range trotRestart + 1 {
		g.step()
	}
	g.jump()
	if g.state != trotRunning || g.dist != 0 {
		t.Fatalf("no restart after the delay: state %v dist %v", g.state, g.dist)
	}
}

func TestTrotLoopKeys(t *testing.T) {
	for _, tc := range []struct{ name, key string }{{"q", "q"}, {"ctrl-c", "\x03"}, {"esc", "\x1b"}} {
		t.Run(tc.name, func(t *testing.T) {
			g := newTestTrot(1)
			keys := make(chan []byte, 2)
			tick := make(chan time.Time)
			var out bytes.Buffer
			done := make(chan error, 1)
			go func() { done <- trotLoop(context.Background(), g, &out, keys, tick, false, func(int) {}) }()
			keys <- []byte(" ")
			tick <- time.Time{}
			keys <- []byte(tc.key)
			select {
			case err := <-done:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("loop didn't quit")
			}
			if g.state != trotRunning {
				t.Errorf("space didn't start the run: %v", g.state)
			}
			if !strings.Contains(out.String(), "\x1b[K\r\n") {
				t.Errorf("frame lines don't end in \\r\\n: %q", out.String())
			}
		})
	}
}

func TestTrotLoopSavesBestOnCrash(t *testing.T) {
	g := newTestTrot(1)
	g.jump()
	keys := make(chan []byte)
	tick := make(chan time.Time)
	var saved []int
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- trotLoop(ctx, g, &bytes.Buffer{}, keys, tick, true, func(hi int) { saved = append(saved, hi) })
	}()
	for range 120 {
		tick <- time.Time{}
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if len(saved) != 1 {
		t.Fatalf("saved %v, want once on the crash", saved)
	}
}

func TestTrotBestFile(t *testing.T) {
	dir := t.TempDir()
	getenv := func(k string) string {
		if k == "BRONTO_CONFIG_DIR" {
			return dir
		}
		return ""
	}
	if got := loadTrotBest(getenv); got != 0 {
		t.Fatalf("no file: best %d", got)
	}
	saveTrotBest(getenv, 42)
	if got := loadTrotBest(getenv); got != 42 {
		t.Fatalf("best %d, want 42", got)
	}
	if _, err := os.Stat(filepath.Join(dir, "bronto", trotBestFile)); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "bronto", trotBestFile), []byte("garbage"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := loadTrotBest(getenv); got != 0 {
		t.Fatalf("garbage file: best %d", got)
	}
}

func TestTrotNeedsATerminal(t *testing.T) {
	oldOut, oldIn := stdoutIsTTY, stdinIsTTY
	stdoutIsTTY, stdinIsTTY = func() bool { return true }, func() bool { return false }
	t.Cleanup(func() { stdoutIsTTY, stdinIsTTY = oldOut, oldIn })
	root := NewRootCmd()
	root.SetOut(&bytes.Buffer{})
	root.SetErr(&bytes.Buffer{})
	root.SetArgs([]string{"trot"})
	err := root.Execute()
	var ce *clierr.Error
	if !errors.As(err, &ce) {
		t.Fatalf("err = %v, want a typed error", err)
	}
	if ce.Message != "bronto trot needs a terminal. Try it in one." || clierr.ExitCode(err) == 0 {
		t.Fatalf("err = %q (%s), exit %d", ce.Message, ce.Code, clierr.ExitCode(err))
	}
}
