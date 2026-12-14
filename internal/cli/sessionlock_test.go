package cli

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zalando/go-keyring"

	"github.com/bronto-community/bronto-cli/internal/auth"
	"github.com/bronto-community/bronto-cli/internal/clierr"
	"github.com/bronto-community/bronto-cli/internal/secrets"
)

// Many sessionTokens (processes, in real life) with the same expired session
// ask for a token at once: the lock makes one of them refresh and the rest
// adopt its stored result, so a rotating refresh token is used once.
func TestConcurrentTokensRefreshExactlyOnce(t *testing.T) {
	browserLoginEnv(t)
	var calls atomic.Int32
	fresh := aliceTok("fresh")
	stubVar(t, &newRefresher, func(auth.Endpoints) auth.Refresher {
		return refresherFunc(func(_, _ string) (*auth.Tokens, error) {
			calls.Add(1)
			time.Sleep(50 * time.Millisecond)
			return &auth.Tokens{IDToken: fresh, ExpiresAt: time.Now().Add(time.Hour)}, nil
		})
	})
	storeSession(t, expiredSession())

	const n = 8
	toks := make([]string, n)
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			toks[i], errs[i] = staleSource(expiredSession()).Token(context.Background())
		}()
	}
	wg.Wait()
	for i := range toks {
		if errs[i] != nil || toks[i] != fresh {
			t.Fatalf("token %d = %q, err %v", i, toks[i], errs[i])
		}
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("refresher ran %d times, want 1", got)
	}
}

// A refresh in flight holds the profile lock, so a login's write waits for
// it, and the new key is what is left stored.
func TestLoginWaitsForARefreshAndItsKeySurvives(t *testing.T) {
	browserLoginEnv(t)
	entered, release := make(chan struct{}), make(chan struct{})
	stubVar(t, &newRefresher, func(auth.Endpoints) auth.Refresher {
		return refresherFunc(func(_, _ string) (*auth.Tokens, error) {
			close(entered)
			<-release
			return &auth.Tokens{IDToken: aliceTok("fresh"), ExpiresAt: time.Now().Add(time.Hour)}, nil
		})
	})
	storeSession(t, expiredSession())

	tokDone := make(chan error, 1)
	go func() {
		_, err := staleSource(expiredSession()).Token(context.Background())
		tokDone <- err
	}()
	<-entered
	loginDone := make(chan error, 1)
	go func() {
		_, err := storeLocked(context.Background(), "default", "new-api-key")
		loginDone <- err
	}()
	select {
	case err := <-loginDone:
		t.Fatalf("login wrote while a refresh held the profile lock (err: %v)", err)
	case <-time.After(150 * time.Millisecond):
	}
	close(release)
	if err := <-tokDone; err != nil {
		t.Fatal(err)
	}
	if err := <-loginDone; err != nil {
		t.Fatal(err)
	}
	if got, _, _ := secrets.Get("default"); got != "new-api-key" {
		t.Fatalf("stored %q, want the new key", got)
	}
}

// Logout holds the lock across the revoke; a refresh that was waiting then
// finds the profile gone and writes nothing back.
func TestRefreshAfterABlockedRevokeWritesNothing(t *testing.T) {
	r := browserLoginEnv(t)
	entered, release := make(chan struct{}), make(chan struct{})
	stubVar(t, &newRevoker, func(auth.Endpoints) interface {
		Revoke(ctx context.Context, clientID, refreshToken string) error
	} {
		return revokeFunc(func() error {
			close(entered)
			<-release
			return nil
		})
	})
	storeSession(t, expiredSession())

	logoutDone := make(chan error, 1)
	go func() {
		_, _, err := runCLI(t, "auth", "logout")
		logoutDone <- err
	}()
	<-entered
	tokDone := make(chan error, 1)
	go func() {
		_, err := staleSource(expiredSession()).Token(context.Background())
		tokDone <- err
	}()
	select {
	case err := <-tokDone:
		t.Fatalf("Token returned while logout held the lock: %v", err)
	case <-time.After(150 * time.Millisecond):
	}
	close(release)
	if err := <-logoutDone; err != nil {
		t.Fatal(err)
	}
	requireAuthExpired(t, <-tokDone, "credentials changed")
	requireNothingStored(t)
	if r.calls != 0 {
		t.Fatalf("refreshed %d times after the logout", r.calls)
	}
}

type revokeFunc func() error

func (f revokeFunc) Revoke(context.Context, string, string) error { return f() }

// Tab completion must not hang on a lock held by a slow process: the 2s
// completion context (shortened here) bounds the wait.
func TestCompletionAppBoundsAHeldSessionLock(t *testing.T) {
	browserLoginEnv(t)
	stubVar(t, &completionTimeout, 200*time.Millisecond)
	stubVar(t, &newRefresher, func(auth.Endpoints) auth.Refresher {
		return refresherFunc(func(_, _ string) (*auth.Tokens, error) {
			t.Error("refreshed without the lock")
			return nil, errors.New("unexpected refresh")
		})
	})
	storeSession(t, expiredSession())

	// Another goroutine holds the lock: in-process, filelock serializes
	// goroutines with a per-path semaphore, so it blocks this one too.
	locked, release := make(chan struct{}), make(chan struct{})
	held := make(chan struct{})
	go func() {
		defer close(held)
		unlock, err := secrets.LockProfile(context.Background(), "default")
		if err != nil {
			t.Error(err)
			close(locked)
			return
		}
		close(locked)
		<-release
		unlock()
	}()
	<-locked
	defer func() { close(release); <-held }()

	cmd, _, err := NewRootCmd().Find([]string{"ping"})
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	app, _, cancel, ok := completionApp(cmd)
	if cancel != nil {
		defer cancel()
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("completionApp took %v with the lock held", elapsed)
	}
	if ok || app != nil {
		t.Fatal("expected no App while the lock is held")
	}
}

// A Cognito call that hangs under the profile lock is cut off at
// lockedNetworkTimeout, so the lock is let go before other processes stop
// waiting for it and refresh with the same refresh token.
func TestRefreshUnderTheLockIsBounded(t *testing.T) {
	browserLoginEnv(t)
	stubVar(t, &lockedNetworkTimeout, 100*time.Millisecond)
	stubVar(t, &newRefresher, func(auth.Endpoints) auth.Refresher {
		return refresherFunc2(func(ctx context.Context, _, _ string) (*auth.Tokens, error) {
			<-ctx.Done() // a Cognito that never answers
			return nil, ctx.Err()
		})
	})
	storeSession(t, expiredSession())

	start := time.Now()
	_, err := staleSource(expiredSession()).Token(context.Background())
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("Token held the lock for %v", elapsed)
	}
	assertLockedTimeout(t, err)
}

// assertLockedTimeout checks that running out of lockedNetworkTimeout fails
// like an HTTP timeout: "timeout", retryable, exit 5.
func assertLockedTimeout(t *testing.T, err error) {
	t.Helper()
	var ce *clierr.Error
	if !errors.As(err, &ce) || ce.Code != "timeout" || !ce.Retryable || clierr.ExitCode(err) != 5 {
		t.Fatalf("err = %#v (exit %d), want a retryable timeout with exit 5", err, clierr.ExitCode(err))
	}
}

func TestRevokeUnderTheLockIsBounded(t *testing.T) {
	stubVar(t, &lockedNetworkTimeout, 100*time.Millisecond)
	r := revokerFunc(func(ctx context.Context) error {
		<-ctx.Done() // a Cognito that never answers
		return ctx.Err()
	})
	s := expiredSession()
	assertLockedTimeout(t, revokeLocked(context.Background(), r, &s))
}

// The caller's own cancellation is not the locked budget: it passes through.
func TestRevokeUnderTheLockKeepsCallerCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	r := revokerFunc(func(ctx context.Context) error { return ctx.Err() })
	s := expiredSession()
	if err := revokeLocked(ctx, r, &s); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
}

type revokerFunc func(ctx context.Context) error

func (f revokerFunc) Revoke(ctx context.Context, _, _ string) error { return f(ctx) }

// A refresh that rotated the refresh token but could not be written back
// leaves this process with a newer session than the stored one. The next
// refresh must use the in-memory token, not adopt the older stored session
// whose refresh token Cognito has already rotated away.
func TestRefreshAfterAnUnsavedRotationKeepsTheNewerSession(t *testing.T) {
	browserLoginEnv(t)
	var mu sync.Mutex
	var used []string
	stubVar(t, &newRefresher, func(auth.Endpoints) auth.Refresher {
		return refresherFunc(func(_, rt string) (*auth.Tokens, error) {
			mu.Lock()
			defer mu.Unlock()
			used = append(used, rt)
			next := map[string]string{"rt-secret": "rt-rotated", "rt-rotated": "rt-rotated-2"}[rt]
			if (len(used) > 1 && rt == "rt-secret") || next == "" {
				return nil, clierr.New("auth_expired", "the session has expired or was revoked")
			}
			exp := timeNow().Add(time.Hour)
			return &auth.Tokens{IDToken: aliceTok(next), RefreshToken: next, ExpiresAt: exp}, nil
		})
	})

	// First refresh: rotates, but the write-back fails.
	unsavableStore(t)
	src := staleSource(expiredSession())
	src.warn = io.Discard
	if _, err := src.Token(context.Background()); err != nil || src.s.RefreshToken != "rt-rotated" {
		t.Fatalf("first refresh: rt %q, err %v", src.s.RefreshToken, err)
	}

	// The store is readable again and still holds the older session.
	keyring.MockInit()
	storeSession(t, expiredSession())

	// Second refresh, once the in-memory session is near expiry.
	later := time.Now().Add(2 * time.Hour)
	stubVar(t, &timeNow, func() time.Time { return later })
	if _, err := src.Token(context.Background()); err != nil {
		t.Fatalf("second refresh: %v (refresh tokens used: %v)", err, used)
	}
	if want := []string{"rt-secret", "rt-rotated"}; strings.Join(used, ",") != strings.Join(want, ",") {
		t.Fatalf("refresh tokens used %v, want %v", used, want)
	}
	if src.s.RefreshToken != "rt-rotated-2" {
		t.Fatalf("refresh token %q, want rt-rotated-2", src.s.RefreshToken)
	}
}

func TestLockedNetworkTimeoutIsBelowTheLockWait(t *testing.T) {
	if lockedNetworkTimeout != secrets.LockedNetworkBudget || lockedNetworkTimeout >= secrets.ProfileLockWait {
		t.Fatalf("lockedNetworkTimeout %v, budget %v, lock wait %v", lockedNetworkTimeout,
			secrets.LockedNetworkBudget, secrets.ProfileLockWait)
	}
}

// unsavableStore makes writes fail while reads still work: no keychain, and
// a credentials file that can't be parsed, so the read-modify-write aborts.
func unsavableStore(t *testing.T) {
	t.Helper()
	keyring.MockInitWithError(errors.New("no keychain"))
	path := filepath.Join(os.Getenv("BRONTO_CONFIG_DIR"), "bronto", "credentials")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("not = [toml"), 0o600); err != nil {
		t.Fatal(err)
	}
}

// A refresh that can't be written back still serves this run: Cognito may
// have rotated the refresh token, so dropping the refreshed session would
// leave the run with a dead one.
func TestTokenKeepsARefreshThatCouldNotBeSaved(t *testing.T) {
	browserLoginEnv(t)
	fresh := aliceTok("fresh")
	stubVar(t, &newRefresher, func(auth.Endpoints) auth.Refresher {
		return refresherFunc(func(_, _ string) (*auth.Tokens, error) {
			return &auth.Tokens{IDToken: fresh, RefreshToken: "rt-rotated", ExpiresAt: time.Now().Add(time.Hour)}, nil
		})
	})
	unsavableStore(t)

	var warn bytes.Buffer
	src := staleSource(expiredSession())
	src.warn = &warn
	tok, err := src.Token(context.Background())
	if err != nil || tok != fresh {
		t.Fatalf("token %q, err %v; want the refreshed token", tok, err)
	}
	if src.s.RefreshToken != "rt-rotated" {
		t.Fatalf("refresh token %q, want the rotated one", src.s.RefreshToken)
	}
	if !strings.Contains(warn.String(), "could not save the refreshed session") {
		t.Fatalf("warning %q", warn.String())
	}
}

func TestLoadSessionKeepsARefreshThatCouldNotBeSaved(t *testing.T) {
	browserLoginEnv(t)
	fresh := aliceTok("fresh")
	stubVar(t, &newRefresher, func(auth.Endpoints) auth.Refresher {
		return refresherFunc(func(_, _ string) (*auth.Tokens, error) {
			return &auth.Tokens{IDToken: fresh, RefreshToken: "rt-rotated", ExpiresAt: time.Now().Add(time.Hour)}, nil
		})
	})
	enc, err := secrets.EncodeSession(expiredSession())
	if err != nil {
		t.Fatal(err)
	}
	unsavableStore(t)

	var warn bytes.Buffer
	s, err := loadSession(context.Background(), "default", enc, &warn)
	if err != nil || s.IDToken != fresh || s.RefreshToken != "rt-rotated" {
		t.Fatalf("session %+v, err %v; want the refreshed session", s, err)
	}
	if !strings.Contains(warn.String(), "could not save the refreshed session") {
		t.Fatalf("warning %q", warn.String())
	}
}
