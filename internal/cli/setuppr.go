package cli

import (
	"context"
	"os"
	"path/filepath"
	"strings"

	"github.com/bronto-community/bronto-cli/internal/clierr"
	"github.com/bronto-community/bronto-cli/internal/instrument"
)

// setup cluster --pr: commit the Helm values to a branch of the GitOps
// repository through the GitHub API and open (or update) a pull request.

// prFromOrigin is --pr without a value: the repository is the origin of
// the clone --out is in.
const prFromOrigin = "origin"

// prTarget resolves --pr into the repository and --out's path in it.
func prTarget(ctx context.Context, flag, out string) (repo, prefix string, err error) {
	top := ""
	if out != "" {
		if b, err := instrumentExec(ctx, instrument.Cmd{Argv: []string{"git", "-C", out, "rev-parse", "--show-toplevel"}}); err == nil {
			top = strings.TrimSpace(string(b))
		}
	}
	switch {
	case flag == prFromOrigin:
		if top == "" {
			return "", "", clierr.New("usage_invalid_flags", "--pr without a repository needs --out inside a clone of the GitOps repository").
				WithHint("Pass the repository: --pr=owner/repo (the files then go to its root), or point --out into a clone.")
		}
		b, err := instrumentExec(ctx, instrument.Cmd{Argv: []string{"git", "-C", top, "remote", "get-url", "origin"}})
		remote := strings.TrimSpace(string(b))
		if repo = instrument.GitHubRepoFromRemote(remote); err != nil || repo == "" {
			return "", "", clierr.New("usage_invalid_flags", "the origin of "+top+" isn't a github.com repository ("+remote+")").
				WithHint("Pass the repository: --pr=owner/repo.")
		}
	case instrument.ValidRepo(flag):
		repo = flag
	default:
		if repo = instrument.GitHubRepoFromRemote(flag); repo == "" {
			return "", "", clierr.New("usage_invalid_flags", "--pr "+flag+": pass owner/repo, or --pr alone for the origin of the clone --out is in")
		}
	}
	if top != "" {
		// --out's path in the clone is its path in the repository, when
		// the clone is of that repository.
		if flag == prFromOrigin || sameRepo(ctx, top, repo) {
			prefix, err = relInRepo(top, out)
			if err != nil {
				return "", "", err
			}
		}
	}
	return repo, prefix, nil
}

func sameRepo(ctx context.Context, top, repo string) bool {
	b, err := instrumentExec(ctx, instrument.Cmd{Argv: []string{"git", "-C", top, "remote", "get-url", "origin"}})
	return err == nil && strings.EqualFold(instrument.GitHubRepoFromRemote(string(b)), repo)
}

func relInRepo(top, out string) (string, error) {
	abs, err := filepath.Abs(out)
	if err != nil {
		return "", err
	}
	if r, err := filepath.EvalSymlinks(abs); err == nil {
		abs = r
	}
	if r, err := filepath.EvalSymlinks(top); err == nil {
		top = r
	}
	rel, err := filepath.Rel(top, abs)
	if err != nil || strings.HasPrefix(rel, "..") {
		return "", clierr.New("usage_invalid_flags", "--out "+out+" isn't inside "+top)
	}
	if rel == "." {
		return "", nil
	}
	return filepath.ToSlash(rel), nil
}

// githubToken is the token for --pr: GH_TOKEN, GITHUB_TOKEN, or the
// GitHub CLI's (gh auth token) when gh is installed.
func githubToken(ctx context.Context) string {
	for _, k := range []string{"GH_TOKEN", "GITHUB_TOKEN"} {
		if v := strings.TrimSpace(os.Getenv(k)); v != "" {
			return v
		}
	}
	b, err := instrumentExec(ctx, instrument.Cmd{Argv: []string{"gh", "auth", "token"}})
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// githubClient is the client --pr uses: the API at GITHUB_API_URL (set in
// GitHub Actions, and for GitHub Enterprise Server), else github.com.
func githubClient(ctx context.Context) (*instrument.GitHub, error) {
	token := githubToken(ctx)
	if token == "" {
		return nil, clierr.New("usage_missing_github_token", "--pr needs a GitHub token").
			WithHint("Set GH_TOKEN or GITHUB_TOKEN (contents: write and pull requests: write on the repository), or sign in with gh auth login.")
	}
	return &instrument.GitHub{APIURL: os.Getenv("GITHUB_API_URL"), Token: token}, nil
}

// isKubeContext reports whether name is a context in the kubeconfig
// (kubectl config get-contexts, read-only).
func isKubeContext(ctx context.Context, name string) bool {
	b, err := instrumentKubectl(ctx, "config", "get-contexts", "-o", "name")
	if err != nil {
		return false
	}
	for _, line := range strings.Split(string(b), "\n") {
		if strings.TrimSpace(line) == name {
			return true
		}
	}
	return false
}
