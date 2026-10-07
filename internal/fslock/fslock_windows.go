//go:build windows

package fslock

import (
	"errors"
	"os"
)

var errUnsupported = errors.New("fslock: unsupported on this platform")

// Lock is a tier-2 stub: Windows needs a different locking mechanism
// (LockFileEx), so state writes there are unimplemented for now.
func Lock(path string) (func() error, error) {
	return nil, errUnsupported
}

// LockShared is a tier-2 stub like Lock.
func LockShared(path string) (func() error, error) {
	return nil, errUnsupported
}

// TryLock is a tier-2 stub like Lock.
func TryLock(path string) (func() error, bool, error) {
	return nil, false, errUnsupported
}

// TryLockShared is a tier-2 stub like Lock.
func TryLockShared(path string) (func() error, bool, error) {
	return nil, false, errUnsupported
}

// TryLockFile is a tier-2 stub like Lock.
func TryLockFile(path string) (*os.File, bool, error) {
	return nil, false, errUnsupported
}

func Held(path string) (bool, error) { return false, errUnsupported }
