//go:build linux

// Package overlay shares fuse-overlayfs marker rules between recovery and linking.
package overlay

import (
	"errors"
	"io/fs"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

var OpaqueKeys = []string{"user.fuseoverlayfs.opaque", "user.overlay.opaque", "trusted.overlay.opaque"}

func Whiteout(name string, fi fs.FileInfo) bool {
	st, ok := fi.Sys().(*syscall.Stat_t)
	return ok && WhiteoutStat(name, st.Mode, st.Rdev)
}

func Opaque(fd int) (bool, error) {
	for _, k := range OpaqueKeys {
		var b [16]byte
		n, e := unix.Fgetxattr(fd, k, b[:])
		if e == nil && n > 0 && (b[0] == 'y' || b[0] == 'Y') {
			return true, nil
		}
		if e != nil && !errors.Is(e, unix.ENODATA) && !errors.Is(e, unix.ENOTSUP) && !(k == "trusted.overlay.opaque" && errors.Is(e, unix.EPERM)) {
			return false, e
		}
	}
	return false, nil
}

func WhiteoutStat(name string, mode uint32, rdev uint64) bool {
	return strings.HasPrefix(name, ".wh.") && mode&unix.S_IFMT == unix.S_IFREG || mode&unix.S_IFMT == unix.S_IFCHR && rdev == 0
}
