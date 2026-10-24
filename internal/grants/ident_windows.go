//go:build windows

package grants

import (
	"errors"
	"os"
)

var errNoIdent = errors.New("file identity is unsupported on this platform")

// FileIdent is a tier-2 stub: Windows file identity is not used in the
// first phase (design 00 §2).
func FileIdent(path string) (dev, inode uint64, err error) {
	return 0, 0, errNoIdent
}

func fileGID(fi os.FileInfo) (int, error) {
	return 0, errNoIdent
}

func isNVIDIADevice(fi os.FileInfo) bool { return false }
