//go:build darwin

package sshd

import (
	"fmt"
	"os"
	"unsafe"

	"golang.org/x/sys/unix"
)

// openPTY allocates a pty pair through /dev/ptmx (posix_openpt,
// grantpt, unlockpt and ptsname as ioctls).
func openPTY() (master, slave *os.File, err error) {
	m, err := unix.Open("/dev/ptmx", unix.O_RDWR|unix.O_NOCTTY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, nil, fmt.Errorf("open /dev/ptmx: %w", err)
	}
	if err := unix.IoctlSetInt(m, unix.TIOCPTYGRANT, 0); err != nil {
		_ = unix.Close(m)
		return nil, nil, fmt.Errorf("grantpt: %w", err)
	}
	if err := unix.IoctlSetInt(m, unix.TIOCPTYUNLK, 0); err != nil {
		_ = unix.Close(m)
		return nil, nil, fmt.Errorf("unlockpt: %w", err)
	}
	buf := make([]byte, 128)
	if _, _, e := unix.Syscall(unix.SYS_IOCTL, uintptr(m), uintptr(unix.TIOCPTYGNAME), uintptr(unsafe.Pointer(&buf[0]))); e != 0 {
		_ = unix.Close(m)
		return nil, nil, fmt.Errorf("ptsname: %w", e)
	}
	n := 0
	for n < len(buf) && buf[n] != 0 {
		n++
	}
	name := string(buf[:n])
	s, err := unix.Open(name, unix.O_RDWR|unix.O_NOCTTY|unix.O_CLOEXEC, 0)
	if err != nil {
		_ = unix.Close(m)
		return nil, nil, fmt.Errorf("open %s: %w", name, err)
	}
	return newMaster(m), os.NewFile(uintptr(s), name), nil
}
