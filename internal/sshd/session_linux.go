//go:build linux

package sshd

import (
	"bufio"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
)

// drainIdle bounds how long output is still read after the session
// helper exited: detached processes may keep the pipe or pty open
// forever, so the channel closes once output has been idle this long.
const drainIdle = 200 * time.Millisecond

type session struct {
	s  *server
	ch ssh.Channel

	mu       sync.Mutex
	env      [][2]string
	term     string
	master   *os.File
	slave    *os.File
	ttyName  string
	agent    bool
	x11      *x11Req
	started  bool
	helper   *os.Process
	cpid     int
	pidKnown chan struct{}
	done     chan struct{} // closed when the helper has exited
	cleanups []func()
}

func (ss *session) addCleanup(f func()) {
	ss.mu.Lock()
	ss.cleanups = append(ss.cleanups, f)
	ss.mu.Unlock()
}

func (ss *session) runCleanups() {
	ss.mu.Lock()
	fs := ss.cleanups
	ss.cleanups = nil
	ss.mu.Unlock()
	for i := len(fs) - 1; i >= 0; i-- {
		fs[i]()
	}
}

func (ss *session) serve(reqs <-chan *ssh.Request) {
	for req := range reqs {
		ok := false
		var after func()
		switch req.Type {
		case "env":
			var p struct{ Name, Value string }
			if ssh.Unmarshal(req.Payload, &p) == nil && p.Name != "" && !strings.ContainsAny(p.Name, "=\x00") {
				ss.mu.Lock()
				ss.env = append(ss.env, [2]string{p.Name, p.Value})
				ss.mu.Unlock()
				ok = true
			}
		case "pty-req":
			var p struct {
				Term                      string
				Cols, Rows, Width, Height uint32
				Modes                     string
			}
			if ssh.Unmarshal(req.Payload, &p) == nil {
				ok = ss.allocPTY(p.Term, p.Cols, p.Rows, p.Width, p.Height)
			}
		case "window-change":
			var p struct{ Cols, Rows, Width, Height uint32 }
			if ssh.Unmarshal(req.Payload, &p) == nil {
				ss.mu.Lock()
				if ss.master != nil {
					setWinsize(ss.master, p.Cols, p.Rows, p.Width, p.Height)
				}
				ss.mu.Unlock()
				ok = true
			}
		case "auth-agent-req@openssh.com":
			ss.mu.Lock()
			ss.agent = true
			ss.mu.Unlock()
			ok = true
		case "x11-req":
			var p x11Req
			if ssh.Unmarshal(req.Payload, &p) == nil {
				ss.mu.Lock()
				ss.x11 = &p
				ss.mu.Unlock()
				ok = true
			}
		case "shell":
			ok, after = ss.start("", false)
		case "exec":
			var p struct{ Command string }
			if ssh.Unmarshal(req.Payload, &p) == nil {
				ok, after = ss.start(p.Command, true)
			}
		case "subsystem":
			var p struct{ Name string }
			if ssh.Unmarshal(req.Payload, &p) == nil && p.Name == "sftp" {
				ok, after = ss.startSFTP()
			}
		case "signal":
			var p struct{ Name string }
			if ssh.Unmarshal(req.Payload, &p) == nil {
				if sig, found := signalByName(p.Name); found {
					ss.signal(sig)
					ok = true
				}
			}
		}
		if req.WantReply {
			_ = req.Reply(ok, nil)
		}
		if after != nil {
			go after()
		}
	}
	// The peer closed the channel (or the connection is gone).
	ss.mu.Lock()
	started := ss.started
	ss.mu.Unlock()
	if started {
		ss.hangup()
	} else {
		ss.closePTY()
		ss.runCleanups()
		_ = ss.ch.Close()
	}
}

func (ss *session) allocPTY(term string, cols, rows, width, height uint32) bool {
	ss.mu.Lock()
	defer ss.mu.Unlock()
	if ss.master != nil || ss.started {
		return false
	}
	m, s, name, err := openPTY()
	if err != nil {
		ss.s.logf("sshd: pty: %v", err)
		return false
	}
	setWinsize(m, cols, rows, width, height)
	ss.master, ss.slave, ss.ttyName, ss.term = m, s, name, term
	return true
}

func (ss *session) closePTY() {
	ss.mu.Lock()
	defer ss.mu.Unlock()
	if ss.slave != nil {
		_ = ss.slave.Close()
		ss.slave = nil
	}
	if ss.master != nil {
		_ = ss.master.Close()
	}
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
		k, v, ok := strings.Cut(kv, "=")
		if ok {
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
// AGENTBOX_EXEC_ID is dropped: it names sshd-stdio's own exec;
// SSH_AUTH_SOCK of the transport process is meaningless here.
func (ss *session) buildEnv(u userInfo) *envList {
	e := newEnvList(ss.s.opts.Env)
	e.unset("AGENTBOX_EXEC_ID")
	e.unset("SSH_AUTH_SOCK") // set below only with agent forwarding
	e.set("USER", u.name)
	e.set("LOGNAME", u.name)
	e.set("HOME", u.home)
	e.set("SHELL", u.shell)
	for _, kv := range ss.env {
		e.set(kv[0], kv[1])
	}
	e.set("SSH_CLIENT", "127.0.0.1 0 22")
	e.set("SSH_CONNECTION", "127.0.0.1 0 127.0.0.1 22")
	e.unset("SSH_TTY")
	if ss.master != nil {
		e.set("SSH_TTY", ss.ttyName)
		if ss.term != "" {
			e.set("TERM", ss.term)
		}
	}
	return e
}

// start launches the session helper for a shell (cmd == "", isExec
// false) or exec request. The returned func runs after the reply.
func (ss *session) start(command string, isExec bool) (bool, func()) {
	ss.mu.Lock()
	defer ss.mu.Unlock()
	if ss.started || len(ss.s.opts.SessionHelper) == 0 {
		return false, nil
	}
	ss.started = true
	u := lookupUser()
	env := ss.buildEnv(u)

	if wantAgent, x11 := ss.agent, ss.x11; wantAgent || x11 != nil {
		dir, err := os.MkdirTemp("", "agentbox-ssh-")
		if err != nil {
			ss.s.logf("sshd: temp dir: %v", err)
		} else {
			ss.cleanups = append(ss.cleanups, func() { _ = os.RemoveAll(dir) })
			// The listeners register their own cleanups.
			ss.mu.Unlock()
			if wantAgent {
				if sock, err := ss.startAgentListener(dir); err != nil {
					ss.s.logf("sshd: agent forwarding: %v", err)
				} else {
					env.set("SSH_AUTH_SOCK", sock)
				}
			}
			if x11 != nil {
				if display, xa, err := ss.startX11(dir, *x11); err != nil {
					ss.s.logf("sshd: x11 forwarding: %v", err)
				} else {
					env.set("DISPLAY", display)
					env.set("XAUTHORITY", xa)
				}
			}
			ss.mu.Lock()
		}
	}

	pty := ss.master != nil
	shell := u.shell
	argv0 := filepath.Base(shell)
	var args []string
	switch {
	case isExec:
		args = []string{"-c", command}
	case pty:
		argv0 = "-" + argv0 // interactive login shell, as sshd does
	}
	argv := append(append([]string{}, ss.s.opts.SessionHelper...), shell, argv0)
	argv = append(argv, args...)

	pidR, pidW, err := os.Pipe()
	if err != nil {
		ss.s.logf("sshd: pipe: %v", err)
		return false, nil
	}
	var stdinW, stdoutR, stderrR *os.File
	var childEnds []*os.File
	var files []*os.File
	if pty {
		files = []*os.File{ss.slave, ss.slave, ss.slave, pidW}
		childEnds = []*os.File{ss.slave, pidW}
	} else {
		inR, inW, err1 := os.Pipe()
		outR, outW, err2 := os.Pipe()
		errR, errW, err3 := os.Pipe()
		if err1 != nil || err2 != nil || err3 != nil {
			for _, f := range []*os.File{pidR, pidW, inR, inW, outR, outW, errR, errW} {
				if f != nil {
					_ = f.Close()
				}
			}
			ss.s.logf("sshd: pipe failed")
			return false, nil
		}
		stdinW, stdoutR, stderrR = inW, outR, errR
		files = []*os.File{inR, outW, errW, pidW}
		childEnds = []*os.File{inR, outW, errW, pidW}
	}
	attr := &os.ProcAttr{
		Dir:   ss.s.opts.Dir,
		Env:   env.list(),
		Files: files,
		Sys:   &syscall.SysProcAttr{Setsid: true, Setctty: pty, Ctty: 0},
	}
	if !ss.s.addSession(ss) {
		for _, f := range append(childEnds, pidR, stdinW, stdoutR, stderrR) {
			if f != nil {
				_ = f.Close()
			}
		}
		return false, nil
	}
	proc, waitCh, err := ss.s.startHelper(argv, attr)
	for _, f := range childEnds {
		_ = f.Close()
	}
	if pty {
		ss.slave = nil
	}
	if err != nil {
		ss.s.logf("sshd: start session: %v", err)
		ss.s.removeSession(ss)
		for _, f := range []*os.File{pidR, stdinW, stdoutR, stderrR} {
			if f != nil {
				_ = f.Close()
			}
		}
		return false, nil
	}
	ss.helper = proc
	ss.pidKnown = make(chan struct{})
	ss.done = make(chan struct{})
	go func() {
		defer close(ss.pidKnown)
		line, _ := bufio.NewReader(pidR).ReadString('\n')
		_ = pidR.Close()
		if pid, err := strconv.Atoi(strings.TrimSpace(line)); err == nil && pid > 1 {
			ss.mu.Lock()
			ss.cpid = pid
			ss.mu.Unlock()
		}
	}()

	master := ss.master
	return true, func() { ss.run(waitCh, master, stdinW, stdoutR, stderrR) }
}

// run pumps the session's stdio, waits for the helper, then sends
// exit-status / exit-signal and closes the channel.
func (ss *session) run(waitCh <-chan syscall.WaitStatus, master, stdinW, stdoutR, stderrR *os.File) {
	var exited atomic.Bool
	var outs []*os.File
	var wg sync.WaitGroup
	drain := func(dst io.Writer, src *os.File) {
		defer wg.Done()
		buf := make([]byte, 32*1024)
		for {
			n, err := src.Read(buf)
			if n > 0 {
				if _, werr := dst.Write(buf[:n]); werr != nil {
					return
				}
			}
			if exited.Load() {
				_ = src.SetReadDeadline(time.Now().Add(drainIdle))
			}
			if err != nil {
				return
			}
		}
	}
	if master != nil {
		outs = []*os.File{master}
		wg.Add(1)
		go drain(ss.ch, master)
		go func() { _, _ = io.Copy(master, ss.ch) }()
	} else {
		outs = []*os.File{stdoutR, stderrR}
		wg.Add(2)
		go drain(ss.ch, stdoutR)
		go drain(ss.ch.Stderr(), stderrR)
		go func() {
			_, _ = io.Copy(stdinW, ss.ch)
			_ = stdinW.Close()
		}()
	}

	ws := <-waitCh
	close(ss.done)
	exited.Store(true)
	for _, f := range outs {
		_ = f.SetReadDeadline(time.Now().Add(drainIdle))
	}
	wg.Wait()

	_ = ss.ch.CloseWrite()
	switch {
	case ws.Exited():
		_, _ = ss.ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{uint32(ws.ExitStatus())}))
	case ws.Signaled():
		name, ok := signalNames[ws.Signal()]
		if !ok {
			name = "KILL"
		}
		_, _ = ss.ch.SendRequest("exit-signal", false, ssh.Marshal(struct {
			Signal     string
			CoreDumped bool
			Msg, Lang  string
		}{name, ws.CoreDump(), "", ""}))
	default:
		_, _ = ss.ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{255}))
	}
	_ = ss.ch.Close()
	for _, f := range outs {
		_ = f.Close()
	}
	if stdinW != nil {
		_ = stdinW.Close()
	}
	ss.runCleanups()
	ss.s.removeSession(ss)
}

// commandPID waits briefly for the helper to report the command pid.
func (ss *session) commandPID() int {
	ss.mu.Lock()
	known := ss.pidKnown
	ss.mu.Unlock()
	if known == nil {
		return 0
	}
	select {
	case <-known:
	case <-time.After(500 * time.Millisecond):
	}
	ss.mu.Lock()
	defer ss.mu.Unlock()
	return ss.cpid
}

func (ss *session) signal(sig syscall.Signal) {
	if pid := ss.commandPID(); pid > 1 && !ss.helperExited() {
		_ = syscall.Kill(-pid, sig)
	}
}

// hangup sends SIGHUP to the command's process group and closes the pty
// master (which hangs up the terminal for the whole session). It returns
// the process group it signalled.
func (ss *session) hangup() int {
	pid := ss.commandPID()
	if pid > 1 && !ss.helperExited() {
		_ = syscall.Kill(-pid, syscall.SIGHUP)
	}
	ss.mu.Lock()
	if ss.master != nil {
		_ = ss.master.Close()
	}
	ss.mu.Unlock()
	return pid
}

func (ss *session) helperPID() int {
	ss.mu.Lock()
	defer ss.mu.Unlock()
	if ss.helper == nil {
		return 0
	}
	return ss.helper.Pid
}

func (ss *session) helperExited() bool {
	ss.mu.Lock()
	done := ss.done
	ss.mu.Unlock()
	if done == nil {
		return true
	}
	select {
	case <-done:
		return true
	default:
		return false
	}
}

// startSFTP serves the sftp subsystem in-process. Relative paths resolve
// from the session directory (the workspace root under ssh-proxy), the
// same place exec sessions start, so `scp f gpu:` and `ssh gpu ls` agree.
func (ss *session) startSFTP() (bool, func()) {
	ss.mu.Lock()
	defer ss.mu.Unlock()
	if ss.started {
		return false, nil
	}
	ss.started = true
	ss.done = make(chan struct{})
	close(ss.done)
	// srv.Close closes its stream; keep the channel open for exit-status.
	stream := struct {
		io.Reader
		io.Writer
		io.Closer
	}{ss.ch, ss.ch, io.NopCloser(nil)}
	dir := ss.s.opts.Dir
	if dir == "" {
		dir, _ = os.Getwd()
	}
	if dir == "" {
		dir = lookupUser().home
	}
	srv, err := sftp.NewServer(stream, sftp.WithServerWorkingDirectory(dir))
	if err != nil {
		return false, nil
	}
	return true, func() {
		err := srv.Serve()
		_ = srv.Close()
		status := uint32(0)
		if err != nil && err != io.EOF {
			status = 1
		}
		_ = ss.ch.CloseWrite()
		_, _ = ss.ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{status}))
		_ = ss.ch.Close()
	}
}
