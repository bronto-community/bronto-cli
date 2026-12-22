package cli

import (
	"context"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/spf13/cobra"
	"golang.org/x/term"

	"github.com/bronto-community/bronto-cli/internal/clierr"
	"github.com/bronto-community/bronto-cli/internal/filelock"
	"github.com/bronto-community/bronto-cli/internal/output"
)

// trotBestFile holds the best score, next to the config file.
const trotBestFile = "trot_best"

// trotEscWait is how long a lone ESC waits for the rest of an arrow key's
// sequence before it counts as the Escape key.
const trotEscWait = 50 * time.Millisecond

func newTrotCmd() *cobra.Command {
	return &cobra.Command{
		Use:    "trot",
		Short:  "🦕🌵",
		Hidden: true,
		Args:   cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if !stdinIsTTY() || !stdoutIsTTY() {
				return errTrotNeedsTTY()
			}
			// No newApp: the game needs no config, so a broken config
			// file or environment mustn't keep it from starting.
			noColor, _ := cmd.Flags().GetBool("no-color")
			color := output.ColorEnabled(noColor, true, os.Getenv)
			return runTrot(cmd.Context(), cmd.OutOrStdout(), color)
		},
	}
}

func errTrotNeedsTTY() error {
	return clierr.New("usage_requires_tty", "bronto trot needs a terminal. Try it in one.")
}

// runTrot plays the game on the real terminal: raw input, the alternate
// screen and a hidden cursor, all restored on every way out (quit, Ctrl-C,
// a signal, an error or a panic).
func runTrot(ctx context.Context, out io.Writer, color bool) error {
	in := os.Stdin
	size := func() (int, int) {
		w, h, err := term.GetSize(int(os.Stdout.Fd()))
		if err != nil || w <= 0 || h <= 0 {
			return 1 << 16, 1 << 16 // unknown: assume it fits
		}
		return w, h
	}
	cols, _ := size()
	cols = max(trotMinCols, min(cols-4, trotMaxCols))
	rng := rand.New(rand.NewPCG(rand.Uint64(), rand.Uint64())) //nolint:gosec // where the cacti go, not a secret
	g := newTrotGame(cols, loadTrotBest(os.Getenv), rng)

	old, err := term.MakeRaw(int(in.Fd()))
	if err != nil {
		return err
	}
	restoreVT := trotEnableVT(os.Stdout)
	defer func() {
		_ = term.Restore(int(in.Fd()), old)
		_, _ = io.WriteString(out, "\x1b[?25h\x1b[?1049l")
		restoreVT()
	}()
	_, _ = io.WriteString(out, "\x1b[?1049h\x1b[?25l\x1b[2J")

	keys := make(chan []byte, 8)
	go trotReadKeys(in, keys)
	ticker := time.NewTicker(time.Second / trotFPS)
	defer ticker.Stop()
	save := func(hi int) { saveTrotBest(ctx, os.Getenv, hi) }
	return trotLoop(ctx, g, out, keys, ticker.C, color, save, size)
}

// trotLoop runs the game until the player quits, the keys run out or ctx
// ends: a key press acts at once, each tick steps the game and redraws it.
// save gets the best score after every crash. q, Escape and the end of
// input return nil; Ctrl-C and ctx ending return a cancellation error, so
// the CLI exits 130 as for any interrupt. While the frame doesn't fit the
// terminal (size reports columns, rows), the game pauses and asks for room.
func trotLoop(ctx context.Context, g *trotGame, out io.Writer, keys <-chan []byte, tick <-chan time.Time,
	color bool, save func(int), size func() (int, int)) error {
	var pending []byte           // an escape sequence cut off at the end of a read
	var escWait <-chan time.Time // runs while pending waits for its rest
	lastRows := -1               // rows drawn last time; a change clears the screen
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case b, ok := <-keys:
			if !ok {
				return nil
			}
			buf := append(append([]byte(nil), pending...), b...)
			pending, escWait = nil, nil
			rest, quit, err := trotKeys(g, buf)
			if quit {
				return err
			}
			if len(rest) > 0 {
				pending, escWait = rest, time.After(trotEscWait)
			}
		case <-escWait:
			// Nothing followed: a lone ESC is the Escape key; a cut-off
			// "ESC [" is dropped.
			lone := len(pending) == 1
			pending, escWait = nil, nil
			if lone {
				return nil
			}
		case <-tick:
			frame, fits := trotFit(g, color, size)
			if fits {
				was := g.state
				g.step()
				if g.state == trotOver && was != trotOver {
					save(g.hi)
				}
				frame, _ = trotFit(g, color, size)
			}
			var sb strings.Builder
			if len(frame) != lastRows {
				sb.WriteString("\x1b[2J") // fewer or other lines than before: wipe the leftovers
				lastRows = len(frame)
			}
			// Raw mode doesn't turn \n into \r\n: send both.
			sb.WriteString("\x1b[H" + strings.Join(frame, "\x1b[K\r\n") + "\x1b[K")
			if _, err := io.WriteString(out, sb.String()); err != nil {
				return err
			}
		}
	}
}

// trotFit renders the frame for a terminal of size(): whole when it fits,
// without the story when only the game fits, and otherwise a line asking
// for a bigger window, with fits false so the game waits.
func trotFit(g *trotGame, color bool, size func() (int, int)) (frame []string, fits bool) {
	w, h := size()
	full := g.lines(color)
	if trotFits(full, w, h) {
		return full, true
	}
	game := full[:len(full)-len(trotStory(g))-1] // and the blank line above the story
	if trotFits(game, w, h) {
		return game, true
	}
	return []string{fmt.Sprintf("Make the window at least %d×%d to trot.", trotTextWidth(game), len(game))}, false
}

func trotFits(lines []string, w, h int) bool {
	return len(lines) <= h && trotTextWidth(lines) <= w
}

// trotTextWidth is the widest line's width in columns, color codes aside.
func trotTextWidth(lines []string) int {
	n := 0
	for _, s := range lines {
		n = max(n, utf8.RuneCountInString(trotSGR.ReplaceAllString(s, "")))
	}
	return n
}

// trotKeys acts on input and reports whether to quit, with the error to
// quit with: nil for q or Escape, context.Canceled for Ctrl-C (in raw mode
// a plain byte, 0x03). An escape sequence cut off at the end of b comes
// back as rest, to be completed by the next read.
func trotKeys(g *trotGame, b []byte) (rest []byte, quit bool, err error) {
	for i := 0; i < len(b); i++ {
		switch c := b[i]; c {
		case 0x03:
			return nil, true, context.Canceled
		case 'q':
			return nil, true, nil
		case 0x1b:
			if i+1 == len(b) || (b[i+1] == '[' || b[i+1] == 'O') && i+2 == len(b) {
				return b[i:], false, nil
			}
			if b[i+1] != '[' && b[i+1] != 'O' {
				return nil, true, nil // Escape, then some other key
			}
			switch b[i+2] {
			case 'A':
				g.jump()
			case 'B':
				g.drop()
			}
			i += 2
		case ' ', 'w':
			g.jump()
		case 's':
			g.drop()
		}
	}
	return nil, false, nil
}

// trotReadKeys forwards what r reads, one read at a time, until it fails.
func trotReadKeys(r io.Reader, keys chan<- []byte) {
	defer close(keys)
	buf := make([]byte, 64)
	for {
		n, err := r.Read(buf)
		if n > 0 {
			keys <- append([]byte(nil), buf[:n]...)
		}
		if err != nil {
			return
		}
	}
}

// loadTrotBest reads the best score; anything wrong with the file is 0.
func loadTrotBest(getenv func(string) string) int {
	path := stateFilePath(getenv, trotBestFile)
	if path == "" {
		return 0
	}
	b, err := os.ReadFile(path) // #nosec G304 -- fixed filename under the user's own config dir
	if err != nil {
		return 0
	}
	n, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil || n < 0 {
		return 0
	}
	return n
}

// saveTrotBest writes hi if it beats the score on disk, silently giving up
// on any error. A lock keeps two games ending at once from writing a lower
// score over a higher one.
func saveTrotBest(ctx context.Context, getenv func(string) string, hi int) {
	path := stateFilePath(getenv, trotBestFile)
	if path == "" {
		return
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return
	}
	unlock, err := filelock.Lock(ctx, path+".lock", 200*time.Millisecond)
	if err != nil {
		return
	}
	defer unlock()
	if loadTrotBest(getenv) >= hi {
		return
	}
	_ = os.WriteFile(path, []byte(strconv.Itoa(hi)+"\n"), 0o600)
}
