//go:build darwin || linux

package grants

import (
	"fmt"
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

// FileIdent returns the (dev, inode) pair of path for grants.json
// comparison (docs/design/grants.md §5).
func FileIdent(path string) (dev, inode uint64, err error) {
	fi, err := os.Lstat(path)
	if err != nil {
		return 0, 0, err
	}
	return identOf(fi)
}

func identOf(fi os.FileInfo) (dev, inode uint64, err error) {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, 0, fmt.Errorf("unsupported stat type %T", fi.Sys())
	}
	return uint64(st.Dev), uint64(st.Ino), nil
}

func fileGID(fi os.FileInfo) (int, error) {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, fmt.Errorf("unsupported stat type %T", fi.Sys())
	}
	return int(st.Gid), nil
}

// Major 195 is the fixed NVIDIA character-device major. UVM and caps
// use dynamic majors and are rejected by their conventional paths.
func isNVIDIADevice(fi os.FileInfo) bool {
	st, ok := fi.Sys().(*syscall.Stat_t)
	return ok && fi.Mode()&os.ModeCharDevice != 0 && unix.Major(uint64(st.Rdev)) == 195
}
