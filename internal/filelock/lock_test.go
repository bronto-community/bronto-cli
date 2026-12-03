package filelock

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

func lockPath(t *testing.T) string {
	t.Helper()
	return filepath.Join(t.TempDir(), "locks", "a.lock")
}

func TestLockContentionBetweenGoroutines(t *testing.T) {
	path := lockPath(t)
	var inside, maxInside int
	var mu sync.Mutex
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			unlock, err := Lock(context.Background(), path, 10*time.Second)
			if err != nil {
				t.Error(err)
				return
			}
			mu.Lock()
			inside++
			maxInside = max(maxInside, inside)
			mu.Unlock()
			time.Sleep(20 * time.Millisecond)
			mu.Lock()
			inside--
			mu.Unlock()
			unlock()
		}()
	}
	wg.Wait()
	if maxInside != 1 {
		t.Fatalf("%d holders at once, want 1", maxInside)
	}
}

func TestLockTimeout(t *testing.T) {
	path := lockPath(t)
	unlock, err := Lock(context.Background(), path, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	done := make(chan error, 1)
	go func() {
		_, err := Lock(context.Background(), path, 150*time.Millisecond)
		done <- err
	}()
	if err := <-done; !errors.Is(err, ErrTimeout) {
		t.Fatalf("err = %v, want ErrTimeout", err)
	}
}

func TestLockContextCancel(t *testing.T) {
	path := lockPath(t)
	unlock, err := Lock(context.Background(), path, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := Lock(ctx, path, 10*time.Second)
		done <- err
	}()
	time.Sleep(50 * time.Millisecond)
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Lock ignored the cancelled context")
	}
}

func TestLockFailsOpenWhenTheDirIsUnwritable(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("permissions are not enforced here")
	}
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	unlock, err := Lock(context.Background(), filepath.Join(dir, "locks", "a.lock"), time.Second)
	if err != nil || unlock == nil {
		t.Fatalf("unlock %v, err %v; want a no-op unlock and no error", unlock != nil, err)
	}
	unlock()
}

// Nesting in one goroutine can't succeed: the second Lock waits out its
// timeout instead of hanging.
func TestLockSameGoroutineTimesOut(t *testing.T) {
	path := lockPath(t)
	unlock, err := Lock(context.Background(), path, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Lock(context.Background(), path, 100*time.Millisecond); !errors.Is(err, ErrTimeout) {
		t.Fatalf("err = %v, want ErrTimeout", err)
	}
	unlock()
	unlock2, err := Lock(context.Background(), path, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	unlock2()
}

func TestLockDirIsPrivate(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no unix modes")
	}
	path := lockPath(t)
	unlock, err := Lock(context.Background(), path, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	unlock()
	if fi, err := os.Stat(filepath.Dir(path)); err != nil || fi.Mode().Perm() != 0o700 {
		t.Fatalf("dir %v, err %v; want 0700", fi, err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("lock file was removed: %v", err)
	}
}

// A different process holds the lock; the parent waits until it exits.
func TestLockAcrossProcesses(t *testing.T) {
	path := lockPath(t)
	cmd := exec.Command(os.Args[0], "-test.run=TestHelperHoldLock")
	cmd.Env = append(os.Environ(), "FILELOCK_HELPER_PATH="+path)
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	// The helper holds the lock until its stdin closes, so the check below
	// can't race a timed release on a slow runner.
	release, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 16)
	n, _ := out.Read(buf) // the helper prints LOCKED once it holds the lock
	if !strings.Contains(string(buf[:n]), "LOCKED") {
		t.Fatalf("helper output %q", buf[:n])
	}
	if _, err := Lock(context.Background(), path, 100*time.Millisecond); !errors.Is(err, ErrTimeout) {
		t.Fatalf("while the helper holds it: err = %v, want ErrTimeout", err)
	}
	_ = release.Close()
	unlock, err := Lock(context.Background(), path, 10*time.Second)
	if err != nil {
		t.Fatalf("after the helper released it: %v", err)
	}
	unlock()
	_ = cmd.Wait()
}

// TestHelperHoldLock is the child side of TestLockAcrossProcesses.
func TestHelperHoldLock(t *testing.T) {
	path := os.Getenv("FILELOCK_HELPER_PATH")
	if path == "" {
		t.Skip("helper process only")
	}
	unlock, err := Lock(context.Background(), path, 5*time.Second)
	if err != nil {
		os.Exit(2)
	}
	_, _ = os.Stdout.WriteString("LOCKED\n")
	_, _ = io.Copy(io.Discard, os.Stdin) // hold until the parent closes stdin
	unlock()
	os.Exit(0)
}
