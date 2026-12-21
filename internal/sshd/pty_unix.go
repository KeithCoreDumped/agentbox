//go:build darwin || linux

package sshd

import (
	"errors"
	"io"
	"os"
	"os/exec"
	"syscall"

	"golang.org/x/sys/unix"
	"golang.org/x/term"
)

// newMaster wraps a pty master fd in non-blocking mode so it is served
// by the runtime poller: Close interrupts a blocked Read.
func newMaster(fd int) *os.File {
	_ = unix.SetNonblock(fd, true)
	return os.NewFile(uintptr(fd), "/dev/ptmx")
}

// StartPTY starts cmd as the session leader of a new host pty whose
// slave is its controlling terminal and stdio, with window size p. The
// slave starts in raw mode: the program behind it (docker exec -t)
// relays bytes to a terminal of its own, which does the line
// discipline. The returned master reads the program's output and takes
// its input; reads end with io.EOF once the program and everything that
// inherited the slave are gone.
func StartPTY(cmd *exec.Cmd, p PTY) (*Master, error) {
	return startPTY(cmd, p, true)
}

// StartPTYCooked is StartPTY with the slave left in the default
// (cooked) line discipline, for a program that copies the terminal's
// modes to the far end and switches it to raw mode itself: ssh -tt sends
// the modes it finds as its pty-req, so a raw slave would give the
// remote terminal no echo, no ICRNL and no signals.
func StartPTYCooked(cmd *exec.Cmd, p PTY) (*Master, error) {
	return startPTY(cmd, p, false)
}

func startPTY(cmd *exec.Cmd, p PTY, raw bool) (*Master, error) {
	m, s, err := openPTY()
	if err != nil {
		return nil, err
	}
	defer s.Close()
	if raw {
		if _, err := term.MakeRaw(int(s.Fd())); err != nil {
			_ = m.Close()
			return nil, err
		}
	}
	_ = unix.IoctlSetWinsize(int(s.Fd()), unix.TIOCSWINSZ, winsize(p.Cols, p.Rows, p.Width, p.Height))
	cmd.Stdin, cmd.Stdout, cmd.Stderr = s, s, s
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Setsid = true
	cmd.SysProcAttr.Setctty = true
	cmd.SysProcAttr.Ctty = 0
	if err := cmd.Start(); err != nil {
		_ = m.Close()
		return nil, err
	}
	return &Master{f: m}, nil
}

// Master is the host side of a pty started by StartPTY.
type Master struct{ f *os.File }

// Read reads program output; the EIO Linux returns once the slave side
// is closed is reported as io.EOF.
func (m *Master) Read(p []byte) (int, error) {
	n, err := m.f.Read(p)
	if err != nil && errors.Is(err, syscall.EIO) {
		err = io.EOF
	}
	return n, err
}

// Write sends input to the program.
func (m *Master) Write(p []byte) (int, error) { return m.f.Write(p) }

// Close closes the master.
func (m *Master) Close() error { return m.f.Close() }

// Resize sets the window size; the kernel sends SIGWINCH to the
// terminal's foreground process group (docker exec -t forwards it).
func (m *Master) Resize(cols, rows, width, height uint32) error {
	rc, err := m.f.SyscallConn()
	if err != nil {
		return err
	}
	var ierr error
	if err := rc.Control(func(fd uintptr) {
		ierr = unix.IoctlSetWinsize(int(fd), unix.TIOCSWINSZ, winsize(cols, rows, width, height))
	}); err != nil {
		return err
	}
	return ierr
}

func winsize(cols, rows, width, height uint32) *unix.Winsize {
	clamp := func(v uint32) uint16 {
		if v > 0xffff {
			return 0xffff
		}
		return uint16(v)
	}
	return &unix.Winsize{Row: clamp(rows), Col: clamp(cols), Xpixel: clamp(width), Ypixel: clamp(height)}
}
