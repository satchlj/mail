// Package flock provides process-shared BSD advisory file locks.
package flock

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

// Lock owns an open file descriptor and its advisory lock.
type Lock struct {
	file *os.File
}

// TryExclusive opens path and attempts a non-blocking exclusive lock. acquired
// is false when another process currently owns the lock.
func TryExclusive(path string) (lock *Lock, acquired bool, err error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, false, fmt.Errorf("create lock directory: %w", err)
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, false, fmt.Errorf("open lock %q: %w", path, err)
	}
	if err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = file.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			return nil, false, nil
		}
		return nil, false, fmt.Errorf("lock %q: %w", path, err)
	}
	return &Lock{file: file}, true, nil
}

// WaitExclusive polls TryExclusive until the lock is acquired or deadline
// passes. acquired is false when another process still owns it at the deadline.
func WaitExclusive(path string, deadline time.Time, poll time.Duration) (lock *Lock, acquired bool, err error) {
	return WaitExclusiveContext(context.Background(), path, time.Until(deadline), poll)
}

// WaitExclusiveContext polls TryExclusive until the lock is acquired, timeout
// elapses, or ctx is canceled. If ctx is canceled it returns ctx.Err().
func WaitExclusiveContext(ctx context.Context, path string, timeout, poll time.Duration) (lock *Lock, acquired bool, err error) {
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	deadline := time.Now().Add(timeout)
	if poll <= 0 {
		poll = 25 * time.Millisecond
	}
	for {
		lock, acquired, err := TryExclusive(path)
		if err != nil || acquired {
			return lock, acquired, err
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return nil, false, nil
		}
		wait := poll
		if wait > remaining {
			wait = remaining
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, false, ctx.Err()
		case <-timer.C:
		}
	}
}

// Close releases the lock. Closing is idempotent.
func (l *Lock) Close() error {
	if l == nil || l.file == nil {
		return nil
	}
	file := l.file
	l.file = nil
	if err := syscall.Flock(int(file.Fd()), syscall.LOCK_UN); err != nil {
		_ = file.Close()
		return fmt.Errorf("unlock %q: %w", file.Name(), err)
	}
	if err := file.Close(); err != nil {
		return fmt.Errorf("close lock %q: %w", file.Name(), err)
	}
	return nil
}
