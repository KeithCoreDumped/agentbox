//go:build darwin || linux

package dockerexec

// Docker integration tests for the Generic executor, behind
// ABX_DOCKER_TEST=1. They create throwaway containers named abx-test-*
// (label agentbox.experiment=261221) and remove them afterwards:
//
//	ABX_DOCKER_TEST=1 go test -count=1 -run Docker -v ./internal/dockerexec/

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
	"golang.org/x/sys/unix"

	"github.com/KeithCoreDumped/agentbox/internal/sshd"
)

var dockerImages = []string{"debian:trixie-slim", "alpine", "busybox"}

func needDocker(t *testing.T) {
	t.Helper()
	if os.Getenv("ABX_DOCKER_TEST") != "1" {
		t.Skip("set ABX_DOCKER_TEST=1 to run Docker tests")
	}
}

// testContainer runs `sleep` in a fresh container and removes it at the
// end of the test.
func testContainer(t *testing.T, image string) string {
	t.Helper()
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	name := "abx-test-" + hex.EncodeToString(b)
	out, err := exec.Command("docker", "run", "-d", "--name", name, "--label", "agentbox.experiment=261221", image, "sleep", "3600").CombinedOutput()
	if err != nil {
		t.Fatalf("docker run %s: %v: %s", image, err, out)
	}
	t.Cleanup(func() { _ = exec.Command("docker", "rm", "-f", name).Run() })
	return name
}

func dockerSh(t *testing.T, name, script string) string {
	t.Helper()
	out, err := exec.Command("docker", "exec", "-u", "0", name, "sh", "-c", script).CombinedOutput()
	if err != nil {
		t.Fatalf("docker exec %s: %v: %s", script, err, out)
	}
	return string(out)
}

// procList is every live process's command line in the container.
func procList(t *testing.T, name string) string {
	return dockerSh(t, name, `for d in /proc/[0-9]*; do read -r s 2>/dev/null <"$d/stat" || continue; case ${s##*) } in Z*) continue;; esac; tr '\0' ' ' <"$d/cmdline" 2>/dev/null; echo; done`)
}

type conn struct {
	client *ssh.Client
	served chan struct{}
}

func connect(t *testing.T, e sshd.Executor) *conn {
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
	c := &conn{served: make(chan struct{})}
	go func() {
		defer close(c.served)
		_ = sshd.Serve(ctx, sc, sshd.Options{Executor: e, Log: testLog{t}})
	}()
	cfg := &ssh.ClientConfig{User: "agent", HostKeyCallback: ssh.InsecureIgnoreHostKey(), Timeout: 10 * time.Second}
	sconn, chans, reqs, err := ssh.NewClientConn(cc, "x", cfg)
	if err != nil {
		t.Fatal(err)
	}
	c.client = ssh.NewClient(sconn, chans, reqs)
	t.Cleanup(func() {
		_ = c.client.Close()
		cancel()
		<-c.served
	})
	return c
}

type testLog struct{ t *testing.T }

func (l testLog) Write(p []byte) (int, error) {
	l.t.Log(strings.TrimSpace(string(p)))
	return len(p), nil
}

func runCmd(t *testing.T, c *ssh.Client, cmd, stdin string) (string, string, int) {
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
	code := 0
	var ee *ssh.ExitError
	if errors.As(err, &ee) {
		code = ee.ExitStatus()
	} else if err != nil {
		t.Fatalf("%s: %v", cmd, err)
	}
	return out.String(), errb.String(), code
}

func TestDockerGenericExec(t *testing.T) {
	needDocker(t)
	for _, img := range dockerImages {
		t.Run(img, func(t *testing.T) {
			t.Parallel()
			name := testContainer(t, img)
			c := connect(t, &Generic{Container: name, Grace: time.Second})
			out, errOut, code := runCmd(t, c.client, "echo out; echo err >&2; exit 7", "")
			if out != "out\n" || errOut != "err\n" || code != 7 {
				t.Fatalf("out %q err %q code %d", out, errOut, code)
			}
			payload := strings.Repeat("0123456789abcdef", 64*1024) // 1 MiB
			if out, _, code := runCmd(t, c.client, "cat", payload); out != payload || code != 0 {
				t.Fatalf("cat: %d bytes, code %d", len(out), code)
			}
			if out, _, _ := runCmd(t, c.client, "wc -c", "abc"); strings.TrimSpace(out) != "3" {
				t.Fatalf("wc -c: %q", out)
			}
			if _, _, code := runCmd(t, c.client, "kill -TERM $$", ""); code != 143 {
				t.Fatalf("signal exit %d", code)
			}
			s, _ := c.client.NewSession()
			_ = s.Setenv("ABX_VAR", "v 1")
			if b, err := s.Output(`printf '%s|%s' "$ABX_VAR" "${SSH_CONNECTION:+set}"`); err != nil || string(b) != "v 1|set" {
				t.Fatalf("env %q %v", b, err)
			}
			_ = s.Close()
			if _, errOut, code := runCmd(t, c.client, "", ""); code != 0 || errOut != "" {
				// Empty exec command: sh -c "" exits 0.
				t.Fatalf("empty command code %d err %q", code, errOut)
			}
			if out, _, code := runCmd(t, c.client, "nonexistent-cmd-x", ""); code != 127 || out != "" {
				t.Fatalf("missing command code %d", code)
			}
			// sftp-server is absent from these images.
			ss, _ := c.client.NewSession()
			ep, _ := ss.StderrPipe()
			if err := ss.RequestSubsystem("sftp"); err != nil {
				t.Fatal(err)
			}
			msg, _ := io.ReadAll(ep)
			_ = ss.Close()
			if !strings.Contains(string(msg), "has no sftp-server") {
				t.Fatalf("sftp stderr %q", msg)
			}
		})
	}
}

func TestDockerGenericUser(t *testing.T) {
	needDocker(t)
	name := testContainer(t, "alpine")
	c := connect(t, &Generic{Container: name, User: "nobody"})
	if out, _, _ := runCmd(t, c.client, "id -u", ""); strings.TrimSpace(out) != "65534" {
		t.Fatalf("id -u %q", out)
	}
	// Non-PTY shell request: the login shell reads commands from stdin.
	s, _ := c.client.NewSession()
	var b bytes.Buffer
	s.Stdout = &b
	s.Stdin = strings.NewReader("echo shell-$((1+1)) $SHELL; exit 4\n")
	if err := s.Shell(); err != nil {
		t.Fatal(err)
	}
	err := s.Wait()
	var ee *ssh.ExitError
	if !errors.As(err, &ee) || ee.ExitStatus() != 4 || !strings.Contains(b.String(), "shell-2 /bin/sh") {
		t.Fatalf("shell %q %v", b.String(), err)
	}
}

// ptyShell opens an interactive PTY shell and returns a line reader.
type ptyShell struct {
	t     *testing.T
	s     *ssh.Session
	in    io.Writer
	lines chan string
}

func openPTYShell(t *testing.T, c *ssh.Client, rows, cols int) *ptyShell {
	t.Helper()
	s, err := c.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	if err := s.RequestPty("xterm", rows, cols, ssh.TerminalModes{}); err != nil {
		t.Fatal(err)
	}
	out, _ := s.StdoutPipe()
	in, _ := s.StdinPipe()
	if err := s.Shell(); err != nil {
		t.Fatal(err)
	}
	p := &ptyShell{t: t, s: s, in: in, lines: make(chan string, 256)}
	go func() {
		r := bufio.NewReader(out)
		for {
			l, err := r.ReadString('\n')
			if l != "" {
				p.lines <- l
			}
			if err != nil {
				close(p.lines)
				return
			}
		}
	}()
	return p
}

// expect sends cmd and waits for a line starting with marker.
func (p *ptyShell) expect(cmd, marker string) string {
	p.t.Helper()
	_, _ = p.in.Write([]byte(cmd + "\n"))
	timeout := time.After(15 * time.Second)
	for {
		select {
		case l, ok := <-p.lines:
			if !ok {
				p.t.Fatalf("shell output ended waiting for %q", marker)
			}
			// bash prefixes output with bracketed-paste control
			// sequences; the echoed command never contains marker.
			if i := strings.Index(l, marker); i >= 0 {
				return strings.TrimSpace(l[i+len(marker):])
			}
		case <-timeout:
			p.t.Fatalf("timeout waiting for %q", marker)
		}
	}
}

func TestDockerGenericPTY(t *testing.T) {
	needDocker(t)
	for _, img := range dockerImages {
		t.Run(img, func(t *testing.T) {
			t.Parallel()
			name := testContainer(t, img)
			c := connect(t, &Generic{Container: name})
			p := openPTYShell(t, c.client, 30, 100)
			// The marker is built by the shell so the echoed command
			// line never matches.
			if got := p.expect(`echo "SZ""=$(stty size)"`, "SZ="); got != "30 100" {
				t.Fatalf("initial size %q", got)
			}
			if err := p.s.WindowChange(50, 132); err != nil {
				t.Fatal(err)
			}
			var got string
			for i := 0; i < 20; i++ {
				// A query right after the resize may still see the old
				// size (docker forwards SIGWINCH asynchronously).
				if got = p.expect(`echo "SZ""=$(stty size)"`, "SZ="); got == "50 132" {
					break
				}
				time.Sleep(100 * time.Millisecond)
			}
			if got != "50 132" {
				t.Fatalf("size after resize %q", got)
			}
			if tty := p.expect(`echo "TT""=$(tty)"`, "TT="); !strings.HasPrefix(tty, "/dev/pts/") {
				t.Fatalf("tty %q", tty)
			}
			_, _ = p.in.Write([]byte("exit 5\n"))
			err := p.s.Wait()
			var ee *ssh.ExitError
			if !errors.As(err, &ee) || ee.ExitStatus() != 5 {
				t.Fatalf("exit %v", err)
			}
		})
	}
}

// TestDockerGenericDisconnect drops the connection with a pipe session
// that forked and a PTY shell with background jobs (each in its own
// process group), and checks that nothing of either session survives.
func TestDockerGenericDisconnect(t *testing.T) {
	needDocker(t)
	for _, img := range dockerImages {
		t.Run(img, func(t *testing.T) {
			t.Parallel()
			name := testContainer(t, img)
			c := connect(t, &Generic{Container: name, Grace: time.Second})
			s, _ := c.client.NewSession()
			out, _ := s.StdoutPipe()
			if err := s.Start("trap '' HUP; sleep 1001 & sleep 1002 & echo ready; wait"); err != nil {
				t.Fatal(err)
			}
			if l, err := bufio.NewReader(out).ReadString('\n'); err != nil || l != "ready\n" {
				t.Fatalf("%q %v", l, err)
			}
			p := openPTYShell(t, c.client, 24, 80)
			p.expect(`sleep 1003 & sleep 1004 & echo "RE""ADY"`, "READY")
			ps := procList(t, name)
			for _, want := range []string{"sleep 1001", "sleep 1002", "sleep 1003", "sleep 1004"} {
				if !strings.Contains(ps, want) {
					t.Fatalf("%s not running before disconnect:\n%s", want, ps)
				}
			}
			start := time.Now()
			_ = c.client.Close()
			select {
			case <-c.served:
			case <-time.After(20 * time.Second):
				t.Fatal("Serve did not return")
			}
			t.Logf("disconnect took %v", time.Since(start))
			if ps := procList(t, name); strings.Contains(ps, "sleep 100") {
				t.Fatalf("session processes survived the disconnect:\n%s", ps)
			}
		})
	}
}

// TestDockerGenericChannelClose closes one session's channel while the
// connection stays up.
func TestDockerGenericChannelClose(t *testing.T) {
	needDocker(t)
	name := testContainer(t, "debian:trixie-slim")
	c := connect(t, &Generic{Container: name, Grace: time.Second})
	s, _ := c.client.NewSession()
	out, _ := s.StdoutPipe()
	if err := s.Start("sleep 1011 & echo ready; exec sleep 1012"); err != nil {
		t.Fatal(err)
	}
	if l, err := bufio.NewReader(out).ReadString('\n'); err != nil || l != "ready\n" {
		t.Fatalf("%q %v", l, err)
	}
	_ = s.Close()
	deadline := time.Now().Add(10 * time.Second)
	for strings.Contains(procList(t, name), "sleep 101") {
		if time.Now().After(deadline) {
			t.Fatalf("session survived its channel:\n%s", procList(t, name))
		}
		time.Sleep(200 * time.Millisecond)
	}
	if out, _, code := runCmd(t, c.client, "echo still-up", ""); out != "still-up\n" || code != 0 {
		t.Fatalf("connection unusable after channel close: %q %d", out, code)
	}
}

func TestDockerGenericNoShell(t *testing.T) {
	needDocker(t)
	name := testContainer(t, "busybox")
	dockerSh(t, name, "rm /bin/sh")
	c := connect(t, &Generic{Container: name})
	_, errOut, code := runCmd(t, c.client, "true", "")
	if code != 127 || !strings.Contains(errOut, "has no /bin/sh") {
		t.Fatalf("exec: code %d stderr %q", code, errOut)
	}
	s, _ := c.client.NewSession()
	if err := s.RequestPty("xterm", 24, 80, ssh.TerminalModes{}); err != nil {
		t.Fatal(err)
	}
	var serr bytes.Buffer
	s.Stderr = &serr
	err := s.Shell()
	if err == nil {
		err = s.Wait()
	}
	var ee *ssh.ExitError
	if !errors.As(err, &ee) || ee.ExitStatus() != 127 || !strings.Contains(serr.String(), "has no /bin/sh") {
		t.Fatalf("pty shell: %v stderr %q", err, serr.String())
	}
}

func TestDockerGenericStopped(t *testing.T) {
	needDocker(t)
	name := testContainer(t, "alpine")
	if out, err := exec.Command("docker", "stop", "-t", "0", name).CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	c := connect(t, &Generic{Container: name})
	_, errOut, code := runCmd(t, c.client, "true", "")
	if code != 1 || !strings.Contains(errOut, "is not running") {
		t.Fatalf("code %d stderr %q", code, errOut)
	}
}

// wsContainer is a debian container with this checkout's agentbox-exec
// copied in and the exec dir created: enough of a workspace for the WS
// executor (no image rebuild needed).
func wsContainer(t *testing.T) string {
	t.Helper()
	arch, err := exec.Command("docker", "info", "--format", "{{.Architecture}}").Output()
	if err != nil {
		t.Fatal(err)
	}
	goarch := map[string]string{"aarch64": "arm64", "arm64": "arm64", "x86_64": "amd64", "amd64": "amd64"}[strings.TrimSpace(string(arch))]
	if goarch == "" {
		t.Skipf("unsupported daemon architecture %q", arch)
	}
	bin := t.TempDir() + "/agentbox-exec"
	build := exec.Command("go", "build", "-o", bin, "github.com/KeithCoreDumped/agentbox/cmd/agentbox-exec")
	build.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS=linux", "GOARCH="+goarch)
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build agentbox-exec: %v: %s", err, out)
	}
	name := testContainer(t, "debian:trixie-slim")
	if out, err := exec.Command("docker", "cp", bin, name+":"+wsHelper).CombinedOutput(); err != nil {
		t.Fatalf("docker cp: %v: %s", err, out)
	}
	dockerSh(t, name, "mkdir -p /run/agentbox/exec /w && echo hi >/w/f.txt")
	return name
}

const wsHelper = "/usr/local/bin/agentbox-exec"

func TestDockerWS(t *testing.T) {
	needDocker(t)
	name := wsContainer(t)
	ws := &WS{Container: name, Dir: "/w", ExecID: "abxtest1", Helper: wsHelper}
	c := connect(t, ws)

	out, errOut, code := runCmd(t, c.client, `printf '%s|%s|%s\n' "$(pwd)" "$IS_SANDBOX" "${SSH_CONNECTION:+set}"; echo err >&2; exit 7`, "")
	if out != "/w|1|set\n" || errOut != "err\n" || code != 7 {
		t.Fatalf("out %q err %q code %d", out, errOut, code)
	}
	if out, _, _ := runCmd(t, c.client, "wc -c", "abcd"); strings.TrimSpace(out) != "4" {
		t.Fatalf("wc %q", out)
	}
	if _, _, code := runCmd(t, c.client, "kill -TERM $$", ""); code != 143 {
		t.Fatalf("signal exit %d", code)
	}

	p := openPTYShell(t, c.client, 30, 100)
	if got := p.expect(`echo "SZ""=$(stty size)"`, "SZ="); got != "30 100" {
		t.Fatalf("pty size %q", got)
	}
	_, _ = p.in.Write([]byte("exit 5\n"))
	var ee *ssh.ExitError
	if err := p.s.Wait(); !errors.As(err, &ee) || ee.ExitStatus() != 5 {
		t.Fatalf("pty exit %v", err)
	}

	// Leave a hung-up session and a deliberately detached process.
	s, _ := c.client.NewSession()
	sout, _ := s.StdoutPipe()
	if err := s.Start("setsid sleep 1021 >/dev/null 2>&1 </dev/null & sleep 1022 & echo ready; wait"); err != nil {
		t.Fatal(err)
	}
	if l, err := bufio.NewReader(sout).ReadString('\n'); err != nil || l != "ready\n" {
		t.Fatalf("%q %v", l, err)
	}
	_ = c.client.Close()
	select {
	case <-c.served:
	case <-time.After(20 * time.Second):
		t.Fatal("Serve did not return")
	}
	ps := procList(t, name)
	if strings.Contains(ps, "sleep 1022") || !strings.Contains(ps, "sleep 1021") {
		t.Fatalf("after disconnect:\n%s", ps)
	}
	report := dockerSh(t, name, "cat /run/agentbox/exec/abxtest1.detached; ls /run/agentbox/exec")
	if !strings.Contains(report, `"cmd":"sleep 1021"`) || strings.Contains(report, ".pid") || strings.Contains(report, "abxtest1.ssh") {
		t.Fatalf("report / leftovers:\n%s", report)
	}
}

func TestDockerWSSFTP(t *testing.T) {
	needDocker(t)
	name := wsContainer(t)
	c := connect(t, &WS{Container: name, Dir: "/w", ExecID: "abxtest2", Helper: wsHelper})
	sc, err := sftp.NewClient(c.client)
	if err != nil {
		t.Fatal(err)
	}
	defer sc.Close()
	if wd, err := sc.Getwd(); err != nil || wd != "/w" {
		t.Fatalf("getwd %q %v", wd, err)
	}
	f, err := sc.Create("put.txt")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.Write([]byte("payload"))
	_ = f.Close()
	if got := dockerSh(t, name, "cat /w/put.txt"); got != "payload" {
		t.Fatalf("put %q", got)
	}
	g, err := sc.Open("f.txt")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(g)
	_ = g.Close()
	if string(b) != "hi\n" {
		t.Fatalf("get %q", b)
	}
}
