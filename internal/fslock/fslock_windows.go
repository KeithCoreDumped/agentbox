//go:build windows

package fslock

import "errors"

var errUnsupported = errors.New("fslock: unsupported on this platform")

// Lock is a tier-2 stub: Windows needs a different locking mechanism
// (LockFileEx), so state writes there are unimplemented for now.
func Lock(path string) (func() error, error) {
	return nil, errUnsupported
}
