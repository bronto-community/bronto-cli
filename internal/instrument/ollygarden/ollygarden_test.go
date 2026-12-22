package ollygarden

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

// The pinned manifest covers each language skill, SKILL.md first.
func TestManifest(t *testing.T) {
	want := []string{"otel-dotnet", "otel-go", "otel-java", "otel-js", "otel-python", "otel-ruby"}
	if got := Skills(); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("skills = %v, want %v", got, want)
	}
	for _, s := range want {
		files := Files(s)
		if len(files) < 2 || files[0].Path != "skills/"+s+"/SKILL.md" {
			t.Errorf("%s: files %v, want SKILL.md first and references", s, files)
		}
		for _, f := range files[1:] {
			if !strings.HasPrefix(f.Path, "skills/"+s+"/references/") || !strings.HasSuffix(f.Path, ".md") {
				t.Errorf("%s: unexpected file %s", s, f.Path)
			}
		}
	}
	for lang, skill := range map[string]string{"python": "otel-python", "typescript": "otel-js", "javascript": "otel-js", "go": "otel-go", "java": "otel-java", "dotnet": "otel-dotnet", "ruby": "otel-ruby", "rust": ""} {
		if got := SkillFor(lang); got != skill {
			t.Errorf("SkillFor(%s) = %q, want %q", lang, got, skill)
		}
	}
	if len(Commit) != 40 {
		t.Errorf("Commit %q isn't a full commit sha", Commit)
	}
}

// testManifest swaps the manifest for one over testdata/skills/otel-test,
// and serves testdata at /<Commit>/..., counting requests.
func testServer(t *testing.T) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var files []File
	for _, p := range []string{"skills/otel-test/SKILL.md", "skills/otel-test/references/setup.md"} {
		b, err := os.ReadFile(filepath.Join("testdata", filepath.FromSlash(p)))
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, File{Path: p, SHA256: sum(b)})
	}
	old := manifest
	manifest = map[string][]File{"otel-test": files}
	t.Cleanup(func() { manifest = old })
	var n atomic.Int32
	fs := http.StripPrefix("/"+Commit, http.FileServer(http.Dir("testdata")))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n.Add(1)
		fs.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv, &n
}

func TestFetchVerifiesAndCaches(t *testing.T) {
	srv, n := testServer(t)
	f := Fetcher{BaseURL: srv.URL, CacheDir: t.TempDir()}
	s, err := f.Fetch(context.Background(), "otel-test")
	if err != nil {
		t.Fatal(err)
	}
	if s.Entry != filepath.Join(f.CacheDir, Commit, "skills", "otel-test", "SKILL.md") || len(s.Files) != 2 || s.Dir != filepath.Dir(s.Entry) {
		t.Fatalf("skill = %+v", s)
	}
	b, err := os.ReadFile(s.Entry)
	if err != nil || !strings.Contains(string(b), "# Test skill") {
		t.Fatalf("SKILL.md = %q, %v", b, err)
	}
	if n.Load() != 2 {
		t.Errorf("%d requests, want 2", n.Load())
	}
	// Cached and verified: no download.
	if _, err := f.Fetch(context.Background(), "otel-test"); err != nil || n.Load() != 2 {
		t.Errorf("second fetch: %v, %d requests", err, n.Load())
	}
	// A cached file that changed is downloaded again.
	if err := os.WriteFile(s.Files[1], []byte("tampered"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := f.Fetch(context.Background(), "otel-test"); err != nil || n.Load() != 3 {
		t.Errorf("after tampering: %v, %d requests", err, n.Load())
	}
	if b, _ := os.ReadFile(s.Files[1]); string(b) == "tampered" {
		t.Error("the tampered file is still cached")
	}
}

func TestFetchChecksumMismatch(t *testing.T) {
	_, _ = testServer(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("something else"))
	}))
	t.Cleanup(srv.Close)
	cache := t.TempDir()
	_, err := Fetcher{BaseURL: srv.URL, CacheDir: cache}.Fetch(context.Background(), "otel-test")
	var ce *ChecksumError
	if !errors.Is(err, ErrChecksum) || !errors.As(err, &ce) || !strings.Contains(ce.URL, "/"+Commit+"/skills/otel-test/SKILL.md") {
		t.Fatalf("err = %v, want a checksum error", err)
	}
	if _, err := os.Stat(filepath.Join(cache, Commit, "skills", "otel-test", "SKILL.md")); !os.IsNotExist(err) {
		t.Errorf("a file that failed its checksum was written (%v)", err)
	}
}

func TestFetchErrors(t *testing.T) {
	srv, _ := testServer(t)
	f := Fetcher{BaseURL: srv.URL + "/missing", CacheDir: t.TempDir()}
	if _, err := f.Fetch(context.Background(), "otel-test"); err == nil || errors.Is(err, ErrChecksum) || !strings.Contains(err.Error(), "404") {
		t.Errorf("missing file: err = %v", err)
	}
	if _, err := f.Fetch(context.Background(), "otel-nope"); err == nil || !strings.Contains(err.Error(), "no skill") {
		t.Errorf("unknown skill: err = %v", err)
	}
}
