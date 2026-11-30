//go:build darwin || linux

package hostinput

import (
	"os"

	"golang.org/x/sys/unix"
)

func openRegular(root *os.Root, name string) (*os.File, error) {
	const flags = os.O_RDONLY | unix.O_NOFOLLOW | unix.O_NONBLOCK
	if root != nil {
		return root.OpenFile(name, flags, 0)
	}
	return os.OpenFile(name, flags, 0)
}

func setBlocking(f *os.File) error {
	return unix.SetNonblock(int(f.Fd()), false)
}
