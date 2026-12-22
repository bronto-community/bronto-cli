package cli

import (
	"fmt"
	"math"
	"math/rand/v2"
	"regexp"
	"strings"
	"unicode/utf8"
)

// `bronto trot` is a hidden easter egg: the retention run, a side-scrolling
// runner after the bronto.io 404 page. The mini mascot runs, cacti come in
// from the right, and every DAY_COLS columns run is one day of retention.
// This file is the game itself, with no terminal in it: trot_term.go runs it.

// Physics and layout. Heights are in pixels, two per text row.
const (
	trotFPS      = 30
	trotPH       = 20          // game area height in pixels (2 per text row)
	trotFeet     = trotPH - 2  // feet row: even, so the sprite sits on the half-block grid
	trotBX       = 4           // the runner's column
	trotG        = 0.13        // gravity, px/frame²
	trotV0       = 1.85        // jump speed, px/frame (about 13 px high, 28 frames)
	trotSpeed0   = 0.5         // cols/frame at the start
	trotSpeedMax = 1.3         // cols/frame at the top
	trotDayCols  = 15          // columns run per day: a day a second at the start
	trotMinCols  = 40          // narrowest playfield
	trotMaxCols  = 100         // widest playfield
	trotIndent   = "  "        // left margin of every line
	trotRestart  = trotFPS / 2 // frames after a crash before space restarts
)

// trotRetentionDays is how long Bronto keeps logs. All text derives from
// it: change it here and nowhere else.
const trotRetentionDays = 365

// Colors, 256-color: all mid-tones, so they read on light and dark themes.
const (
	trotBrontoSGR = "\x1b[38;5;220m" // the mascot yellow, as in version --verbose
	trotCactusSGR = "\x1b[38;5;71m"  // green
	trotFloorSGR  = "\x1b[38;5;137m" // sand
	trotCloudSGR  = "\x1b[38;5;187m" // the website's tan clouds
	trotDotsSGR   = "\x1b[38;5;245m" // grey
	trotFgReset   = "\x1b[39m"
)

type trotPt struct{ x, y int }

// trotSprite reads pixel art: '#' is ink.
func trotSprite(rows ...string) []trotPt {
	var out []trotPt
	for y, r := range rows {
		for x, c := range r {
			if c == '#' {
				out = append(out, trotPt{x, y})
			}
		}
	}
	return out
}

// halfBlockPixels turns half-block art (two stacked pixels per cell) back
// into pixels.
func halfBlockPixels(rows []string) []trotPt {
	var out []trotPt
	for r, row := range rows {
		for x, c := range []rune(row) {
			if c == '█' || c == '▀' {
				out = append(out, trotPt{x, 2 * r})
			}
			if c == '█' || c == '▄' {
				out = append(out, trotPt{x, 2*r + 1})
			}
		}
	}
	return out
}

// trotWithout returns s minus the pixel p.
func trotWithout(s []trotPt, p trotPt) []trotPt {
	out := make([]trotPt, 0, len(s))
	for _, q := range s {
		if q != p {
			out = append(out, q)
		}
	}
	return out
}

func trotWidth(s []trotPt) int {
	w := 0
	for _, p := range s {
		w = max(w, p.x+1)
	}
	return w
}

func trotHeight(s []trotPt) int {
	h := 0
	for _, p := range s {
		h = max(h, p.y+1)
	}
	return h
}

// The runner is the smallest mascot (version --verbose), standing on three
// feet; the two run poses each lift one.
var (
	trotStand = halfBlockPixels(mascotMini)
	trotRun1  = trotWithout(trotStand, trotPt{4, 4})
	trotRun2  = trotWithout(trotStand, trotPt{2, 4})
)

// trotCacti all have arms: no sticks.
var trotCacti = [][]trotPt{
	trotSprite("#.#", "###", ".#.", ".#."),
	trotSprite("#..", "#.#", "###", ".#.", ".#."),
	trotSprite("..#..", "#.#.#", "#####", "..#..", "..#.."),
	trotSprite("..#..", "#.#..", "#.#.#", "###.#", "..###", "..#.."),
}

var trotCloud = trotSprite("..####..", "########")

type trotState int

const (
	trotReady trotState = iota
	trotRunning
	trotOver
)

// trotObstacle is a cluster of cacti; its pixels sit with their bottom at
// y=0 (y <= 0), so FEET+y puts them on the ground.
type trotObstacle struct {
	x   float64
	pix []trotPt
}

type trotDot struct {
	x  float64
	ch rune
}

// trotGame is the whole game state. step advances it one frame; lines
// renders it.
type trotGame struct {
	w     int // playfield width in columns
	hi    int // best score
	rng   *rand.Rand
	frame int

	clouds []float64
	dots   []trotDot

	h, vy     float64 // height above the ground and vertical speed, px
	dist      float64 // columns run
	speed     float64 // columns per frame
	obstacles []trotObstacle
	untilNext float64 // columns until the next cluster
	state     trotState
	deadAt    int
	spawned   bool // the first cluster is out
}

func newTrotGame(cols, hi int, rng *rand.Rand) *trotGame {
	g := &trotGame{w: cols, hi: hi, rng: rng}
	g.clouds = []float64{g.uniform(float64(cols)), g.uniform(float64(cols))}
	dotChars := []rune("..·˙")
	for range cols / 4 {
		x := g.uniform(float64(cols))
		g.dots = append(g.dots, trotDot{x, dotChars[rng.IntN(len(dotChars))]})
	}
	g.reset()
	g.state = trotReady
	return g
}

// uniform is a random float in [0, b).
func (g *trotGame) uniform(b float64) float64 { return b * g.rng.Float64() }

func (g *trotGame) reset() {
	g.h, g.vy, g.dist = 0, 0, 0
	g.speed = trotSpeed0
	g.obstacles = nil
	g.untilNext = 0
	g.state = trotRunning
	g.deadAt = 0
	g.spawned = false
}

// score is the days run.
func (g *trotGame) score() int { return int(g.dist / trotDayCols) }

func (g *trotGame) jump() {
	switch g.state {
	case trotReady:
		g.reset()
	case trotOver:
		if g.frame-g.deadAt > trotRestart {
			g.reset()
		}
		return
	}
	if g.h == 0 {
		g.vy = trotV0
	}
}

func (g *trotGame) drop() {
	if g.state == trotRunning && g.h > 0 {
		g.vy = min(g.vy, -trotV0)
	}
}

// cluster picks one to three cacti, never wider than one jump clears:
// about 22 frames above cactus height.
func (g *trotGame) cluster() []trotPt {
	room := max(g.speed*22-5, 5)
	counts := []int{1, 1, 1, 2, 2, 3}
	n := counts[g.rng.IntN(len(counts))]
	var pix []trotPt
	x := 0
	for range n {
		var fits [][]trotPt
		for _, c := range trotCacti {
			if float64(x+trotWidth(c)) <= room {
				fits = append(fits, c)
			}
		}
		if len(fits) == 0 {
			break
		}
		c := fits[g.rng.IntN(len(fits))]
		h := trotHeight(c)
		for _, p := range c {
			pix = append(pix, trotPt{x + p.x, p.y - h + 1})
		}
		x += trotWidth(c) + 1
	}
	return pix
}

func (g *trotGame) step() {
	g.frame++
	// Scenery moves even before the run starts, slowly.
	drift := 0.0
	if g.state == trotRunning {
		drift = g.speed
	}
	lowest := math.Inf(1)
	for i := range g.clouds {
		g.clouds[i] -= 0.08 + drift*0.1
		lowest = min(lowest, g.clouds[i])
	}
	if lowest < -10 || len(g.clouds) < 2 {
		kept := g.clouds[:0]
		for _, c := range g.clouds {
			if c > -10 {
				kept = append(kept, c)
			}
		}
		kept = append(kept, float64(g.w)+g.uniform(20))
		g.clouds = kept
	}
	if g.state != trotRunning {
		return
	}
	for i := range g.dots {
		g.dots[i].x -= drift
		if g.dots[i].x <= -1 {
			g.dots[i].x += float64(g.w) + 1
		}
	}

	g.dist += g.speed
	// Speeds up steadily, reaching top speed at 90% of the retention.
	top := trotRetentionDays * 0.9
	g.speed = trotSpeed0 + (trotSpeedMax-trotSpeed0)*min(float64(g.score()), top)/top

	if g.h > 0 || g.vy > 0 {
		g.h += g.vy
		g.vy -= trotG
		if g.h <= 0 {
			g.h, g.vy = 0, 0
		}
	}

	kept := g.obstacles[:0]
	for _, o := range g.obstacles {
		o.x -= g.speed
		if o.x > -12 {
			kept = append(kept, o)
		}
	}
	g.obstacles = kept
	g.untilNext -= g.speed
	if g.untilNext <= 0 {
		pix := g.cluster()
		// The first cluster starts on screen, about 2 s away; the rest come
		// in from the edge.
		x := float64(g.w)
		if !g.spawned {
			x = trotBX + 30
		}
		g.spawned = true
		g.obstacles = append(g.obstacles, trotObstacle{x, pix})
		air := 2 * trotV0 / trotG * g.speed // columns covered by one jump
		g.untilNext = float64(trotWidth(pix)) + air*1.2 + 6 + g.uniform(35)
	}

	body := map[trotPt]bool{}
	for _, p := range g.brontoPixels() {
		body[p] = true
	}
	for _, o := range g.obstacles {
		ox := int(math.RoundToEven(o.x))
		for _, p := range o.pix {
			if body[trotPt{ox + p.x, trotFeet + p.y}] {
				g.state = trotOver
				g.deadAt = g.frame
				g.hi = max(g.hi, g.score())
				return
			}
		}
	}
}

// brontoPixels places the runner, in whole cells so it is crisp in the
// air too.
func (g *trotGame) brontoPixels() []trotPt {
	pose := trotStand
	if g.state == trotRunning && g.h == 0 {
		pose = trotRun2
		if (g.frame/3)%2 == 1 {
			pose = trotRun1
		}
	}
	top := trotFeet - 4 - 2*int(math.RoundToEven(g.h/2))
	out := make([]trotPt, len(pose))
	for i, p := range pose {
		out[i] = trotPt{trotBX + p.x, top + p.y}
	}
	return out
}

// trotDays says n days, singular for one.
func trotDays(n int) string {
	if n == 1 {
		return "1 day"
	}
	return fmt.Sprintf("%d days", n)
}

// trotStory is the text under the game: the retention run.
func trotStory(g *trotGame) []string {
	score := g.score()
	var msg string
	switch {
	case g.state == trotOver && score > trotRetentionDays:
		msg = fmt.Sprintf("Your logs made it %s: longer than Bronto keeps them.", trotDays(score))
	case g.state == trotOver && score == trotRetentionDays:
		msg = fmt.Sprintf("Your logs made it %s: as long as Bronto keeps them.", trotDays(score))
	case g.state == trotOver:
		msg = fmt.Sprintf("Your logs made it %s. Bronto keeps them %d.", trotDays(score), trotRetentionDays)
	case g.state == trotRunning && score >= trotRetentionDays:
		msg = fmt.Sprintf("%s: as long as Bronto keeps your logs. Keep going.", trotDays(trotRetentionDays))
	}
	return []string{
		"\x1b[1mThe retention run\x1b[22m",
		"",
		fmt.Sprintf("Bronto keeps every log for %s. Can you outrun the cacti that long?", trotDays(trotRetentionDays)),
		"",
		msg,
		"",
		"\x1b[2mspace jump   ↓ drop   q quit\x1b[22m",
	}
}

var trotSGR = regexp.MustCompile(`\x1b\[[0-9;]*m`)

// Pixel kinds, by priority: the runner over cacti over clouds.
const (
	trotNone byte = iota
	trotCloudKind
	trotCactusKind
	trotBrontoKind
)

var trotKindSGR = map[byte]string{
	trotBrontoKind: trotBrontoSGR,
	trotCactusKind: trotCactusSGR,
	trotCloudKind:  trotCloudSGR,
	trotNone:       trotFgReset,
}

// lines renders the frame: the status line, the game area in half-blocks,
// the floor, the dots under it and the story. color false gives plain text.
func (g *trotGame) lines(color bool) []string {
	var grid [trotPH][]byte
	for y := range grid {
		grid[y] = make([]byte, g.w)
	}
	plot := func(x, y int, k byte) {
		if x >= 0 && x < g.w && y >= 0 && y < trotPH && k > grid[y][x] {
			grid[y][x] = k
		}
	}
	for i, cx := range g.clouds {
		x0 := int(math.RoundToEven(cx))
		for _, p := range trotCloud {
			plot(x0+p.x, 2+4*(i%2)+p.y, trotCloudKind)
		}
	}
	for _, o := range g.obstacles {
		ox := int(math.RoundToEven(o.x))
		for _, p := range o.pix {
			plot(ox+p.x, trotFeet+p.y, trotCactusKind)
		}
	}
	for _, p := range g.brontoPixels() {
		plot(p.x, p.y, trotBrontoKind)
	}

	out := make([]string, 0, trotPH/2+12)
	left := map[trotState]string{
		trotReady:   "Press space to run",
		trotRunning: "",
		trotOver:    "Game over — press space to run again",
	}[g.state]
	right := fmt.Sprintf("BEST %03d   ", g.hi)
	score := fmt.Sprintf("DAY %03d", g.score())
	if g.score() < trotRetentionDays {
		score += fmt.Sprintf(" / %d", trotRetentionDays)
	}
	pad := strings.Repeat(" ", max(0, g.w-utf8.RuneCountInString(left)-len(right)-len(score)))
	out = append(out, "\x1b[2m"+left+pad+right+"\x1b[22m\x1b[1m"+score+"\x1b[22m", "")

	for r := 0; r < trotPH/2; r++ {
		var sb strings.Builder
		cur := trotNone
		for x := 0; x < g.w; x++ {
			t, b := grid[2*r][x], grid[2*r+1][x]
			var ch string
			k := cur
			switch {
			case t != trotNone && b != trotNone && t == b:
				ch, k = "█", t
			case t != trotNone && b != trotNone && t > b:
				ch, k = "▀", t // two kinds share a cell: the more important one wins
			case t != trotNone && b != trotNone:
				ch, k = "▄", b
			case t != trotNone:
				ch, k = "▀", t
			case b != trotNone:
				ch, k = "▄", b
			default:
				ch = " "
			}
			if k != cur {
				sb.WriteString(trotKindSGR[k])
				cur = k
			}
			sb.WriteString(ch)
		}
		sb.WriteString(trotFgReset)
		out = append(out, sb.String())
	}
	out = append(out, trotFloorSGR+strings.Repeat("▔", g.w)+trotFgReset)
	dots := []rune(strings.Repeat(" ", g.w))
	for _, d := range g.dots {
		if x := int(math.RoundToEven(d.x)); x >= 0 && x < g.w {
			dots[x] = d.ch
		}
	}
	out = append(out, trotDotsSGR+string(dots)+trotFgReset, "")
	out = append(out, trotStory(g)...)
	for i, s := range out {
		if !color {
			s = trotSGR.ReplaceAllString(s, "")
		}
		out[i] = trotIndent + s
	}
	return out
}
