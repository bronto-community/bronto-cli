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
	"testing"
	"time"

	toml "github.com/pelletier/go-toml/v2"
	"github.com/zalando/go-keyring"

	"github.com/bronto-community/bronto-cli/internal/clierr"
	"github.com/bronto-community/bronto-cli/internal/filelock"
)

const service = "bronto-cli"

var ErrNotFound = errors.New("no stored credential")

// The keychain calls, as variables so tests can make one of them fail on
// its own (go-keyring's mock fails all of them or none). Tests still call
// keyring.MockInit first, so the real OS keychain is never touched.
var (
	keyringSet    = keyring.Set
	keyringGet    = keyring.Get
	keyringDelete = keyring.Delete
)

func account(profile string) string {
	if profile == "" {
		return "default"
	}
	return profile
}

// Store saves key for profile in the OS keychain, falling back to the
// credentials file when the keychain refuses it (no backend, or a value too
// large for it, such as a browser session). It reports whether the fallback
// was used.
//
// Get reads the keychain first, so when falling back Store removes any
// older keychain entry for the profile: left in place, it would shadow the
// new credential (an old API key hiding a fresh session, which logout would
// then never revoke). It writes the file first, so a failed write leaves the
// old credential usable; when the old entry then can't be removed, Store
// fails with config_keychain_error, since Get would not read the new one.
func Store(profile, key string) (bool, error) {
	acct := account(profile)
	if err := keyringSet(service, acct, key); err != nil {
		// File first: if that write fails, the old credential stays usable.
		if err := fileStore(acct, key); err != nil {
			return true, err
		}
		return true, clearKeychain(acct)
	}
	return false, nil
}

// clearKeychain deletes the keychain entry for acct, if there is one. A
// failed delete counts only when an entry is still readable afterwards:
// a missing entry, an unsupported platform or an unavailable backend all
// leave nothing that Get could return.
func clearKeychain(acct string) error {
	derr := keyringDelete(service, acct)
	if errors.Is(derr, keyring.ErrNotFound) {
		derr = nil
	}
	if _, gerr := keyringGet(service, acct); gerr == nil {
		msg := "a keychain entry for " + acct + " could not be removed"
		if derr != nil {
			msg += ": " + derr.Error()
		}
		return clierr.New("config_keychain_error", msg).
			WithHint("Delete the \"" + service + "\" entry for \"" + acct + "\" from the OS keychain, then retry.")
	}
	return nil
}

// KeychainAvailable reports whether the OS keychain can be used here; an
// agent's sandbox or a machine without a keychain service can't use it.
func KeychainAvailable() bool {
	_, err := keyringGet(service, "bronto-cli-keychain-check")
	return err == nil || errors.Is(err, keyring.ErrNotFound)
}

// StoreIn stores a credential in one place only: the OS keychain, or the
// credentials file when file is set. Unlike Store, it never falls back, so
// the reader can be told where to look.
func StoreIn(name, key string, file bool) error {
	if file {
		return fileStore(account(name), key)
	}
	return keyringSet(service, account(name), key)
}

// GetFile reads a credential from the credentials file only.
func GetFile(name string) (string, error) { return fileGet(account(name)) }

// Get resolves the stored credential for profile: the OS keychain first,
// falling back to the credentials file when the keychain has no entry (or
// is unavailable). A corrupt fallback file is a genuine, typed error (a
// config_parse_error from fileGet) and is surfaced as such — never
// flattened to ErrNotFound, which would make it indistinguishable from "no
// key configured" to callers such as NewApp and 'auth status'.
func Get(profile string) (string, bool, error) {
	key, err := keyringGet(service, account(profile))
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
// nothing left to remove. What does fail is an entry that survives: if the
// keychain still returns a value after the delete, Delete reports
// config_keychain_error instead of claiming the credential is gone.
func Delete(profile string) error {
	acct := account(profile)
	kerr := clearKeychain(acct)
	ferr := fileDelete(acct)
	if ferr != nil && !errors.Is(ferr, ErrNotFound) {
		return ferr // genuine file I/O error: never mask this
	}
	return kerr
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

// Lock timing. A waiter that gives up proceeds unlocked, which reopens the
// race the lock closes (two processes refreshing with the same rotating
// refresh token), so a waiter must outwait any live holder:
//
//   - LockedNetworkBudget bounds all network work done under the profile
//     lock, in total: the session refresh (at most two Cognito calls share
//     it) or logout's revoke. Callers enforce it with a context deadline.
//   - Under the profile lock a holder also does a few keychain reads, one
//     write, and may wait up to credentialsLockWait for the credentials file.
//   - ProfileLockWait, the waiter's patience, is the budget plus 7 s of
//     headroom for that local work: 8 s + 2 s + keychain I/O stays well
//     below 15 s.
//
// A holder that dies releases the lock with its process, so the wait only
// runs out on a holder stuck outside the network (a hung keychain prompt).
const (
	LockedNetworkBudget = 8 * time.Second
	ProfileLockWait     = 15 * time.Second
	// credentialsLockWait is short: the credentials lock covers only a
	// local read-modify-write of one small file.
	credentialsLockWait = 2 * time.Second
)

// lockWait is how long the profile lock waits before the caller proceeds
// unlocked. A variable so tests can shorten it.
var lockWait = ProfileLockWait

// Lock locations. A lock must live where every process that touches the
// thing it guards finds the same file:
//
//   - The credentials-file lock guards <config>/bronto/credentials, so it
//     lives next to it, under <config>/bronto/locks: processes with
//     different config directories have different files.
//   - The profile locks (LockProfile, LockOnce) guard the profile's
//     credential, which is usually a keychain entry keyed only by the
//     profile name, so they live in one per-user place that doesn't depend
//     on BRONTO_CONFIG_DIR or XDG_CONFIG_HOME: <user cache dir>/bronto/locks.
//     A credential that lives in the credentials file instead is covered
//     too, as two processes sharing that file and a profile name also share
//     this lock.
//
// The cache directory rather than the config directory, because
// os.UserConfigDir honors XDG_CONFIG_HOME, one of the variables that moves
// the config directory, and lock files are disposable state, not settings.

// userLockDir is the per-user directory for the profile locks. A variable
// so tests can point it at t.TempDir().
var userLockDir = defaultUserLockDir

// errNoUserLockDir makes the profile locks use the config directory.
var errNoUserLockDir = errors.New("no per-user lock directory")

func defaultUserLockDir() (string, error) {
	// In a test binary, unless a test points userLockDir somewhere, the
	// profile locks go under the config directory (which tests set to a
	// temp dir), so no test ever creates a file in the real user directory.
	if testing.Testing() {
		return "", errNoUserLockDir
	}
	d, err := os.UserCacheDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(d, "bronto", "locks"), nil
}

// configLockPath is the lock file for name under <config>/bronto/locks. Lock
// files are never deleted.
func configLockPath(name string) (string, error) {
	base, err := configBase()
	if err != nil {
		return "", err
	}
	return filepath.Join(base, "locks", name+".lock"), nil
}

// profileLockPath is the lock file for name in the per-user lock directory.
// When that directory can't be resolved or created (no home directory, a
// read-only cache), it falls back to the config directory, where the lock
// still serializes processes that share a config directory.
func profileLockPath(name string) (string, error) {
	if dir, err := userLockDir(); err == nil && dir != "" {
		if os.MkdirAll(dir, 0o700) == nil { // #nosec G703 -- dir is the user's own cache dir
			return filepath.Join(dir, name+".lock"), nil
		}
	}
	return configLockPath(name)
}

// lockFile takes the lock at the path that pathFor gives for name. It waits
// up to wait, then returns a no-op unlock so the caller proceeds unlocked
// (its re-read guards stay as the fallback), as it does when the lock can't
// be set up at all. Only a cancelled ctx is an error.
func lockFile(ctx context.Context, pathFor func(string) (string, error), name string, wait time.Duration) (func(), error) {
	if ctx == nil {
		ctx = context.Background()
	}
	path, err := pathFor(name)
	if err != nil {
		return func() {}, nil //nolint:nilerr // no lock dir: fail open, like an uncreatable lock file
	}
	unlock, err := filelock.Lock(ctx, path, wait)
	if err != nil {
		if cerr := ctx.Err(); cerr != nil {
			return nil, cerr
		}
		return func() {}, nil // timeout (a nested lock in the same goroutine also lands here after the wait): proceed unlocked
	}
	return unlock, nil
}

// profileLockName is the lock file name for a profile-scoped lock: a hash,
// so any profile name makes a safe file name.
func profileLockName(prefix, profile string) string {
	sum := sha256.Sum256([]byte(prefix + account(profile)))
	return hex.EncodeToString(sum[:])[:16]
}

// LockProfile serializes session refresh, login and logout for profile
// across processes, whatever their config directory. Hold it around the
// read-modify-write of the profile's credential and call unlock when done.
// Lock order: the profile lock, then the credentials-file lock that Store,
// Delete and friends take themselves. It never fails except for a cancelled
// ctx: after ProfileLockWait, or when the lock file can't be created, it
// returns a no-op unlock. Holders must keep their network calls within
// LockedNetworkBudget.
func LockProfile(ctx context.Context, profile string) (unlock func(), err error) {
	return lockFile(ctx, profileLockPath, profileLockName("", profile), lockWait)
}

// ErrLocked is LockOnce's answer when another process holds the lock.
var ErrLocked = errors.New("held by another process")

// LockOnce takes the lock named name, for work that may hold it for a long
// time (a sign-up waiting for its email to be verified), so it doesn't wait:
// it returns ErrLocked at once when another process holds it. Like
// LockProfile, it lives in the per-user lock directory and fails open when
// the lock file can't be set up.
func LockOnce(ctx context.Context, name string) (unlock func(), err error) {
	path, err := profileLockPath(profileLockName("once:", name))
	if err != nil {
		return func() {}, nil //nolint:nilerr // no lock dir: fail open, like an uncreatable lock file
	}
	unlock, err = filelock.Lock(ctx, path, 50*time.Millisecond)
	if errors.Is(err, filelock.ErrTimeout) {
		return nil, ErrLocked
	}
	return unlock, err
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
//
// The lock deliberately ignores the caller's cancellation (Store and Delete
// take no ctx, and this uses context.Background()): a store that runs
// right after a refresh must still land, or the just-rotated refresh token
// is lost and the next run fails with auth_expired. Instead the wait is
// short (credentialsLockWait), since holders only rewrite one small file,
// and it fails open like the profile lock.
func mutateFileMap(fn func(m map[string]string) error) error {
	unlock, err := lockFile(context.Background(), configLockPath, "credentials", credentialsLockWait)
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
