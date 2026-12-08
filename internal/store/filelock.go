package store

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"
)

// ErrLocked reports that another holder, in this process or another, has the
// file lock.
var ErrLocked = errors.New("store: locked")

// lockPoll is how often LockFile retries a lock someone else holds.
const lockPoll = 50 * time.Millisecond

// FileLock is an exclusive OS advisory lock (flock) on a root-relative lock file,
// held across processes and across goroutines of one process. The kernel releases
// it when the holder's process ends, so a crash never leaves it held. The lock
// file itself is never removed: removing it would let a waiter lock a file that a
// new holder no longer sees.
type FileLock struct{ f *os.File }

// LockFile blocks until it holds the lock on path (creating the file if needed)
// or ctx is done.
func LockFile(ctx context.Context, path string) (*FileLock, error) {
	for {
		l, err := TryLockFile(path)
		if !errors.Is(err, ErrLocked) {
			return l, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(lockPoll):
		}
	}
}

// TryLockFile takes the lock on path if it is free, and otherwise returns
// ErrLocked at once.
func TryLockFile(path string) (*FileLock, error) {
	abs, err := resolve(path)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(abs, os.O_RDWR|os.O_CREATE, 0o644) //nolint:gosec // a root-relative path checked by resolve
	if err != nil {
		return nil, err
	}
	if err := tryFlock(f); err != nil {
		_ = f.Close()
		return nil, err
	}
	return &FileLock{f: f}, nil
}

// SetInfo replaces the lock file's content with info, such as who holds the
// lock, for ReadLockInfo. Only the holder writes it.
func (l *FileLock) SetInfo(info []byte) error {
	if err := l.f.Truncate(0); err != nil {
		return err
	}
	_, err := l.f.WriteAt(info, 0)
	return err
}

// Unlock releases the lock.
func (l *FileLock) Unlock() error {
	if l == nil || l.f == nil {
		return nil
	}
	err := errors.Join(unflock(l.f), l.f.Close())
	l.f = nil
	return err
}

// ReadLockInfo returns what the lock's holder wrote with SetInfo; empty when
// there is no lock file or nothing was written.
func ReadLockInfo(path string) ([]byte, error) {
	abs, err := resolve(path)
	if err != nil {
		return nil, err
	}
	f, err := os.Open(abs) //nolint:gosec // a root-relative path checked by resolve
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, 1<<16))
	if err != nil {
		return nil, fmt.Errorf("read lock %s: %w", path, err)
	}
	return data, nil
}
