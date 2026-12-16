package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"strconv"
	"syscall"

	"golang.org/x/sys/unix"

	"github.com/KeithCoreDumped/agentbox/internal/sshd"
)

// sshdStdio implements `--sshd-stdio`: the embedded SSH server on
// stdin/stdout (plan 261216-ssh-bridge §6.2–§6.3).
//
// --kill compatibility: killSession signals the process group named by
// the pid file. sshd-stdio publishes its own pid and makes itself a
// process group leader, while every session helper starts in its own
// session (setsid), so the TERM from --kill reaches only sshd-stdio,
// which then runs the disconnect sequence (SIGHUP sessions, 2 s grace,
// report survivors) well within --kill's 5 s KILL grace.
func sshdStdio() int {
	normalizeUmask()
	if pgid, _ := syscall.Getpgid(0); pgid != os.Getpid() {
		if err := syscall.Setpgid(0, 0); err != nil {
			fmt.Fprintf(os.Stderr, "agentbox-exec: sshd: setpgid: %v\n", err)
		}
	}
	if err := unix.Prctl(unix.PR_SET_CHILD_SUBREAPER, 1, 0, 0, 0); err != nil {
		fmt.Fprintf(os.Stderr, "agentbox-exec: sshd: subreaper: %v\n", err)
	}

	execID := os.Getenv("AGENTBOX_EXEC_ID")
	if validExecID(execID) {
		pidPath, err := createPIDFile(execID)
		if err == nil {
			err = os.WriteFile(pidPath, []byte(strconv.Itoa(os.Getpid())), 0o600)
		}
		if err != nil {
			fmt.Fprintf(os.Stderr, "agentbox-exec: cannot publish pid file: %v\n", err)
			return 90
		}
		defer func() { _ = os.Remove(pidPath) }()
	} else {
		execID = ""
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP)
	defer stop()

	exe, err := os.Executable()
	if err != nil {
		exe = "/proc/self/exe"
	}
	// Non-blocking stdio goes through the runtime poller, so closing it
	// on SIGTERM interrupts a blocked read.
	_ = syscall.SetNonblock(0, true)
	_ = syscall.SetNonblock(1, true)
	rw := &stdioRW{in: os.NewFile(0, "stdin"), out: os.NewFile(1, "stdout")}
	err = sshd.Serve(ctx, rw, sshd.Options{
		Env:           sandboxEnv(os.Environ(), geteuid()),
		SessionHelper: []string{exe, "--sshd-session"},
		Reap:          true,
		ExecID:        execID,
		DetachedDir:   pidDir,
		Log:           os.Stderr,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "agentbox-exec: sshd: %v\n", err)
	}
	return 0
}

func sshdSession(args []string) int { return sshd.SessionMain(args) }

type stdioRW struct{ in, out *os.File }

func (s *stdioRW) Read(p []byte) (int, error)  { return s.in.Read(p) }
func (s *stdioRW) Write(p []byte) (int, error) { return s.out.Write(p) }
func (s *stdioRW) Close() error {
	_ = s.in.Close()
	return s.out.Close()
}
