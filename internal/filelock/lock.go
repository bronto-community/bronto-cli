// Package filelock is a small cross-process advisory file lock. The bronto
// CLI uses it to serialize session refresh, login and logout on one
// profile, so two processes never refresh (and rotate) the same refresh
// token at once or write over each other's credentials.
//
// The lock is advisory, released by the OS when the process dies, and fails
// open: when the lock file can't be created the caller proceeds unlocked.
package filelock

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// ErrTimeout is returned when the lock was not acquired within the timeout.
var ErrTimeout = errors.New("filelock: timed out waiting for the lock")

const (
	minBackoff = 10 * time.Millisecond
	maxBackoff = 100 * time.Millisecond
)

// sems holds one capacity-1 semaphore per path: it serializes goroutines of
// this process, so only one of them at a time contends for the file lock.
var sems = struct {
	sync.Mutex
	m map[string]chan struct{}
}{m: map[string]chan struct{}{}}

func semFor(path string) chan struct{} {
	sems.Lock()
	defer sems.Unlock()
	c, ok := sems.m[path]
	if !ok {
		c = make(chan struct{}, 1)
		sems.m[path] = c
	}
	return c
}

// Lock takes an exclusive lock on path, creating the file and its 0700
// directory when needed, and waits up to timeout for it. It tries without
// blocking and backs off from 10 ms to 100 ms, so ctx is honored: on
// cancellation it returns ctx.Err(). On timeout it returns ErrTimeout. When
// the lock file can't be created or opened (read-only file system, EACCES,
// EPERM) it fails open: a no-op unlock and a nil error. Lock files are never
// deleted.
func Lock(ctx context.Context, path string, timeout time.Duration) (unlock func(), err error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	sem := semFor(path)
	select {
	case sem <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-deadline.C:
		return nil, ErrTimeout
	}
	release := func() { <-sem }
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil { // #nosec G703 -- path is derived from the resolved config dir
		release()
		return func() {}, nil
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600) // #nosec G304 G703 -- path is derived from the resolved config dir
	if err != nil {
		release()
		return func() {}, nil
	}
	delay := minBackoff
	for {
		got, terr := tryLock(f)
		if terr != nil {
			_ = f.Close()
			release()
			return func() {}, nil // the file system can't lock: fail open
		}
		if got {
			break
		}
		t := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			t.Stop()
			_ = f.Close()
			release()
			return nil, ctx.Err()
		case <-deadline.C:
			t.Stop()
			_ = f.Close()
			release()
			return nil, ErrTimeout
		case <-t.C:
		}
		if delay *= 2; delay > maxBackoff {
			delay = maxBackoff
		}
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			_ = unlockFile(f)
			_ = f.Close()
			release()
		})
	}, nil
}
