package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// The coding agent may run the smoke command while it works, but not the
// script in the app's directory: it can edit that, and then run whatever
// it wrote. Before the agent starts, pinSmoke copies the script to a new
// temporary directory outside the target, which the agent's edit rules
// don't reach, and the agent's one Bash rule names that copy exactly.
//
// The copy sits in a mirror of the path from the repository's top (or the
// target) down to the script's directory, whose other entries are
// symlinks to the real ones: a script that finds its files next to itself
// ("$(dirname "$0")/requirements.txt", "$here/../mock-llm") still finds
// them. What the script creates next to itself (a .venv) lands in the
// mirror, not the tree.
//
// Node.js is the exception: it resolves a module from its real path, so
// app code reached through the mirror's symlinks would look for packages
// next to the real files and miss a node_modules the script installed in
// the mirror. For a directory on the way with a package.json and no
// node_modules, the tree gets a node_modules symlink to the mirror's
// (where the script installs), removed again when the pinned copy goes.

// plainCommand is a smoke command pinSmoke can pin: a script and plain
// arguments, nothing for a shell to expand.
var plainCommand = regexp.MustCompile(`^[A-Za-z0-9_./=:@%+,-]+( [A-Za-z0-9_./=:@%+,-]+)*$`)

// pinSmoke pins the smoke command's script (dir is the resolved target)
// and returns the command that runs the pinned copy, and a cleanup that
// removes it. A command that isn't a script in the target with plain
// arguments (make smoke, npm run smoke) can't be pinned: "" and no error,
// and the agent doesn't get it.
func pinSmoke(ctx context.Context, dir, smoke string) (string, func(), error) {
	none := func() {}
	if !plainCommand.MatchString(smoke) {
		return "", none, nil
	}
	fields := strings.Fields(smoke)
	script := filepath.FromSlash(fields[0])
	if !filepath.IsAbs(script) {
		if !strings.ContainsRune(fields[0], '/') {
			return "", none, nil // a command on PATH, not a file here
		}
		script = filepath.Join(dir, script)
	}
	real, err := filepath.EvalSymlinks(script)
	if err != nil {
		return "", none, nil //nolint:nilerr // not a file: not pinnable
	}
	if info, err := os.Stat(real); err != nil || !info.Mode().IsRegular() {
		return "", none, nil //nolint:nilerr // not a regular file: not pinnable
	}
	root := dir
	if top, err := gitIn(ctx, dir, "rev-parse", "--show-toplevel"); err == nil && top != "" {
		if r, err := filepath.EvalSymlinks(top); err == nil {
			root = r
		}
	}
	rel, err := filepath.Rel(root, real)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", none, nil //nolint:nilerr // outside the repository: not pinned
	}
	tmp, err := os.MkdirTemp("", "bronto-smoke-")
	if err != nil {
		return "", none, err
	}
	var bridges []string
	cleanup := func() {
		for _, b := range bridges {
			removeBridge(b, tmp)
		}
		bridges = nil
		_ = os.RemoveAll(tmp)
	}
	pinned, bridges, err := mirrorScript(root, rel, tmp)
	if err != nil {
		cleanup()
		return "", none, err
	}
	cmd := strings.Join(append([]string{filepath.ToSlash(pinned)}, fields[1:]...), " ")
	if !plainCommand.MatchString(cmd) {
		cleanup()
		return "", none, nil // the temporary path needs quoting
	}
	return cmd, cleanup, nil
}

// mirrorScript copies root/rel to tmp/rel (read and execute only) and
// mirrors the directories on the way: real directories down the path,
// symlinks to everything else in them. It returns the copy and the
// node_modules symlinks it put in the tree (see above).
func mirrorScript(root, rel, tmp string) (string, []string, error) {
	parts := strings.Split(filepath.ToSlash(rel), "/")
	src, dst := root, tmp
	var bridges []string
	for i, part := range parts {
		entries, err := os.ReadDir(src)
		if err != nil {
			return "", bridges, err
		}
		for _, e := range entries {
			if e.Name() == part || e.Name() == ".git" {
				continue
			}
			if err := os.Symlink(filepath.Join(src, e.Name()), filepath.Join(dst, e.Name())); err != nil {
				return "", bridges, err
			}
		}
		if fileIn(src, "package.json") {
			if _, err := os.Lstat(filepath.Join(src, "node_modules")); errors.Is(err, os.ErrNotExist) {
				// Dangling until the script installs there: a script that
				// installs only when node_modules is missing still does.
				if err := os.Symlink(filepath.Join(dst, "node_modules"), filepath.Join(src, "node_modules")); err != nil {
					return "", bridges, err
				}
				bridges = append(bridges, filepath.Join(src, "node_modules"))
			}
		}
		src, dst = filepath.Join(src, part), filepath.Join(dst, part)
		if i < len(parts)-1 {
			if err := os.Mkdir(dst, 0o700); err != nil {
				return "", bridges, err
			}
		}
	}
	b, err := os.ReadFile(src) // #nosec G304 -- the user's own smoke script
	if err != nil {
		return "", bridges, err
	}
	if err := os.WriteFile(dst, b, 0o500); err != nil { // #nosec G306,G703 -- a script to run, readable by the user only, in our own temporary directory
		return "", bridges, fmt.Errorf("pin the smoke script: %w", err)
	}
	return dst, bridges, nil
}

// removeBridge removes a node_modules symlink mirrorScript put in the
// tree, if it is still the one pointing into tmp.
func removeBridge(link, tmp string) {
	if target, err := os.Readlink(link); err == nil && strings.HasPrefix(target, tmp+string(filepath.Separator)) {
		_ = os.Remove(link)
	}
}
