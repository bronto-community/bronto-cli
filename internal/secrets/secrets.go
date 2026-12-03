// Package secrets stores API keys in the OS keychain (macOS Keychain,
// Linux Secret Service, Windows Credential Manager) with a 0600
// credentials-file fallback for headless environments (spec §6).
package secrets

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"time"

	toml "github.com/pelletier/go-toml/v2"
	"github.com/zalando/go-keyring"

	"github.com/bronto-community/bronto-cli/internal/clierr"
	"github.com/bronto-community/bronto-cli/internal/filelock"
)

const service = "bronto-cli"

var ErrNotFound = errors.New("no stored credential")

func account(profile string) string {
	if profile == "" {
		return "default"
	}
	return profile
}

func Store(profile, key string) (bool, error) {
	if err := keyring.Set(service, account(profile), key); err != nil {
		return true, fileStore(account(profile), key)
	}
	return false, nil
}

// Get resolves the stored credential for profile: the OS keychain first,
// falling back to the credentials file when the keychain has no entry (or
// is unavailable). A corrupt fallback file is a genuine, typed error (a
// config_parse_error from fileGet) and is surfaced as such — never
// flattened to ErrNotFound, which would make it indistinguishable from "no
// key configured" to callers such as NewApp and 'auth status'.
func Get(profile string) (string, bool, error) {
	key, err := keyring.Get(service, account(profile))
	if err == nil {
		return key, false, nil
	}
	if errors.Is(err, keyring.ErrNotFound) {
		// keychain works but has no entry; still consult the fallback file
		// (a credential stored under fallback earlier must stay readable).
		key, ferr := fileGet(account(profile))
		if ferr != nil {
			if errors.Is(ferr, ErrNotFound) {
				return "", false, ErrNotFound
			}
			return "", false, ferr
		}
		return key, true, nil
	}
	key, ferr := fileGet(account(profile))
	if ferr != nil {
		if errors.Is(ferr, ErrNotFound) {
			return "", true, ErrNotFound
		}
		return "", true, ferr
	}
	return key, true, nil
}

// Delete removes the stored credential for profile from both the keyring
// and the fallback file, and is idempotent (deleting twice, or deleting a
// profile that was never stored, is not an error).
//
// The file store is treated as the source of truth: a genuine file I/O
// error (a corrupt or unreadable credentials file) always surfaces,
// regardless of what the keyring did. The keyring side, on the other hand,
// is never fatal on its own — "not found", "unsupported platform", and a
// wholesale-unavailable backend (e.g. no D-Bus / Secret Service on a
// headless box) are all indistinguishable from Delete's point of view, and
// none of them should block logout when the file confirms there is
// nothing left to remove.
func Delete(profile string) error {
	_ = keyring.Delete(service, account(profile))
	ferr := fileDelete(account(profile))
	if ferr != nil && !errors.Is(ferr, ErrNotFound) {
		return ferr // genuine file I/O error: never mask this
	}
	return nil
}

// configBase is the bronto directory under BRONTO_CONFIG_DIR or the OS user
// config directory.
func configBase() (string, error) {
	dir := os.Getenv("BRONTO_CONFIG_DIR")
	if dir == "" {
		d, err := os.UserConfigDir()
		if err != nil {
			return "", err
		}
		dir = d
	}
	return filepath.Join(dir, "bronto"), nil
}

func credentialsPath() (string, error) {
	base, err := configBase()
	if err != nil {
		return "", err
	}
	return filepath.Join(base, "credentials"), nil
}

// lockWait is how long a lock waits before the caller proceeds unlocked.
// A variable so tests can shorten it.
var lockWait = 10 * time.Second

// lockPath is the lock file for name under <config>/bronto/locks. Lock files
// are never deleted.
func lockPath(name string) (string, error) {
	base, err := configBase()
	if err != nil {
		return "", err
	}
	return filepath.Join(base, "locks", name+".lock"), nil
}

// lockFile takes the lock named name. It waits up to lockWait, then returns
// a no-op unlock so the caller proceeds unlocked (its re-read guards stay
// as the fallback), as it does when the lock can't be set up at all. Only
// a cancelled ctx is an error.
func lockFile(ctx context.Context, name string) (func(), error) {
	if ctx == nil {
		ctx = context.Background()
	}
	path, err := lockPath(name)
	if err != nil {
		return func() {}, nil //nolint:nilerr // no config dir: fail open, like an uncreatable lock file
	}
	unlock, err := filelock.Lock(ctx, path, lockWait)
	if err != nil {
		if cerr := ctx.Err(); cerr != nil {
			return nil, cerr
		}
		return func() {}, nil // timeout (a nested lock in the same goroutine also lands here after lockWait): proceed unlocked
	}
	return unlock, nil
}

// LockProfile serializes session refresh, login and logout for profile
// across processes. Hold it around the read-modify-write of the profile's
// credential and call unlock when done. Lock order: the profile lock, then
// the credentials-file lock that Store, Delete and friends take themselves.
// It never fails except for a cancelled ctx: after lockWait, or when the
// lock file can't be created, it returns a no-op unlock.
func LockProfile(ctx context.Context, profile string) (unlock func(), err error) {
	sum := sha256.Sum256([]byte(account(profile)))
	return lockFile(ctx, hex.EncodeToString(sum[:])[:16])
}

// readFileMap loads the fallback credentials file. A missing file is not an
// error (an empty map is returned); an existing file that cannot be read or
// parsed is a genuine, typed error — callers must not silently treat it as
// empty, since doing so and then rewriting it would drop every other
// profile's credentials.
func readFileMap() (map[string]string, string, error) {
	path, err := credentialsPath()
	if err != nil {
		return nil, "", err
	}
	m := map[string]string{}
	b, err := os.ReadFile(path) // #nosec G304 -- path is derived from the resolved config dir, not remote input
	if err != nil {
		if os.IsNotExist(err) {
			return m, path, nil
		}
		return nil, "", err
	}
	if err := toml.Unmarshal(b, &m); err != nil {
		return nil, "", clierr.New("config_parse_error", "cannot parse "+path+": "+err.Error())
	}
	return m, path, nil
}

// renameFile is the commit step of the atomic credentials write, injectable
// so tests can simulate a crash between writing the temp file and swapping
// it into place.
var renameFile = os.Rename

// writeCredentials writes b to path atomically: a 0600 temp file in the
// same directory, fsync-free, swapped in with a single rename. This means
// the credentials file is only ever the complete old content or the
// complete new content — a crash mid-write can't truncate it (dropping
// every other profile's key), and the new bytes are never briefly readable
// at looser permissions. 2026-07-23 audit.
func writeCredentials(path string, b []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".credentials-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	// Best-effort cleanup: a no-op after a successful rename (the temp no
	// longer exists), the safety net on any failure before/at the rename.
	defer func() { _ = os.Remove(tmpName) }()
	if err := tmp.Chmod(0o600); err != nil { // guarantee 0600 before the secret lands
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(b); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return renameFile(tmpName, path)
}

// mutateFileMap loads the fallback credentials map, applies fn, and writes
// it back atomically. fn returning an error aborts without writing.
//
// The credentials file is shared by every profile, so the read-modify-write
// holds the global credentials lock: the innermost lock, taken after any
// profile lock.
func mutateFileMap(fn func(m map[string]string) error) error {
	unlock, err := lockFile(context.Background(), "credentials")
	if err != nil {
		return err
	}
	defer unlock()
	m, path, err := readFileMap()
	if err != nil {
		return err
	}
	if err := fn(m); err != nil {
		return err
	}
	b, err := toml.Marshal(m)
	if err != nil {
		return err
	}
	return writeCredentials(path, b)
}

func fileStore(account, key string) error {
	return mutateFileMap(func(m map[string]string) error {
		m[account] = key
		return nil
	})
}

func fileGet(account string) (string, error) {
	m, _, err := readFileMap()
	if err != nil {
		return "", err
	}
	key, ok := m[account]
	if !ok || key == "" {
		return "", ErrNotFound
	}
	return key, nil
}

func fileDelete(account string) error {
	return mutateFileMap(func(m map[string]string) error {
		if _, ok := m[account]; !ok {
			return ErrNotFound
		}
		delete(m, account)
		return nil
	})
}
