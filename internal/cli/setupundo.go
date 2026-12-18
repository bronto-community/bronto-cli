package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/bronto-community/bronto-cli/internal/clierr"
	"github.com/bronto-community/bronto-cli/internal/instrument"
	"github.com/spf13/cobra"
)

// bronto setup app|compose|cluster --undo removes exactly what the
// target's manifest (setupmanifest.go) lists: it stops what setup started
// (compose containers, cluster Helm releases), puts back or deletes the
// files, removes the lines it added (.env, .gitignore), switches away from
// and deletes the branch it committed to, deletes the secret and namespace
// it created, and last revokes the keys it created. Something changed since
// setup (a file's hash, a branch with more commits) stops it: a terminal
// asks, --force goes ahead. A branch with commits of the user's is never
// deleted.

// undoStep is one thing --undo does.
type undoStep struct {
	Action string `json:"action"` // stop, restore, delete, remove-line, switch-branch, delete-branch, uninstall, revoke
	What   string `json:"what"`
	// Changed: it changed since setup; --undo goes ahead only with
	// --force (or a yes on a terminal).
	Changed bool   `json:"changed,omitempty"`
	Note    string `json:"note,omitempty"`
	// run does it; done updates the manifest after it worked, failed
	// after it didn't (what a rerun needs to retry it).
	run    func(ctx context.Context) error
	done   func(m *setupManifest)
	failed func(m *setupManifest)
}

// undoPlan is what --undo shows (JSON with -o json).
type undoPlan struct {
	Kind   instrument.TargetKind `json:"kind"`
	Target string                `json:"target"`
	Steps  []undoStep            `json:"steps"`
}

func runUndo(cmd *cobra.Command, f instrumentFlags, t instrument.Target) error {
	app, err := newApp(cmd, appOptions{noCredentials: true})
	if err != nil {
		return err
	}
	ctx := cmd.Context()
	target := manifestTarget(ctx, t)
	man, err := readManifest(t.Kind, target)
	if err != nil {
		return clierr.New("config_parse_error", "can't read the setup record: "+err.Error())
	}
	if man == nil {
		return clierr.New("usage_invalid_args", "nothing to undo: this machine has no record of bronto setup "+string(t.Kind)+" for "+target).
			WithHint("--undo only removes what bronto setup recorded here (in last-setup.json next to the CLI's config).")
	}
	plan := undoPlan{Kind: t.Kind, Target: target, Steps: undoSteps(ctx, cmd, *man)}
	if err := onboardingOutput(app, plan, undoText(plan)); err != nil {
		return err
	}
	if app.DryRun || len(plan.Steps) == 0 {
		if len(plan.Steps) == 0 && !app.DryRun {
			return finishUndo(t.Kind, target, nil)
		}
		return nil
	}
	var changed []string
	for _, s := range plan.Steps {
		if s.Changed {
			changed = append(changed, s.What)
		}
	}
	interactiveTTY := app.StdoutIsTTY && stdinIsTTY()
	if len(changed) > 0 && !f.force {
		if f.yes || !interactiveTTY {
			return clierr.New("config_changed", "changed since bronto setup added it: "+strings.Join(changed, "; ")).
				WithHint("Rerun with --force to undo it all the same (those changes are lost), or undo them by hand.")
		}
		ok, err := confirm(cmd, app, "Some of it changed since setup. Undo anyway, losing those changes? [y/N]: ", false)
		if err != nil || !ok {
			if err == nil {
				app.Notef("Nothing changed.\n")
			}
			return err
		}
	} else if !f.yes {
		if !interactiveTTY {
			return clierr.New("usage_confirmation_required", "undoing requires confirmation").
				WithHint("Show this plan to the user, then rerun with --yes; or pass --dry-run to only see it.")
		}
		ok, err := confirm(cmd, app, "Undo? [y/N]: ", false)
		if err != nil || !ok {
			if err == nil {
				app.Notef("Nothing changed.\n")
			}
			return err
		}
	}
	left := *man
	var failed []string
	for _, s := range plan.Steps {
		if s.run == nil {
			continue
		}
		if err := s.run(ctx); err != nil {
			failed = append(failed, s.What+": "+err.Error())
			app.Notef("✗ %s %s: %v\n", s.Action, s.What, err)
			if s.failed != nil {
				s.failed(&left)
			}
			continue
		}
		app.Notef("✓ %s %s\n", s.Action, s.What)
		if s.done != nil {
			s.done(&left)
		}
	}
	if err := finishUndo(t.Kind, target, &left); err != nil {
		app.Notef("! couldn't update the setup record: %v\n", err)
	}
	if len(failed) > 0 {
		return clierr.New("instrument_undo_failed", "not everything could be undone:\n"+strings.Join(failed, "\n")).
			WithHint("Fix the cause and rerun --undo: it retries only what is left.")
	}
	app.Notef("Undone.\n")
	return nil
}

// finishUndo writes back what is left of the manifest (nothing: the entry
// goes), and forgets the target as the last setup.
func finishUndo(kind instrument.TargetKind, target string, left *setupManifest) error {
	empty := left == nil || len(left.Files) == 0 && len(left.Resources) == 0 && len(left.Keys) == 0 && left.Branch == nil && len(left.Stop) == 0
	if err := updateManifest(kind, target, func(m *setupManifest) bool {
		if !empty {
			*m = *left
		}
		return !empty
	}); err != nil {
		return err
	}
	r, err := readLastSetup()
	if err != nil || r == nil || !empty || r.Kind != kind {
		return err
	}
	if r.Target == target || kind == instrument.KindCluster && clusterContext(context.Background(), r.Target) == target {
		*r = lastSetup{Targets: r.Targets}
		return writeLastSetup(*r)
	}
	return nil
}

func undoText(p undoPlan) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Undo bronto setup %s for %s:\n", p.Kind, displayPath(p.Target))
	if len(p.Steps) == 0 {
		b.WriteString("  nothing left to undo\n")
	}
	for _, s := range p.Steps {
		mark := " "
		if s.Changed {
			mark = "!"
		}
		fmt.Fprintf(&b, "  %s %-13s %s", mark, s.Action, s.What)
		if s.Note != "" {
			fmt.Fprintf(&b, " (%s)", s.Note)
		}
		b.WriteString("\n")
	}
	return strings.TrimRight(b.String(), "\n")
}

// undoSteps are the steps for a manifest, in order: stop what runs, files,
// the branch, cluster objects, then the keys.
func undoSteps(ctx context.Context, cmd *cobra.Command, m setupManifest) []undoStep {
	var steps []undoStep
	if m.Kind == instrument.KindCompose {
		steps = append(steps, composeStopStep(m)...)
	}
	for _, r := range m.Resources {
		if r.Kind == "helm-release" {
			steps = append([]undoStep{helmUninstallStep(r)}, steps...) // OBI before the collector
		}
	}
	// A committed app branch takes its files with it.
	branchFiles := m.Kind == instrument.KindApp && m.Branch != nil && m.Branch.CheckedOut
	if !branchFiles {
		for _, file := range m.Files {
			if s, ok := fileUndoStep(m, file); ok {
				steps = append(steps, s)
			}
		}
	}
	if m.Branch != nil {
		steps = append(steps, branchUndoSteps(ctx, m)...)
	}
	for _, r := range m.Resources {
		if r.Kind == "secret" || r.Kind == "namespace" {
			steps = append(steps, kubeDeleteStep(r))
		}
	}
	for _, k := range m.Keys {
		steps = append(steps, keyUndoStep(cmd, k))
	}
	return steps
}

// composeStopStep stops and removes the containers of the services setup
// added: with docker compose while the compose file still lists them, else
// (compose can't read the file, or an earlier --undo restored it before it
// could stop them) by the labels compose put on them. When both fail, the
// record keeps the services, so a rerun of --undo retries.
func composeStopStep(m setupManifest) []undoStep {
	src, _ := os.ReadFile(m.Target) // #nosec G304 -- the recorded compose file
	listed := instrument.ComposeMarkedServices(src)
	svcs := append([]string{}, listed...)
	for _, s := range m.Stop {
		if !slices.Contains(svcs, s) {
			svcs = append(svcs, s)
		}
	}
	if len(svcs) == 0 {
		return nil
	}
	dir := filepath.Dir(m.Target)
	project := composeProjectLabel(m.Target, src)
	return []undoStep{{Action: "stop", What: "containers " + strings.Join(svcs, ", "), Note: "if they run",
		run: func(ctx context.Context) error {
			rest := svcs
			var composeErr error
			if len(listed) > 0 {
				argv := append(append(composeArgs(m.Target), "rm", "-s", "-f"), listed...)
				// The compose file needs the key to parse; any value does for rm.
				var env []string
				if !ingestKeyAvailable(dir) {
					env = []string{instrument.IngestKeyEnv + "=unused"}
				}
				out, err := instrumentExec(ctx, instrument.Cmd{Argv: argv, Env: env, Dir: dir})
				if err == nil {
					rest = slices.DeleteFunc(slices.Clone(svcs), func(s string) bool { return slices.Contains(listed, s) })
				} else {
					composeErr = errors.New(lastLines(err.Error(), out))
				}
			}
			if len(rest) == 0 {
				return nil
			}
			if err := removeComposeContainers(ctx, project, rest); err != nil {
				if composeErr != nil {
					return fmt.Errorf("%w; by label: %w", composeErr, err)
				}
				return err
			}
			return nil
		},
		done:   func(sm *setupManifest) { sm.Stop = nil },
		failed: func(sm *setupManifest) { sm.Stop = svcs },
	}}
}

// removeComposeContainers removes the containers of the compose project's
// services svcs, found by the labels docker compose sets, without reading
// the compose file. None is fine: nothing to stop.
func removeComposeContainers(ctx context.Context, project string, svcs []string) error {
	if project == "" {
		return errors.New("no compose project name to find the containers by")
	}
	argv := []string{"docker", "ps", "-a", "--filter", "label=com.docker.compose.project=" + project,
		"--format", `{{.ID}} {{.Label "com.docker.compose.service"}}`}
	out, err := instrumentExec(ctx, instrument.Cmd{Argv: argv})
	if err != nil {
		return errors.New(lastLines(err.Error(), out))
	}
	var ids []string
	for _, line := range strings.Split(string(out), "\n") {
		id, svc, ok := strings.Cut(strings.TrimSpace(line), " ")
		if ok && slices.Contains(svcs, svc) {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	if out, err := instrumentExec(ctx, instrument.Cmd{Argv: append([]string{"docker", "rm", "-f"}, ids...)}); err != nil {
		return errors.New(lastLines(err.Error(), out))
	}
	return nil
}

// composeArgs is "docker compose" for a compose file, as setup ran it.
func composeArgs(file string) []string {
	files, _ := composeFiles(file)
	up := instrument.ComposeUpArgs(files)
	return up[:len(up)-2] // without "up -d"
}

func fileUndoStep(m setupManifest, file manifestFile) (undoStep, bool) {
	path := file.Path
	drop := func(sm *setupManifest) {
		var keep []manifestFile
		for _, x := range sm.Files {
			if !samePath(x.Path, path) {
				keep = append(keep, x)
			}
		}
		sm.Files = keep
	}
	cur, _ := fileSHA256(path)
	s := undoStep{What: displayPath(path), done: drop}
	switch file.Action {
	case "created":
		if cur == "" {
			return undoStep{}, false
		}
		s.Action, s.Changed = "delete", cur != file.SHA256
		s.run = func(context.Context) error {
			if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
			removeEmptyDir(filepath.Dir(path))
			return nil
		}
	case "modified":
		s.Action, s.Changed = "restore", cur != file.SHA256
		switch {
		case file.Backup != "":
			s.Note = "as before setup"
			s.run = func(context.Context) error { return restoreFile(m, path, file) }
		case m.Kind == instrument.KindApp:
			s.Note = "from git (HEAD)"
			s.run = func(ctx context.Context) error { return gitRestore(ctx, path) }
		default:
			return undoStep{}, false
		}
	case "deleted":
		s.Action, s.Note, s.Changed = "restore", "from git (HEAD)", cur != ""
		s.run = func(ctx context.Context) error { return gitRestore(ctx, path) }
	case "line":
		if file.Var != "" {
			v := dotenvValue(path, file.Var)
			if v == "" {
				return undoStep{}, false
			}
			s.Action, s.What, s.Changed = "remove-line", file.Var+" from "+displayPath(path), sha256Hex([]byte(v)) != file.ValueSHA256
			s.run = func(context.Context) error {
				_, err := removeLines(path, file.Created, lineToDrop{Var: file.Var})
				return err
			}
		} else {
			s.Action, s.What = "remove-line", file.Line+" from "+displayPath(path)
			s.run = func(context.Context) error {
				_, err := removeLines(path, file.Created, lineToDrop{Line: file.Line})
				return err
			}
		}
	default:
		return undoStep{}, false
	}
	return s, true
}

// restoreFile puts a modified file's earlier content back. The compose
// file, when it changed since setup (--force), keeps those changes and
// loses only the services setup added.
func restoreFile(m setupManifest, path string, file manifestFile) error {
	cur, err := os.ReadFile(path) // #nosec G304 -- a recorded file
	if err != nil {
		return err
	}
	var content []byte
	if sha256Hex(cur) != file.SHA256 && samePath(path, m.Target) && m.Kind == instrument.KindCompose {
		s, err := instrument.StripCompose(cur)
		if err != nil {
			return err
		}
		content = []byte(s)
	} else if content, err = readBackup(file.Backup); err != nil {
		return fmt.Errorf("the copy from before setup is gone (%w)", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	return rewriteFile(path, content, info.Mode().Perm())
}

// gitRestore checks a file out from HEAD (setup app without a commit).
func gitRestore(ctx context.Context, path string) error {
	_, err := gitIn(ctx, filepath.Dir(path), "checkout", "HEAD", "--", filepath.Base(path))
	return err
}

// removeEmptyDir removes dir when it is empty (setup's bronto/).
func removeEmptyDir(dir string) {
	if entries, err := os.ReadDir(dir); err == nil && len(entries) == 0 {
		_ = os.Remove(dir)
	}
}

func branchUndoSteps(ctx context.Context, m setupManifest) []undoStep {
	b := *m.Branch
	tip, err := gitIn(ctx, b.Repo, "rev-parse", "--verify", "--quiet", "refs/heads/"+b.Name)
	if err != nil {
		return nil // gone already
	}
	drop := func(sm *setupManifest) {
		sm.Branch = nil
		if b.CheckedOut {
			sm.Files = nil
		}
	}
	if tip != b.Commit {
		return []undoStep{{Action: "keep-branch", What: b.Name, Changed: true, Note: "it has commits since setup: switch back and delete it yourself"}}
	}
	var steps []undoStep
	if b.CheckedOut {
		head, _ := gitIn(ctx, b.Repo, "symbolic-ref", "--short", "-q", "HEAD")
		if head == b.Name {
			dirty, _ := gitIn(ctx, b.Repo, "status", "--porcelain", "--untracked-files=no")
			steps = append(steps, undoStep{Action: "switch-branch", What: "back to " + b.Base, Changed: dirty != "",
				Note: "uncommitted changes go along", run: func(ctx context.Context) error {
					_, err := gitIn(ctx, b.Repo, "switch", "-q", b.Base)
					if err != nil {
						_, err = gitIn(ctx, b.Repo, "switch", "-q", "--detach", b.Base)
					}
					return err
				}})
		}
	}
	steps = append(steps, undoStep{Action: "delete-branch", What: b.Name + " (" + short(b.Commit) + ")", run: func(ctx context.Context) error {
		// Only while it still points at setup's commit.
		if _, err := gitIn(ctx, b.Repo, "update-ref", "-d", "refs/heads/"+b.Name, b.Commit); err != nil {
			return err
		}
		if gitDir, err := gitIn(ctx, b.Repo, "rev-parse", "--absolute-git-dir"); err == nil {
			_ = os.Remove(filepath.Join(gitDir, "bronto-pr-"+strings.ReplaceAll(b.Name, "/", "-")+".md"))
		}
		return nil
	}, done: drop})
	return steps
}

func helmUninstallStep(r manifestResource) undoStep {
	argv := []string{"helm", "uninstall", r.Name, "-n", r.Namespace}
	if r.Context != "" {
		argv = append(argv, "--kube-context", r.Context)
	}
	return undoStep{Action: "uninstall", What: "Helm release " + r.Namespace + "/" + r.Name, run: func(ctx context.Context) error {
		out, err := instrumentExec(ctx, instrument.Cmd{Argv: argv})
		if err != nil && strings.Contains(err.Error()+string(out), "not found") {
			return nil
		}
		return err
	}, done: dropResource(r)}
}

func kubeDeleteStep(r manifestResource) undoStep {
	args := []string{"delete", r.Kind, r.Name, "--ignore-not-found"}
	what := r.Kind + " " + r.Name
	if r.Namespace != "" {
		args = append(args, "-n", r.Namespace)
		what = r.Kind + " " + r.Namespace + "/" + r.Name
	}
	argv := instrument.KubectlArgs(r.Context, args...)
	return undoStep{Action: "delete", What: what, run: func(ctx context.Context) error {
		_, err := instrumentExec(ctx, instrument.Cmd{Argv: argv})
		return err
	}, done: dropResource(r)}
}

func dropResource(r manifestResource) func(*setupManifest) {
	return func(sm *setupManifest) {
		var keep []manifestResource
		for _, x := range sm.Resources {
			if x != r {
				keep = append(keep, x)
			}
		}
		sm.Resources = keep
	}
}

// keyUndoStep revokes a key setup created. The CLI's credentials are only
// needed here, so they are read when it runs.
func keyUndoStep(cmd *cobra.Command, k manifestKey) undoStep {
	return undoStep{Action: "revoke", What: "ingestion key " + k.Name, run: func(ctx context.Context) error {
		capp, err := newApp(cmd, appOptions{})
		if err != nil {
			return err
		}
		return revokeKey(ctx, capp, k)
	}, done: func(sm *setupManifest) {
		var keep []manifestKey
		for _, x := range sm.Keys {
			if x.ID != k.ID {
				keep = append(keep, x)
			}
		}
		sm.Keys = keep
	}}
}
