//go:build darwin || linux

package fslock

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
)

// Lock acquires an exclusive flock on path, creating the file and its
// parent directory if needed, and returns the unlock function.
func Lock(path string) (func() error, error) {
	return lock(path, syscall.LOCK_EX)
}

// LockShared acquires a shared flock on path. Multiple holders may
// share the lock; an exclusive Lock waits until they all release.
func LockShared(path string) (func() error, error) {
	return lock(path, syscall.LOCK_SH)
}

func lock(path string, how int) (func() error, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), how); err != nil {
		f.Close()
		return nil, err
	}
	return func() error {
		return errors.Join(syscall.Flock(int(f.Fd()), syscall.LOCK_UN), f.Close())
	}, nil
}

// TryLock is Lock without blocking: acquired reports whether the lock was
// taken (false means another process holds it). Used to probe singleton
// liveness — e.g. whether a container's reaper is running (docs/design/session-execution.md §4).
func TryLock(path string) (unlock func() error, acquired bool, err error) {
	return tryLock(path, syscall.LOCK_EX)
}

// TryLockShared is LockShared without blocking.
func TryLockShared(path string) (unlock func() error, acquired bool, err error) {
	return tryLock(path, syscall.LOCK_SH)
}

func tryLock(path string, how int) (func() error, bool, error) {
	f, acquired, err := tryLockFile(path, how)
	if err != nil || !acquired {
		return nil, acquired, err
	}
	return func() error {
		return errors.Join(syscall.Flock(int(f.Fd()), syscall.LOCK_UN), f.Close())
	}, true, nil
}

// TryLockFile is TryLock but hands back the open, locked file itself:
// closing it releases the lock, and passing it to a child via
// cmd.ExtraFiles keeps the lock held across the handoff (same open file
// description). The reaper spawn path relies on that to keep reaper.lock
// continuously held from probe to running reaper (docs/design/session-execution.md §4).
func TryLockFile(path string) (f *os.File, acquired bool, err error) {
	return tryLockFile(path, syscall.LOCK_EX)
}

func tryLockFile(path string, how int) (f *os.File, acquired bool, err error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, false, err
	}
	f, err = os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, false, err
	}
	err = syscall.Flock(int(f.Fd()), how|syscall.LOCK_NB)
	if errors.Is(err, syscall.EWOULDBLOCK) {
		f.Close()
		return nil, false, nil
	}
	if err != nil {
		f.Close()
		return nil, false, err
	}
	return f, true, nil
}

// Held probes an existing lock without creating files or directories.
func Held(path string) (bool, error) {
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer f.Close()
	err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	if errors.Is(err, syscall.EWOULDBLOCK) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	return false, syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
}
