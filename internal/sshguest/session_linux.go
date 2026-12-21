//go:build linux

package sshguest

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"github.com/pkg/sftp"
	"golang.org/x/sys/unix"
)

// DefaultGrace is how long a hung-up session's processes get to exit
// before the survivors are reported as detached.
const DefaultGrace = 2 * time.Second

// Config is what agentbox-exec supplies to the entries.
type Config struct {
	// Dir is the exec dir holding pid files and reports.
	Dir string
	// Env is the base session environment (the container environment
	// as a shim session sees it).
	Env []string
	// Grace overrides DefaultGrace.
	Grace time.Duration
	// Stderr receives the helper's own messages. Nil means os.Stderr.
	Stderr io.Writer
}

func (c Config) grace() time.Duration {
	if c.Grace > 0 {
		return c.Grace
	}
	return DefaultGrace
}

func (c Config) stderr() io.Writer {
	if c.Stderr != nil {
		return c.Stderr
	}
	return os.Stderr
}

// userInfo is the passwd entry of the current uid.
type userInfo struct{ name, home, shell string }

// lookupUser reads /etc/passwd for the current uid, falling back to the
// environment. A var so tests can pin HOME.
var lookupUser = func() userInfo {
	u := userInfo{name: os.Getenv("USER"), home: os.Getenv("HOME"), shell: os.Getenv("SHELL")}
	uid := strconv.Itoa(os.Getuid())
	if f, err := os.Open("/etc/passwd"); err == nil {
		sc := bufio.NewScanner(f)
		for sc.Scan() {
			fs := strings.Split(sc.Text(), ":")
			if len(fs) >= 7 && fs[2] == uid {
				u = userInfo{name: fs[0], home: fs[5], shell: fs[6]}
				break
			}
		}
		_ = f.Close()
	}
	switch filepath.Base(u.shell) {
	case "", ".", "/", "nologin", "false":
		u.shell = "/bin/bash"
	}
	if u.home == "" {
		u.home = "/"
	}
	return u
}

// envList is an ordered environment with override semantics.
type envList struct {
	keys []string
	vals map[string]string
}

func newEnvList(base []string) *envList {
	e := &envList{vals: map[string]string{}}
	for _, kv := range base {
		if k, v, ok := strings.Cut(kv, "="); ok {
			e.set(k, v)
		}
	}
	return e
}

func (e *envList) set(k, v string) {
	if _, ok := e.vals[k]; !ok {
		e.keys = append(e.keys, k)
	}
	e.vals[k] = v
}

func (e *envList) unset(k string) {
	if _, ok := e.vals[k]; !ok {
		return
	}
	delete(e.vals, k)
	for i, kk := range e.keys {
		if kk == k {
			e.keys = append(e.keys[:i], e.keys[i+1:]...)
			break
		}
	}
}

func (e *envList) list() []string {
	out := make([]string, 0, len(e.keys))
	for _, k := range e.keys {
		out = append(out, k+"="+e.vals[k])
	}
	return out
}

// buildEnv layers, like sshd: base (container env, as for shim
// sessions) → passwd identity → client env requests → SSH_* variables.
func buildEnv(base []string, u userInfo, spec SessionSpec, tty string) []string {
	e := newEnvList(base)
	e.unset("AGENTBOX_EXEC_ID")
	e.unset("SSH_AUTH_SOCK")
	e.set("USER", u.name)
	e.set("LOGNAME", u.name)
	e.set("HOME", u.home)
	e.set("SHELL", u.shell)
	for _, kv := range spec.Env {
		e.set(kv[0], kv[1])
	}
	e.set("SSH_CLIENT", "127.0.0.1 0 22")
	e.set("SSH_CONNECTION", "127.0.0.1 0 127.0.0.1 22")
	e.unset("SSH_TTY")
	if tty != "" {
		e.set("SSH_TTY", tty)
		if spec.Term != "" {
			e.set("TERM", spec.Term)
		}
	}
	return e.list()
}

// SessionMain is `agentbox-exec --sshd-session ID [--term T] [--env
// K=V]... [--command CMD]`, started by the host with `docker exec -i
// [-t]`, so it already leads its own session (and owns the container
// pty under -t). It becomes a child subreaper, publishes <ID>.pid, runs
// the login shell (or `shell -c CMD`) in its own process group (the
// terminal's foreground group under a pty), forwards signals to that
// group, and exits with the command's status (128+N when killed by
// signal N).
//
// A SIGHUP (from --sshd-hangup) marks a hangup: after forwarding it the
// helper waits up to the grace period for its descendants to go, then
// writes the survivors to <ID>.detached and exits even if the command
// ignored the signal. After a normal exit, descendants still alive are
// listed on stderr.
func SessionMain(cfg Config, args []string) int {
	errw := cfg.stderr()
	spec, err := ParseSessionArgs(args)
	if err != nil {
		fmt.Fprintf(errw, "agentbox-exec: %v\n", err)
		return 90
	}
	if err := unix.Prctl(unix.PR_SET_CHILD_SUBREAPER, 1, 0, 0, 0); err != nil {
		fmt.Fprintf(errw, "agentbox: cannot become subreaper: %v\n", err)
	}
	self := os.Getpid()
	pidPath := filepath.Join(cfg.Dir, spec.ID+".pid")
	if err := writeFileAtomic(pidPath, []byte(strconv.Itoa(self)+"\n")); err != nil {
		fmt.Fprintf(errw, "agentbox-exec: cannot publish pid file: %v\n", err)
		return 90
	}
	defer func() { _ = os.Remove(pidPath) }()

	// Catch (never ignore: ignored dispositions are inherited across
	// exec) the signals we forward. SIGPIPE is caught so a write to a
	// closed stream after a disconnect does not kill us.
	sigCh := make(chan os.Signal, 8)
	signal.Notify(sigCh, syscall.SIGHUP, syscall.SIGINT, syscall.SIGTERM, syscall.SIGQUIT,
		syscall.SIGUSR1, syscall.SIGUSR2, syscall.SIGALRM, syscall.SIGPIPE)

	u := lookupUser()
	tty := ""
	ctty := isCtty(0)
	if ctty {
		tty, _ = os.Readlink("/proc/self/fd/0")
	}
	shell := u.shell
	argv := []string{filepath.Base(shell)}
	switch {
	case spec.Command != nil:
		argv = append(argv, "-c", *spec.Command)
	case ctty:
		argv[0] = "-" + argv[0] // interactive login shell, as sshd does
	}
	cmd := exec.Command(shell)
	cmd.Args = argv
	cmd.Env = buildEnv(cfg.Env, u, spec, tty)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if ctty {
		// Same as the wrapper (session-execution.md §4): the command's
		// group must own the terminal or it stops on SIGTTIN/SIGTTOU.
		cmd.SysProcAttr.Foreground = true
		cmd.SysProcAttr.Ctty = 0
	}
	if err := cmd.Start(); err != nil {
		fmt.Fprintf(errw, "agentbox: %v\n", err)
		return 127
	}
	pid := cmd.Process.Pid
	_ = writeFileAtomic(pidPath, []byte(strconv.Itoa(self)+" "+strconv.Itoa(pid)+"\n"))

	// Own every wait: orphans reparented to us are reaped as they exit
	// so they do not show up as zombies in the report.
	statusCh := make(chan syscall.WaitStatus, 1)
	go func() {
		for {
			var ws syscall.WaitStatus
			wpid, err := syscall.Wait4(-1, &ws, 0, nil)
			if err == syscall.EINTR {
				continue
			}
			if err != nil {
				// ECHILD: nothing left to wait for.
				statusCh <- syscall.WaitStatus(0xff << 8)
				return
			}
			if wpid == pid {
				statusCh <- ws
				return
			}
		}
	}()

	var hupAt time.Time
	var hupTimer <-chan time.Time
	var status syscall.WaitStatus
	exited := false
	for !exited {
		select {
		case s := <-sigCh:
			sc, ok := s.(syscall.Signal)
			if !ok || sc == syscall.SIGPIPE {
				continue
			}
			_ = syscall.Kill(-pid, sc)
			if sc == syscall.SIGHUP && hupAt.IsZero() {
				hupAt = time.Now()
				hupTimer = time.After(cfg.grace())
			}
		case status = <-statusCh:
			exited = true
		case <-hupTimer:
			// The command ignored the hangup: leave it running.
			exited = true
			status = syscall.WaitStatus(129 << 8)
		}
	}

	var procs []procStat
	if !hupAt.IsZero() {
		deadline := hupAt.Add(cfg.grace())
		for {
			reapZombies()
			procs = liveDescendants(self)
			if len(procs) == 0 || time.Now().After(deadline) {
				break
			}
			time.Sleep(50 * time.Millisecond)
		}
		list := make([]DetachedProcess, 0, len(procs))
		for _, p := range procs {
			list = append(list, DetachedProcess{PID: p.pid, Cmd: cmdline(p.pid)})
		}
		writeDetached(filepath.Join(cfg.Dir, spec.ID+DetachedSuffix), list)
	} else {
		reapZombies()
		procs = liveDescendants(self)
		if len(procs) > 0 {
			// Let a just-forked `setsid cmd &` finish exec so the
			// report shows its final command line (and short-lived
			// ones vanish).
			time.Sleep(100 * time.Millisecond)
			reapZombies()
			procs = liveDescendants(self)
		}
	}
	reportDetached(errw, procs)

	switch {
	case status.Exited():
		return status.ExitStatus()
	case status.Signaled():
		return 128 + int(status.Signal())
	}
	return 255
}

func reportDetached(w io.Writer, procs []procStat) {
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

func writeFileAtomic(path string, data []byte) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

func writeDetached(path string, list []DetachedProcess) {
	if list == nil {
		list = []DetachedProcess{}
	}
	b, _ := json.Marshal(list)
	_ = writeFileAtomic(path, append(b, '\n'))
}

// sessionPIDs reads <sid>.pid: helper pid and, once started, command pid.
func sessionPIDs(path string) (helper, command int, ok bool) {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0, 0, false
	}
	f := strings.Fields(string(b))
	if len(f) == 0 {
		return 0, 0, false
	}
	helper, err = strconv.Atoi(f[0])
	if err != nil || helper <= 1 {
		return 0, 0, false
	}
	if len(f) > 1 {
		if c, err := strconv.Atoi(f[1]); err == nil && c > 1 {
			command = c
		}
	}
	return helper, command, true
}

// sessionFiles lists the session IDs of execID with a file ending in
// suffix in dir.
func sessionFiles(dir, execID, suffix string) []string {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	prefix := sessionPrefix(execID)
	var out []string
	for _, e := range ents {
		name := e.Name()
		id, ok := strings.CutSuffix(name, suffix)
		if !ok || !strings.HasPrefix(id, prefix) || !e.Type().IsRegular() {
			continue
		}
		if n := strings.TrimPrefix(id, prefix); n == "" || strings.Trim(n, "0123456789") != "" {
			continue
		}
		out = append(out, id)
	}
	sort.Strings(out)
	return out
}

// HasSessions reports whether execID has session helpers registered in
// dir (used by --kill to run the hangup sequence instead).
func HasSessions(dir, execID string) bool {
	return len(sessionFiles(dir, execID, ".pid")) > 0
}

// HangupMain is `agentbox-exec --sshd-hangup EXEC-ID [SID...]`. It sends
// SIGHUP to the named session helpers (all of EXEC-ID's without SIDs)
// and waits for them to finish their hangup sequence. Without SIDs it
// then merges every <sid>.detached of EXEC-ID into <EXEC-ID>.detached
// (written even when empty: `agentbox remote disconnect` waits for it) and
// prints one line per detached process.
func HangupMain(cfg Config, execID string, sids []string, out io.Writer) int {
	errw := cfg.stderr()
	if !ValidID(execID) {
		fmt.Fprintf(errw, "agentbox-exec: invalid exec-id %q\n", execID)
		return 90
	}
	all := len(sids) == 0
	if all {
		sids = sessionFiles(cfg.Dir, execID, ".pid")
	}
	var helpers []int
	for _, sid := range sids {
		if !ValidID(sid) || !strings.HasPrefix(sid, sessionPrefix(execID)) {
			fmt.Fprintf(errw, "agentbox-exec: invalid session id %q\n", sid)
			return 90
		}
		path := filepath.Join(cfg.Dir, sid+".pid")
		h, _, ok := sessionPIDs(path)
		if !ok || !isSessionHelper(h) {
			if _, err := os.Stat(path); err == nil {
				_ = os.Remove(path) // stale: the helper is gone
			}
			continue
		}
		if err := syscall.Kill(h, syscall.SIGHUP); err == nil {
			helpers = append(helpers, h)
		}
	}
	// The helpers give their sessions the grace period; allow for the
	// report on top.
	deadline := time.Now().Add(cfg.grace() + 2*time.Second)
	for time.Now().Before(deadline) {
		running := false
		for _, h := range helpers {
			if isSessionHelper(h) {
				running = true
				break
			}
		}
		if !running {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !all {
		return 0
	}
	list := []DetachedProcess{}
	for _, sid := range sessionFiles(cfg.Dir, execID, DetachedSuffix) {
		path := filepath.Join(cfg.Dir, sid+DetachedSuffix)
		b, err := os.ReadFile(path)
		if err == nil {
			var l []DetachedProcess
			if json.Unmarshal(b, &l) == nil {
				list = append(list, l...)
			}
		}
		_ = os.Remove(path)
	}
	sort.Slice(list, func(i, j int) bool { return list[i].PID < list[j].PID })
	writeDetached(filepath.Join(cfg.Dir, execID+DetachedSuffix), list)
	for _, p := range list {
		fmt.Fprintf(out, "agentbox: detached process left running after disconnect: pid %d %s\n", p.PID, p.Cmd)
	}
	return 0
}

// SignalMain is `agentbox-exec --sshd-signal SID NAME`: it delivers an
// SSH signal request to the session's command group.
func SignalMain(cfg Config, sid, name string) int {
	errw := cfg.stderr()
	sig, ok := signalByName(name)
	if !ValidID(sid) || !ok {
		fmt.Fprintf(errw, "agentbox-exec: usage: %s SID SIGNAL\n", SignalFlag)
		return 90
	}
	h, c, ok := sessionPIDs(filepath.Join(cfg.Dir, sid+".pid"))
	if !ok || c == 0 || !isSessionHelper(h) {
		fmt.Fprintf(errw, "agentbox-exec: no running session %s\n", sid)
		return 1
	}
	if err := syscall.Kill(-c, sig); err != nil {
		fmt.Fprintf(errw, "agentbox-exec: %v\n", err)
		return 1
	}
	return 0
}

// SFTPMain is `agentbox-exec --sftp-server`: the sftp subsystem on
// stdin/stdout. Relative paths resolve from the working directory (the
// workspace root `docker exec -w` sets), the same place exec sessions
// start, so `scp f gpu:` and `ssh gpu ls` agree; HOME is the fallback.
func SFTPMain(stdin io.Reader, stdout io.Writer) int {
	dir, _ := os.Getwd()
	if dir == "" {
		dir = lookupUser().home
	}
	stream := struct {
		io.Reader
		io.Writer
		io.Closer
	}{stdin, stdout, io.NopCloser(nil)}
	srv, err := sftp.NewServer(stream, sftp.WithServerWorkingDirectory(dir))
	if err != nil {
		fmt.Fprintf(os.Stderr, "agentbox-exec: sftp: %v\n", err)
		return 1
	}
	if err := srv.Serve(); err != nil && err != io.EOF {
		fmt.Fprintf(os.Stderr, "agentbox-exec: sftp: %v\n", err)
		return 1
	}
	return 0
}
