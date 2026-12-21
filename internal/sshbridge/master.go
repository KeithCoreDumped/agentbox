package sshbridge

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/KeithCoreDumped/agentbox/internal/atomicfile"
	"github.com/KeithCoreDumped/agentbox/internal/buildid"
	"github.com/KeithCoreDumped/agentbox/internal/fslock"
	"github.com/KeithCoreDumped/agentbox/internal/paths"
)

// Agentbox-managed OpenSSH masters (docs/plans/261221-remote.md §3.4).
//
// One ControlMaster per (destination, authentication), established
// explicitly under a flock: concurrent ControlMaster=auto first
// connections each authenticate in full and only one becomes the master,
// which would submit a password several times. Every use goes through
// ExecArgv, which can never fall back to a direct connection.

// sshConfigFile, when set, is passed as -F to every ssh this file runs.
// Production leaves it empty so the user's ~/.ssh/config applies (jump
// hosts, ciphers); tests point it at a private file.
var sshConfigFile string

// runSSH runs short ssh control commands (-O check/exit/forward/cancel).
var runSSH Runner = ExecRunner

// askpassExecutable is the binary the askpass wrapper runs.
var askpassExecutable = buildid.Self

// shortSocketBase is the parent of the fallback socket directory
// abx-<uid> used when the state directory path is too long.
var shortSocketBase = "/tmp"

// Master timing, see the plan: ControlPersist keeps an idle master for
// ten minutes; ServerAlive drops a master whose remote stops answering
// after about 45 s, since `-O check` only sees the local process.
const (
	controlPersist      = "600"
	serverAliveInterval = "15"
	serverAliveCountMax = "3"
)

// ControlPathMax is the longest ControlPath ssh can listen on. The master
// first binds <path>.<16 random chars> (17 bytes) and renames it, and
// sun_path holds 104 bytes on macOS and 108 on Linux including the NUL:
// measured limits are 86 (macOS, OpenSSH 10.3) and 90 (Linux, 9.6).
func ControlPathMax() int {
	if runtime.GOOS == "linux" {
		return 90
	}
	return 86
}

func sshStateDir() string { return filepath.Join(paths.StateDir(), "ssh") }

// KnownHostsFile is agentbox's own known_hosts, the only one masters
// read and write; the user's ~/.ssh/known_hosts is never consulted.
func KnownHostsFile() string { return filepath.Join(sshStateDir(), "known_hosts") }

// AskpassScript is the SSH_ASKPASS wrapper. ssh runs SSH_ASKPASS as a
// single program with the prompt as its only argument, so the wrapper
// adds the hidden verb: exec '<agentbox>' __ssh-askpass "$@".
func AskpassScript() string { return filepath.Join(sshStateDir(), "askpass") }

// ControlPath returns the master socket for (d, a): StateDir()/cm/<key>,
// or <shortSocketBase>/abx-<uid>/<key> when that is longer than
// ControlPathMax. The directory is created 0700.
func ControlPath(d Dest, a Auth) (string, error) {
	return controlPath(filepath.Join(paths.StateDir(), "cm"), shortSocketBase, a.Key(d), ControlPathMax())
}

func controlPath(primary, shortBase, key string, max int) (string, error) {
	if p := filepath.Join(primary, key); len(p) <= max {
		if err := os.MkdirAll(filepath.Dir(primary), 0o700); err != nil {
			return "", err
		}
		return p, ensurePrivateDir(primary, true)
	}
	dir := filepath.Join(shortBase, "abx-"+strconv.Itoa(os.Getuid()))
	p := filepath.Join(dir, key)
	if len(p) > max {
		return "", fmt.Errorf("control socket path %s is longer than %d bytes", p, max)
	}
	return p, ensurePrivateDir(dir, false)
}

// ensurePrivateDir creates dir 0700 and checks that it is a directory
// owned by this user, tightening its mode if needed. In a shared
// directory such as /tmp (follow false) a symlink is refused, so another
// user cannot pre-create the path to capture the sockets.
func ensurePrivateDir(dir string, follow bool) error {
	if err := os.Mkdir(dir, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return err
	}
	stat := os.Lstat
	if follow {
		stat = os.Stat
	}
	st, err := stat(dir)
	if err != nil {
		return err
	}
	if !st.IsDir() {
		return fmt.Errorf("%s is not a directory", dir)
	}
	if sys, ok := st.Sys().(*syscall.Stat_t); !ok || int(sys.Uid) != os.Getuid() {
		return fmt.Errorf("%s is not owned by the current user", dir)
	}
	if st.Mode().Perm()&0o077 != 0 {
		return os.Chmod(dir, 0o700)
	}
	return nil
}

// sshPath escapes a path for an ssh option that undergoes %-expansion
// (ControlPath, -S, IdentityFile, UserKnownHostsFile) and, for -o
// values, quotes it so spaces do not split it.
func sshPath(p string, quote bool) string {
	p = strings.ReplaceAll(p, "%", "%%")
	if quote && strings.ContainsAny(p, " \t") {
		p = `"` + p + `"`
	}
	return p
}

func sshBase() []string {
	argv := []string{sshBin}
	if sshConfigFile != "" {
		argv = append(argv, "-F", sshConfigFile)
	}
	return argv
}

// muxOptions make every use of a master fail at once when the master is
// gone: without them `-S` silently falls back to a direct connection
// that bypasses the lock and the authentication settings.
// LogLevel=ERROR keeps "Shared connection closed" out of a pty.
var muxOptions = []string{
	"-o", "ControlMaster=no",
	"-o", "ProxyCommand=/usr/bin/false",
	"-o", "BatchMode=yes",
	"-o", "LogLevel=ERROR",
}

// ExecArgv is an ssh argv (argv[0] = "ssh") that runs only through the
// master at socket: ssh -S <socket> -o ControlMaster=no
// -o ProxyCommand=/usr/bin/false -o BatchMode=yes -o LogLevel=ERROR
// [-l user] [-p port] <extra...> -- <host>. extra are ssh options; the
// caller appends a remote command, if any.
func ExecArgv(d Dest, socket string, extra ...string) []string {
	argv := append(sshBase(), "-S", sshPath(socket, false))
	argv = append(argv, muxOptions...)
	argv = append(argv, d.options()...)
	argv = append(argv, extra...)
	return append(argv, "--", d.Host)
}

// OuterArgvVia is the outer bridge ssh through the master at socket: the
// non-interactive, forwarding-free bridge options plus those of
// ExecArgv, then remoteCmd.
func OuterArgvVia(d Dest, socket, remoteCmd string) []string {
	return append(ExecArgv(d, socket, baseOptions...), remoteCmd)
}

// masterArgv establishes the master. ClearAllForwardings and the other
// "no" options keep forwardings and commands from the user's ssh_config
// off the master; -O forward adds forwardings later. -N with
// ControlPersist returns once authenticated, leaving the master in the
// background (it does not hold the caller's stdio).
//
// method is the single PreferredAuthentications method of a password
// master (authPassword or authKbdInteractive); other masters ignore it.
func masterArgv(d Dest, a Auth, socket, method string) []string {
	argv := append(sshBase(),
		"-o", "ControlMaster=yes",
		"-o", "ControlPath="+sshPath(socket, true),
		"-o", "ControlPersist="+controlPersist,
		"-o", "ServerAliveInterval="+serverAliveInterval,
		"-o", "ServerAliveCountMax="+serverAliveCountMax,
		"-o", "StrictHostKeyChecking=accept-new",
		"-o", "UserKnownHostsFile="+sshPath(KnownHostsFile(), true),
		"-o", "GlobalKnownHostsFile=/dev/null",
		"-o", "LogLevel=ERROR",
		"-o", "ClearAllForwardings=yes",
		"-o", "ForwardAgent=no",
		"-o", "ForwardX11=no",
		"-o", "PermitLocalCommand=no",
	)
	switch {
	case a.Password != "":
		// Not BatchMode: askpass must run. One method per ssh: with both
		// enabled, ssh still sends an empty keyboard-interactive answer
		// after askpass declines the second prompt, and PAM logs a
		// second failure for one wrong password.
		if method == "" {
			method = authPassword
		}
		argv = append(argv,
			"-o", "BatchMode=no",
			"-o", "NumberOfPasswordPrompts=1",
			"-o", "PreferredAuthentications="+method,
		)
	case a.Identity != "":
		argv = append(argv,
			"-o", "BatchMode=yes",
			"-i", sshPath(ExpandHome(a.Identity), false),
			"-o", "IdentitiesOnly=yes",
		)
	default:
		argv = append(argv, "-o", "BatchMode=yes")
	}
	argv = append(argv, "-N")
	return append(argv, d.Args()...)
}

// EnsureKnownHosts creates agentbox's known_hosts (and its directory) and
// checks that it is writable. A master still works when it is not, but
// accept-new then records nothing; callers may warn.
func EnsureKnownHosts() error {
	p := KnownHostsFile()
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(p, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600)
	if err != nil {
		return err
	}
	return f.Close()
}

func writeAskpassScript() (string, error) {
	exe, err := askpassExecutable()
	if err != nil {
		return "", err
	}
	p := AskpassScript()
	data := []byte("#!/bin/sh\nexec " + shellQuote(exe) + " " + AskpassVerb + " \"$@\"\n")
	if cur, err := os.ReadFile(p); err == nil && bytes.Equal(cur, data) {
		if st, err := os.Stat(p); err == nil && st.Mode().Perm() == 0o700 {
			return p, nil
		}
	}
	return p, atomicfile.Write(p, data, 0o700)
}

// masterEnv drops any askpass settings inherited from the caller and,
// for a password master, adds agentbox's own.
func masterEnv(extra ...string) []string {
	var env []string
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		switch k {
		case "SSH_ASKPASS", "SSH_ASKPASS_REQUIRE", askpassSocketEnv:
			continue
		}
		env = append(env, kv)
	}
	return append(env, extra...)
}

// lockMaster serializes establishing, renewing and closing one master.
func lockMaster(ctx context.Context, key string) (func() error, error) {
	path := filepath.Join(paths.LocksDir(), "ssh-master-"+key+".lock")
	for {
		unlock, ok, err := fslock.TryLock(path)
		if err != nil {
			return nil, err
		}
		if ok {
			return unlock, nil
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// masterAlive reports whether a master answers on socket. `-O check`
// only reaches the local master process: a remote that stopped answering
// is detected by ServerAlive, a dead session by the next use failing.
func masterAlive(ctx context.Context, d Dest, socket string) bool {
	if _, err := os.Lstat(socket); err != nil {
		return false
	}
	res, err := runSSH(ctx, ExecArgv(d, socket, "-O", "check"), nil)
	return err == nil && res.ExitCode == 0
}

// EnsureMaster returns the socket of a live master for (d, a), reusing
// one that answers `-O check`, otherwise removing a stale socket and
// establishing a new master. Failures are *Failure (SSHFailure) or
// context/local errors.
//
// A password master enables one method per ssh: password first; when
// that is refused and the server lists keyboard-interactive but not
// password among the methods that can continue, one keyboard-interactive
// attempt follows. A wrong password thus reaches the server once.
//
// `-O check` cannot see a remote that went away while the local master
// still runs: when a use through ExecArgv fails with ssh's 255 and no
// output, call RenewMaster once and retry.
func EnsureMaster(ctx context.Context, d Dest, a Auth) (string, error) {
	return ensureMaster(ctx, d, a, false, time.Time{})
}

// RenewMaster replaces the master for (d, a) after a failed use: unless
// another caller already renewed it after since (the time the failing
// caller obtained the socket), it closes the old master, removes the
// socket and establishes a new one.
func RenewMaster(ctx context.Context, d Dest, a Auth, since time.Time) (string, error) {
	return ensureMaster(ctx, d, a, true, since)
}

func ensureMaster(ctx context.Context, d Dest, a Auth, renew bool, since time.Time) (string, error) {
	if err := a.Validate(); err != nil {
		return "", err
	}
	key := a.Key(d)
	sock, err := ControlPath(d, a)
	if err != nil {
		return "", err
	}
	unlock, err := lockMaster(ctx, key)
	if err != nil {
		return "", err
	}
	defer unlock()
	fresh := true
	if renew {
		st, err := os.Lstat(sock)
		fresh = err == nil && st.ModTime().After(since)
	}
	alive := masterAlive(ctx, d, sock)
	if alive && fresh {
		return sock, nil
	}
	if alive {
		_, _ = runSSH(ctx, ExecArgv(d, sock, "-O", "exit"), nil)
	}
	// A socket nobody answers on would make ControlMaster=yes print
	// "already exists, disabling multiplexing" and connect without one.
	if err := os.Remove(sock); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return "", err
	}
	err = startMaster(ctx, d, a, sock, authPassword)
	if a.Password != "" && retryKbdInteractive(err) {
		// The server does not offer the password method: nothing was
		// submitted, so one keyboard-interactive attempt follows.
		if rerr := os.Remove(sock); rerr != nil && !errors.Is(rerr, fs.ErrNotExist) {
			return "", rerr
		}
		err = startMaster(ctx, d, a, sock, authKbdInteractive)
	}
	if err != nil {
		return "", err
	}
	return sock, nil
}

// Methods a password master tries, one per ssh.
const (
	authPassword       = "password"
	authKbdInteractive = "keyboard-interactive"
)

// deniedMethodsRE captures the methods ssh lists when it gives up:
// "user@host: Permission denied (publickey,keyboard-interactive)."
var deniedMethodsRE = regexp.MustCompile(`Permission denied \(([^)]*)\)`)

// retryKbdInteractive reports whether a password-method attempt failed
// because the server offers keyboard-interactive but not password.
func retryKbdInteractive(err error) bool {
	var f *Failure
	if !errors.As(err, &f) || f.ExitCode != 255 {
		return false
	}
	m := deniedMethodsRE.FindAllStringSubmatch(f.Stderr, -1)
	if m == nil {
		return false
	}
	methods := strings.Split(m[len(m)-1][1], ",")
	return !slices.Contains(methods, authPassword) && slices.Contains(methods, authKbdInteractive)
}

func startMaster(ctx context.Context, d Dest, a Auth, sock, method string) error {
	_ = EnsureKnownHosts() // unwritable: the master still works, nothing is recorded
	argv := masterArgv(d, a, sock, method)
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	// No controlling terminal and stdin /dev/null: ssh must use askpass
	// (or fail in BatchMode), never prompt on a tty, and the master must
	// not belong to the caller's session.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	// stderr goes to a file, not a pipe: should the backgrounded master
	// keep the descriptor, Wait would block on a pipe.
	errf, err := os.CreateTemp("", "agentbox-ssh-*.err")
	if err != nil {
		return err
	}
	defer os.Remove(errf.Name())
	defer errf.Close()
	cmd.Stderr = errf
	var srv *askpassServer
	if a.Password != "" {
		script, err := writeAskpassScript()
		if err != nil {
			return fmt.Errorf("writing ssh askpass wrapper: %w", err)
		}
		srv, err = startAskpassServer(sock+".ap", a.Password)
		if err != nil {
			return fmt.Errorf("askpass socket: %w", err)
		}
		defer srv.Close()
		cmd.Env = masterEnv("SSH_ASKPASS="+script, "SSH_ASKPASS_REQUIRE=force", askpassSocketEnv+"="+sock+".ap")
	} else {
		cmd.Env = masterEnv()
	}
	if err := cmd.Start(); err != nil {
		return &Failure{Kind: KindConnect, Detail: "cannot run ssh: " + err.Error(), ExitCode: -1}
	}
	if srv != nil {
		srv.setPID(cmd.Process.Pid)
	}
	werr := cmd.Wait()
	stderr := readTail(errf, 4096)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if werr != nil {
		var ee *exec.ExitError
		if !errors.As(werr, &ee) {
			return &Failure{Kind: KindConnect, Detail: werr.Error(), ExitCode: -1, Stderr: stderr}
		}
		return SSHFailure(ee.ExitCode(), stderr)
	}
	if !masterAlive(ctx, d, sock) {
		return &Failure{Kind: KindConnect, Detail: "ssh master did not stay up after authenticating", ExitCode: -1, Stderr: stderr}
	}
	return nil
}

func readTail(f *os.File, max int64) string {
	st, err := f.Stat()
	if err != nil {
		return ""
	}
	off := max64(0, st.Size()-max)
	b, _ := io.ReadAll(io.NewSectionReader(f, off, st.Size()-off))
	return strings.TrimSpace(string(b))
}

func max64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}

// ExitMaster closes the master for (d, a) with `-O exit` and removes its
// socket. No master is not an error.
func ExitMaster(ctx context.Context, d Dest, a Auth) error {
	key := a.Key(d)
	sock, err := ControlPath(d, a)
	if err != nil {
		return err
	}
	unlock, err := lockMaster(ctx, key)
	if err != nil {
		return err
	}
	defer unlock()
	if _, err := os.Lstat(sock); errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	_, err = runSSH(ctx, ExecArgv(d, sock, "-O", "exit"), nil)
	if rerr := os.Remove(sock); rerr != nil && !errors.Is(rerr, fs.ErrNotExist) {
		return rerr
	}
	return err
}

func forwardArgs(op, flag, spec string) ([]string, error) {
	if flag != "-L" && flag != "-R" {
		return nil, fmt.Errorf("forward flag %q: want -L or -R", flag)
	}
	if spec == "" || spec[0] == '-' || strings.ContainsAny(spec, " \t\r\n") {
		return nil, fmt.Errorf("invalid forward spec %q", spec)
	}
	return []string{"-O", op, flag, spec}, nil
}

// Forward adds a forwarding to the master at socket: ssh -O forward
// <flag> <spec>, flag -L or -R. For a remote spec with port 0 the
// server-allocated port, which ssh prints on stdout, is returned;
// otherwise the result is 0. Cancel a port-0 forwarding with the same
// spec, not with the allocated port.
func Forward(ctx context.Context, d Dest, socket, flag, spec string) (int, error) {
	args, err := forwardArgs("forward", flag, spec)
	if err != nil {
		return 0, err
	}
	res, err := runSSH(ctx, ExecArgv(d, socket, args...), nil)
	if err != nil {
		return 0, err
	}
	if res.ExitCode != 0 {
		return 0, fmt.Errorf("ssh -O forward %s %s: %s (exit %d)", flag, spec, SanitizeLine(string(res.Stderr), 300), res.ExitCode)
	}
	out := strings.TrimSpace(string(res.Stdout))
	if out == "" {
		return 0, nil
	}
	port, err := strconv.Atoi(out)
	if err != nil || port < 1 || port > 65535 {
		return 0, fmt.Errorf("ssh -O forward %s %s: unexpected output %q", flag, spec, SanitizeLine(out, 100))
	}
	return port, nil
}

// CancelForward removes a forwarding added by Forward with the same flag
// and spec. ssh exits 0 even when the cancel fails, so any stderr output
// is treated as failure.
func CancelForward(ctx context.Context, d Dest, socket, flag, spec string) error {
	args, err := forwardArgs("cancel", flag, spec)
	if err != nil {
		return err
	}
	res, err := runSSH(ctx, ExecArgv(d, socket, args...), nil)
	if err != nil {
		return err
	}
	if msg := strings.TrimSpace(string(res.Stderr)); res.ExitCode != 0 || msg != "" {
		return fmt.Errorf("ssh -O cancel %s %s: %s (exit %d)", flag, spec, SanitizeLine(msg, 300), res.ExitCode)
	}
	return nil
}
