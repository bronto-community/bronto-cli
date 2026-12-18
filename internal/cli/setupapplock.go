package cli

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/bronto-community/bronto-cli/internal/instrument"
	"github.com/bronto-community/bronto-cli/internal/instrument/agent"
)

// Lock files. The agent adds dependencies to a manifest (package.json, a
// Gemfile) but can't run the package manager that writes its lock file,
// so a committed branch would fail npm ci or a frozen bundle install.
// After the agent, before the commit, bronto updates the lock file of
// each manifest the agent changed: in a temporary copy, like the check
// run (resolving only: npm with --package-lock-only --ignore-scripts,
// bundle lock), copying back only the lock file.

// lockCommand is how a lock file is brought up to date in dir.
type lockCommand struct {
	argv []string
	env  func(dir string) []string
}

var lockCommands = map[string]lockCommand{
	"package-lock.json": {argv: []string{"npm", "install", "--package-lock-only", "--ignore-scripts", "--no-audit", "--no-fund"},
		env: func(string) []string { return []string{"npm_config_global=false"} }},
	// bundler's settings in the copy, so a user's frozen or deployment
	// setting doesn't apply.
	"Gemfile.lock": {argv: []string{"bundle", "lock"},
		env: func(dir string) []string {
			return []string{"BUNDLE_APP_CONFIG=" + filepath.Join(dir, ".bronto-check-bundle", "config"), "BUNDLE_FROZEN=false", "BUNDLE_DEPLOYMENT=false"}
		}},
}

// lockTimeout bounds one lock file update.
const lockTimeout = 3 * time.Minute

// syncLockfiles updates, in dir, the lock file next to each manifest in
// changed (paths relative to dir) that has one. It returns the lock files
// it rewrote and why others couldn't be updated.
func syncLockfiles(ctx context.Context, ui setupUI, dir string, changed []string) (updated, problems []string) {
	var locks []string // relative to dir
	for _, f := range changed {
		lock, ok := agent.LockFiles[filepath.Base(f)]
		if !ok {
			continue
		}
		rel := filepath.Join(filepath.Dir(f), lock)
		if fileIn(dir, rel) {
			locks = append(locks, rel)
		}
	}
	if len(locks) == 0 {
		return nil, nil
	}
	sort.Strings(locks)
	work, cleanup, err := checkCopy(ctx, dir)
	defer cleanup()
	if err != nil {
		return nil, []string{"couldn't copy the app to update " + strings.Join(locks, ", ") + ": " + err.Error()}
	}
	env := checkEnv(instrument.Plan{}, "")
	for _, rel := range locks {
		lc := lockCommands[filepath.Base(rel)]
		if onPath(lc.argv[0]) == "" {
			problems = append(problems, rel+": "+lc.argv[0]+" isn't on PATH")
			continue
		}
		cmd := strings.Join(lc.argv, " ")
		ui.Start("Updating "+rel+" ("+cmd+")…", "\nUpdating "+rel+" ("+cmd+", in a temporary copy)...\n")
		sub := filepath.Join(work, filepath.Dir(rel))
		var out bytes.Buffer
		err := runArgv(ctx, sub, lc.argv, append(append([]string{}, env...), lc.env(work)...), lockTimeout, io.MultiWriter(&out, ui.Output()))
		ui.Stop()
		if ctx.Err() != nil {
			return updated, problems
		}
		if err != nil {
			problems = append(problems, rel+": "+cmd+" failed: "+lastLine(out.String(), err))
			continue
		}
		b, err := os.ReadFile(filepath.Join(work, rel)) // #nosec G304 -- the copy's lock file
		if err != nil {
			problems = append(problems, rel+": "+err.Error())
			continue
		}
		dst := filepath.Join(dir, rel)
		if old, err := os.ReadFile(dst); err == nil && bytes.Equal(old, b) { // #nosec G304 -- the target's lock file
			continue
		}
		info, err := os.Stat(dst)
		if err != nil {
			problems = append(problems, rel+": "+err.Error())
			continue
		}
		if err := os.WriteFile(dst, b, info.Mode().Perm()); err != nil { // #nosec G703 -- the target's own lock file
			problems = append(problems, rel+": "+err.Error())
			continue
		}
		updated = append(updated, filepath.ToSlash(rel))
	}
	return updated, problems
}

// lastLine is the line of a command's output that says what went wrong:
// the first that mentions an error, else the last one, else err.
func lastLine(out string, err error) string {
	lines := strings.Split(strings.TrimSpace(out), "\n")
	for _, l := range lines {
		if strings.Contains(l, "rror") || strings.Contains(l, "Could not") {
			l = strings.TrimSpace(l)
			if len(l) > 300 {
				l = l[:300] + "…"
			}
			return l
		}
	}
	if l := strings.TrimSpace(lines[len(lines)-1]); l != "" {
		return l
	}
	return err.Error()
}
