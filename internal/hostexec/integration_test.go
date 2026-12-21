package hostexec

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"

	"github.com/KeithCoreDumped/agentbox/internal/sshbridge"
	"github.com/KeithCoreDumped/agentbox/internal/sshd"
	"github.com/KeithCoreDumped/agentbox/internal/testutil/sshdtest"
)

type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuf) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// sshClients lists local ssh processes that use the master at sock.
func sshClients(sock string) []string {
	out, _ := exec.Command("ps", "-axo", "pid=,command=").Output()
	var l []string
	for _, line := range strings.Split(string(out), "\n") {
		if strings.Contains(line, "-S "+sock) {
			l = append(l, strings.TrimSpace(line))
		}
	}
	return l
}

func fileConn(t *testing.T, fd int) net.Conn {
	f := os.NewFile(uintptr(fd), "socketpair")
	defer f.Close()
	c, err := net.FileConn(f)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func masterPID(t *testing.T, d sshbridge.Dest, sock string) string {
	t.Helper()
	argv := sshbridge.ExecArgv(d, sock, "-O", "check")
	out, _ := exec.Command(argv[0], argv[1:]...).CombinedOutput()
	m := regexp.MustCompile(`pid=(\d+)`).FindStringSubmatch(string(out))
	if m == nil {
		t.Fatalf("-O check: %s", out)
	}
	return m[1]
}

func TestIntegrationHostExec(t *testing.T) {
	srv := sshdtest.Start(t)
	t.Cleanup(sshbridge.SetSSHConfigForTest(srv.ConfigFile))
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	d, err := sshbridge.ParseDest("bob@127.0.0.1:" + srv.Port)
	if err != nil {
		t.Fatal(err)
	}
	a := sshbridge.Auth{Identity: srv.Key}
	t.Cleanup(func() { _ = sshbridge.ExitMaster(context.Background(), d, a) })

	var log syncBuf
	e, err := New(ctx, d, a, &log)
	if err != nil {
		t.Fatalf("New: %v\n%s", err, srv.Logs())
	}
	t.Cleanup(func() { _ = e.Close() }) // after a failure; Close is idempotent
	sock := e.sock

	// An in-memory stream pair (net.Pipe is unbuffered: both sides
	// send their version line first and would deadlock).
	fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	if err != nil {
		t.Fatal(err)
	}
	sc, cc := fileConn(t, fds[0]), fileConn(t, fds[1])
	served := make(chan error, 1)
	go func() {
		served <- sshd.Serve(ctx, sc, sshd.Options{Executor: e.Executor(), Forwarder: e.Forwarder(), Log: &log})
	}()
	conn, chans, reqs, err := ssh.NewClientConn(cc, "agentbox", &ssh.ClientConfig{
		User:            "agent",
		HostKeyCallback: ssh.InsecureIgnoreHostKey(),
	})
	if err != nil {
		t.Fatal(err)
	}
	client := ssh.NewClient(conn, chans, reqs)
	defer client.Close()

	run := func(cmd string, stdin io.Reader) (string, int) {
		t.Helper()
		s, err := client.NewSession()
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		s.Stdin = stdin
		var out syncBuf
		s.Stdout, s.Stderr = &out, &out
		err = s.Run(cmd)
		var ee *ssh.ExitError
		switch {
		case err == nil:
			return out.String(), 0
		case errors.As(err, &ee):
			return out.String(), ee.ExitStatus()
		}
		t.Fatalf("%s: %v", cmd, err)
		return "", 0
	}

	t.Run("exec exit codes", func(t *testing.T) {
		if out, rc := run("id -un", nil); rc != 0 || out != "bob\n" {
			t.Fatalf("id: %q %d", out, rc)
		}
		if out, rc := run("echo out; echo err >&2; exit 3", nil); rc != 3 || out != "out\nerr\n" {
			t.Fatalf("exit 3: %q %d", out, rc)
		}
		// Documented: a signal death is indistinguishable from an ssh failure.
		if _, rc := run("kill -9 $$", nil); rc != 255 {
			t.Fatalf("killed: %d, want 255", rc)
		}
	})

	t.Run("stdin", func(t *testing.T) {
		data := make([]byte, 256<<10)
		_, _ = rand.Read(data)
		s, err := client.NewSession()
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		s.Stdin = bytes.NewReader(data)
		out, err := s.Output("cat")
		if err != nil || !bytes.Equal(out, data) {
			t.Fatalf("cat: %d bytes, %v", len(out), err)
		}
	})

	t.Run("env not passed", func(t *testing.T) {
		s, err := client.NewSession()
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		if err := s.Setenv("ABX_SECRET", "value-xyz"); err != nil {
			t.Fatal(err)
		}
		out, err := s.Output("echo ${ABX_SECRET-unset}")
		if err != nil || string(out) != "unset\n" {
			t.Fatalf("env: %q %v", out, err)
		}
		if l := log.String(); !strings.Contains(l, "not passing environment requests") || !strings.Contains(l, "ABX_SECRET") || strings.Contains(l, "value-xyz") {
			t.Fatalf("log: %q", l)
		}
	})

	t.Run("pty size, resize and TERM", func(t *testing.T) {
		s, err := client.NewSession()
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		if err := s.RequestPty("xterm-abx", 24, 80, ssh.TerminalModes{}); err != nil {
			t.Fatal(err)
		}
		in, _ := s.StdinPipe()
		var out syncBuf
		s.Stdout = &out
		if err := s.Start(`echo "term=$TERM"; stty size; read x; stty size; exit 5`); err != nil {
			t.Fatal(err)
		}
		waitFor := func(sub string) {
			deadline := time.Now().Add(15 * time.Second)
			for !strings.Contains(out.String(), sub) {
				if time.Now().After(deadline) {
					t.Fatalf("no %q in %q", sub, out.String())
				}
				time.Sleep(50 * time.Millisecond)
			}
		}
		waitFor("24 80")
		if err := s.WindowChange(40, 132); err != nil {
			t.Fatal(err)
		}
		time.Sleep(500 * time.Millisecond)
		_, _ = io.WriteString(in, "\r")
		waited := make(chan error, 1)
		go func() { waited <- s.Wait() }()
		var ee *ssh.ExitError
		select {
		case err := <-waited:
			if !errors.As(err, &ee) || ee.ExitStatus() != 5 {
				t.Fatalf("pty exit: %v (output %q)", err, out.String())
			}
		case <-time.After(20 * time.Second):
			t.Fatalf("pty session did not end; output %q\nlog:\n%s", out.String(), log.String())
		}
		waitFor("40 132")
		if !strings.Contains(out.String(), "term=xterm-abx") {
			t.Fatalf("TERM not passed: %q", out.String())
		}
		t.Logf("pty output: %q", out.String())
	})

	t.Run("sftp put and get", func(t *testing.T) {
		c, err := sftp.NewClient(client)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		data := make([]byte, 1<<20)
		_, _ = rand.Read(data)
		f, err := c.Create("/home/bob/abx-put.bin")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.Write(data); err != nil {
			t.Fatal(err)
		}
		f.Close()
		g, err := c.Open("/home/bob/abx-put.bin")
		if err != nil {
			t.Fatal(err)
		}
		got, err := io.ReadAll(g)
		g.Close()
		if err != nil || !bytes.Equal(got, data) {
			t.Fatalf("get: %d bytes, %v", len(got), err)
		}
		if out, rc := run("wc -c < /home/bob/abx-put.bin", nil); rc != 0 || strings.TrimSpace(out) != "1048576" {
			t.Fatalf("remote size: %q %d", out, rc)
		}
	})

	t.Run("-L to a loopback-only service", func(t *testing.T) {
		c, err := client.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", sshdtest.LoopbackPort))
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(c)
		c.Close()
		if strings.TrimSpace(string(b)) != sshdtest.LoopbackGreeting {
			t.Fatalf("-L read %q", b)
		}
		if _, err := client.Dial("tcp", "127.0.0.1:7778"); err == nil {
			t.Fatal("dial to a closed port succeeded")
		} else {
			t.Logf("closed port: %v", err)
		}
	})

	t.Run("-R", func(t *testing.T) {
		ln, err := client.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		port := ln.Addr().(*net.TCPAddr).Port
		if port == 0 {
			t.Fatal("no allocated port")
		}
		go func() {
			for {
				c, err := ln.Accept()
				if err != nil {
					return
				}
				fmt.Fprintln(c, "hello-from-client")
				c.Close()
			}
		}()
		probe := fmt.Sprintf("socat -t5 -T5 - TCP:127.0.0.1:%d </dev/null", port)
		if out, rc := run(probe, nil); rc != 0 || out != "hello-from-client\n" {
			t.Fatalf("remote connect: %q %d\nlog: %s", out, rc, log.String())
		}
		if err := ln.Close(); err != nil {
			t.Fatal(err)
		}
		time.Sleep(200 * time.Millisecond)
		if out, rc := run(probe, nil); rc == 0 {
			t.Fatalf("forward still open after cancel: %q", out)
		}
		if strings.Contains(log.String(), "cancel remote forward") {
			t.Fatalf("cancel failed: %s", log.String())
		}
	})

	t.Run("master lost while idle is renewed for new channels", func(t *testing.T) {
		old := masterPID(t, d, sock)
		sshdtest.Run(t, "kill", "-9", old)
		time.Sleep(200 * time.Millisecond)
		if out, rc := run("echo renewed", nil); rc != 0 || out != "renewed\n" {
			t.Fatalf("after master kill: %q %d\n%s", out, rc, log.String())
		}
		if masterPID(t, d, sock) == old {
			t.Fatal("master not renewed")
		}
		if c, err := client.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", sshdtest.LoopbackPort)); err != nil {
			t.Fatalf("-L after renewal: %v", err)
		} else {
			c.Close()
		}
		// Master exited and socket removed: renewed before the channel.
		if err := sshbridge.ExitMaster(ctx, d, a); err != nil {
			t.Fatal(err)
		}
		if out, rc := run("echo again", nil); rc != 0 || out != "again\n" {
			t.Fatalf("after master exit: %q %d", out, rc)
		}
		if n := strings.Count(log.String(), "is gone; re-establishing"); n != 2 {
			t.Fatalf("renewals logged: %d, want 2\n%s", n, log.String())
		}
	})

	t.Run("disconnect leaves no ssh clients", func(t *testing.T) {
		s1, _ := client.NewSession()
		if err := s1.Start("sleep 301"); err != nil {
			t.Fatal(err)
		}
		s2, _ := client.NewSession()
		_ = s2.RequestPty("xterm", 24, 80, ssh.TerminalModes{})
		if err := s2.Start("sleep 302"); err != nil {
			t.Fatal(err)
		}
		lc, err := client.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", sshdtest.LoopbackPort))
		if err != nil {
			t.Fatal(err)
		}
		_ = lc
		ln, err := client.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		_ = ln
		time.Sleep(500 * time.Millisecond)
		if n := len(sshClients(sock)); n < 2 {
			t.Fatalf("expected running ssh clients, found %d", n)
		}
		dir := e.dir
		t0 := time.Now()
		client.Close()
		select {
		case err := <-served:
			t.Logf("Serve returned after %v: %v", time.Since(t0), err)
		case <-time.After(20 * time.Second):
			t.Fatal("Serve did not return")
		}
		t0 = time.Now()
		if err := e.Close(); err != nil {
			t.Fatal(err)
		}
		t.Logf("Close took %v", time.Since(t0))
		if l := sshClients(sock); len(l) != 0 {
			t.Fatalf("ssh clients left: %q", l)
		}
		if dir != "" {
			if _, err := exec.Command("test", "-e", dir).CombinedOutput(); err == nil {
				t.Fatalf("socket directory %s left", dir)
			}
		}
		// The master stays (ControlPersist); ExitMaster at cleanup.
		masterPID(t, d, sock)
		time.Sleep(time.Second)
		ps, _ := exec.Command("docker", "exec", srv.Container, "ps", "-o", "args").Output()
		if strings.Contains(string(ps), "sleep 302") {
			t.Errorf("remote PTY session survived the disconnect:\n%s", ps)
		}
		t.Logf("remote non-PTY session still running after disconnect (OpenSSH behaviour): %v", strings.Contains(string(ps), "sleep 301"))
		t.Logf("executor log:\n%s", log.String())
	})
}
