package cli

import "strings"

// The animated setup renderer's mascots: the hand-drawn mini mascot
// (mascotMini, versioncmd.go) thinks and paces; the compact figure
// (mascotFrameSmall) celebrates at the end. The poses below are variations
// of mascotMini, drawn by hand like it, six cells wide.

// miniWidth is the mini mascot's width in cells.
const miniWidth = 6

var (
	// miniNod lowers the snout: thinking.
	miniNod = []string{"    █▄", " ▄███", "▀ ▀ ▀"}
	// miniBackUp and miniFrontUp lift a leg: with mascotMini, a walk.
	miniBackUp  = []string{"    █▀", " ▄███", "▀   ▀"}
	miniFrontUp = []string{"    █▀", " ▄███", "▀ ▀  "}
)

// miniThinking is the thinking pose for animation frame n: a slow nod.
func miniThinking(n int) []string {
	if n/5%2 == 1 {
		return miniNod
	}
	return mascotMini
}

// miniWalk is the walk cycle's pose for frame n, facing right.
func miniWalk(n int) []string {
	return [][]string{mascotMini, miniBackUp, mascotMini, miniFrontUp}[n%4]
}

// mirrorMini turns a mini pose to face left.
func mirrorMini(rows []string) []string {
	out := make([]string, len(rows))
	for i, r := range rows {
		rs := []rune(r)
		for len(rs) < miniWidth {
			rs = append(rs, ' ')
		}
		for a, b := 0, len(rs)-1; a < b; a, b = a+1, b-1 {
			rs[a], rs[b] = rs[b], rs[a]
		}
		out[i] = string(rs)
	}
	return out
}

// paintMini colors a mini pose's rows (padded to its width) in the
// mascot's yellow.
func paintMini(rows []string, st mascotStyle) []string {
	out := make([]string, len(rows))
	for i, r := range rows {
		pad := strings.Repeat(" ", max(0, miniWidth-len([]rune(r))))
		out[i] = paintMascot(st, r) + pad
	}
	return out
}

// paintMascot colors s in the mascot's yellow (unless monochrome).
func paintMascot(st mascotStyle, s string) string {
	if st.colors == nil || strings.TrimSpace(s) == "" {
		return s
	}
	return "\x1b[38;" + st.colors['y'] + "m" + s + mascotReset
}

// pacePose is the mini mascot pacing a track cols wide at frame n: its
// column, and its pose (facing the way it walks).
func pacePose(n, cols int) (int, []string) {
	span := max(1, cols-miniWidth)
	pos := n % (2 * span)
	if pos < span {
		return pos, miniWalk(n)
	}
	return 2*span - pos, mirrorMini(miniWalk(n))
}

// celebrateFrame is the compact figure under a speech bubble, lifted
// lift pixel rows (0..2) off the ground: frames of a hop.
func celebrateFrame(msg string, lift int, st mascotStyle) []string {
	fig := trimmedFrameOf(mascotFrameSmall)
	rows := make([]string, 0, len(fig)+2)
	for i := 0; i < 2-lift; i++ {
		rows = append(rows, "")
	}
	rows = append(rows, fig...)
	for i := 0; i < lift; i++ {
		rows = append(rows, "")
	}
	art := renderMascotRows(rows, st)
	if lift == 0 && len(art) > 0 && art[0] == "" { // the tether reaches down to the head
		art[0] = strings.Repeat(" ", headColumn(fig)) + "\\"
	}
	return append(bubbleOver(fig, msg), art...)
}
