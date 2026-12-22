// Package ghfake is an in-memory GitHub REST API for tests: one
// repository with the Git Data and pull request calls setup cluster --pr
// makes.
package ghfake

import (
	"crypto/sha1" // #nosec G505 -- fake object ids
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// Server is the fake API. Its fields are its state, for assertions.
type Server struct {
	URL   string // the API base URL
	Token string // the token it accepts
	t     testing.TB
	repo  string

	mu sync.Mutex
	// State. Read it after the calls under test have returned.
	Refs    map[string]string            // branch → commit
	Commits map[string]Commit            // sha → commit
	Trees   map[string]map[string]string // sha → path → content
	Pulls   []Pull
	Calls   []string
}

// Commit is a commit object.
type Commit struct {
	Tree, Parent, Message string
}

// Pull is a pull request.
type Pull struct {
	Number      int
	Head, Base  string
	Title, Body string
	State       string
}

// New starts a fake API for repo (owner/repo) with one commit on main.
func New(t testing.TB, repo string) *Server {
	f := &Server{t: t, repo: repo, Token: "ghs_test", Refs: map[string]string{}, Commits: map[string]Commit{}, Trees: map[string]map[string]string{}}
	root := f.tree(map[string]string{"README.md": "gitops\n"})
	f.Refs["main"] = f.commit(Commit{Tree: root, Message: "init"})
	srv := httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(srv.Close)
	f.URL = srv.URL
	return f
}

func hashOf(v any) string {
	b, _ := json.Marshal(v)
	h := sha1.Sum(b) // #nosec G401 -- fake object ids
	return hex.EncodeToString(h[:])
}

func (f *Server) tree(files map[string]string) string {
	sha := hashOf(files)
	f.Trees[sha] = files
	return sha
}

func (f *Server) commit(c Commit) string {
	sha := hashOf(c)
	f.Commits[sha] = c
	return sha
}

// File is a file's content on a branch.
func (f *Server) File(branch, path string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.Trees[f.Commits[f.Refs[branch]].Tree][path]
}

func (f *Server) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Calls = append(f.Calls, r.Method+" "+r.URL.Path)
	if r.Header.Get("Authorization") != "Bearer "+f.Token {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"message":"Bad credentials"}`))
		return
	}
	var body map[string]any
	_ = json.NewDecoder(r.Body).Decode(&body)
	reply := func(code int, v any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(v)
	}
	notFound := func() { reply(http.StatusNotFound, map[string]string{"message": "Not Found"}) }
	prefix := "/repos/" + f.repo
	if !strings.HasPrefix(r.URL.Path, prefix) {
		notFound()
		return
	}
	path := strings.TrimPrefix(r.URL.Path, prefix)
	ref := func(sha string) map[string]any { return map[string]any{"object": map[string]string{"sha": sha}} }
	switch {
	case r.Method == http.MethodGet && path == "":
		reply(200, map[string]string{"default_branch": "main"})
	case r.Method == http.MethodGet && strings.HasPrefix(path, "/git/ref/heads/"):
		sha, ok := f.Refs[strings.TrimPrefix(path, "/git/ref/heads/")]
		if !ok {
			notFound()
			return
		}
		reply(200, ref(sha))
	case r.Method == http.MethodGet && strings.HasPrefix(path, "/git/commits/"):
		c, ok := f.Commits[strings.TrimPrefix(path, "/git/commits/")]
		if !ok {
			notFound()
			return
		}
		reply(200, map[string]any{"tree": map[string]string{"sha": c.Tree}})
	case r.Method == http.MethodPost && path == "/git/trees":
		files := map[string]string{}
		for k, v := range f.Trees[body["base_tree"].(string)] {
			files[k] = v
		}
		for _, e := range body["tree"].([]any) {
			e := e.(map[string]any)
			if e["mode"] != "100644" || e["type"] != "blob" {
				f.t.Errorf("tree entry %v", e)
			}
			files[e["path"].(string)] = e["content"].(string)
		}
		reply(201, map[string]string{"sha": f.tree(files)})
	case r.Method == http.MethodPost && path == "/git/commits":
		if _, ok := body["author"]; ok {
			f.t.Error("the commit must have no custom author, so GitHub can sign it for an App")
		}
		parents := body["parents"].([]any)
		sha := f.commit(Commit{Tree: body["tree"].(string), Parent: parents[0].(string), Message: body["message"].(string)})
		reply(201, map[string]string{"sha": sha})
	case r.Method == http.MethodPost && path == "/git/refs":
		branch := strings.TrimPrefix(body["ref"].(string), "refs/heads/")
		if _, ok := f.Refs[branch]; ok {
			reply(422, map[string]string{"message": "Reference already exists"})
			return
		}
		f.Refs[branch] = body["sha"].(string)
		reply(201, ref(f.Refs[branch]))
	case r.Method == http.MethodPatch && strings.HasPrefix(path, "/git/refs/heads/"):
		branch := strings.TrimPrefix(path, "/git/refs/heads/")
		sha := body["sha"].(string)
		if body["force"] != false || f.Commits[sha].Parent != f.Refs[branch] {
			reply(422, map[string]string{"message": "Update is not a fast forward"})
			return
		}
		f.Refs[branch] = sha
		reply(200, ref(sha))
	case r.Method == http.MethodGet && path == "/pulls":
		owner, _, _ := strings.Cut(f.repo, "/")
		out := []map[string]any{}
		for _, p := range f.Pulls {
			if owner+":"+p.Head == r.URL.Query().Get("head") && p.State == r.URL.Query().Get("state") {
				out = append(out, f.pullJSON(p))
			}
		}
		reply(200, out)
	case r.Method == http.MethodPost && path == "/pulls":
		p := Pull{Number: len(f.Pulls) + 1, Head: body["head"].(string), Base: body["base"].(string), Title: body["title"].(string), Body: body["body"].(string), State: "open"}
		f.Pulls = append(f.Pulls, p)
		reply(201, f.pullJSON(p))
	case r.Method == http.MethodPatch && strings.HasPrefix(path, "/pulls/"):
		n, _ := strconv.Atoi(strings.TrimPrefix(path, "/pulls/"))
		if n < 1 || n > len(f.Pulls) {
			notFound()
			return
		}
		f.Pulls[n-1].Title, f.Pulls[n-1].Body = body["title"].(string), body["body"].(string)
		reply(200, f.pullJSON(f.Pulls[n-1]))
	default:
		notFound()
	}
}

func (f *Server) pullJSON(p Pull) map[string]any {
	return map[string]any{"number": p.Number, "html_url": fmt.Sprintf("https://github.com/%s/pull/%d", f.repo, p.Number)}
}

// Files are the paths on a branch.
func (f *Server) Files(branch string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	tree := f.Trees[f.Commits[f.Refs[branch]].Tree]
	out := make([]string, 0, len(tree))
	for p := range tree {
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}
