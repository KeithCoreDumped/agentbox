//go:build linux

package sshd

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"
	"golang.org/x/sys/unix"
)

// TestMain doubles the test binary as the session helper, as a
// subprocess sshd-stdio server, and as an agent client.
func TestMain(m *testing.M) {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "--sshd-session":
			os.Exit(SessionMain(os.Args[2:]))
		case "--sshd-stdio-test":
			os.Exit(stdioServerMain())
		case "--agent-list":
			os.Exit(agentListMain())
		}
	}
	os.Exit(m.Run())
}

func stdioServerMain() int {
	_ = unix.Prctl(unix.PR_SET_CHILD_SUBREAPER, 1, 0, 0, 0)
	_ = syscall.SetNonblock(0, true)
	_ = syscall.SetNonblock(1, true)
	rw := &testRW{os.NewFile(0, "stdin"), os.NewFile(1, "stdout")}
	err := Serve(context.Background(), rw, Options{
		SessionHelper: []string{os.Args[0], "--sshd-session"},
		Reap:          true,
		ExecID:        os.Getenv("TEST_EXEC_ID"),
		DetachedDir:   os.Getenv("TEST_DETACHED_DIR"),
		Log:           os.Stderr,
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
	}
	return 0
}

func agentListMain() int {
	c, err := net.Dial("unix", os.Getenv("SSH_AUTH_SOCK"))
	if err != nil {
		fmt.Println("dial:", err)
		return 1
	}
	keys, err := agent.NewClient(c).List()
	if err != nil {
		fmt.Println("list:", err)
		return 1
	}
	for _, k := range keys {
		fmt.Println(k.Format, k.Comment)
	}
	return 0
}

type testRW struct{ in, out *os.File }

func (t *testRW) Read(p []byte) (int, error)  { return t.in.Read(p) }
func (t *testRW) Write(p []byte) (int, error) { return t.out.Write(p) }
func (t *testRW) Close() error                { _ = t.in.Close(); return t.out.Close() }

func clientConfig() *ssh.ClientConfig {
	return &ssh.ClientConfig{User: "agent", HostKeyCallback: ssh.InsecureIgnoreHostKey(), Timeout: 10 * time.Second}
}

// newClient serves one connection over a socketpair (net.Pipe is
// unbuffered and deadlocks the simultaneous SSH version exchange).
func newClient(t *testing.T, home string) *ssh.Client { t.Helper(); return newClientDir(t, home, "") }

func newClientDir(t *testing.T, home, dir string) *ssh.Client {
	t.Helper()
	if home != "" {
		old := lookupUser
		lookupUser = func() userInfo { u := old(); u.home = home; return u }
		t.Cleanup(func() { lookupUser = old })
	}
	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	mk := func(fd int) net.Conn {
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
	served := make(chan struct{})
	go func() {
		defer close(served)
		_ = Serve(ctx, sc, Options{
			SessionHelper: []string{os.Args[0], "--sshd-session"},
			Dir:           dir,
			Log:           testLog{t},
			Grace:         300 * time.Millisecond,
		})
	}()
	conn, chans, reqs, err := ssh.NewClientConn(cc, "x", clientConfig())
	if err != nil {
		t.Fatal(err)
	}
	client := ssh.NewClient(conn, chans, reqs)
	t.Cleanup(func() {
		_ = client.Close()
		cancel()
		<-served
	})
	return client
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

func TestExecExitStatus(t *testing.T) {
	c := newClient(t, "")
	out, _, err := run(t, c, "echo hello; exit 7", "")
	if out != "hello\n" {
		t.Fatalf("stdout %q", out)
	}
	var ee *ssh.ExitError
	if !errorAs(err, &ee) || ee.ExitStatus() != 7 {
		t.Fatalf("err %v, want exit 7", err)
	}
	if _, _, err := run(t, c, "true", ""); err != nil {
		t.Fatalf("true: %v", err)
	}
}

func TestExecSignal(t *testing.T) {
	c := newClient(t, "")
	_, _, err := run(t, c, "kill -TERM $$", "")
	var ee *ssh.ExitError
	if !errorAs(err, &ee) || ee.Signal() != "TERM" {
		t.Fatalf("err %v, want signal TERM", err)
	}
}

func TestStdinPipe(t *testing.T) {
	c := newClient(t, "")
	in := strings.Repeat("0123456789abcdef", 64*1024) // 1 MiB
	out, _, err := run(t, c, "cat", in)
	if err != nil || out != in {
		t.Fatalf("cat: err %v, len %d want %d", err, len(out), len(in))
	}
}

func TestEnv(t *testing.T) {
	t.Setenv("AGENTBOX_EXEC_ID", "parent-exec")
	c := newClient(t, "")
	s, err := c.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.Setenv("FOO_TEST", "bar baz"); err != nil {
		t.Fatal(err)
	}
	out, err := s.Output(`printf '%s|%s|%s|%s|%s' "$FOO_TEST" "${SSH_CONNECTION:+set}" "${SSH_TTY-unset}" "${AGENTBOX_EXEC_ID-unset}" "$(pwd)"`)
	if err != nil {
		t.Fatal(err)
	}
	wd, _ := os.Getwd()
	want := "bar baz|set|unset|unset|" + wd
	if string(out) != want {
		t.Fatalf("got %q want %q", out, want)
	}
}

func TestSFTP(t *testing.T) {
	// home names the session dir here; $HOME is elsewhere and must not be used.
	home := t.TempDir()
	c := newClientDir(t, t.TempDir(), home)
	sc, err := sftp.NewClient(c)
	if err != nil {
		t.Fatal(err)
	}
	defer sc.Close()
	f, err := sc.Create("put.txt") // relative: from the session dir, not $HOME
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write([]byte("payload")); err != nil {
		t.Fatal(err)
	}
	_ = f.Close()
	b, err := os.ReadFile(filepath.Join(home, "put.txt"))
	if err != nil || string(b) != "payload" {
		t.Fatalf("put: %q %v", b, err)
	}
	st, err := sc.Stat(filepath.Join(home, "put.txt"))
	if err != nil || st.Size() != 7 {
		t.Fatalf("stat: %v %v", st, err)
	}
	g, err := sc.Open("put.txt")
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(g)
	_ = g.Close()
	if string(got) != "payload" {
		t.Fatalf("get: %q", got)
	}
	if wd, err := sc.Getwd(); err != nil || wd != home {
		t.Fatalf("getwd %q %v", wd, err)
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
	c := newClient(t, "")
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
	c := newClient(t, "")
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

func TestAgentForwarding(t *testing.T) {
	c := newClient(t, "")
	_, priv, _ := ed25519.GenerateKey(rand.Reader)
	kr := agent.NewKeyring()
	if err := kr.Add(agent.AddedKey{PrivateKey: priv, Comment: "test-key"}); err != nil {
		t.Fatal(err)
	}
	if err := agent.ForwardToAgent(c, kr); err != nil {
		t.Fatal(err)
	}
	s, err := c.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := agent.RequestAgentForwarding(s); err != nil {
		t.Fatal(err)
	}
	out, err := s.CombinedOutput(`stat -c %a "$(dirname "$SSH_AUTH_SOCK")"; ` + os.Args[0] + ` --agent-list`)
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if !strings.HasPrefix(string(out), "700\n") || !strings.Contains(string(out), "ssh-ed25519 test-key") {
		t.Fatalf("output %q", out)
	}
}

func TestPTY(t *testing.T) {
	c := newClient(t, "")
	s, err := c.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.RequestPty("xterm-test", 30, 100, ssh.TerminalModes{}); err != nil {
		t.Fatal(err)
	}
	out, err := s.Output(`echo "pty:$(tty)|$TERM|$SSH_TTY|$(stty size)"`)
	if err != nil {
		t.Fatal(err)
	}
	if !regexp.MustCompile(`pty:(/dev/pts/\d+)\|xterm-test\|(/dev/pts/\d+)\|30 100`).Match(out) {
		t.Fatalf("output %q", out)
	}
}

func TestPTYShell(t *testing.T) {
	c := newClient(t, "")
	s, err := c.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.RequestPty("xterm", 24, 80, ssh.TerminalModes{}); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	s.Stdout = &out
	in, _ := s.StdinPipe()
	if err := s.Shell(); err != nil {
		t.Fatal(err)
	}
	_, _ = in.Write([]byte("echo marker-$((40+2)); exit 3\n"))
	err = s.Wait()
	var ee *ssh.ExitError
	if !errorAs(err, &ee) || ee.ExitStatus() != 3 {
		t.Fatalf("err %v, want exit 3; out %q", err, out.String())
	}
	if !strings.Contains(out.String(), "marker-42") {
		t.Fatalf("out %q", out.String())
	}
}

func TestDetachedOnExit(t *testing.T) {
	c := newClient(t, "")
	start := time.Now()
	out, stderr, err := run(t, c, "setsid sleep 31 >/dev/null 2>&1 & sleep 32 & echo started", "")
	if err != nil || out != "started\n" {
		t.Fatalf("err %v out %q", err, out)
	}
	if time.Since(start) > 3*time.Second {
		t.Fatalf("session held open %v by background processes", time.Since(start))
	}
	re := regexp.MustCompile(`agentbox: detached process still running: pid (\d+) `)
	ms := re.FindAllStringSubmatch(stderr, -1)
	for _, m := range ms {
		pid, _ := strconv.Atoi(m[1])
		_ = syscall.Kill(pid, syscall.SIGKILL)
	}
	if len(ms) != 2 || !strings.Contains(stderr, DetachedHint) {
		t.Fatalf("stderr %q", stderr)
	}
}

// TestDisconnect runs the server as a subreaper subprocess over stdio,
// drops the connection, and checks the HUP / grace / report sequence.
func TestDisconnect(t *testing.T) {
	dir := t.TempDir()
	cmd := exec.Command(os.Args[0], "--sshd-stdio-test")
	cmd.Env = append(os.Environ(), "TEST_EXEC_ID=abc123", "TEST_DETACHED_DIR="+dir)
	var serr bytes.Buffer
	cmd.Stderr = &serr
	stdin, _ := cmd.StdinPipe()
	stdout, _ := cmd.StdoutPipe()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	conn, chans, reqs, err := ssh.NewClientConn(&pipeConn{stdout, stdin}, "x", clientConfig())
	if err != nil {
		t.Fatal(err)
	}
	client := ssh.NewClient(conn, chans, reqs)
	s, _ := client.NewSession()
	sout, _ := s.StdoutPipe()
	marker := filepath.Join(dir, "hup")
	if err := s.Start("trap 'touch " + marker + "; exit 1' HUP; setsid sh -c 'echo ready; exec sleep 33 2>/dev/null' & while :; do sleep 0.1; done"); err != nil {
		t.Fatal(err)
	}
	if line, err := bufio.NewReader(sout).ReadString('\n'); err != nil || line != "ready\n" {
		t.Fatalf("session did not start: %q %v", line, err)
	}
	start := time.Now()
	_ = stdin.Close() // transport EOF
	_ = cmd.Wait()
	if d := time.Since(start); d > 4*time.Second {
		t.Fatalf("disconnect took %v", d)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("session did not get SIGHUP: %v; server log %s", err, serr.String())
	}
	b, err := os.ReadFile(filepath.Join(dir, "abc123.detached"))
	if err != nil {
		t.Fatalf("detached file: %v; server log %s", err, serr.String())
	}
	var list []DetachedProcess
	if err := json.Unmarshal(b, &list); err != nil {
		t.Fatal(err)
	}
	for _, p := range list {
		defer syscall.Kill(p.PID, syscall.SIGKILL)
	}
	if len(list) != 1 || list[0].Cmd != "sleep 33" {
		t.Fatalf("detached %s; server log %s", b, serr.String())
	}
	if err := syscall.Kill(list[0].PID, 0); err != nil {
		t.Fatalf("detached process was killed: %v", err)
	}
	if !strings.Contains(serr.String(), "detached process left running after disconnect: pid "+strconv.Itoa(list[0].PID)) {
		t.Fatalf("server log %q", serr.String())
	}
}

type pipeConn struct {
	r io.ReadCloser
	w io.WriteCloser
}

func (p *pipeConn) Read(b []byte) (int, error)       { return p.r.Read(b) }
func (p *pipeConn) Write(b []byte) (int, error)      { return p.w.Write(b) }
func (p *pipeConn) Close() error                     { _ = p.w.Close(); return p.r.Close() }
func (p *pipeConn) LocalAddr() net.Addr              { return stdioAddr{} }
func (p *pipeConn) RemoteAddr() net.Addr             { return stdioAddr{} }
func (p *pipeConn) SetDeadline(time.Time) error      { return nil }
func (p *pipeConn) SetReadDeadline(time.Time) error  { return nil }
func (p *pipeConn) SetWriteDeadline(time.Time) error { return nil }

func errorAs(err error, target **ssh.ExitError) bool {
	ee, ok := err.(*ssh.ExitError)
	if ok {
		*target = ee
	}
	return ok
}
