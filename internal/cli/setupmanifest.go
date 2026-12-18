package cli

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/bronto-community/bronto-cli/internal/instrument"
)

// The setup manifest: per target, everything bronto setup app, compose or
// cluster created or changed there, so a rerun updates it in place and
// --undo removes exactly that. It is kept in the last-setup record
// (setuprecord.go) under "targets", keyed by kind and target. It holds no
// secrets: files carry content hashes (and, for files that existed
// before, a copy of their earlier content under setup-backups/), keys
// their id, name and the hash of the secret stored for the target.

// setupManifest is one target's entry.
type setupManifest struct {
	Kind instrument.TargetKind `json:"kind"`
	// Target is the absolute compose file or app directory, or the kube
	// context (resolved, never "").
	Target    string    `json:"target"`
	UpdatedAt time.Time `json:"updated_at"`
	// Project is the compose project name the key is named after.
	Project   string             `json:"project,omitempty"`
	Files     []manifestFile     `json:"files,omitempty"`
	Resources []manifestResource `json:"resources,omitempty"`
	Keys      []manifestKey      `json:"keys,omitempty"`
	Branch    *manifestBranch    `json:"branch,omitempty"`
	// Stop are the compose services setup added whose containers an
	// --undo couldn't stop: the next --undo stops them by their labels,
	// since the restored compose file no longer lists them.
	Stop []string `json:"stop,omitempty"`
}

// manifestFile is a file setup created or changed.
type manifestFile struct {
	Path string `json:"path"` // absolute
	// Action: created (undo deletes it), modified (undo puts Backup
	// back), deleted (an agent deleted it; undo can only restore it from
	// git), or line (setup added one line, Line or the Var assignment;
	// undo takes that line out).
	Action string `json:"action"`
	SHA256 string `json:"sha256,omitempty"` // content after setup
	Backup string `json:"backup,omitempty"` // the earlier content's copy
	// Line is the line setup added (.gitignore); Var the variable it set
	// (.env), whose value's hash is ValueSHA256.
	Line        string `json:"line,omitempty"`
	Var         string `json:"var,omitempty"`
	ValueSHA256 string `json:"value_sha256,omitempty"`
	// Created: a line file setup created, so undo deletes it when it ends
	// up empty.
	Created bool `json:"created,omitempty"`
}

// manifestResource is something setup cluster installed.
type manifestResource struct {
	Kind      string `json:"kind"` // helm-release, secret, namespace
	Name      string `json:"name"`
	Namespace string `json:"namespace,omitempty"`
	Context   string `json:"context,omitempty"`
}

// manifestKey is an ingestion key setup created.
type manifestKey struct {
	ID        string    `json:"id"`
	Name      string    `json:"name"`
	CreatedAt time.Time `json:"created_at"`
	ExpiresAt int64     `json:"expires_at,omitempty"` // Unix seconds; 0 never
	// SecretSHA256 is the hash of the secret, to recognise it in .env.
	SecretSHA256 string `json:"secret_sha256,omitempty"`
	// Stored: the secret went where the target reads it (.env, the
	// cluster's secret). A key that never got there is revoked on undo all
	// the same.
	Stored bool `json:"stored,omitempty"`
}

// manifestBranch is the git branch setup committed to.
type manifestBranch struct {
	Repo   string `json:"repo"`
	Name   string `json:"name"`
	Commit string `json:"commit"`
	// Base is the branch (or commit) that was checked out before.
	Base string `json:"base,omitempty"`
	// CheckedOut: setup switched the work tree to Name (setup app).
	CheckedOut bool `json:"checked_out,omitempty"`
}

func targetKey(kind instrument.TargetKind, target string) string { return string(kind) + " " + target }

// readManifest returns the target's entry, or nil.
func readManifest(kind instrument.TargetKind, target string) (*setupManifest, error) {
	r, err := readLastSetup()
	if err != nil || r == nil {
		return nil, err
	}
	return r.Targets[targetKey(kind, target)], nil
}

// updateManifest changes the target's entry (creating it), in the record
// on disk; fn returning false drops the entry.
func updateManifest(kind instrument.TargetKind, target string, fn func(m *setupManifest) bool) error {
	r, err := readLastSetup()
	if err != nil {
		return err
	}
	if r == nil {
		r = &lastSetup{}
	}
	if r.Targets == nil {
		r.Targets = map[string]*setupManifest{}
	}
	key := targetKey(kind, target)
	m := r.Targets[key]
	if m == nil {
		m = &setupManifest{Kind: kind, Target: target}
	}
	if fn(m) {
		m.UpdatedAt = timeNow().UTC().Truncate(time.Second)
		r.Targets[key] = m
	} else {
		delete(r.Targets, key)
	}
	return writeLastSetup(*r)
}

// activeKeys are the keys setup created for the target and hasn't revoked.
func (m *setupManifest) activeKeys() []manifestKey {
	if m == nil {
		return nil
	}
	return m.Keys
}

// file is the manifest's entry for path, or nil.
func (m *setupManifest) file(path string) *manifestFile {
	if m == nil {
		return nil
	}
	for i := range m.Files {
		if samePath(m.Files[i].Path, path) {
			return &m.Files[i]
		}
	}
	return nil
}

// samePath reports whether two manifest paths name the same file, whatever
// their separators or (on Windows) letter case.
func samePath(a, b string) bool {
	a, b = filepath.Clean(filepath.FromSlash(a)), filepath.Clean(filepath.FromSlash(b))
	if runtime.GOOS == "windows" {
		return strings.EqualFold(a, b)
	}
	return a == b
}

// putFile adds or replaces the entry for f.Path.
func (m *setupManifest) putFile(f manifestFile) {
	if old := m.file(f.Path); old != nil {
		*old = f
		return
	}
	m.Files = append(m.Files, f)
	sort.Slice(m.Files, func(i, j int) bool { return m.Files[i].Path < m.Files[j].Path })
}

// putResource adds r unless it is there.
func (m *setupManifest) putResource(r manifestResource) {
	for _, x := range m.Resources {
		if x == r {
			return
		}
	}
	m.Resources = append(m.Resources, r)
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// fileSHA256 is a file's content hash; "" when it doesn't exist.
func fileSHA256(path string) (string, error) {
	b, err := os.ReadFile(path) // #nosec G304 -- a file setup wrote
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return sha256Hex(b), nil
}

// saveBackup keeps a copy of content under <config dir>/bronto/setup-backups,
// named by its hash, and returns that path.
func saveBackup(content []byte) (string, error) {
	dir, err := backupsDir()
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	path := filepath.Join(dir, sha256Hex(content))
	if _, err := os.Stat(path); err == nil {
		return path, nil
	}
	return path, os.WriteFile(path, content, 0o600)
}

func backupsDir() (string, error) {
	rec, err := lastSetupPath()
	if err != nil {
		return "", err
	}
	return filepath.Join(filepath.Dir(rec), "setup-backups"), nil
}

// readBackup reads the copy saveBackup kept. Only the recorded path's
// file name counts: the copy is always in the backups directory, named by
// its content's hash, which it must still match.
func readBackup(recorded string) ([]byte, error) {
	dir, err := backupsDir()
	if err != nil {
		return nil, err
	}
	name := filepath.Base(recorded)
	b, err := os.ReadFile(filepath.Join(dir, name)) // #nosec G304 -- a file name (filepath.Base) in setup's own backups directory
	if err != nil {
		return nil, err
	}
	if sha256Hex(b) != name {
		return nil, errors.New("the copy " + name + " doesn't match its hash")
	}
	return b, nil
}

// recordWrittenFile records a file setup is about to write (before is its
// content now, nil when it doesn't exist) and then wrote (after). A file
// an earlier run created stays "created"; a file that existed keeps the
// backup of its content from before the first run, unless it was changed
// since that run (then the content before this run is the backup).
func recordWrittenFile(m *setupManifest, path string, before, after []byte, existed bool, base func([]byte) []byte) error {
	old := m.file(path)
	f := manifestFile{Path: path, SHA256: sha256Hex(after)}
	switch {
	case old != nil && old.Action == "created":
		f.Action = "created"
	case old != nil && old.Action == "modified" && existed && sha256Hex(before) == old.SHA256:
		f.Action, f.Backup = "modified", old.Backup
	case !existed:
		f.Action = "created"
	default:
		orig := before
		if base != nil {
			orig = base(before)
		}
		backup, err := saveBackup(orig)
		if err != nil {
			return err
		}
		f.Action, f.Backup = "modified", backup
	}
	m.putFile(f)
	return nil
}
