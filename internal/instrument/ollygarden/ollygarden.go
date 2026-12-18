// Package ollygarden fetches the language skills of
// ollygarden/opentelemetry-agent-skills (Apache-2.0), which tell a coding
// agent how to set OpenTelemetry up in an application: the base layer
// bronto setup app --agent asks for in every app, under Bronto's own
// export rules and before any GenAI playbook.
//
// The skill text isn't part of the CLI. At run time the files of a skill
// are downloaded at one pinned commit, checked against the SHA-256 sums in
// manifest.sha256 (embedded), and kept in the user cache directory. A file
// whose sum doesn't match is never written or used. The files are reading
// material for the agent, never executed.
//
// To move to a new release: fetch the skill files at the release's commit,
// regenerate manifest.sha256 (shasum -a 256 over skills/otel-*/SKILL.md and
// skills/otel-*/references/*.md, paths from the repository root), and
// update Version and Commit.
package ollygarden

import (
	"bufio"
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

const (
	// Repo is the GitHub repository the skills come from.
	Repo = "ollygarden/opentelemetry-agent-skills"
	// Version is the release the manifest pins.
	Version = "v1.1.0"
	// Commit is Version's commit: files are fetched at it, never at a
	// branch, which moves.
	Commit = "7629532a1735e960018220734069a149d6840516"
	// DefaultBaseURL serves the repository's files: <base>/<commit>/<path>.
	DefaultBaseURL = "https://raw.githubusercontent.com/" + Repo
	// maxFileBytes caps a downloaded file; the largest is about 23 KB.
	maxFileBytes = 1 << 20
)

//go:embed manifest.sha256
var manifestText string

// File is one file of a skill: its path in the repository and its
// SHA-256 sum (hex).
type File struct {
	Path   string
	SHA256 string
}

// manifest maps a skill name to its files, SKILL.md first.
var manifest = parseManifest(manifestText)

func parseManifest(text string) map[string][]File {
	out := map[string][]File{}
	sc := bufio.NewScanner(strings.NewReader(text))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		sum, p, ok := strings.Cut(line, "  ")
		parts := strings.Split(p, "/")
		if !ok || len(sum) != 64 || len(parts) < 3 || parts[0] != "skills" {
			panic("ollygarden: bad manifest line: " + line)
		}
		out[parts[1]] = append(out[parts[1]], File{Path: p, SHA256: sum})
	}
	for name, files := range out {
		sort.SliceStable(files, func(i, j int) bool {
			return path.Base(files[i].Path) == "SKILL.md" && path.Base(files[j].Path) != "SKILL.md"
		})
		out[name] = files
	}
	return out
}

// languageSkills maps a detected language to its skill.
var languageSkills = map[string]string{
	"python":     "otel-python",
	"javascript": "otel-js",
	"typescript": "otel-js",
	"go":         "otel-go",
	"java":       "otel-java",
	"dotnet":     "otel-dotnet",
	"ruby":       "otel-ruby",
}

// SkillFor is the skill for a detected language, "" when there is none.
func SkillFor(language string) string {
	return languageSkills[language]
}

// Files are a skill's files, nil for an unknown skill.
func Files(skill string) []File {
	return append([]File(nil), manifest[skill]...)
}

// Skills lists the skills the manifest pins, sorted.
func Skills() []string {
	out := make([]string, 0, len(manifest))
	for n := range manifest {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

// ErrChecksum: a downloaded file isn't the one the manifest pins.
var ErrChecksum = errors.New("checksum mismatch")

// ChecksumError is a downloaded file whose SHA-256 sum isn't the pinned one.
type ChecksumError struct {
	URL, Want, Got string
}

func (e *ChecksumError) Error() string {
	return fmt.Sprintf("%s: sha256 %s, want %s", e.URL, e.Got, e.Want)
}

func (e *ChecksumError) Unwrap() error { return ErrChecksum }

// Skill is a skill whose files are on disk, verified.
type Skill struct {
	Name string
	// Dir holds SKILL.md and references/.
	Dir string
	// Entry is the absolute path of SKILL.md.
	Entry string
	// Files are the absolute paths of all its files, SKILL.md first.
	Files []string
}

// Fetcher downloads skills into a cache.
type Fetcher struct {
	// BaseURL serves the files as <BaseURL>/<Commit>/<path>
	// (DefaultBaseURL when empty).
	BaseURL string
	// CacheDir keeps verified files as <CacheDir>/<Commit>/<path>
	// (DefaultCacheDir when empty).
	CacheDir string
	// Client is the HTTP client (a 30-second-timeout one when nil).
	Client *http.Client
}

// DefaultCacheDir is <user cache dir>/bronto/ollygarden.
func DefaultCacheDir() (string, error) {
	d, err := os.UserCacheDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(d, "bronto", "ollygarden"), nil
}

// Fetch makes a skill's files available on disk: each cached file whose
// sum matches is kept, every other one is downloaded and verified first.
func (f Fetcher) Fetch(ctx context.Context, skill string) (Skill, error) {
	files := manifest[skill]
	if len(files) == 0 {
		return Skill{}, fmt.Errorf("no skill %q in %s %s", skill, Repo, Version)
	}
	cache := f.CacheDir
	if cache == "" {
		var err error
		if cache, err = DefaultCacheDir(); err != nil {
			return Skill{}, fmt.Errorf("no cache directory for the %s skills: %w", Repo, err)
		}
	}
	root := filepath.Join(cache, Commit)
	s := Skill{Name: skill, Dir: filepath.Join(root, filepath.FromSlash(path.Join("skills", skill)))}
	for _, file := range files {
		local := filepath.Join(root, filepath.FromSlash(file.Path))
		if !cachedOK(local, file.SHA256) {
			b, err := f.download(ctx, file)
			if err != nil {
				return Skill{}, err
			}
			if err := writeAtomic(local, b); err != nil {
				return Skill{}, fmt.Errorf("caching %s: %w", file.Path, err)
			}
		}
		s.Files = append(s.Files, local)
		if path.Base(file.Path) == "SKILL.md" {
			s.Entry = local
		}
	}
	return s, nil
}

// cachedOK reports whether the cached file is there with the pinned sum.
func cachedOK(local, want string) bool {
	b, err := os.ReadFile(local) // #nosec G304 -- inside the CLI's own cache directory
	return err == nil && sum(b) == want
}

func (f Fetcher) download(ctx context.Context, file File) ([]byte, error) {
	base := f.BaseURL
	if base == "" {
		base = DefaultBaseURL
	}
	url := strings.TrimRight(base, "/") + "/" + Commit + "/" + file.Path
	client := f.Client
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "bronto-cli")
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("downloading %s: %w", url, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("downloading %s: %s", url, resp.Status)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxFileBytes+1))
	if err != nil {
		return nil, fmt.Errorf("downloading %s: %w", url, err)
	}
	if len(b) > maxFileBytes {
		return nil, &ChecksumError{URL: url, Want: file.SHA256, Got: "of a file over 1 MiB"}
	}
	if got := sum(b); got != file.SHA256 {
		return nil, &ChecksumError{URL: url, Want: file.SHA256, Got: got}
	}
	return b, nil
}

func sum(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

// writeAtomic writes b to path through a temporary file in its directory.
func writeAtomic(p string, b []byte) error {
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(p), ".tmp-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	if _, err := tmp.Write(b); err != nil {
		_ = tmp.Close()
		_ = os.Remove(name)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(name)
		return err
	}
	if err := os.Rename(name, p); err != nil {
		_ = os.Remove(name)
		return err
	}
	return nil
}
