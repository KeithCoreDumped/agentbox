//go:build linux

package sshd

import (
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"strconv"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

// pidFD is the descriptor on which the session helper reports the
// command's pid (= its process group) to the server.
const pidFD = 3

// SessionMain is the per-session subreaper (`agentbox-exec
// --sshd-session PATH ARGV0 [ARGS...]`). The server starts it with
// setsid (and, for pty sessions, the pty slave as controlling terminal
// on stdio). It becomes a child subreaper, runs the command in its own
// process group (the terminal's foreground group under a pty), writes
// the command pid to fd 3, waits, reports descendants still alive on
// stderr, and exits with the command's status — re-raising the
// command's terminating signal so the server can send exit-signal.
func SessionMain(args []string) int {
	if len(args) < 2 {
		fmt.Fprintln(os.Stderr, "agentbox-exec: usage: --sshd-session PATH ARGV0 [ARGS...]")
		return 90
	}
	if err := unix.Prctl(unix.PR_SET_CHILD_SUBREAPER, 1, 0, 0, 0); err != nil {
		fmt.Fprintf(os.Stderr, "agentbox: cannot become subreaper: %v\n", err)
	}
	syscall.CloseOnExec(pidFD)
	pidOut := os.NewFile(pidFD, "sshd-pid")

	// Catch (never ignore: ignored dispositions are inherited across
	// exec) the signals we forward. SIGPIPE is caught so a write to a
	// closed channel pipe after a disconnect does not kill us.
	sigCh := make(chan os.Signal, 8)
	fwd := []os.Signal{syscall.SIGHUP, syscall.SIGINT, syscall.SIGTERM, syscall.SIGQUIT,
		syscall.SIGUSR1, syscall.SIGUSR2, syscall.SIGALRM, syscall.SIGPIPE}
	signal.Notify(sigCh, fwd...)

	cmd := exec.Command(args[0])
	cmd.Args = args[1:]
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if isCtty(0) {
		// Same as the wrapper (session-execution.md §4): the command's
		// group must own the terminal or it stops on SIGTTIN/SIGTTOU.
		cmd.SysProcAttr.Foreground = true
		cmd.SysProcAttr.Ctty = 0
	}
	if err := cmd.Start(); err != nil {
		fmt.Fprintf(os.Stderr, "agentbox: %v\n", err)
		_ = pidOut.Close()
		return 127
	}
	pid := cmd.Process.Pid
	if pidOut != nil {
		_, _ = pidOut.WriteString(strconv.Itoa(pid) + "\n")
		_ = pidOut.Close()
	}
	go func() {
		for s := range sigCh {
			if sc, ok := s.(syscall.Signal); ok && sc != syscall.SIGPIPE {
				_ = syscall.Kill(-pid, sc)
			}
		}
	}()

	// Own every wait: orphans reparented to us are reaped as they exit
	// so they do not show up as zombies in the report.
	var status syscall.WaitStatus
	for {
		var ws syscall.WaitStatus
		wpid, err := syscall.Wait4(-1, &ws, 0, nil)
		if err == syscall.EINTR {
			continue
		}
		if err != nil {
			fmt.Fprintf(os.Stderr, "agentbox: wait: %v\n", err)
			return 90
		}
		if wpid == pid {
			status = ws
			break
		}
	}
	reapZombies()
	procs := liveDescendants(os.Getpid(), nil)
	if len(procs) > 0 {
		// Let a just-forked `setsid cmd &` finish exec so the report
		// shows its final command line (and short-lived ones vanish).
		time.Sleep(100 * time.Millisecond)
		reapZombies()
		procs = liveDescendants(os.Getpid(), nil)
	}
	reportDetached(os.Stderr, procs)

	switch {
	case status.Exited():
		return status.ExitStatus()
	case status.Signaled():
		sig := status.Signal()
		// Re-raise so the server observes the signal itself. No core
		// file for the helper.
		_ = syscall.Setrlimit(syscall.RLIMIT_CORE, &syscall.Rlimit{})
		signal.Reset(sig)
		_ = syscall.Kill(os.Getpid(), sig)
		time.Sleep(100 * time.Millisecond)
		return 128 + int(sig)
	}
	return 90
}

func reapZombies() {
	for {
		var ws syscall.WaitStatus
		pid, err := syscall.Wait4(-1, &ws, syscall.WNOHANG, nil)
		if err == syscall.EINTR {
			continue
		}
		if err != nil || pid <= 0 {
			return
		}
	}
}

func reportDetached(w *os.File, procs []procStat) {
	for _, p := range procs {
		fmt.Fprintf(w, "agentbox: detached process still running: pid %d %s\n", p.pid, cmdline(p.pid))
	}
	if len(procs) > 0 {
		fmt.Fprintln(w, DetachedHint)
	}
}

// isCtty reports whether fd is our controlling terminal (TIOCGPGRP
// fails with ENOTTY otherwise).
func isCtty(fd int) bool {
	var pgrp int32
	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), uintptr(syscall.TIOCGPGRP), uintptr(unsafe.Pointer(&pgrp)))
	return errno == 0
}
