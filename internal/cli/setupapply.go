package cli

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/bronto-community/bronto-cli/internal/clierr"
	"github.com/bronto-community/bronto-cli/internal/instrument"
)

// What setup app, compose and cluster do around applying a plan: name the
// target in the setup record, put the ingestion key in the plan and where
// the target reads it, and record what was created or changed.

// manifestTarget names a target in the setup record: the absolute compose
// file or app directory, or the kube context (the current one resolved).
func manifestTarget(ctx context.Context, t instrument.Target) string {
	if t.Kind == instrument.KindCluster {
		return clusterContext(ctx, t.Location)
	}
	if abs, err := filepath.Abs(t.Location); err == nil {
		return abs
	}
	return t.Location
}

func existingNames(found []instrument.Existing) []string {
	var out []string
	for _, e := range found {
		if !e.Recorded {
			out = append(out, e.Name)
		}
	}
	return out
}

// planComposeKeyFiles puts the key into a compose plan: the key step says
// where it comes from (and is the CLI's when it stores or finds it), and
// .env and .gitignore show up among the files when setup writes them.
func planComposeKeyFiles(p *instrument.Plan, kc keyChoice, dir string, gitignore bool) {
	for i, s := range p.Steps {
		if !keyStep(s) {
			continue
		}
		switch kc.plan.Source {
		case instrument.KeyCreate:
			p.Steps[i].Summary = "Store the new ingestion key as " + instrument.IngestKeyEnv + " in .env next to the compose file (never in the compose file)"
		case instrument.KeyReuse, instrument.KeyKeep:
			p.Steps[i].Summary = instrument.IngestKeyEnv + " is in .env already"
		case instrument.KeyEnv:
			p.Steps[i].Summary = instrument.IngestKeyEnv + " comes from the environment (--key-from-env); docker compose needs it in the shell each time"
		}
		p.Steps[i].Automated = true
	}
	if kc.plan.Source != instrument.KeyCreate {
		return
	}
	action := instrument.FileCreate
	if _, err := os.Stat(filepath.Join(dir, ".env")); err == nil {
		action = instrument.FileModify
	}
	p.Files = append(p.Files, instrument.FileChange{Path: ".env", Action: action, Summary: instrument.IngestKeyEnv + " (the new ingestion key; the plan never shows it)"})
	if gitignore {
		action = instrument.FileCreate
		if _, err := os.Stat(filepath.Join(dir, ".gitignore")); err == nil {
			action = instrument.FileModify
		}
		p.Files = append(p.Files, instrument.FileChange{Path: ".gitignore", Action: action, Summary: "ignore .env, which holds the key"})
	}
	if os.Getenv(instrument.IngestKeyEnv) != "" {
		p.Warnings = append(p.Warnings, instrument.IngestKeyEnv+" is set in this shell, and docker compose prefers it to .env: unset it before running docker compose yourself, or pass --key-from-env to use it.")
	}
}

// planClusterKeyStep says in the secret step where the key comes from.
func planClusterKeyStep(p *instrument.Plan, kc keyChoice) {
	for i, s := range p.Steps {
		if s.Kind != instrument.StepRun || !strings.Contains(s.Command, "create secret generic "+instrument.HelmSecretName) {
			continue
		}
		switch kc.plan.Source {
		case instrument.KeyCreate:
			p.Steps[i].Summary = "Store the new ingestion key " + kc.plan.Name + " as secret " + instrument.HelmNamespace + "/" + instrument.HelmSecretName
		case instrument.KeyReuse:
			p.Steps[i].Summary = "Secret " + instrument.HelmNamespace + "/" + instrument.HelmSecretName + " holds " + kc.plan.Name + " already: kept"
		case instrument.KeyEnv:
			p.Steps[i].Summary = "Store " + instrument.IngestKeyEnv + " from the environment as secret " + instrument.HelmNamespace + "/" + instrument.HelmSecretName
		}
	}
}

// clusterSecretExists and clusterNamespaceExists read the cluster
// (kubectl get, read-only).
func clusterSecretExists(ctx context.Context, kctx string) bool {
	_, err := instrumentKubectl(ctx, instrument.KubectlArgs(kctx, "get", "secret", instrument.HelmSecretName, "-n", instrument.HelmNamespace, "-o", "name")[1:]...)
	return err == nil
}

func clusterNamespaceExists(ctx context.Context, kctx string) bool {
	_, err := instrumentKubectl(ctx, instrument.KubectlArgs(kctx, "get", "namespace", instrument.HelmNamespace, "-o", "name")[1:]...)
	return err == nil
}

// recordManifest changes the target's manifest; failing to write it is a
// warning (the setup itself worked) that says --undo won't know.
func recordManifest(app *App, kind instrument.TargetKind, target string, fn func(m *setupManifest)) {
	err := updateManifest(kind, target, func(m *setupManifest) bool { fn(m); return true })
	if err != nil {
		app.Notef("! couldn't record this setup for --undo and reruns: %v\n", err)
	}
}

func (m *setupManifest) hasResource(kind string) bool {
	if m == nil {
		return false
	}
	for _, r := range m.Resources {
		if r.Kind == kind {
			return true
		}
	}
	return false
}

// keyLife says when a key expires.
func keyLife(expiresAt int64) string {
	if expiresAt == 0 {
		return "no expiry"
	}
	return "expires " + time.Unix(expiresAt, 0).UTC().Format("2006-01-02")
}

// storeComposeKey writes a new key into .env and makes sure git ignores
// .env, recording both.
func storeComposeKey(app *App, t instrument.Target, target, dir string, kc keyChoice, k *createdKey, gitignore bool) error {
	if k == nil {
		return nil
	}
	env := filepath.Join(dir, ".env")
	abs, _ := filepath.Abs(env)
	existed := true
	if _, err := os.Stat(env); errors.Is(err, os.ErrNotExist) {
		existed = false
	}
	if _, err := setDotenv(env, instrument.IngestKeyEnv, kc.secret); err != nil {
		return clierr.New("instrument_apply_failed", "the key "+k.Name+" was created, but writing "+displayPath(env)+" failed: "+err.Error()).
			WithHint("Fix the cause and rerun (a new key is created; bronto setup compose --undo revokes both).")
	}
	app.Notef("✓ %s: %s set\n", displayPath(env), instrument.IngestKeyEnv)
	recordManifest(app, t.Kind, target, func(m *setupManifest) {
		f := manifestFile{Path: abs, Action: "line", Var: instrument.IngestKeyEnv, ValueSHA256: k.SecretSHA256, Created: !existed}
		if old := m.file(abs); old != nil {
			f.Created = old.Created
		}
		m.putFile(f)
		for i := range m.Keys {
			if m.Keys[i].ID == k.ID {
				m.Keys[i].Stored = true
			}
		}
	})
	if !gitignore {
		return nil
	}
	created, err := ensureGitignore(dir)
	if err != nil {
		return clierr.New("instrument_apply_failed", "couldn't add .env to "+displayPath(filepath.Join(dir, ".gitignore"))+": "+err.Error()).
			WithHint("Add .env to .gitignore yourself: it holds the ingestion key.")
	}
	gi, _ := filepath.Abs(filepath.Join(dir, ".gitignore"))
	app.Notef("✓ %s: .env added\n", displayPath(gi))
	recordManifest(app, t.Kind, target, func(m *setupManifest) {
		if m.file(gi) == nil {
			m.putFile(manifestFile{Path: gi, Action: "line", Line: gitignoreLine, Created: created})
		}
	})
	return nil
}

// fileBefore is a file's content before apply.
type fileBefore struct {
	content []byte
	existed bool
}

// snapshotFiles reads the plan's generated files under dir before apply.
func snapshotFiles(p instrument.Plan, dir string) map[string]fileBefore {
	out := map[string]fileBefore{}
	if dir == "" {
		return out
	}
	for _, fc := range p.Files {
		if fc.Content == "" {
			continue
		}
		path, err := filepath.Abs(filepath.Join(dir, filepath.FromSlash(fc.Path)))
		if err != nil {
			continue
		}
		b, err := os.ReadFile(path) // #nosec G304 -- a file the plan writes
		out[path] = fileBefore{content: b, existed: err == nil}
	}
	return out
}

// recordApplied records what Apply wrote and installed.
func recordApplied(ctx context.Context, app *App, t instrument.Target, target string, f instrumentFlags, p instrument.Plan, before map[string]fileBefore, res instrument.ApplyResult, k *createdKey, nsExisted bool) {
	composeFile := ""
	if t.Kind == instrument.KindCompose {
		composeFile, _ = filepath.Abs(t.Location)
	}
	recordManifest(app, t.Kind, target, func(m *setupManifest) {
		if t.Kind == instrument.KindCompose {
			m.Project = composeProject(t.Location, p.Detection.Source)
		}
		for _, w := range res.Written {
			abs, err := filepath.Abs(w)
			if err != nil {
				continue
			}
			b, ok := before[abs]
			if !ok {
				continue // a path in a git commit (cluster): the branch is recorded
			}
			after, err := os.ReadFile(abs) // #nosec G304 -- the file apply just wrote
			if err != nil {
				continue
			}
			var base func([]byte) []byte
			if abs == composeFile {
				// The user's own file: without what an earlier setup added.
				base = func(src []byte) []byte {
					if s, err := instrument.StripCompose(src); err == nil {
						return []byte(s)
					}
					return src
				}
			}
			if err := recordWrittenFile(m, abs, b.content, after, b.existed, base); err != nil {
				app.Notef("! couldn't keep a copy of %s for --undo: %v\n", displayPath(abs), err)
			}
		}
		if res.Branch != "" {
			repo := ""
			if out, err := instrumentExec(ctx, instrument.Cmd{Argv: []string{"git", "-C", f.out, "rev-parse", "--show-toplevel"}}); err == nil {
				repo = strings.TrimSpace(string(out))
			}
			m.Branch = &manifestBranch{Repo: repo, Name: res.Branch, Commit: res.Commit}
		}
		if t.Kind == instrument.KindCluster && f.apply {
			kctx := target
			if kctx == "current" {
				kctx = t.Location
			}
			if f.ingestKey != "" {
				m.putResource(manifestResource{Kind: "secret", Name: instrument.HelmSecretName, Namespace: instrument.HelmNamespace, Context: kctx})
				if !nsExisted {
					m.putResource(manifestResource{Kind: "namespace", Name: instrument.HelmNamespace, Context: kctx})
				}
			}
			for _, r := range instrument.PlanReleases(p) {
				m.putResource(manifestResource{Kind: "helm-release", Name: r.Name, Namespace: instrument.HelmNamespace, Context: kctx})
			}
			if k != nil {
				for i := range m.Keys {
					if m.Keys[i].ID == k.ID {
						m.Keys[i].Stored = true
					}
				}
			}
		}
	})
}

// restartCollector restarts the cluster's collector so it reads a new key.
func restartCollector(ctx context.Context, app *App, kctx string) error {
	for _, args := range [][]string{
		instrument.KubectlArgs(kctx, "-n", instrument.HelmNamespace, "rollout", "restart", "deployment/"+instrument.CollectorName),
		instrument.KubectlArgs(kctx, "-n", instrument.HelmNamespace, "rollout", "status", "deployment/"+instrument.CollectorName, "--timeout", "3m"),
	} {
		if out, err := instrumentExec(ctx, instrument.Cmd{Argv: args}); err != nil {
			return clierr.New("instrument_apply_failed", "the new key is in the secret, but "+instrument.ShellJoin(args)+" failed: "+lastLines(err.Error(), out)).
				WithHint("Fix the cause, run " + instrument.ShellJoin(args) + ", then revoke the old key with bronto api-keys delete.")
		}
		app.Notef("✓ ran %s\n", instrument.ShellJoin(args))
	}
	return nil
}

// revokeOld revokes the keys rotation replaced, once the new key is in
// use (running). Otherwise it says how to, later.
func revokeOld(ctx context.Context, app, capp *App, kind instrument.TargetKind, target string, keys []manifestKey, running bool) {
	for _, k := range keys {
		if !running {
			app.Notef("! the old key %s still works: once the new key is in use, revoke it with bronto api-keys delete %s\n", k.Name, k.ID)
			continue
		}
		if err := revokeKey(ctx, capp, k); err != nil {
			app.Notef("! couldn't revoke the old key %s: %v (revoke it with bronto api-keys delete %s)\n", k.Name, err, k.ID)
			continue
		}
		app.Notef("✓ revoked the old key %s\n", k.Name)
		id := k.ID
		recordManifest(app, kind, target, func(m *setupManifest) {
			var keep []manifestKey
			for _, x := range m.Keys {
				if x.ID != id {
					keep = append(keep, x)
				}
			}
			m.Keys = keep
		})
	}
}
