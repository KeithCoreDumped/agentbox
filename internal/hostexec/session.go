package hostexec

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/KeithCoreDumped/agentbox/internal/sshbridge"
	"github.com/KeithCoreDumped/agentbox/internal/sshd"
)

// StartError is a session start failure shown to the client.
type StartError struct {
	Msg  string
	Code int
}

func (e *StartError) Error() string { return e.Msg }

// ExitCode is the exit status the client sees.
func (e *StartError) ExitCode() int { return e.Code }

type executor struct{ e *Exec }

func (x executor) Start(ctx context.Context, req sshd.Request) (sshd.Process, error) {
	return x.e.start(ctx, req)
}

// Disconnect hangs up the running sessions and closes the forwarding
// clients and listeners of the connection.
func (x executor) Disconnect(running []sshd.Process) { x.e.endAll(running) }

// sessionArgv is the ssh argv for req through the master at sock.
func sessionArgv(d sshbridge.Dest, sock string, req sshd.Request) []string {
	switch {
	case req.Subsystem != "":
		return append(sshbridge.ExecArgv(d, sock, "-T", "-s"), req.Subsystem)
	case req.PTY != nil:
		argv := sshbridge.ExecArgv(d, sock, "-tt")
		if req.Command != "" {
			argv = append(argv, req.Command)
		}
		return argv
	}
	argv := sshbridge.ExecArgv(d, sock, "-T")
	if req.Command != "" {
		argv = append(argv, req.Command)
	}
	return argv
}

// envNames lists the names of env requests, sorted and deduplicated.
func envNames(env [][2]string) string {
	seen := map[string]bool{}
	var names []string
	for _, kv := range env {
		if !seen[kv[0]] {
			seen[kv[0]] = true
			names = append(names, kv[0])
		}
	}
	sort.Strings(names)
	return strings.Join(names, " ")
}

// proc is one session: an ssh client, replaced once when it could not
// reach the master.
type proc struct {
	e   *Exec
	req sshd.Request

	// Without a PTY: stdin and stdout are pipes shared by the attempts,
	// stderr is filtered per attempt into errR. With a PTY: input goes
	// to the current attempt's pty, its output is filtered into outPR.
	inR, inW   *os.File
	outR, outW *os.File
	errR       *io.PipeReader
	errW       *io.PipeWriter
	outPR      *io.PipeReader
	outPW      *io.PipeWriter

	mu     sync.Mutex
	cur    *attempt
	size   sshd.PTY // latest window size under a PTY
	hungup bool

	done       chan struct{}
	status     sshd.ExitStatus
	hangupOnce sync.Once
}

var _ sshd.Process = (*proc)(nil)

// attempt is one ssh client run.
type attempt struct {
	cmd    *exec.Cmd
	master *sshd.Master // PTY
	diag   *os.File     // stderr read end without a PTY
	exited chan struct{}
	err    error
}

func (e *Exec) start(ctx context.Context, req sshd.Request) (sshd.Process, error) {
	if req.Subsystem != "" && req.Subsystem != "sftp" {
		return nil, &StartError{Msg: "agentbox: unsupported subsystem " + req.Subsystem, Code: 1}
	}
	if len(req.Env) > 0 {
		e.logf("not passing environment requests to host %s: %s", e.d, envNames(req.Env))
	}
	p := &proc{e: e, req: req, done: make(chan struct{})}
	if req.PTY != nil {
		p.size = *req.PTY
		p.outPR, p.outPW = io.Pipe()
	} else {
		var err error
		if p.inR, p.inW, err = os.Pipe(); err != nil {
			return nil, err
		}
		if p.outR, p.outW, err = os.Pipe(); err != nil {
			closeFiles(p.inR, p.inW)
			return nil, err
		}
		p.errR, p.errW = io.Pipe()
	}
	sock, since, renewed, err := e.master(ctx)
	var a *attempt
	if err == nil {
		a, err = p.launch(sock)
	}
	if err != nil {
		p.closeAll()
		return nil, &StartError{Msg: fmt.Sprintf("agentbox: cannot reach host %s: %v", e.d, err), Code: 255}
	}
	e.mu.Lock()
	if e.closed {
		e.mu.Unlock()
		p.kill(a)
		p.closeAll()
		return nil, &StartError{Msg: "agentbox: connection closing", Code: 255}
	}
	e.procs[p] = struct{}{}
	e.mu.Unlock()
	go p.run(ctx, a, sock, since, renewed)
	return p, nil
}

// launch starts an ssh client for the session through the master at sock.
func (p *proc) launch(sock string) (*attempt, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.hungup {
		return nil, errors.New("session hung up")
	}
	argv := sessionArgv(p.e.d, sock, p.req)
	cmd := exec.Command(argv[0], argv[1:]...)
	a := &attempt{cmd: cmd, exited: make(chan struct{})}
	if p.req.PTY != nil {
		cmd.Env = ptyEnv(p.req.PTY.Term)
		m, err := sshd.StartPTYCooked(cmd, p.size)
		if err != nil {
			return nil, err
		}
		a.master = m
	} else {
		cmd.Env = os.Environ()
		errR, errW, err := os.Pipe()
		if err != nil {
			return nil, err
		}
		cmd.Stdin, cmd.Stdout, cmd.Stderr = p.inR, p.outW, errW
		// Own process group: a terminal signal to ssh-proxy is not
		// meant for the session clients.
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		err = cmd.Start()
		errW.Close()
		if err != nil {
			errR.Close()
			return nil, err
		}
		a.diag = errR
	}
	go func() {
		a.err = cmd.Wait()
		close(a.exited)
	}()
	p.cur = a
	return a, nil
}

// run drives the session's attempts and ends it.
func (p *proc) run(ctx context.Context, a *attempt, sock string, since time.Time, renewed bool) {
	out := io.Writer(p.errW)
	if p.req.PTY != nil {
		out = p.outPW
	}
	var code int
	for {
		var f muxFilter
		code = p.follow(a, &f, out)
		if !renewed && !p.isHungUp() && p.e.retryable(sock, code, f.held) {
			renewed = true
			var err error
			sock, since, err = p.e.renew(ctx, since)
			if err == nil {
				a, err = p.launch(sock)
			}
			if err == nil {
				continue
			}
			eol := "\n"
			if p.req.PTY != nil {
				eol = "\r\n"
			}
			fmt.Fprintf(out, "agentbox: cannot reach host %s: %v%s", p.e.d, err, eol)
			code = 255
			break
		}
		_, _ = out.Write(f.flush())
		break
	}
	// The last attempt is over: close our copies of the shared pipes so
	// the server sees EOF once the client and the master let go.
	closeFiles(p.inR, p.outW)
	if p.errW != nil {
		p.errW.Close()
	}
	if p.outPW != nil {
		p.outPW.Close()
	}
	p.status = sshd.ExitStatus{Code: code}
	p.e.mu.Lock()
	delete(p.e.procs, p)
	p.e.mu.Unlock()
	close(p.done)
}

// follow copies an attempt's diagnostics (the whole output under a PTY)
// through f into out until the client has exited and the output is
// drained, and returns the client's exit code.
func (p *proc) follow(a *attempt, f *muxFilter, out io.Writer) int {
	src := io.Reader(a.diag)
	if a.master != nil {
		src = a.master
	}
	copied := make(chan struct{})
	go func() {
		defer close(copied)
		buf := make([]byte, 32<<10)
		for {
			n, err := src.Read(buf)
			if n > 0 {
				if b := f.feed(buf[:n]); len(b) > 0 {
					if _, werr := out.Write(b); werr != nil {
						return
					}
				}
			}
			if err != nil {
				return
			}
		}
	}()
	<-a.exited
	// The master holds the client's descriptors until it has closed
	// the session; after that the output must end soon. After a hangup
	// nobody reads it, and the master keeps a session without a PTY
	// (and the descriptors) until the remote command ends.
	if !p.isHungUp() {
		select {
		case <-copied:
		case <-time.After(clientExitWait):
		}
	}
	if a.master != nil {
		_ = a.master.Close()
	} else {
		_ = a.diag.Close()
	}
	<-copied
	return exitCode(a.err)
}

// exitCode maps an ssh client's end to the session's exit status.
func exitCode(err error) int {
	if err == nil {
		return 0
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		if ws, ok := ee.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
			return 128 + int(ws.Signal())
		}
		if c := ee.ExitCode(); c >= 0 {
			return c
		}
	}
	return 255
}

func (p *proc) isHungUp() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.hungup
}

func (p *proc) Stdin() io.WriteCloser {
	if p.req.PTY != nil {
		return ptyInput{p}
	}
	return p.inW
}

func (p *proc) Stdout() io.Reader {
	if p.req.PTY != nil {
		return p.outPR
	}
	return p.outR
}

func (p *proc) Stderr() io.Reader {
	if p.req.PTY != nil {
		return nil
	}
	return p.errR
}

func (p *proc) Wait() sshd.ExitStatus {
	<-p.done
	return p.status
}

func (p *proc) exited() bool {
	select {
	case <-p.done:
		return true
	default:
		return false
	}
}

// ptyInput writes to the current attempt's pty; Close is a no-op, as
// under any PTY.
type ptyInput struct{ p *proc }

func (w ptyInput) Write(b []byte) (int, error) {
	w.p.mu.Lock()
	a := w.p.cur
	w.p.mu.Unlock()
	if a == nil || a.master == nil {
		return 0, errors.New("no pty")
	}
	return a.master.Write(b)
}

func (ptyInput) Close() error { return nil }

func (p *proc) Resize(cols, rows, width, height uint32) error {
	if p.req.PTY == nil {
		return errors.New("no pty")
	}
	p.mu.Lock()
	p.size.Cols, p.size.Rows, p.size.Width, p.size.Height = cols, rows, width, height
	a := p.cur
	p.mu.Unlock()
	if a == nil {
		return nil
	}
	return a.master.Resize(cols, rows, width, height)
}

// Signal is not supported: OpenSSH's client has no way to send one.
func (p *proc) Signal(string) error {
	return errors.New("signals are not supported for host sessions")
}

// Hangup ends the ssh client: SIGHUP (its stdin closed without a PTY),
// SIGKILL after clientExitWait. The master then closes the remote
// session as on any client disconnect. Output not yet read by the
// server is discarded.
func (p *proc) Hangup() {
	p.hangupOnce.Do(func() {
		p.mu.Lock()
		p.hungup = true
		a := p.cur
		p.mu.Unlock()
		// The server stops reading after a hangup: unblock our copies
		// and its reads, which would otherwise wait for the master to
		// let go of the session's descriptors.
		closeFiles(p.outR)
		if p.outPR != nil {
			p.outPR.Close()
		}
		if p.errR != nil {
			p.errR.Close()
		}
		if p.exited() {
			return
		}
		if p.inW != nil {
			p.inW.Close()
		}
		if a != nil {
			_ = a.cmd.Process.Signal(syscall.SIGHUP)
		}
		select {
		case <-p.done:
			return
		case <-time.After(clientExitWait):
		}
		p.mu.Lock()
		a = p.cur
		p.mu.Unlock()
		p.kill(a)
		<-p.done
	})
}

func (p *proc) kill(a *attempt) {
	if a != nil && a.cmd.Process != nil {
		_ = a.cmd.Process.Kill()
	}
}

// closeAll releases the pipes of a session that never ran.
func (p *proc) closeAll() {
	closeFiles(p.inR, p.inW, p.outR, p.outW)
	if p.errR != nil {
		p.errR.Close()
		p.errW.Close()
	}
	if p.outPR != nil {
		p.outPR.Close()
		p.outPW.Close()
	}
}

func closeFiles(fs ...*os.File) {
	for _, f := range fs {
		if f != nil {
			_ = f.Close()
		}
	}
}
