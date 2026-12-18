package secrets

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/zalando/go-keyring"

	"github.com/bronto-community/bronto-cli/internal/clierr"
)

// writeCredentialsFile writes raw bytes at BRONTO_CONFIG_DIR/bronto/credentials
// with the given permission, creating parent directories as needed.
func writeCredentialsFile(t *testing.T, dir string, b []byte, perm os.FileMode) string {
	t.Helper()
	path := filepath.Join(dir, "bronto", "credentials")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, b, perm); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestStoreGetDeleteRoundTrip(t *testing.T) {
	keyring.MockInit()
	t.Setenv("BRONTO_CONFIG_DIR", t.TempDir()) // isolate the fallback file path too
	fb, err := Store("prod", "sekret-key")
	if err != nil || fb {
		t.Fatalf("store: fb=%v err=%v", fb, err)
	}
	key, fb, err := Get("prod")
	if err != nil || fb || key != "sekret-key" {
		t.Fatalf("get: %q fb=%v err=%v", key, fb, err)
	}
	if err := Delete("prod"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := Get("prod"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("after delete: %v", err)
	}
}

// StoreIn writes to the one store it's told, never the other, and GetFile
// reads the file even when the keychain holds a different value.
func TestStoreInKeepsToOneStore(t *testing.T) {
	keyring.MockInit()
	t.Setenv("BRONTO_CONFIG_DIR", t.TempDir())
	if !KeychainAvailable() {
		t.Fatal("the mock keychain reads as unavailable")
	}
	if err := StoreIn("otel:x", "in-keychain", false); err != nil {
		t.Fatal(err)
	}
	if _, err := GetFile("otel:x"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("the keychain store wrote the file: %v", err)
	}
	if err := StoreIn("otel:x", "in-file", true); err != nil {
		t.Fatal(err)
	}
	if got, err := GetFile("otel:x"); err != nil || got != "in-file" {
		t.Fatalf("file = %q, %v", got, err)
	}
	if got, _, _ := Get("otel:x"); got != "in-keychain" {
		t.Fatalf("the file store changed the keychain: %q", got)
	}
}

func TestEmptyProfileMapsToDefault(t *testing.T) {
	keyring.MockInit()
	t.Setenv("BRONTO_CONFIG_DIR", t.TempDir())
	if _, err := Store("", "k1"); err != nil {
		t.Fatal(err)
	}
	key, _, err := Get("default")
	if err != nil || key != "k1" {
		t.Fatalf("got %q, %v", key, err)
	}
}

// TestDeleteSemantics locks in the Delete truth table: a genuine file I/O
// error (e.g. an unparseable credentials file) always surfaces, regardless
// of what the keyring side did; any keyring-side error (not-found,
// unsupported platform, or a fully unavailable backend) is never fatal on
// its own, since the file store is the source of truth for "is anything
// left" once the keyring can't be reasoned about.
func TestDeleteSemantics(t *testing.T) {
	t.Run("nothing stored anywhere is idempotent", func(t *testing.T) {
		keyring.MockInit()
		t.Setenv("BRONTO_CONFIG_DIR", t.TempDir())
		if err := Delete("ghost"); err != nil {
			t.Fatalf("want nil, got %v", err)
		}
	})

	t.Run("keyring deletes, file was never used", func(t *testing.T) {
		keyring.MockInit()
		t.Setenv("BRONTO_CONFIG_DIR", t.TempDir())
		if fb, err := Store("prod", "k"); err != nil || fb {
			t.Fatalf("store: fb=%v err=%v", fb, err)
		}
		if err := Delete("prod"); err != nil {
			t.Fatalf("want nil, got %v", err)
		}
	})

	t.Run("keyring backend fully unavailable, file deletes (first headless logout)", func(t *testing.T) {
		keyring.MockInitWithError(errors.New("no dbus"))
		t.Setenv("BRONTO_CONFIG_DIR", t.TempDir())
		if fb, err := Store("prod", "k"); err != nil || !fb {
			t.Fatalf("store: fb=%v err=%v", fb, err)
		}
		if err := Delete("prod"); err != nil {
			t.Fatalf("want nil (file deletion succeeded, keyring error is non-fatal), got %v", err)
		}
	})

	t.Run("keyring backend fully unavailable, file already gone (second headless logout)", func(t *testing.T) {
		keyring.MockInitWithError(errors.New("no dbus"))
		t.Setenv("BRONTO_CONFIG_DIR", t.TempDir())
		if err := Delete("prod"); err != nil {
			t.Fatalf("want nil (idempotent second logout), got %v", err)
		}
	})

	t.Run("keyring unsupported platform, file not-found", func(t *testing.T) {
		keyring.MockInitWithError(keyring.ErrUnsupportedPlatform)
		t.Setenv("BRONTO_CONFIG_DIR", t.TempDir())
		if err := Delete("prod"); err != nil {
			t.Fatalf("want nil, got %v", err)
		}
	})

	t.Run("genuine file I/O error surfaces even though keyring succeeded", func(t *testing.T) {
		keyring.MockInit()
		dir := t.TempDir()
		t.Setenv("BRONTO_CONFIG_DIR", dir)
		writeCredentialsFile(t, dir, []byte("not [valid toml =\n"), 0o600)
		err := Delete("prod")
		if err == nil {
			t.Fatal("want a genuine file parse error to surface, got nil")
		}
		if errors.Is(err, ErrNotFound) {
			t.Fatalf("want a genuine parse error, not ErrNotFound: %v", err)
		}
	})
}

// TestGetSurfacesCorruptFileAsTypedError pins that Get, like Store/Delete,
// treats a corrupt fallback file as a genuine typed error — not ErrNotFound.
// Swallowing it as ErrNotFound would make a corrupt file indistinguishable
// from "no key configured" to callers.
func TestGetSurfacesCorruptFileAsTypedError(t *testing.T) {
	keyring.MockInitWithError(errors.New("no keyring"))
	dir := t.TempDir()
	t.Setenv("BRONTO_CONFIG_DIR", dir)
	writeCredentialsFile(t, dir, []byte("not [valid toml =\n"), 0o600)

	_, _, err := Get("prod")
	if err == nil {
		t.Fatal("want error")
	}
	if errors.Is(err, ErrNotFound) {
		t.Fatalf("want a typed parse error, not ErrNotFound: %v", err)
	}
	var ce *clierr.Error
	if !errors.As(err, &ce) || ce.Code != "config_parse_error" {
		t.Fatalf("want config_parse_error, got %v (%T)", err, err)
	}
}

// TestGetSurfacesCorruptFileWhenKeyringHasNoEntry covers the other branch of
// Get: the keychain works but has no entry for this profile, so Get still
// consults the fallback file — which is corrupt.
func TestGetSurfacesCorruptFileWhenKeyringHasNoEntry(t *testing.T) {
	keyring.MockInit() // keychain works, but has no entry -> keyring.ErrNotFound
	dir := t.TempDir()
	t.Setenv("BRONTO_CONFIG_DIR", dir)
	writeCredentialsFile(t, dir, []byte("not [valid toml =\n"), 0o600)

	_, _, err := Get("prod")
	var ce *clierr.Error
	if !errors.As(err, &ce) || ce.Code != "config_parse_error" {
		t.Fatalf("want config_parse_error, got %v (%T)", err, err)
	}
}

func TestFileStoreRefusesToRewriteCorruptFile(t *testing.T) {
	keyring.MockInitWithError(errors.New("no keyring"))
	dir := t.TempDir()
	t.Setenv("BRONTO_CONFIG_DIR", dir)
	writeCredentialsFile(t, dir, []byte("not [valid toml =\n"), 0o600)
	if _, err := Store("prod", "new-key"); err == nil {
		t.Fatal("want Store to refuse to rewrite a corrupt existing credentials file")
	}
}

func TestFileStoreRepairsLoosePermissions(t *testing.T) {
	keyring.MockInitWithError(errors.New("no keyring"))
	dir := t.TempDir()
	t.Setenv("BRONTO_CONFIG_DIR", dir)
	path := writeCredentialsFile(t, dir, []byte("existing = \"k0\"\n"), 0o644)
	if _, err := Store("prod", "k1"); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	// Windows has no unix permission bits: the file is protected by the
	// user profile's ACL, and Go reports every writable file as 0666.
	if runtime.GOOS == "windows" {
		return
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("credentials file perm = %v, want 0600", perm)
	}
}

func TestFileFallbackWhenKeyringUnavailable(t *testing.T) {
	keyring.MockInitWithError(errors.New("no dbus"))
	t.Setenv("BRONTO_CONFIG_DIR", t.TempDir())
	fb, err := Store("prod", "file-key")
	if err != nil || !fb {
		t.Fatalf("store fallback: fb=%v err=%v", fb, err)
	}
	key, fb, err := Get("prod")
	if err != nil || !fb || key != "file-key" {
		t.Fatalf("get fallback: %q fb=%v err=%v", key, fb, err)
	}
	if err := Delete("prod"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := Get("prod"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("after delete: %v", err)
	}
}

// TestFileStoreAtomicPreservesOriginalOnCommitFailure pins crash-safety of
// the credentials rewrite: it must write a temp file and rename it into
// place, so a failure at the commit step leaves the PREVIOUS file fully
// intact rather than a truncated/partial one that drops every other
// profile's key. renameFile is the injectable commit seam. 2026-07-23
// audit. A regression to a direct in-place os.WriteFile fails the
// "original preserved" assertion below.
func TestFileStoreAtomicPreservesOriginalOnCommitFailure(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("BRONTO_CONFIG_DIR", dir)

	if err := fileStore("alpha", "keyAlpha"); err != nil {
		t.Fatal(err)
	}

	orig := renameFile
	renameFile = func(_, _ string) error { return errors.New("simulated crash at commit") }
	t.Cleanup(func() { renameFile = orig })

	if err := fileStore("beta", "keyBeta"); err == nil {
		t.Fatal("expected the commit failure to surface as an error")
	}

	// The pre-existing profile must survive untouched.
	got, err := fileGet("alpha")
	if err != nil || got != "keyAlpha" {
		t.Fatalf("original credential lost after a failed write: got %q, err %v", got, err)
	}
	// The failed write must not have persisted the new profile.
	if _, err := fileGet("beta"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("failed write leaked the new profile: %v", err)
	}
	// No leftover temp file beside the credentials file.
	entries, _ := os.ReadDir(filepath.Join(dir, "bronto"))
	for _, e := range entries {
		if e.Name() != "credentials" && e.Name() != "locks" {
			t.Errorf("leftover temp artifact after failed write: %q", e.Name())
		}
	}
}

// With the keyring failing, every profile lands in the one credentials
// file. Concurrent stores for different profiles must not lose each other's
// key (the read-modify-write holds the credentials lock).
func TestConcurrentFileStoresOnTwoProfilesKeepBoth(t *testing.T) {
	keyring.MockInitWithError(errors.New("keyring unavailable"))
	t.Setenv("BRONTO_CONFIG_DIR", t.TempDir())
	const rounds = 15
	var wg sync.WaitGroup
	for i := 0; i < rounds; i++ {
		for _, p := range []string{"a", "b"} {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if _, err := Store(fmt.Sprintf("%s%d", p, i), "key-"+p); err != nil {
					t.Error(err)
				}
			}()
		}
	}
	wg.Wait()
	for i := 0; i < rounds; i++ {
		for _, p := range []string{"a", "b"} {
			if got, err := fileGet(fmt.Sprintf("%s%d", p, i)); err != nil || got != "key-"+p {
				t.Fatalf("profile %s%d: %q, %v (lost update)", p, i, got, err)
			}
		}
	}
}

func TestLockProfileProceedsUnlockedAfterTheWait(t *testing.T) {
	t.Setenv("BRONTO_CONFIG_DIR", t.TempDir())
	old := lockWait
	lockWait = 100 * time.Millisecond
	t.Cleanup(func() { lockWait = old })
	unlock, err := LockProfile(context.Background(), "p")
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	done := make(chan error, 1)
	go func() {
		u, err := LockProfile(context.Background(), "p") // held elsewhere: times out, proceeds
		if u != nil {
			u()
		}
		done <- err
	}()
	if err := <-done; err != nil {
		t.Fatalf("err = %v, want nil after the wait", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := LockProfile(ctx, "p"); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
}

// A holder's worst case under the profile lock (all its network calls, plus
// a wait for the credentials file) must stay well below how long waiters
// wait, or a waiter proceeds unlocked while the holder is still refreshing.
func TestProfileLockOutwaitsAHolder(t *testing.T) {
	if hold := LockedNetworkBudget + credentialsLockWait; hold+5*time.Second > ProfileLockWait {
		t.Fatalf("holder may hold %v, waiters wait %v: want at least 5s of headroom", hold, ProfileLockWait)
	}
	if lockWait != ProfileLockWait {
		t.Fatalf("lockWait = %v, want ProfileLockWait", lockWait)
	}
}

// Another process holding LockProfile for the same profile, under the same
// BRONTO_CONFIG_DIR, blocks this one until it lets go; another profile's
// lock is independent.
func TestLockProfileAcrossProcesses(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("BRONTO_CONFIG_DIR", dir)
	cmd, release := holdProfileLockInHelper(t, "p")

	old := lockWait
	t.Cleanup(func() { lockWait = old })
	lockWait = 300 * time.Millisecond

	start := time.Now()
	unlock, err := LockProfile(context.Background(), "p")
	if err != nil {
		t.Fatal(err)
	}
	unlock()
	if elapsed := time.Since(start); elapsed < lockWait {
		t.Fatalf("took the lock in %v while the helper held it; want a wait of %v", elapsed, lockWait)
	}

	lockWait = 10 * time.Second
	start = time.Now()
	unlock, err = LockProfile(context.Background(), "other")
	if err != nil {
		t.Fatal(err)
	}
	unlock()
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("another profile's lock waited %v for the helper", elapsed)
	}

	_ = release.Close()
	if err := cmd.Wait(); err != nil {
		t.Fatalf("helper: %v", err)
	}
	start = time.Now()
	unlock, err = LockProfile(context.Background(), "p")
	if err != nil {
		t.Fatal(err)
	}
	unlock()
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("waited %v after the helper exited", elapsed)
	}
}

// holdProfileLockInHelper starts a helper process, with this process's
// environment plus env, that takes LockProfile for profile and holds it
// until release is closed.
func holdProfileLockInHelper(t *testing.T, profile string, env ...string) (*exec.Cmd, io.Closer) {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestHelperHoldProfileLock$") // #nosec G204 -- the test binary itself
	cmd.Env = append(append(os.Environ(), "SECRETS_HELPER_PROFILE="+profile), env...)
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	release, err := cmd.StdinPipe() // the helper holds the lock until stdin closes
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = release.Close(); _ = cmd.Wait() })
	sc := bufio.NewScanner(out)
	for sc.Scan() && sc.Text() != "LOCKED" {
	}
	if sc.Err() != nil || sc.Text() != "LOCKED" {
		t.Fatalf("helper never took the lock (last line %q, err %v)", sc.Text(), sc.Err())
	}
	go func() { _, _ = io.Copy(io.Discard, out) }()
	return cmd, release
}

// useUserLockDir points the per-user lock directory at a temp dir for t,
// so the test never locks a file in the real user directory.
func useUserLockDir(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "user-locks")
	old := userLockDir
	userLockDir = func() (string, error) { return dir, nil }
	t.Cleanup(func() { userLockDir = old })
	return dir
}

// The keychain entry is keyed by profile name only, so its lock must not
// depend on the config directory: two config dirs resolve to the same path,
// in the per-user lock directory.
func TestProfileLockIgnoresTheConfigDir(t *testing.T) {
	userDir := useUserLockDir(t)
	var paths []string
	for _, cfg := range []string{t.TempDir(), t.TempDir()} {
		t.Setenv("BRONTO_CONFIG_DIR", cfg)
		for _, name := range []string{profileLockName("", "p"), profileLockName("once:", "p")} {
			p, err := profileLockPath(name)
			if err != nil {
				t.Fatal(err)
			}
			if filepath.Dir(p) != userDir {
				t.Fatalf("lock %s is outside the per-user lock dir %s", p, userDir)
			}
			paths = append(paths, p)
		}
	}
	if paths[0] != paths[2] || paths[1] != paths[3] {
		t.Fatalf("lock paths differ between config dirs: %v", paths)
	}
	if paths[0] == paths[1] {
		t.Fatalf("LockProfile and LockOnce share %s", paths[0])
	}
}

// The scenario of #301: another process holding a profile's lock under a
// different BRONTO_CONFIG_DIR still blocks this one.
func TestLockProfileAcrossConfigDirs(t *testing.T) {
	userDir := useUserLockDir(t)
	t.Setenv("BRONTO_CONFIG_DIR", t.TempDir())
	cmd, release := holdProfileLockInHelper(t, "p",
		"BRONTO_CONFIG_DIR="+t.TempDir(), "SECRETS_HELPER_USER_LOCK_DIR="+userDir)

	old := lockWait
	t.Cleanup(func() { lockWait = old })
	lockWait = 300 * time.Millisecond
	start := time.Now()
	unlock, err := LockProfile(context.Background(), "p")
	if err != nil {
		t.Fatal(err)
	}
	unlock()
	if elapsed := time.Since(start); elapsed < lockWait {
		t.Fatalf("took the lock in %v while a process with another config dir held it", elapsed)
	}
	_ = release.Close()
	if err := cmd.Wait(); err != nil {
		t.Fatalf("helper: %v", err)
	}
}

// The credentials-file lock guards a file that is per config dir, so it
// stays next to that file, as before: one lock per config dir, none in the
// per-user lock directory.
func TestCredentialsLockStaysInTheConfigDir(t *testing.T) {
	userDir := useUserLockDir(t)
	keyring.MockInitWithError(errors.New("no keychain")) // Store falls back to the file
	t.Cleanup(keyring.MockInit)
	var paths []string
	for _, cfg := range []string{t.TempDir(), t.TempDir()} {
		t.Setenv("BRONTO_CONFIG_DIR", cfg)
		if _, err := Store("p", "k"); err != nil {
			t.Fatal(err)
		}
		want := filepath.Join(cfg, "bronto", "locks", "credentials.lock")
		if p, err := configLockPath("credentials"); err != nil || p != want {
			t.Fatalf("credentials lock %q, %v; want %q", p, err, want)
		}
		if _, err := os.Stat(want); err != nil {
			t.Fatalf("Store took no lock at %s: %v", want, err)
		}
		paths = append(paths, want)
	}
	if paths[0] == paths[1] {
		t.Fatal("two config dirs share one credentials lock")
	}
	if _, err := os.Stat(filepath.Join(userDir, "credentials.lock")); !os.IsNotExist(err) {
		t.Fatalf("credentials lock in the per-user dir: %v", err)
	}
}

// Without a usable per-user lock directory, the profile locks fall back to
// the config directory instead of going unlocked.
func TestProfileLockFallsBackToTheConfigDir(t *testing.T) {
	cfg := t.TempDir()
	t.Setenv("BRONTO_CONFIG_DIR", cfg)
	want := filepath.Join(cfg, "bronto", "locks", profileLockName("", "p")+".lock")
	blocker := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(blocker, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	old := userLockDir
	t.Cleanup(func() { userLockDir = old })
	for name, f := range map[string]func() (string, error){
		"unresolvable": func() (string, error) { return "", errors.New("no home") },
		"uncreatable":  func() (string, error) { return filepath.Join(blocker, "locks"), nil },
		"test default": defaultUserLockDir, // tests never lock in the real user dir
	} {
		userLockDir = f
		if got, err := profileLockPath(profileLockName("", "p")); err != nil || got != want {
			t.Fatalf("%s: lock path %q, %v; want %q", name, got, err, want)
		}
	}
	unlock, err := LockProfile(context.Background(), "p")
	if err != nil {
		t.Fatal(err)
	}
	unlock()
	if _, err := os.Stat(want); err != nil {
		t.Fatalf("no lock file at %s: %v", want, err)
	}
}

// TestHelperHoldProfileLock is the child side of TestLockProfileAcrossProcesses.
func TestHelperHoldProfileLock(t *testing.T) {
	profile := os.Getenv("SECRETS_HELPER_PROFILE")
	if profile == "" {
		t.Skip("helper process only")
	}
	if dir := os.Getenv("SECRETS_HELPER_USER_LOCK_DIR"); dir != "" {
		userLockDir = func() (string, error) { return dir, nil }
	}
	unlock, err := LockProfile(context.Background(), profile)
	if err != nil {
		os.Exit(2)
	}
	_, _ = os.Stdout.WriteString("LOCKED\n")
	_, _ = io.Copy(io.Discard, os.Stdin) // hold until the parent closes stdin
	unlock()
	os.Exit(0)
}

// fakeKeychain makes single keychain calls fail on top of go-keyring's
// in-memory mock (which can only fail every call or none), so these tests
// still never reach the real OS keychain. maxSet mimics a keychain that
// refuses large values (macOS and Windows return ErrSetDataTooBig).
func fakeKeychain(t *testing.T, maxSet int, deleteErr error) {
	t.Helper()
	keyring.MockInit()
	t.Setenv("BRONTO_CONFIG_DIR", t.TempDir())
	t.Cleanup(func() {
		keyringSet, keyringGet, keyringDelete = keyring.Set, keyring.Get, keyring.Delete
	})
	keyringSet = func(svc, user, pass string) error {
		if maxSet > 0 && len(pass) > maxSet {
			return keyring.ErrSetDataTooBig
		}
		return keyring.Set(svc, user, pass)
	}
	keyringDelete = func(svc, user string) error {
		if deleteErr != nil {
			return deleteErr
		}
		return keyring.Delete(svc, user)
	}
}

// bigSession is a value the size of a real browser session (~5 KB).
func bigSession() string {
	b := make([]byte, 5*1024)
	for i := range b {
		b[i] = 'a' + byte(i%26)
	}
	return "session:" + string(b)
}

func TestStoreFallbackRemovesStaleKeychainEntry(t *testing.T) {
	fakeKeychain(t, 2048, nil)
	if fb, err := Store("prod", "old-api-key"); err != nil || fb {
		t.Fatalf("seed: fb=%v err=%v", fb, err)
	}
	session := bigSession()
	fb, err := Store("prod", session)
	if err != nil || !fb {
		t.Fatalf("store: fb=%v err=%v, want the file fallback", fb, err)
	}
	if _, err := keyring.Get(service, "prod"); !errors.Is(err, keyring.ErrNotFound) {
		t.Fatalf("stale keychain entry survived: err=%v", err)
	}
	got, fromFile, err := Get("prod")
	if err != nil || !fromFile || got != session {
		t.Fatalf("Get: fromFile=%v err=%v len=%d, want the stored session from the file", fromFile, err, len(got))
	}
}

func TestStoreFallbackFailsWhenStaleEntryCannotBeRemoved(t *testing.T) {
	fakeKeychain(t, 2048, errors.New("keychain locked"))
	if _, err := Store("prod", "old-api-key"); err != nil {
		t.Fatal(err)
	}
	session := bigSession()
	_, err := Store("prod", session)
	var ce *clierr.Error
	if !errors.As(err, &ce) || ce.Code != "config_keychain_error" {
		t.Fatalf("want config_keychain_error, got %v", err)
	}
	// The file is written first, so the new credential isn't lost; the
	// error tells the user the old keychain entry still shadows it.
	if got, ferr := fileGet("prod"); ferr != nil || got != session {
		t.Fatalf("file should hold the new session: err=%v", ferr)
	}
}

// A failed file write must not cost the user their old credential.
func TestStoreFallbackKeepsOldEntryWhenFileWriteFails(t *testing.T) {
	fakeKeychain(t, 2048, nil)
	if _, err := Store("prod", "old-api-key"); err != nil {
		t.Fatal(err)
	}
	blocker := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(blocker, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("BRONTO_CONFIG_DIR", blocker) // the credentials file can't be created under a file
	if _, err := Store("prod", bigSession()); err == nil {
		t.Fatal("want an error when the credentials file can't be written")
	}
	if got, fromFile, err := Get("prod"); err != nil || fromFile || got != "old-api-key" {
		t.Fatalf("old credential lost: got=%q fromFile=%v err=%v", got, fromFile, err)
	}
}

func TestStoreFallbackWithoutExistingEntryIgnoresDeleteError(t *testing.T) {
	fakeKeychain(t, 2048, errors.New("keychain locked"))
	session := bigSession()
	if fb, err := Store("prod", session); err != nil || !fb {
		t.Fatalf("store: fb=%v err=%v", fb, err)
	}
	if got, fromFile, err := Get("prod"); err != nil || !fromFile || got != session {
		t.Fatalf("Get: fromFile=%v err=%v", fromFile, err)
	}
}

func TestDeleteLeavesNothingBehind(t *testing.T) {
	fakeKeychain(t, 2048, nil)
	if _, err := Store("prod", "k"); err != nil {
		t.Fatal(err)
	}
	if err := fileStore("prod", "file-copy"); err != nil {
		t.Fatal(err)
	}
	if err := Delete("prod"); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, _, err := Get("prod"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Get after Delete: want ErrNotFound, got %v", err)
	}
}

func TestDeleteReportsSurvivingKeychainEntry(t *testing.T) {
	fakeKeychain(t, 0, errors.New("keychain locked"))
	if _, err := Store("prod", "k"); err != nil {
		t.Fatal(err)
	}
	err := Delete("prod")
	var ce *clierr.Error
	if !errors.As(err, &ce) || ce.Code != "config_keychain_error" {
		t.Fatalf("want config_keychain_error, got %v", err)
	}
}
