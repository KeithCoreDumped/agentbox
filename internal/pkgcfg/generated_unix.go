//go:build linux || darwin

package pkgcfg

import (
	"errors"
	"io"
	"os"
	"syscall"
)

// Container-controlled output may be a FIFO, device, symlink or huge file.
// Open without following the final link and without blocking, then inspect the
// opened descriptor. A racing replacement cannot redirect or block this read.
func readGenerated(root *os.Root, name string) ([]byte, error) {
	f, e := root.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if e != nil {
		return nil, e
	}
	defer f.Close()
	fi, e := f.Stat()
	if e != nil {
		return nil, e
	}
	if !fi.Mode().IsRegular() || fi.Size() > 4<<20 {
		return nil, errors.New("generated configuration is not a bounded regular file")
	}
	return io.ReadAll(io.LimitReader(f, 4<<20+1))
}
