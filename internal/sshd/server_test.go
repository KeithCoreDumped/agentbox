//go:build darwin || linux

package sshd

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/sys/unix"
)

// localExec runs session programs as local `sh -c` processes: the
// protocol handling is tested without Docker.
type localExec struct {
	mu           sync.Mutex
	starts       []Request
	disconnected []Process
	disconnects  int
	hangups      int
	failWith     error
}

type localProc struct {
	e      *localExec
	cmd    *exec.Cmd
	master *Master
	stdin  io.WriteCloser
	stdout io.Reader
	stderr io.Reader
	done   chan struct{}
	status ExitStatus
}

func (e *localExec) Start(_ context.Context, r Request) (Process, error) {
	e.mu.Lock()
	e.starts = append(e.starts, r)
	fail := e.failWith
	e.mu.Unlock()
	if fail != nil {
		return nil, fail
	}
	script := r.Command
	switch {
	case r.Subsystem != "":
		return nil, errors.New("no subsystem here")
	case r.Shell():
		script = "exec sh -i"
	}
	cmd := exec.Command("/bin/sh", "-c", script)
	cmd.Env = os.Environ()
	for _, kv := range r.Env {
		cmd.Env = append(cmd.Env, kv[0]+"="+kv[1])
	}
	p := &localProc{e: e, cmd: cmd, done: make(chan struct{})}
	if r.PTY != nil {
		cmd.Env = append(cmd.Env, "TERM="+r.PTY.Term)
		m, err := StartPTY(cmd, *r.PTY)
		if err != nil {
			return nil, err
		}
		p.master, p.stdin, p.stdout = m, nopCloser{m}, m
	} else {
		inR, inW, _ := os.Pipe()
		outR, outW, _ := os.Pipe()
		errR, errW, _ := os.Pipe()
		cmd.Stdin, cmd.Stdout, cmd.Stderr = inR, outW, errW
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		if err := cmd.Start(); err != nil {
			return nil, err
		}
		_ = inR.Close()
		_ = outW.Close()
		_ = errW.Close()
		p.stdin, p.stdout, p.stderr = inW, outR, errR
	}
	go func() {
		err := cmd.Wait()
		var ee *exec.ExitError
		switch {
		case err == nil:
		case errors.As(err, &ee):
			if ws, ok := ee.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
				p.status = ExitStatus{Signal: strings.TrimPrefix(unix.SignalName(ws.Signal()), "SIG")}
			} else {
				p.status = ExitStatus{Code: ee.ExitCode()}
			}
		default:
			p.status = ExitStatus{Code: 255}
		}
		close(p.done)
	}()
	return p, nil
}

func (e *localExec) Disconnect(running []Process) {
	e.mu.Lock()
	e.disconnects++
	e.disconnected = append(e.disconnected, running...)
	e.mu.Unlock()
	for _, p := range running {
		_ = p.Signal("HUP")
	}
}

type nopCloser struct{ io.Writer }

func (nopCloser) Close() error { return nil }

func (p *localProc) Stdin() io.WriteCloser { return p.stdin }
func (p *localProc) Stdout() io.Reader     { return p.stdout }
func (p *localProc) Stderr() io.Reader     { return p.stderr }
func (p *localProc) Wait() ExitStatus      { <-p.done; return p.status }
func (p *localProc) Resize(c, r, w, h uint32) error {
	if p.master == nil {
		return errors.New("no pty")
	}
	return p.master.Resize(c, r, w, h)
}
func (p *localProc) Signal(name string) error {
	sig := unix.SignalNum("SIG" + name)
	if sig == 0 {
		return fmt.Errorf("unknown signal %s", name)
	}
	return syscall.Kill(-p.cmd.Process.Pid, sig)
}
func (p *localProc) Hangup() {
	p.e.mu.Lock()
	p.e.hangups++
	p.e.mu.Unlock()
	_ = p.Signal("HUP")
}

// localForwarder dials and listens on the host.
type localForwarder struct{}

func (localForwarder) Dial(ctx context.Context, host string, port uint32) (net.Conn, error) {
	var d net.Dialer
	return d.DialContext(ctx, "tcp", net.JoinHostPort(host, strconv.Itoa(int(port))))
}

func (localForwarder) Listen(_ context.Context, host string, port uint32) (net.Listener, error) {
	return net.Listen("tcp", net.JoinHostPort(host, strconv.Itoa(int(port))))
}

func clientConfig() *ssh.ClientConfig {
	return &ssh.ClientConfig{User: "agent", HostKeyCallback: ssh.InsecureIgnoreHostKey(), Timeout: 10 * time.Second}
}

type testServer struct {
	client *ssh.Client
	cancel context.CancelFunc
	served chan struct{}
}

// newServer serves one connection over a socketpair (net.Pipe is
// unbuffered and deadlocks the simultaneous SSH version exchange).
func newServer(t *testing.T, e Executor, f Forwarder) *testServer {
	t.Helper()
	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM, 0)
	if err != nil {
		t.Fatal(err)
	}
	mk := func(fd int) net.Conn {
		unix.CloseOnExec(fd)
		f := os.NewFile(uintptr(fd), "sp")
		c, err := net.FileConn(f)
		_ = f.Close()
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	sc, cc := mk(fds[0]), mk(fds[1])
	ctx, cancel := context.WithCancel(context.Background())
	ts := &testServer{cancel: cancel, served: make(chan struct{})}
	go func() {
		defer close(ts.served)
		_ = Serve(ctx, sc, Options{Executor: e, Forwarder: f, Log: testLog{t}})
	}()
	conn, chans, reqs, err := ssh.NewClientConn(cc, "x", clientConfig())
	if err != nil {
		t.Fatal(err)
	}
	ts.client = ssh.NewClient(conn, chans, reqs)
	t.Cleanup(func() {
		_ = ts.client.Close()
		cancel()
		<-ts.served
	})
	return ts
}

type testLog struct{ t *testing.T }

func (l testLog) Write(p []byte) (int, error) {
	l.t.Log(strings.TrimSpace(string(p)))
	return len(p), nil
}

func run(t *testing.T, c *ssh.Client, cmd string, stdin string) (string, string, error) {
	t.Helper()
	s, err := c.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var out, errb bytes.Buffer
	s.Stdout, s.Stderr = &out, &errb
	if stdin != "" {
		s.Stdin = strings.NewReader(stdin)
	}
	err = s.Run(cmd)
	return out.String(), errb.String(), err
}

func exitError(err error) *ssh.ExitError {
	var ee *ssh.ExitError
	if errors.As(err, &ee) {
		return ee
	}
	return nil
}

func TestExecExitStatus(t *testing.T) {
	c := newServer(t, &localExec{}, nil).client
	out, errOut, err := run(t, c, "echo hello; echo oops >&2; exit 7", "")
	if out != "hello\n" || errOut != "oops\n" {
		t.Fatalf("stdout %q stderr %q", out, errOut)
	}
	if ee := exitError(err); ee == nil || ee.ExitStatus() != 7 {
		t.Fatalf("err %v, want exit 7", err)
	}
	if _, _, err := run(t, c, "true", ""); err != nil {
		t.Fatalf("true: %v", err)
	}
}

func TestExecSignal(t *testing.T) {
	c := newServer(t, &localExec{}, nil).client
	_, _, err := run(t, c, "kill -TERM $$", "")
	if ee := exitError(err); ee == nil || ee.Signal() != "TERM" {
		t.Fatalf("err %v, want signal TERM", err)
	}
}

func TestStdinPipe(t *testing.T) {
	c := newServer(t, &localExec{}, nil).client
	in := strings.Repeat("0123456789abcdef", 64*1024) // 1 MiB
	out, _, err := run(t, c, "cat", in)
	if err != nil || out != in {
		t.Fatalf("cat: err %v, len %d want %d", err, len(out), len(in))
	}
}

func TestEnvRequests(t *testing.T) {
	e := &localExec{}
	c := newServer(t, e, nil).client
	s, err := c.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.Setenv("FOO_TEST", "bar baz"); err != nil {
		t.Fatal(err)
	}
	out, err := s.Output(`printf '%s' "$FOO_TEST"`)
	if err != nil || string(out) != "bar baz" {
		t.Fatalf("got %q %v", out, err)
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if len(e.starts) != 1 || len(e.starts[0].Env) != 1 || e.starts[0].Env[0] != [2]string{"FOO_TEST", "bar baz"} || e.starts[0].PTY != nil {
		t.Fatalf("request %+v", e.starts)
	}
}

func TestStartErrorOnStderr(t *testing.T) {
	e := &localExec{failWith: exitCodeErr{"agentbox: target has no /bin/sh", 127}}
	c := newServer(t, e, nil).client
	_, errOut, err := run(t, c, "true", "")
	if ee := exitError(err); ee == nil || ee.ExitStatus() != 127 {
		t.Fatalf("err %v, want exit 127", err)
	}
	if errOut != "agentbox: target has no /bin/sh\n" {
		t.Fatalf("stderr %q", errOut)
	}
}

type exitCodeErr struct {
	msg  string
	code int
}

func (e exitCodeErr) Error() string { return e.msg }
func (e exitCodeErr) ExitCode() int { return e.code }

func TestSubsystemRequest(t *testing.T) {
	e := &localExec{}
	c := newServer(t, e, nil).client
	s, err := c.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ep, _ := s.StderrPipe()
	if err := s.RequestSubsystem("sftp"); err != nil {
		t.Fatal(err)
	}
	errb, _ := io.ReadAll(ep)
	e.mu.Lock()
	defer e.mu.Unlock()
	if len(e.starts) != 1 || e.starts[0].Subsystem != "sftp" || !strings.Contains(string(errb), "no subsystem") {
		t.Fatalf("starts %+v stderr %q", e.starts, errb)
	}
	if err := func() error {
		s2, _ := c.NewSession()
		defer s2.Close()
		return s2.RequestSubsystem("other")
	}(); err == nil {
		t.Fatal("unknown subsystem accepted")
	}
}

func TestPTY(t *testing.T) {
	c := newServer(t, &localExec{}, nil).client
	s, err := c.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.RequestPty("xterm-test", 30, 100, ssh.TerminalModes{}); err != nil {
		t.Fatal(err)
	}
	out, err := s.Output(`echo "pty:$TERM|$(stty size)"`)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(out), "pty:xterm-test|30 100") {
		t.Fatalf("output %q", out)
	}
}

func TestPTYShellWindowChange(t *testing.T) {
	c := newServer(t, &localExec{}, nil).client
	s, err := c.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.RequestPty("xterm", 24, 80, ssh.TerminalModes{}); err != nil {
		t.Fatal(err)
	}
	pr, pw := io.Pipe()
	s.Stdout = pw
	in, _ := s.StdinPipe()
	if err := s.Shell(); err != nil {
		t.Fatal(err)
	}
	lines := bufio.NewReader(pr)
	waitFor := func(want string) {
		t.Helper()
		got := make(chan error, 1)
		go func() {
			var seen strings.Builder
			for {
				l, err := lines.ReadString('\n')
				seen.WriteString(l)
				if strings.Contains(l, want) && !strings.Contains(l, "echo") {
					got <- nil
					return
				}
				if err != nil {
					got <- fmt.Errorf("%v; seen %q", err, seen.String())
					return
				}
			}
		}()
		select {
		case err := <-got:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("timeout waiting for %q", want)
		}
	}
	_, _ = in.Write([]byte("stty size; echo m1-$((40+2))\n"))
	waitFor("m1-42")
	if err := s.WindowChange(50, 132); err != nil {
		t.Fatal(err)
	}
	_, _ = in.Write([]byte("echo size-$(stty size | tr ' ' x); exit 3\n"))
	waitFor("size-50x132")
	go func() { _, _ = io.Copy(io.Discard, pr) }()
	err = s.Wait()
	_ = pw.Close()
	if ee := exitError(err); ee == nil || ee.ExitStatus() != 3 {
		t.Fatalf("err %v, want exit 3", err)
	}
}

func echoListener(t *testing.T) net.Listener {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() { _, _ = io.Copy(c, c); _ = c.Close() }()
		}
	}()
	return l
}

func roundTrip(t *testing.T, c net.Conn, msg string) {
	t.Helper()
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := c.Write([]byte(msg)); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, len(msg))
	if _, err := io.ReadFull(c, buf); err != nil || string(buf) != msg {
		t.Fatalf("echo %q %v", buf, err)
	}
}

func TestDirectTCPIP(t *testing.T) {
	l := echoListener(t)
	c := newServer(t, &localExec{}, localForwarder{}).client
	conn, err := c.Dial("tcp", l.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	roundTrip(t, conn, "via -L")
	if _, err := c.Dial("tcp", "127.0.0.1:1"); err == nil {
		t.Fatal("dial to closed port succeeded")
	}
}

func TestTCPIPForward(t *testing.T) {
	c := newServer(t, &localExec{}, localForwarder{}).client
	rl, err := c.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := rl.Addr().(*net.TCPAddr).Port
	if port == 0 {
		t.Fatal("no allocated port")
	}
	go func() {
		for {
			c, err := rl.Accept()
			if err != nil {
				return
			}
			go func() { _, _ = io.Copy(c, c); _ = c.Close() }()
		}
	}()
	conn, err := net.Dial("tcp", "127.0.0.1:"+strconv.Itoa(port))
	if err != nil {
		t.Fatal(err)
	}
	roundTrip(t, conn, "via -R")
	_ = conn.Close()
	if err := rl.Close(); err != nil { // cancel-tcpip-forward
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond)
	if c2, err := net.Dial("tcp", "127.0.0.1:"+strconv.Itoa(port)); err == nil {
		_ = c2.Close()
		t.Fatal("listener survived cancel")
	}
}

func TestForwardingUnavailable(t *testing.T) {
	l := echoListener(t)
	c := newServer(t, &localExec{}, nil).client
	_, err := c.Dial("tcp", l.Addr().String())
	var oce *ssh.OpenChannelError
	if !errors.As(err, &oce) || oce.Reason != ssh.Prohibited || oce.Message != ForwardingUnavailable {
		t.Fatalf("dial err %v", err)
	}
	if _, err := c.Listen("tcp", "127.0.0.1:0"); err == nil {
		t.Fatal("remote forward accepted without a forwarder")
	}
}

func TestChannelCloseHangsUp(t *testing.T) {
	e := &localExec{}
	c := newServer(t, e, nil).client
	s, err := c.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	out, _ := s.StdoutPipe()
	if err := s.Start("echo ready; while :; do sleep 0.1; done"); err != nil {
		t.Fatal(err)
	}
	if l, err := bufio.NewReader(out).ReadString('\n'); err != nil || l != "ready\n" {
		t.Fatalf("%q %v", l, err)
	}
	_ = s.Close()
	deadline := time.Now().Add(5 * time.Second)
	for {
		e.mu.Lock()
		h := e.hangups
		e.mu.Unlock()
		if h == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("no hangup after channel close")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestDisconnectHandsRunningToExecutor(t *testing.T) {
	e := &localExec{}
	ts := newServer(t, e, nil)
	s, err := ts.client.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	out, _ := s.StdoutPipe()
	if err := s.Start("echo ready; while :; do sleep 0.1; done"); err != nil {
		t.Fatal(err)
	}
	if l, err := bufio.NewReader(out).ReadString('\n'); err != nil || l != "ready\n" {
		t.Fatalf("%q %v", l, err)
	}
	if _, _, err := run(t, ts.client, "true", ""); err != nil {
		t.Fatal(err)
	}
	_ = ts.client.Close() // transport EOF
	select {
	case <-ts.served:
	case <-time.After(10 * time.Second):
		t.Fatal("Serve did not return")
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.disconnects != 1 || len(e.disconnected) != 1 || e.hangups != 0 {
		t.Fatalf("disconnects %d running %d hangups %d", e.disconnects, len(e.disconnected), e.hangups)
	}
}

func TestCancelDisconnects(t *testing.T) {
	e := &localExec{}
	ts := newServer(t, e, nil)
	ts.cancel()
	select {
	case <-ts.served:
	case <-time.After(10 * time.Second):
		t.Fatal("Serve did not return on cancel")
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.disconnects != 1 {
		t.Fatalf("disconnects %d", e.disconnects)
	}
}
