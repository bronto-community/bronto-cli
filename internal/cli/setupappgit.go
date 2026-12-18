package cli

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/bronto-community/bronto-cli/internal/instrument"
	"github.com/bronto-community/bronto-cli/internal/instrument/agent"
	"github.com/bronto-community/bronto-cli/internal/instrument/ollygarden"
)

// setup app --agent commits the agent's changes on a branch of their own,
// bronto/setup-instrumentation, when the target is in a git repository:
// the user reviews them as a diff and --undo switches back. The commit
// uses the user's git configuration as it is (signing included); when it
// fails, the changes stay in the work tree, uncommitted, on the branch
// that was checked out before.

// appCommit is what committing the agent's changes did.
type appCommit struct {
	Repo, Branch, Base, Commit string
	// Err: committing failed; the changes are left uncommitted.
	Err string
}

// gitIn runs git in dir through the applier's runner.
func gitIn(ctx context.Context, dir string, args ...string) (string, error) {
	out, err := instrumentExec(ctx, instrument.Cmd{Argv: append([]string{"git", "-C", dir}, args...)})
	return strings.TrimSpace(string(out)), err
}

// commitAgentChanges commits changed (paths relative to dir) on appBranch.
// Outside a git repository it does nothing.
func commitAgentChanges(ctx context.Context, dir string, changed []string, p instrument.Plan) appCommit {
	top, err := gitIn(ctx, dir, "rev-parse", "--show-toplevel")
	if err != nil || len(changed) == 0 {
		return appCommit{}
	}
	c := appCommit{Repo: top, Branch: appBranch}
	if _, err := gitIn(ctx, dir, "rev-parse", "--verify", "HEAD"); err != nil {
		c.Err = "the repository has no commits yet"
		return c
	}
	c.Base, err = gitIn(ctx, dir, "symbolic-ref", "--short", "-q", "HEAD")
	if err != nil || c.Base == "" {
		c.Base, _ = gitIn(ctx, dir, "rev-parse", "HEAD") // detached
	}
	switched := false
	if c.Base != appBranch {
		if _, err := gitIn(ctx, dir, "rev-parse", "--verify", "--quiet", "refs/heads/"+appBranch); err == nil {
			c.Err = "branch " + appBranch + " exists already (an earlier run): check it out and rerun, or delete it"
			return c
		}
		// The new branch starts here and takes the uncommitted changes along.
		if _, err := gitIn(ctx, dir, "switch", "-q", "-c", appBranch); err != nil {
			c.Err = err.Error()
			return c
		}
		switched = true
	}
	paths := make([]string, 0, len(changed))
	for _, f := range changed {
		paths = append(paths, filepath.FromSlash(f))
	}
	undo := func(err error) appCommit {
		c.Err = err.Error()
		_, _ = gitIn(ctx, dir, append([]string{"reset", "-q", "--"}, paths...)...)
		if switched {
			_, _ = gitIn(ctx, dir, "switch", "-q", c.Base)
			_, _ = gitIn(ctx, dir, "branch", "-q", "-D", appBranch)
		}
		c.Branch = ""
		return c
	}
	if _, err := gitIn(ctx, dir, append([]string{"add", "-A", "--"}, paths...)...); err != nil {
		return undo(err)
	}
	msg := "Instrument " + p.Export.ServiceName + " with OpenTelemetry for Bronto\n\nChanges made by a coding agent following " + commitGuides(p) +
		", from bronto setup app --agent. Message content " + onOffText(p.CaptureContent) + ".\nUndo: bronto setup app --undo\n"
	args := append([]string{"commit", "-q", "-m", msg, "--"}, paths...)
	if _, err := gitIn(ctx, dir, args...); err != nil {
		return undo(err)
	}
	c.Commit, _ = gitIn(ctx, dir, "rev-parse", "HEAD")
	return c
}

// commitGuides names what the agent followed, for the commit message.
func commitGuides(p instrument.Plan) string {
	var parts []string
	if sk := agent.SkillNames(p); len(sk) > 0 {
		parts = append(parts, "the OpenTelemetry skills of "+ollygarden.Repo+" "+ollygarden.Version+" ("+strings.Join(sk, ", ")+")")
	}
	if pb := agentPlaybooks(p); len(pb) > 0 {
		parts = append(parts, "Bronto's playbooks ("+strings.Join(pb, ", ")+")")
	}
	return strings.Join(parts, " and ")
}

func agentPlaybooks(p instrument.Plan) []string {
	var out []string
	for _, s := range p.Steps {
		if s.Playbook != "" && !contains(out, s.Playbook) {
			out = append(out, s.Playbook)
		}
	}
	return out
}

// recordAgentChanges records the files the agent changed (relative to dir,
// with their hashes before and after) and the commit.
func recordAgentChanges(app *App, target, dir string, before, after map[string]string, changed []string, c appCommit) {
	recordManifest(app, instrument.KindApp, target, func(m *setupManifest) {
		for _, rel := range changed {
			path := filepath.Join(dir, filepath.FromSlash(rel))
			f := manifestFile{Path: path, SHA256: after[rel]}
			switch {
			case before[rel] == "":
				f.Action = "created"
			case after[rel] == "":
				f.Action = "deleted"
			default:
				f.Action = "modified"
			}
			if old := m.file(path); old != nil && old.Action == "created" {
				f.Action = "created"
			}
			m.putFile(f)
		}
		if c.Commit != "" {
			b := &manifestBranch{Repo: c.Repo, Name: c.Branch, Commit: c.Commit, Base: c.Base, CheckedOut: true}
			// A rerun commits on top: undo still goes back to the first base.
			if old := m.Branch; old != nil && old.Base != "" && old.Base != appBranch {
				b.Base = old.Base
			}
			m.Branch = b
		}
	})
}

// commitText says what committing did, for the summary.
func commitText(c appCommit) string {
	switch {
	case c.Repo == "":
		return ""
	case c.Err != "":
		return fmt.Sprintf("Not committed (%s): the changes are in the work tree, uncommitted.", strings.TrimSpace(c.Err))
	}
	return fmt.Sprintf("Committed on branch %s (%s), off %s. Review it with git diff %s...%s; undo with bronto setup app --undo.", c.Branch, short(c.Commit), c.Base, c.Base, c.Branch)
}

// commitLines is commitText for the animated renderer: two short lines
// that don't wrap, the second dim. ok is false when there is nothing to
// say or committing failed (use commitText then).
func commitLines(c appCommit) (head, hint string, ok bool) {
	if c.Repo == "" || c.Err != "" {
		return "", "", false
	}
	return fmt.Sprintf("Committed on %s (%s)", c.Branch, short(c.Commit)),
		fmt.Sprintf("  review: git diff %s...%s · undo: bronto setup app --undo", c.Base, c.Branch), true
}
