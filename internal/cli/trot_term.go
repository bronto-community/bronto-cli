package cli

import (
	"context"
	"io"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"golang.org/x/term"

	"github.com/bronto-community/bronto-cli/internal/clierr"
)

// trotBestFile holds the best score, next to the config file.
const trotBestFile = "trot_best"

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
			app, err := newApp(cmd, appOptions{noCredentials: true})
			if err != nil {
				return err
			}
			return runTrot(cmd.Context(), app)
		},
	}
}

func errTrotNeedsTTY() error {
	return clierr.New("usage_requires_tty", "bronto trot needs a terminal. Try it in one.")
}

// runTrot plays the game on the real terminal: raw input, the alternate
// screen and a hidden cursor, all restored on every way out (quit, Ctrl-C,
// a signal, an error or a panic).
func runTrot(ctx context.Context, app *App) error {
	in, out := os.Stdin, os.Stdout
	cols := 80
	if w, _, err := term.GetSize(int(out.Fd())); err == nil && w > 0 {
		cols = w
	}
	cols = max(trotMinCols, min(cols-4, trotMaxCols))
	rng := rand.New(rand.NewPCG(rand.Uint64(), rand.Uint64())) //nolint:gosec // where the cacti go, not a secret
	g := newTrotGame(cols, loadTrotBest(os.Getenv), rng)

	old, err := term.MakeRaw(int(in.Fd()))
	if err != nil {
		return err
	}
	restoreVT := trotEnableVT(out)
	defer func() {
		_ = term.Restore(int(in.Fd()), old)
		_, _ = io.WriteString(app.Stdout, "\x1b[?25h\x1b[?1049l")
		restoreVT()
	}()
	_, _ = io.WriteString(app.Stdout, "\x1b[?1049h\x1b[?25l\x1b[2J")

	keys := make(chan []byte, 8)
	go trotReadKeys(in, keys)
	ticker := time.NewTicker(time.Second / trotFPS)
	defer ticker.Stop()
	saved := g.hi
	save := func(hi int) {
		if hi > saved {
			saved = hi
			saveTrotBest(os.Getenv, hi)
		}
	}
	return trotLoop(ctx, g, app.Stdout, keys, ticker.C, app.Color, save)
}

// trotLoop runs the game until the player quits, the keys run out or ctx
// ends: a key press acts at once, each tick steps the game and redraws it.
// save gets the best score after every crash.
func trotLoop(ctx context.Context, g *trotGame, out io.Writer, keys <-chan []byte, tick <-chan time.Time, color bool, save func(int)) error {
	for {
		select {
		case <-ctx.Done():
			return nil
		case b, ok := <-keys:
			if !ok || trotKeys(g, b) {
				return nil
			}
		case <-tick:
			was := g.state
			g.step()
			if g.state == trotOver && was != trotOver {
				save(g.hi)
			}
			// Raw mode doesn't turn \n into \r\n: send both.
			frame := "\x1b[H" + strings.Join(g.lines(color), "\x1b[K\r\n") + "\x1b[K"
			if _, err := io.WriteString(out, frame); err != nil {
				return err
			}
		}
	}
}

// trotKeys acts on one read of input and reports whether to quit. In raw
// mode Ctrl-C is a plain byte, 0x03.
func trotKeys(g *trotGame, b []byte) (quit bool) {
	s := string(b)
	if strings.ContainsAny(s, "q\x03") || s == "\x1b" {
		return true
	}
	if strings.ContainsAny(s, " w") || strings.Contains(s, "\x1b[A") {
		g.jump()
	}
	if strings.ContainsRune(s, 's') || strings.Contains(s, "\x1b[B") {
		g.drop()
	}
	return false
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

// saveTrotBest writes the best score, silently giving up on any error.
func saveTrotBest(getenv func(string) string, hi int) {
	path := stateFilePath(getenv, trotBestFile)
	if path == "" {
		return
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return
	}
	_ = os.WriteFile(path, []byte(strconv.Itoa(hi)+"\n"), 0o600)
}
