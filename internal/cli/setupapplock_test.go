package cli

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

// The lock file of a manifest the agent changed is brought up to date in
// a copy and copied back; one that can't be updated is reported.
func TestSyncLockfiles(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses sh scripts as npm and bundle")
	}
	bin := t.TempDir()
	for name, script := range map[string]string{
		// npm: the lock file records what package.json says, and the
		// copy's node_modules must stay out of the tree.
		"npm":    "#!/bin/sh\nmkdir -p node_modules\n{ echo locked; cat package.json; } > package-lock.json\n",
		"bundle": "#!/bin/sh\necho 'Could not find gem' >&2\necho \"  from /usr/bin/bundle:23\" >&2\nexit 7\n",
	} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(script), 0o700); err != nil { // #nosec G306 -- test executables
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	dir := t.TempDir()
	for name, content := range map[string]string{
		"package.json": `{"dependencies":{"@opentelemetry/api":"1.9.0"}}`, "package-lock.json": "old\n",
		"ruby/Gemfile": "gem 'opentelemetry-sdk'\n", "ruby/Gemfile.lock": "old\n",
		"other/package.json": "{}", "other/package-lock.json": "untouched\n",
	} {
		p := filepath.Join(dir, filepath.FromSlash(name))
		_ = os.MkdirAll(filepath.Dir(p), 0o750)
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	ui := &plainUI{app: &App{Stderr: io.Discard}}
	updated, problems := syncLockfiles(context.Background(), ui, dir, []string{"package.json", "ruby/Gemfile", "app.js"})
	if !slices.Equal(updated, []string{"package-lock.json"}) {
		t.Errorf("updated = %v", updated)
	}
	if len(problems) != 1 || !strings.HasPrefix(problems[0], filepath.Join("ruby", "Gemfile.lock")+": bundle lock failed: Could not find gem") {
		t.Errorf("problems = %q", problems)
	}
	if got := readFile(t, filepath.Join(dir, "package-lock.json")); !strings.HasPrefix(got, "locked\n{") {
		t.Errorf("package-lock.json = %q", got)
	}
	for name, want := range map[string]string{"ruby/Gemfile.lock": "old\n", "other/package-lock.json": "untouched\n"} {
		if got := readFile(t, filepath.Join(dir, filepath.FromSlash(name))); got != want {
			t.Errorf("%s = %q, want it untouched", name, got)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "node_modules")); err == nil {
		t.Error("node_modules landed in the tree")
	}
	// Nothing to do without a changed manifest that has a lock file.
	if u, p := syncLockfiles(context.Background(), ui, dir, []string{"main.go"}); u != nil || p != nil {
		t.Errorf("no manifests: %v %v", u, p)
	}
}
