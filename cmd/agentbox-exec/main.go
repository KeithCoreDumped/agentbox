//go:build darwin || linux

// Command agentbox-exec is the in-container session wrapper.
//
// It is baked into the managed image as a static Linux binary and invoked
// via `docker exec ... agentbox-exec -- <real cli> <args...>`. It places the
// real CLI in its own process group, records the child PID under
// /run/agentbox/exec/<exec-id>.pid, and forwards the exit code. The
// `--kill <exec-id>` mode terminates a session's process group on behalf of
// the host-side reaper. See docs/design/session-execution.md §4.
package main

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"github.com/KeithCoreDumped/agentbox/internal/auxfiles"
	"github.com/KeithCoreDumped/agentbox/internal/netrelay"
	"github.com/KeithCoreDumped/agentbox/internal/paths"
	"github.com/KeithCoreDumped/agentbox/internal/sshguest"
	"github.com/KeithCoreDumped/agentbox/internal/tunnel"
)

// pidDir and filesDir are GuestExecDir and GuestFilesDir inside the
// container — the bind-mounted host run dir (docs/design/container.md §3). Vars so
// tests can redirect them.
var (
	pidDir   = paths.GuestExecDir
	filesDir = paths.GuestFilesDir
)

const (
	// killGrace is the TERM grace period --kill allows before escalating
	// to SIGKILL (docs/design/session-execution.md §4).
	killGrace = 5 * time.Second
)

// pidPublishWait bounds how long --kill waits for a session to publish
// its pid: the wrapper creates the pid file before spawning and fills it
// right after, so absent-or-empty only means "still initializing" or
// "already gone" — and a cancel landing mid-spawn must still kill the
// group. A var so tests can shorten it.
var pidPublishWait = 5 * time.Second

// stdinIsCtty reports whether stdin is this process's controlling
// terminal — the `docker exec -t` case (docs/design/session-execution.md §1.1). TIOCGPGRP fails
// with ENOTTY for pipes and for ttys that are not our controlling one,
// where TIOCSPGRP would fail too. A var so tests can pin it.
var stdinIsCtty = func() bool {
	var pgrp int32
	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, 0, uintptr(syscall.TIOCGPGRP), uintptr(unsafe.Pointer(&pgrp)))
	return errno == 0
}

func main() {
	args := os.Args[1:]
	if len(args) > 0 && args[0] == "--uv-stage" {
		os.Exit(uvStage(args[1:]))
	}
	if uvRole(os.Args[0]) {
		os.Exit(runUV(filepath.Base(os.Args[0]), args))
	}
	if len(args) == 1 && args[0] == "--tunnel" {
		if err := tunnel.ServeGuestWithDiagnostics(os.Stdin, os.Stdout, os.Stderr); err != nil {
			fmt.Fprintln(os.Stderr, "tunnel: transport ended")
			os.Exit(1)
		}
		return
	}
	switch {
	case len(args) == 1 && strings.HasPrefix(args[0], "--tmp-"):
		os.Exit(tmpMain(args[0]))
	case len(args) == 1 && args[0] == netrelay.GuestFlag:
		os.Exit(netrelay.Main())
	case len(args) == 1 && args[0] == "--fs-digest":
		os.Exit(fsDigest(os.Stdin, os.Stdout))
	case len(args) == 1 && args[0] == "--uv-check":
		os.Exit(checkUV())
	case len(args) == 1 && args[0] == auxfiles.ProtocolFlag:
		fmt.Println(auxfiles.ProtocolVersion)
		os.Exit(0)
	case len(args) == 2 && args[0] == "--ssh-bridge":
		os.Exit(sshBridge(args[1]))
	case len(args) >= 2 && args[0] == sshguest.SessionFlag:
		os.Exit(sshdSession(args[1:]))
	case len(args) >= 2 && args[0] == sshguest.HangupFlag:
		os.Exit(sshdHangup(args[1], args[2:]))
	case len(args) == 3 && args[0] == sshguest.SignalFlag:
		os.Exit(sshdSignal(args[1], args[2]))
	case len(args) == 1 && args[0] == sshguest.SFTPFlag:
		os.Exit(sftpServer())
	case len(args) == 2 && args[0] == "--kill":
		os.Exit(killSession(args[1]))
	case len(args) >= 3 && args[0] == "--cleanup-residual":
		os.Exit(cleanupResidual(args[1], args[2:]))
	case len(args) == 3 && args[0] == "--ensure-user":
		os.Exit(ensureUserMain(args[1], args[2]))
	case len(args) >= 1 && strings.HasPrefix(args[0], "--home-"):
		os.Exit(homeMain(args))
	case len(args) >= 1 && args[0] == "--":
		os.Exit(runWrapped(args[1:]))
	default:
		fmt.Fprintln(os.Stderr, "agentbox-exec: usage: agentbox-exec -- CMD [ARGS...] | agentbox-exec --kill EXEC-ID | agentbox-exec --cleanup-residual CLI PATH... | agentbox-exec --aux-protocol | agentbox-exec --ssh-bridge NAME | agentbox-exec --ensure-user UID GID | agentbox-exec --home-ensure ROOT ID WORKSPACE PROFILE LAYOUT")
		os.Exit(90)
	}
}

// runWrapped spawns argv in its own process group, records the child PID
// for --kill, waits, and exits with the child's exit code. stdio is
// inherited byte-for-byte — the wrapper never touches the streams.
func runWrapped(argv []string) int {
	if len(argv) == 0 || argv[0] == "" {
		fmt.Fprintln(os.Stderr, "agentbox-exec: empty command")
		return 90
	}
	updateHint(argv)
	normalizeUmask()
	execID := os.Getenv("AGENTBOX_EXEC_ID")
	tracked := validExecID(execID)

	// Publish intent BEFORE spawning: the file exists but stays empty
	// until the child's pid lands in it, so --kill waits for the pid
	// instead of reading "no pid file" as "session already ended".
	home := os.Getenv("HOME")
	var cleanupSpec auxfiles.CleanupSpec
	defer func() {
		if len(cleanupSpec.Paths) > 0 {
			auxfiles.CleanupResidual(pidDir, execID, cleanupSpec.CLI, home, cleanupSpec.Paths)
		}
	}()

	var pidPath string
	if tracked {
		p, err := createPIDFile(execID)
		if err != nil {
			fmt.Fprintf(os.Stderr, "agentbox-exec: cannot create pid file: %v\n", err)
			return 90
		}
		pidPath = p
		defer func() { _ = os.Remove(pidPath) }()
	}

	// Install auxiliary and required files staged by the host before spawning,
	// so the CLI sees them on first read (docs/design/agent-config.md §3). Required file
	// failures abort before starting the CLI; auxiliary config warns only.
	if tracked {
		var err error
		cleanupSpec, err = auxfiles.Install(
			filepath.Join(pidDir, auxfiles.ManifestName(execID)),
			pidDir,
			filepath.Join(filesDir, auxfiles.SnapshotSubdirName, execID),
			home,
			func(w string) {
				fmt.Fprintf(os.Stderr, "agentbox-exec: warning: %s\n", w)
			},
		)
		if err != nil {
			fmt.Fprintf(os.Stderr, "agentbox-exec: %v\n", err)
			return 90
		}
		if len(cleanupSpec.PreStart) > 0 {
			auxfiles.CleanupResidual(pidDir, execID, cleanupSpec.CLI, home, cleanupSpec.PreStart)
		}
	}

	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Env = sandboxEnv(os.Environ(), geteuid())
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	// Own process group: --kill signals the whole group so subprocesses
	// the CLI spawned die with it, while the wrapper itself stays outside
	// the group and keeps waiting (docs/design/session-execution.md §4).
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if stdinIsCtty() {
		// Under a TTY the new group must also own the terminal, or the CLI
		// is stopped by SIGTTIN/SIGTTOU on its first read or raw-mode
		// switch. Ctty is the descriptor in this (parent) process.
		cmd.SysProcAttr.Foreground = true
		cmd.SysProcAttr.Ctty = int(os.Stdin.Fd())
	}
	if err := cmd.Start(); err != nil {
		fmt.Fprintf(os.Stderr, "agentbox-exec: %v\n", err)
		return 127
	}
	if tracked {
		if err := os.WriteFile(pidPath, []byte(strconv.Itoa(cmd.Process.Pid)), 0o600); err != nil {
			// A session whose pid never reaches the file is an
			// unkillable orphan: kill the group and fail the launch.
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			fmt.Fprintf(os.Stderr, "agentbox-exec: cannot publish pid file: %v\n", err)
			return 90
		}
	}

	// docker exec never forwards signals, but a signal delivered
	// in-container (docker stop, manual kill) must reach the group rather
	// than strand it when the wrapper dies first.
	sigCh := make(chan os.Signal, 4)
	signal.Notify(sigCh, syscall.SIGHUP, syscall.SIGINT, syscall.SIGTERM, syscall.SIGQUIT)
	go func() {
		for s := range sigCh {
			if sc, ok := s.(syscall.Signal); ok {
				_ = syscall.Kill(-cmd.Process.Pid, sc)
			}
		}
	}()

	err := cmd.Wait()
	signal.Stop(sigCh)
	if pidPath != "" {
		_ = os.Remove(pidPath)
	}
	if err == nil {
		return 0
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		if ws, ok := exitErr.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
			return 128 + int(ws.Signal())
		}
		if code := exitErr.ExitCode(); code >= 0 {
			return code
		}
	}
	fmt.Fprintf(os.Stderr, "agentbox-exec: %v\n", err)
	return 90
}

// createPIDFile creates <pidDir>/<exec-id>.pid empty, before the child
// exists. The child's pid is written into it right after Start; the gap
// is the "initializing" window --kill waits out.
// normalizeUmask replaces a umask of 0 with 022 before the session starts.
// Some Docker runtimes (OrbStack) start exec processes with umask 0, which
// would leave new workspace files world-writable on the host. Any other
// value, such as a user's 077 or the usual 022, is kept (docs/design/session-execution.md §4).
func normalizeUmask() {
	if old := syscall.Umask(0o022); old != 0 {
		syscall.Umask(old)
	}
}

func createPIDFile(execID string) (string, error) {
	if err := os.MkdirAll(pidDir, 0o700); err != nil {
		return "", err
	}
	path := filepath.Join(pidDir, execID+".pid")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return "", err
	}
	return path, f.Close()
}

// validExecID guards the pid-file path: the id is host-generated hex,
// but it arrives via the environment/argv and must never escape pidDir.
func validExecID(id string) bool {
	if id == "" || len(id) > 128 || strings.Contains(id, "..") {
		return false
	}
	for _, r := range id {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_', r == '.':
		default:
			return false
		}
	}
	return true
}

// cleanupResidual implements `--cleanup-residual <cli> <guest-path>...`:
// removes residual ephemeral files from $HOME if no live session of cli
// remains in pidDir.
func cleanupResidual(cli string, guestPaths []string) int {
	auxfiles.CleanupResidual(pidDir, "", cli, os.Getenv("HOME"), guestPaths)
	return 0
}

// killSession implements `--kill <exec-id>` (docs/design/session-execution.md §4): wait out the
// publish window for the session's pid, then TERM the process group,
// allow a grace period for clean exits, and KILL whatever remains.
func killSession(execID string) int {
	if !validExecID(execID) {
		fmt.Fprintf(os.Stderr, "agentbox-exec: invalid exec-id %q\n", execID)
		return 90
	}
	// An ssh-proxy connection runs no wrapper of its own: its session
	// helpers are hung up (SIGHUP, grace, detached report) instead.
	if sshdSessions(execID) {
		return sshdHangup(execID, nil)
	}
	pidPath := filepath.Join(pidDir, execID+".pid")

	// Wait for the pid to be published: absent means the wrapper has not
	// created it yet (or the session already ended); empty means the
	// wrapper is between createPIDFile and Start. A cancel landing
	// mid-spawn must still kill the group.
	var pid int
	deadline := time.Now().Add(pidPublishWait)
	for {
		data, err := os.ReadFile(pidPath)
		switch {
		case err == nil && len(strings.TrimSpace(string(data))) == 0:
			// created, not yet filled — still initializing
		case err == nil:
			p, perr := strconv.Atoi(strings.TrimSpace(string(data)))
			if perr != nil || p <= 1 {
				// pid <= 1 must never be signalled: kill(-1) targets
				// every process in the container.
				fmt.Fprintf(os.Stderr, "agentbox-exec: bad pid file for %q\n", execID)
				return 90
			}
			pid = p
		case errors.Is(err, fs.ErrNotExist):
			// not created yet — initializing, or already cleaned up
		default:
			fmt.Fprintf(os.Stderr, "agentbox-exec: %v\n", err)
			return 90
		}
		if pid > 0 {
			break
		}
		if !time.Now().Before(deadline) {
			return 0 // never published: nothing to kill
		}
		time.Sleep(50 * time.Millisecond)
	}

	// The child was setpgid'd, so its pgid equals its pid; -pid reaches
	// the whole session group.
	_ = syscall.Kill(-pid, syscall.SIGTERM)
	for deadline := time.Now().Add(killGrace); time.Now().Before(deadline); {
		if !groupAlive(pid) {
			return 0
		}
		time.Sleep(50 * time.Millisecond)
	}
	_ = syscall.Kill(-pid, syscall.SIGKILL)
	return 0
}

// groupAlive reports whether any process in the group still exists.
// Zombies count as alive until reaped, which is fine — the grace period
// is bounded and the KILL is unconditional afterwards.
func groupAlive(pgid int) bool {
	err := syscall.Kill(-pgid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

// sandboxEnv enables Claude's bypass mode for rootless UID 0 sessions.
// Preserve explicit settings, including an empty value.
func sandboxEnv(env []string, euid int) []string {
	if euid != 0 {
		return env
	}
	for _, kv := range env {
		if strings.HasPrefix(kv, "IS_SANDBOX=") {
			return env
		}
	}
	return append(env, "IS_SANDBOX=1")
}
