package instrument

import (
	"context"
	"sort"
	"strings"
	"testing"

	"github.com/bronto-community/bronto-cli/internal/instrument/ghfake"
)

func TestOpenPRCreatesThenUpdates(t *testing.T) {
	fake := ghfake.New(t, "acme/gitops")
	gh := GitHub{APIURL: fake.URL, Token: fake.Token}
	pr := PullRequestPlan{Repo: "acme/gitops", Branch: PRBranch("kind-dev"), Title: PRTitle}
	files := map[string]string{"clusters/dev/bronto/obi-values.yaml": "a: 1\n", "clusters/dev/bronto/collector-values.yaml": "b: 1\n"}
	ctx := context.Background()

	first, err := gh.OpenPR(ctx, pr, files, "body 1")
	if err != nil {
		t.Fatal(err)
	}
	if !first.Created || first.Number != 1 || first.Commit == "" || first.URL != "https://github.com/acme/gitops/pull/1" {
		t.Fatalf("first = %+v", first)
	}
	if fake.File(pr.Branch, "clusters/dev/bronto/obi-values.yaml") != "a: 1\n" || fake.File(pr.Branch, "README.md") != "gitops\n" {
		t.Error("the branch must hold the files on top of the base tree")
	}
	if fake.Pulls[0].Base != "main" || fake.Pulls[0].Head != pr.Branch {
		t.Errorf("pull = %+v", fake.Pulls[0])
	}

	// Same content: no new commit, the open pull request is updated.
	again, err := gh.OpenPR(ctx, pr, files, "body 2")
	if err != nil {
		t.Fatal(err)
	}
	if again.Created || again.Commit != "" || again.Number != 1 || len(fake.Pulls) != 1 || fake.Pulls[0].Body != "body 2" {
		t.Fatalf("again = %+v, pulls %+v", again, fake.Pulls)
	}

	// Changed content: a commit on top of the branch, still one pull request.
	files["clusters/dev/bronto/obi-values.yaml"] = "a: 2\n"
	third, err := gh.OpenPR(ctx, pr, files, "body 3")
	if err != nil {
		t.Fatal(err)
	}
	if third.Created || third.Commit == "" || len(fake.Pulls) != 1 || fake.Commits[third.Commit].Parent != first.Commit {
		t.Fatalf("third = %+v", third)
	}
	if fake.File(pr.Branch, "clusters/dev/bronto/obi-values.yaml") != "a: 2\n" {
		t.Error("the branch must hold the new content")
	}

	// A closed pull request: the next run opens a new one on the same branch.
	fake.Pulls[0].State = "closed"
	fourth, err := gh.OpenPR(ctx, pr, files, "body 4")
	if err != nil || !fourth.Created || fourth.Number != 2 {
		t.Fatalf("fourth = %+v, %v", fourth, err)
	}
}

func TestOpenPRErrors(t *testing.T) {
	fake := ghfake.New(t, "acme/gitops")
	ctx := context.Background()
	pr := PullRequestPlan{Repo: "acme/gitops", Branch: "b", Title: "t"}
	_, err := GitHub{APIURL: fake.URL, Token: "wrong"}.OpenPR(ctx, pr, map[string]string{"x": "y"}, "")
	if err == nil || !strings.Contains(err.Error(), "401 Bad credentials") || !strings.Contains(err.Error(), "invalid or expired") {
		t.Errorf("bad token: %v", err)
	}
	pr.Repo = "acme/other"
	_, err = GitHub{APIURL: fake.URL, Token: fake.Token}.OpenPR(ctx, pr, map[string]string{"x": "y"}, "")
	if err == nil || !strings.Contains(err.Error(), "404") || !strings.Contains(err.Error(), "can't see the repository") {
		t.Errorf("unknown repository: %v", err)
	}
	pr.Repo = "not a repo"
	if _, err := (GitHub{APIURL: fake.URL}).OpenPR(ctx, pr, nil, ""); err == nil {
		t.Error("an invalid owner/repo must fail before any call")
	}
}

func TestGitHubRepoFromRemote(t *testing.T) {
	for in, want := range map[string]string{
		"https://github.com/acme/gitops.git":             "acme/gitops",
		"https://github.com/acme/gitops":                 "acme/gitops",
		"https://x-access-token:t@github.com/acme/g.git": "acme/g",
		"git@github.com:acme/gitops.git":                 "acme/gitops",
		"ssh://git@github.com/acme/gitops.git\n":         "acme/gitops",
		"https://gitlab.com/acme/gitops.git":             "",
		"/srv/git/gitops.git":                            "",
	} {
		if got := GitHubRepoFromRemote(in); got != want {
			t.Errorf("%q: got %q, want %q", in, got, want)
		}
	}
	for in, want := range map[string]string{"": "bronto/instrument-cluster", "kind-dev": "bronto/instrument-cluster-kind-dev",
		"arn:aws:eks:eu-west-1:1:cluster/prod": "bronto/instrument-cluster-arn-aws-eks-eu-west-1-1-cluster-prod"} {
		if got := PRBranch(in); got != want {
			t.Errorf("PRBranch(%q) = %q, want %q", in, got, want)
		}
	}
}

// The applier opens the pull request with the plan's files under --out's
// path in the repository, and writes nothing locally.
func TestClusterApplierOpensPR(t *testing.T) {
	fake := ghfake.New(t, "acme/gitops")
	d, err := ClusterDetector{Kubectl: fakeKubectl(t)}.Detect(context.Background(), Target{Kind: KindCluster, Location: "kind-dev"})
	if err != nil {
		t.Fatal(err)
	}
	p, err := DefaultPlanner{}.Plan(context.Background(), d, Options{Endpoint: testEndpoint, PR: true, PRRepo: "acme/gitops", PRPrefix: "clusters/dev", Namespaces: []string{"shop"}})
	if err != nil {
		t.Fatal(err)
	}
	out := t.TempDir()
	noExec := func(_ context.Context, c Cmd) ([]byte, error) {
		t.Errorf("no local command expected: %v", c.Argv)
		return nil, nil
	}
	res, err := ClusterApplier{Out: out, Exec: noExec, GitHub: &GitHub{APIURL: fake.URL, Token: fake.Token}}.Apply(context.Background(), p)
	if err != nil {
		t.Fatal(err)
	}
	if res.PRURL == "" || !res.PRCreated || res.Branch != "bronto/instrument-cluster-kind-dev" || len(res.Written) != 0 {
		t.Fatalf("res = %+v", res)
	}
	var paths []string
	for path := range fake.Trees[fake.Commits[fake.Refs[res.Branch]].Tree] {
		paths = append(paths, path)
	}
	sort.Strings(paths)
	if strings.Join(paths, ",") != "README.md,clusters/dev/bronto/collector-values.yaml,clusters/dev/bronto/obi-values.yaml" {
		t.Errorf("branch files = %v", paths)
	}
	if body := fake.Pulls[0].Body; !strings.Contains(body, "`clusters/dev/bronto/obi-values.yaml`") || !strings.Contains(body, "bronto setup verify") {
		t.Errorf("body:\n%s", body)
	}
	if _, err := (ClusterApplier{Out: out}).Apply(context.Background(), p); err == nil {
		t.Error("a pull request plan without a GitHub client must fail")
	}
}
