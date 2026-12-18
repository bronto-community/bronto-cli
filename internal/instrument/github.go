package instrument

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"time"
)

// A pull request for setup cluster --pr, opened through GitHub's REST API.
//
// The commit is made server-side with the Git Data API (blobs inline in a
// tree, a commit, a ref), so --pr needs no local clone, never pushes with
// local git, and never runs local commit signing. GitHub signs a commit it
// creates this way for a GitHub App (an installation token and no custom
// author); with a user's token the commit is the user's, unsigned. The
// branch is stable per kube context, so a rerun adds a commit to the same
// branch and updates the open pull request instead of opening a second one.

// DefaultGitHubAPI is the REST API of github.com.
const DefaultGitHubAPI = "https://api.github.com"

// PullRequestPlan is the pull request a plan opens or updates.
type PullRequestPlan struct {
	Repo string `json:"repo"` // owner/repo
	// Base is the branch the pull request targets; "" is the repository's
	// default branch, looked up when applying.
	Base   string `json:"base,omitempty"`
	Branch string `json:"branch"`
	Title  string `json:"title"`
	// Files are the paths the commit writes, relative to the repository's
	// root: --out's path in the repository plus each plan file's path.
	Files []string `json:"files"`
	// Prefix is --out's path relative to the repository root ("" = the root).
	Prefix string `json:"-"`
}

var repoNameRe = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`)

// ValidRepo reports whether s is owner/repo.
func ValidRepo(s string) bool { return repoNameRe.MatchString(s) && !strings.Contains(s, "..") }

var githubRemoteRe = regexp.MustCompile(`^(?:https?://(?:[^@/]+@)?github\.com/|ssh://git@github\.com(?::\d+)?/|git@github\.com:)([A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+?)(?:\.git)?/?$`)

// GitHubRepoFromRemote is owner/repo of a github.com remote URL (https or
// ssh), or "" when the URL isn't one.
func GitHubRepoFromRemote(remote string) string {
	m := githubRemoteRe.FindStringSubmatch(strings.TrimSpace(remote))
	if m == nil {
		return ""
	}
	return m[1]
}

// PRBranch is the branch setup cluster --pr commits to: one per kube
// context, so a rerun updates the same branch and pull request.
func PRBranch(kubeContext string) string {
	if kubeContext == "" {
		return "bronto/instrument-cluster"
	}
	return "bronto/instrument-cluster-" + strings.Trim(branchUnsafe.ReplaceAllString(strings.ReplaceAll(kubeContext, "/", "-"), "-"), "-.")
}

// GitHub is a small client for the REST calls --pr needs.
type GitHub struct {
	APIURL string // "" = DefaultGitHubAPI
	Token  string
	HTTP   *http.Client // nil = a client with a 30s timeout
}

// PRResult is what OpenPR did.
type PRResult struct {
	URL    string
	Number int
	Branch string
	Commit string // "" when the branch already had these files
	// Created: a new pull request; otherwise the open one was updated.
	Created bool
}

// GitHubError is a failed GitHub API call.
type GitHubError struct {
	Method, Path string
	Status       int
	Message      string
}

func (e *GitHubError) Error() string {
	msg := fmt.Sprintf("GitHub %s %s: %d", e.Method, e.Path, e.Status)
	if e.Message != "" {
		msg += " " + e.Message
	}
	switch e.Status {
	case http.StatusUnauthorized:
		msg += " (the token is invalid or expired)"
	case http.StatusForbidden, http.StatusNotFound:
		msg += " (the token can't see the repository, or lacks contents: write and pull-requests: write)"
	}
	return msg
}

func (g GitHub) do(ctx context.Context, method, path string, body, out any) error {
	base := strings.TrimRight(g.APIURL, "/")
	if base == "" {
		base = DefaultGitHubAPI
	}
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, base+path, rd)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", "bronto-cli")
	if g.Token != "" {
		req.Header.Set("Authorization", "Bearer "+g.Token)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	client := g.HTTP
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode >= 300 {
		var e struct {
			Message string `json:"message"`
		}
		_ = json.Unmarshal(data, &e)
		return &GitHubError{Method: method, Path: path, Status: resp.StatusCode, Message: e.Message}
	}
	if out != nil && len(data) > 0 {
		return json.Unmarshal(data, out)
	}
	return nil
}

func isNotFound(err error) bool {
	var ge *GitHubError
	return errors.As(err, &ge) && ge.Status == http.StatusNotFound
}

func escRef(branch string) string {
	parts := strings.Split(branch, "/")
	for i, p := range parts {
		parts[i] = url.PathEscape(p)
	}
	return strings.Join(parts, "/")
}

// OpenPR commits files (path in the repository → content) to pr.Branch
// and opens a pull request from it, or, when the branch exists, adds a
// commit on top of it and updates its open pull request. A rerun with the
// same content adds no commit.
func (g GitHub) OpenPR(ctx context.Context, pr PullRequestPlan, files map[string]string, body string) (PRResult, error) {
	res := PRResult{Branch: pr.Branch}
	if !ValidRepo(pr.Repo) {
		return res, fmt.Errorf("%q isn't owner/repo", pr.Repo)
	}
	repo := "/repos/" + pr.Repo
	base := pr.Base
	if base == "" {
		var r struct {
			DefaultBranch string `json:"default_branch"`
		}
		if err := g.do(ctx, http.MethodGet, repo, nil, &r); err != nil {
			return res, err
		}
		base = r.DefaultBranch
	}
	type ref struct {
		Object struct {
			SHA string `json:"sha"`
		} `json:"object"`
	}
	var head ref
	exists := true
	if err := g.do(ctx, http.MethodGet, repo+"/git/ref/heads/"+escRef(pr.Branch), nil, &head); err != nil {
		if !isNotFound(err) {
			return res, err
		}
		exists = false
		if err := g.do(ctx, http.MethodGet, repo+"/git/ref/heads/"+escRef(base), nil, &head); err != nil {
			return res, fmt.Errorf("base branch %s: %w", base, err)
		}
	}
	parent := head.Object.SHA
	var pc struct {
		Tree struct {
			SHA string `json:"sha"`
		} `json:"tree"`
	}
	if err := g.do(ctx, http.MethodGet, repo+"/git/commits/"+parent, nil, &pc); err != nil {
		return res, err
	}
	type entry struct {
		Path    string `json:"path"`
		Mode    string `json:"mode"`
		Type    string `json:"type"`
		Content string `json:"content"`
	}
	var entries []entry
	for _, path := range sortedKeys(files) {
		entries = append(entries, entry{Path: path, Mode: "100644", Type: "blob", Content: files[path]})
	}
	var tree struct {
		SHA string `json:"sha"`
	}
	if err := g.do(ctx, http.MethodPost, repo+"/git/trees", map[string]any{"base_tree": pc.Tree.SHA, "tree": entries}, &tree); err != nil {
		return res, err
	}
	if tree.SHA != pc.Tree.SHA || !exists {
		var c struct {
			SHA string `json:"sha"`
		}
		// No author or committer: the commit is the token's account's, so
		// GitHub can sign it for an App.
		if err := g.do(ctx, http.MethodPost, repo+"/git/commits", map[string]any{"message": pr.Title + "\n\n" + body, "tree": tree.SHA, "parents": []string{parent}}, &c); err != nil {
			return res, err
		}
		res.Commit = c.SHA
		if exists {
			err := g.do(ctx, http.MethodPatch, repo+"/git/refs/heads/"+escRef(pr.Branch), map[string]any{"sha": c.SHA, "force": false}, nil)
			if err != nil {
				return res, err
			}
		} else if err := g.do(ctx, http.MethodPost, repo+"/git/refs", map[string]any{"ref": "refs/heads/" + pr.Branch, "sha": c.SHA}, nil); err != nil {
			return res, err
		}
	}
	owner, _, _ := strings.Cut(pr.Repo, "/")
	type pull struct {
		Number  int    `json:"number"`
		HTMLURL string `json:"html_url"`
	}
	var open []pull
	q := url.Values{"head": {owner + ":" + pr.Branch}, "state": {"open"}}
	if err := g.do(ctx, http.MethodGet, repo+"/pulls?"+q.Encode(), nil, &open); err != nil {
		return res, err
	}
	var p pull
	if len(open) > 0 {
		if err := g.do(ctx, http.MethodPatch, fmt.Sprintf("%s/pulls/%d", repo, open[0].Number), map[string]any{"title": pr.Title, "body": body}, &p); err != nil {
			return res, err
		}
	} else {
		if err := g.do(ctx, http.MethodPost, repo+"/pulls", map[string]any{"title": pr.Title, "head": pr.Branch, "base": base, "body": body}, &p); err != nil {
			return res, err
		}
		res.Created = true
	}
	res.URL, res.Number = p.HTMLURL, p.Number
	return res, nil
}

func sortedKeys(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
