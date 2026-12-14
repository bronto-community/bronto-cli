package instrument

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// Cmd is a program to run.
type Cmd struct {
	Argv  []string
	Stdin []byte
	Env   []string // added to the inherited environment
	Dir   string   // working directory ("" = the current one)
}

// Exec runs a program and returns its stdout. The cli package passes one
// that shells out; tests pass fakes.
type Exec func(ctx context.Context, c Cmd) ([]byte, error)

// automatedFiles are the files a plan's automated write_file steps write.
func automatedFiles(p Plan) []FileChange {
	want := map[string]bool{}
	for _, s := range p.Steps {
		if s.Kind == StepWriteFile && s.Automated {
			for _, f := range s.Files {
				want[f] = true
			}
		}
	}
	var out []FileChange
	for _, f := range p.Files {
		if want[f.Path] && f.Content != "" {
			out = append(out, f)
		}
	}
	return out
}

// FileApplier writes a plan's generated files under Dir: the compose
// file's directory for compose plans.
type FileApplier struct {
	Dir string
}

func (a FileApplier) Apply(_ context.Context, p Plan) (ApplyResult, error) {
	var res ApplyResult
	for _, f := range automatedFiles(p) {
		path, err := writeUnder(a.Dir, f)
		if err != nil {
			return res, err
		}
		res.Written = append(res.Written, path)
	}
	res.Skipped = skippedSteps(p)
	return res, nil
}

// writeUnder writes f below dir, keeping an existing file's mode.
func writeUnder(dir string, f FileChange) (string, error) {
	rel := filepath.FromSlash(f.Path)
	if filepath.IsAbs(rel) || strings.HasPrefix(filepath.Clean(rel), "..") {
		return "", fmt.Errorf("refusing to write %s outside %s", f.Path, dir)
	}
	path := filepath.Join(dir, rel)
	mode := os.FileMode(0o644)
	if info, err := os.Stat(path); err == nil {
		mode = info.Mode().Perm()
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return "", err
	}
	if err := os.WriteFile(path, []byte(f.Content), mode); err != nil { // #nosec G306 -- config files, mode of the file they replace
		return "", err
	}
	return path, nil
}

func skippedSteps(p Plan) []string {
	var out []string
	for _, s := range p.Steps {
		if !s.Automated {
			out = append(out, s.ID)
		}
	}
	return out
}

// ClusterApplier carries out a cluster plan: it writes the Helm values
// into Out and, with Install, installs them into the cluster.
//
// When Out is inside a git work tree, the values go to a new local branch
// instead, committed with git plumbing so the working tree and the current
// branch stay untouched, plus a pull request description next to it. It
// never pushes: opening the pull request is the user's step.
type ClusterApplier struct {
	Out     string // "" writes nothing
	Install bool
	// IngestKey is the key for the collector's secret: a key setup just
	// created, or BRONTO_INGEST_KEY (--key-from-env). Needed only with
	// Install, unless KeepSecret.
	IngestKey string
	// KeepSecret: the secret already holds the key an earlier setup
	// created, so install leaves it as it is.
	KeepSecret bool
	Exec       Exec
	// TempDir is where install-time values files go ("" = os.TempDir()).
	TempDir string
	// GitHub opens the pull request of a plan with PullRequest (--pr)
	// instead of writing into Out.
	GitHub *GitHub
}

var branchUnsafe = regexp.MustCompile(`[^A-Za-z0-9._/-]+`)

// BranchName is the local branch a cluster plan is committed to, named
// after id: the run id when there is one, else the time.
func BranchName(id string) string {
	return "bronto/instrument-cluster-" + branchUnsafe.ReplaceAllString(id, "-")
}

// branchNow is the clock BranchName falls back to; a var for tests.
var branchNow = time.Now

func (a ClusterApplier) Apply(ctx context.Context, p Plan) (ApplyResult, error) {
	var res ApplyResult
	files := automatedFiles(p)
	if p.PullRequest != nil {
		if err := a.openPR(ctx, p, files, &res); err != nil {
			return res, err
		}
	} else if a.Out != "" {
		top, err := a.Exec(ctx, Cmd{Argv: []string{"git", "-C", a.Out, "rev-parse", "--show-toplevel"}})
		if err == nil {
			if err := a.commit(ctx, p, strings.TrimSpace(string(top)), files, &res); err != nil {
				return res, err
			}
		} else {
			for _, f := range files {
				path, err := writeUnder(a.Out, f)
				if err != nil {
					return res, err
				}
				res.Written = append(res.Written, path)
			}
		}
	}
	if a.Install {
		if err := a.install(ctx, p, files, &res); err != nil {
			return res, err
		}
	}
	res.Skipped = skippedSteps(p)
	return res, nil
}

// commit puts files on a new branch off HEAD without touching the working
// tree, the index or the current branch.
func (a ClusterApplier) commit(ctx context.Context, p Plan, top string, files []FileChange, res *ApplyResult) error {
	absOut, err := filepath.Abs(a.Out)
	if err != nil {
		return err
	}
	if resolved, err := filepath.EvalSymlinks(absOut); err == nil {
		absOut = resolved
	}
	if resolved, err := filepath.EvalSymlinks(top); err == nil {
		top = resolved
	}
	prefix, err := filepath.Rel(top, absOut)
	if err != nil {
		return err
	}
	git := func(stdin []byte, env []string, args ...string) (string, error) {
		out, err := a.Exec(ctx, Cmd{Argv: append([]string{"git", "-C", top}, args...), Stdin: stdin, Env: env})
		return strings.TrimSpace(string(out)), err
	}
	if _, err := git(nil, nil, "rev-parse", "--verify", "HEAD"); err != nil {
		return errors.New(top + " has no commits yet: commit something first, or pass a directory outside a git repository")
	}
	id := p.RunID
	if id == "" {
		id = branchNow().UTC().Format("20060102-150405")
	}
	branch := BranchName(id)
	if _, err := git(nil, nil, "rev-parse", "--verify", "--quiet", "refs/heads/"+branch); err == nil {
		return errors.New("branch " + branch + " already exists: delete it, or rerun in a second")
	}
	gitDir, err := git(nil, nil, "rev-parse", "--absolute-git-dir")
	if err != nil {
		return err
	}
	index := []string{"GIT_INDEX_FILE=" + filepath.Join(gitDir, "bronto-instrument.index")}
	defer func() { _ = os.Remove(filepath.Join(gitDir, "bronto-instrument.index")) }()
	if _, err := git(nil, index, "read-tree", "HEAD"); err != nil {
		return err
	}
	var paths []string
	for _, f := range files {
		blob, err := git([]byte(f.Content), nil, "hash-object", "-w", "--stdin")
		if err != nil {
			return err
		}
		path := filepath.ToSlash(filepath.Join(prefix, filepath.FromSlash(f.Path)))
		if _, err := git(nil, index, "update-index", "--add", "--cacheinfo", "100644,"+blob+","+path); err != nil {
			return err
		}
		paths = append(paths, path)
	}
	tree, err := git(nil, index, "write-tree")
	if err != nil {
		return err
	}
	title, body := prDescription(p, paths)
	commit, err := git([]byte(title+"\n\n"+body), nil, "commit-tree", tree, "-p", "HEAD", "-F", "-")
	if err != nil {
		return err
	}
	if _, err := git(nil, nil, "branch", branch, commit); err != nil {
		return err
	}
	desc := filepath.Join(gitDir, "bronto-pr-"+strings.ReplaceAll(branch, "/", "-")+".md")
	if err := os.WriteFile(desc, []byte("# "+title+"\n\n"+body), 0o600); err != nil {
		return err
	}
	res.Branch, res.Commit, res.PRDescription = branch, commit, desc
	res.Written = append(res.Written, paths...)
	return nil
}

// PRTitle is the title of setup cluster's pull request and commit.
const PRTitle = "Send cluster telemetry to Bronto (OBI with GenAI capture + collector)"

// openPR commits files to the plan's pull request branch through the
// GitHub API and opens or updates its pull request.
func (a ClusterApplier) openPR(ctx context.Context, p Plan, files []FileChange, res *ApplyResult) error {
	if a.GitHub == nil {
		return errors.New("no GitHub client for the pull request")
	}
	pr := *p.PullRequest
	content := map[string]string{}
	var paths []string
	for _, f := range files {
		path := pathInRepo(pr.Prefix, f.Path)
		content[path] = f.Content
		paths = append(paths, path)
	}
	_, body := prDescription(p, paths)
	r, err := a.GitHub.OpenPR(ctx, pr, content, body)
	if err != nil {
		return fmt.Errorf("pull request on %s: %w", pr.Repo, err)
	}
	res.PRURL, res.PRCreated, res.Branch, res.Commit = r.URL, r.Created, r.Branch, r.Commit
	return nil
}

func prDescription(p Plan, paths []string) (title, body string) {
	title = PRTitle
	var b strings.Builder
	if len(PlanReleases(p)) < len(HelmReleases()) {
		b.WriteString("Generated by `bronto setup cluster --existing amend`. An OpenTelemetry Collector that exports OTLP/HTTP to Bronto (" + p.Export.Endpoint + "); the cluster's own OBI is kept: turn on its GenAI capture and send its traces to " + HelmCollectorEndpoint() + ".\n\n")
	} else {
		b.WriteString("Generated by `bronto setup cluster`. Zero-code instrumentation: OBI (OpenTelemetry eBPF Instrumentation) runs as a DaemonSet with GenAI capture on (message content " + onOff(p.CaptureContent) + ") and sends to an OpenTelemetry Collector, which exports OTLP/HTTP to Bronto (" + p.Export.Endpoint + ").\n\n")
	}
	b.WriteString("Files:\n")
	for _, path := range paths {
		b.WriteString("- `" + path + "`\n")
	}
	b.WriteString("\nBefore merging, store the ingestion key as a secret (it is not in this change):\n\n```sh\n" + SecretCommand("") + "\n```\n\n")
	b.WriteString("Install (or let your GitOps controller do it):\n\n```sh\n")
	for _, r := range PlanReleases(p) {
		b.WriteString(ShellJoin(HelmInstallArgs(r, "", r.Values)) + "\n")
	}
	b.WriteString("```\n\nThen check: `" + p.Verify.Command + "`\n")
	for _, w := range p.Warnings {
		b.WriteString("\n> " + w + "\n")
	}
	return title, b.String()
}

// install applies the secret, installs both charts, and sets the run id
// on the collector for the verify run.
func (a ClusterApplier) install(ctx context.Context, p Plan, files []FileChange, res *ApplyResult) error {
	if a.IngestKey == "" && !a.KeepSecret {
		return errors.New(IngestKeyEnv + " is not set: the collector needs an ingestion key")
	}
	kctx := p.Target.Location
	run := func(stdin []byte, argv ...string) error {
		res.Ran = append(res.Ran, ShellJoin(argv))
		out, err := a.Exec(ctx, Cmd{Argv: argv, Stdin: stdin})
		if err != nil {
			return fmt.Errorf("%s: %w%s", ShellJoin(argv), err, tail(out))
		}
		return nil
	}
	if a.IngestKey != "" {
		manifest, err := SecretManifest(a.IngestKey)
		if err != nil {
			return err
		}
		if err := run(manifest, KubectlArgs(kctx, "apply", "-f", "-")...); err != nil {
			return err
		}
	}
	dir, err := os.MkdirTemp(a.TempDir, "bronto-cluster-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	for _, f := range files {
		if _, err := writeUnder(dir, f); err != nil {
			return err
		}
	}
	for _, r := range PlanReleases(p) {
		if err := run(nil, HelmInstallArgs(r, kctx, filepath.Join(dir, filepath.FromSlash(r.Values)))...); err != nil {
			return err
		}
	}
	if p.RunID != "" {
		if err := run(nil, SetRunIDArgs(kctx, p.RunID)...); err != nil {
			return err
		}
		if err := run(nil, KubectlArgs(kctx, "-n", HelmNamespace, "rollout", "status", "deployment/"+CollectorName, "--timeout", "3m")...); err != nil {
			return err
		}
	}
	return nil
}

func tail(out []byte) string {
	out = bytes.TrimSpace(out)
	if len(out) == 0 {
		return ""
	}
	if len(out) > 400 {
		out = out[len(out)-400:]
	}
	return ": " + string(out)
}
