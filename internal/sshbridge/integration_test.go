package sshbridge

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/KeithCoreDumped/agentbox/internal/testutil/sshdtest"
)

// askpassLogEnv makes the test binary, run as SSH_ASKPASS through the
// wrapper, append one line per invocation to the named file.
const askpassLogEnv = "ABX_TEST_ASKPASS_LOG"

func TestMain(m *testing.M) {
	// The askpass wrapper execs os.Executable() (this test binary) with
	// __ssh-askpass PROMPT.
	if len(os.Args) >= 2 && os.Args[1] == AskpassVerb {
		rc := RunAskpass(os.Args[2:], os.Stdout, os.Stderr)
		if p := os.Getenv(askpassLogEnv); p != "" {
			if f, err := os.OpenFile(p, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600); err == nil {
				fmt.Fprintf(f, "ppid=%d rc=%d %q\n", os.Getppid(), rc, strings.Join(os.Args[2:], " "))
				f.Close()
			}
		}
		os.Exit(rc)
	}
	os.Exit(m.Run())
}

type itEnv struct {
	*sshdtest.Server
	t      *testing.T
	askLog string
}

var (
	itRun   = sshdtest.Run
	randHex = sshdtest.RandHex
)

func setupIntegration(t *testing.T) *itEnv {
	srv := sshdtest.Start(t)
	e := &itEnv{Server: srv, t: t, askLog: filepath.Join(srv.Base, "askpass.log")}
	t.Setenv(askpassLogEnv, e.askLog)
	old := sshConfigFile
	sshConfigFile = srv.ConfigFile
	t.Cleanup(func() { sshConfigFile = old })
	return e
}

func (e *itEnv) askpassCalls() []string {
	data, err := os.ReadFile(e.askLog)
	if err != nil {
		return nil
	}
	return strings.Split(strings.TrimSpace(string(data)), "\n")
}

func (e *itEnv) dest(user string) Dest {
	return e.destPort(user, e.Port)
}

func (e *itEnv) destPort(user, port string) Dest {
	d, err := ParseDest(user + "@127.0.0.1:" + port)
	if err != nil {
		e.t.Fatal(err)
	}
	return d
}

// run executes remoteCmd through the master at sock.
func (e *itEnv) run(d Dest, sock, remoteCmd string) (string, int) {
	argv := append(ExecArgv(d, sock), remoteCmd)
	cmd := exec.Command(argv[0], argv[1:]...)
	out, err := cmd.CombinedOutput()
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return strings.TrimSpace(string(out)), ee.ExitCode()
	}
	if err != nil {
		e.t.Fatal(err)
	}
	return strings.TrimSpace(string(out)), 0
}

func masterPID(t *testing.T, d Dest, sock string) string {
	out, _ := exec.Command(ExecArgv(d, sock, "-O", "check")[0], ExecArgv(d, sock, "-O", "check")[1:]...).CombinedOutput()
	m := regexp.MustCompile(`pid=(\d+)`).FindStringSubmatch(string(out))
	if m == nil {
		t.Fatalf("-O check: %s", out)
	}
	return m[1]
}

func TestIntegrationMasters(t *testing.T) {
	e := setupIntegration(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	alice := e.dest("alice")
	pw := Auth{Password: e.Password}
	bob := e.dest("bob")
	key := Auth{Identity: e.Key}
	t.Cleanup(func() {
		for _, m := range []struct {
			d Dest
			a Auth
		}{{alice, pw}, {bob, key}, {Dest{Host: "abx-alias"}, key}} {
			_ = ExitMaster(context.Background(), m.d, m.a)
		}
		if out, err := exec.Command("pgrep", "-f", e.Base).Output(); err == nil {
			t.Errorf("ssh processes left: %s", out)
		}
	})

	var sock string
	t.Run("password master, askpass once, accept-new", func(t *testing.T) {
		var err error
		sock, err = EnsureMaster(ctx, alice, pw)
		if err != nil {
			t.Fatalf("EnsureMaster: %v\n%s", err, e.Logs())
		}
		if calls := e.askpassCalls(); len(calls) != 1 || !strings.Contains(calls[0], " rc=0 ") || !strings.Contains(calls[0], "alice@127.0.0.1's password:") {
			t.Fatalf("askpass calls: %q", calls)
		}
		if out, rc := e.run(alice, sock, "id -un"); rc != 0 || out != "alice" {
			t.Fatalf("exec: %q rc=%d", out, rc)
		}
		kh, err := os.ReadFile(KnownHostsFile())
		if err != nil || !strings.HasPrefix(string(kh), "[127.0.0.1]:"+e.Port+" ssh-ed25519 ") || strings.Count(string(kh), "\n") != 1 {
			t.Fatalf("own known_hosts: %q %v", kh, err)
		}
		if _, err := os.Stat(filepath.Join(e.Base, "known_hosts.default")); !os.IsNotExist(err) {
			t.Fatalf("config default known_hosts used: %v", err)
		}
		if !strings.HasPrefix(sock, filepath.Join(e.Base, "st", "agentbox", "cm")+"/") {
			t.Fatalf("socket %s not in the state directory", sock)
		}
	})

	t.Run("reuse", func(t *testing.T) {
		start := time.Now()
		s2, err := EnsureMaster(ctx, alice, pw)
		if err != nil || s2 != sock {
			t.Fatalf("EnsureMaster again: %q %v", s2, err)
		}
		if n := len(e.askpassCalls()); n != 1 {
			t.Fatalf("askpass called %d times, want 1", n)
		}
		t.Logf("reuse took %v", time.Since(start))
	})

	t.Run("concurrent first connections authenticate once", func(t *testing.T) {
		if err := ExitMaster(ctx, alice, pw); err != nil {
			t.Fatal(err)
		}
		before := len(e.askpassCalls())
		var wg sync.WaitGroup
		errs := make([]error, 4)
		for i := range errs {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, errs[i] = EnsureMaster(ctx, alice, pw)
			}()
		}
		wg.Wait()
		for _, err := range errs {
			if err != nil {
				t.Fatal(err)
			}
		}
		if n := len(e.askpassCalls()) - before; n != 1 {
			t.Fatalf("askpass called %d times for 4 concurrent EnsureMaster, want 1", n)
		}
	})

	failures := `Failed (password|keyboard-interactive/pam) for alice`
	wrongOnce := func(t *testing.T, d Dest, wantFailure string) {
		t.Helper()
		before := len(e.askpassCalls())
		failedBefore := e.Count(failures)
		methodBefore := e.Count(wantFailure)
		bad := Auth{Password: "wrong-" + randHex(4)}
		_, err := EnsureMaster(ctx, d, bad)
		var f *Failure
		if !errors.As(err, &f) || f.Kind != KindConnect || f.Detail != "authentication failed" {
			t.Fatalf("EnsureMaster with a wrong password: %v", err)
		}
		time.Sleep(500 * time.Millisecond) // let sshd log
		calls := e.askpassCalls()[before:]
		if len(calls) != 1 || !strings.Contains(calls[0], " rc=0 ") {
			t.Fatalf("askpass calls %q, want exactly one answered", calls)
		}
		total, method := e.Count(failures)-failedBefore, e.Count(wantFailure)-methodBefore
		t.Logf("sshd failures for one wrong password: %d (%s: %d)", total, wantFailure, method)
		if total != 1 || method != 1 {
			t.Fatalf("sshd logged %d failures (%d matching %q), want exactly 1\n%s", total, method, wantFailure, e.Logs())
		}
		if strings.Contains(err.Error(), bad.Password) {
			t.Fatal("error contains the password")
		}
	}

	t.Run("wrong password is submitted once", func(t *testing.T) {
		wrongOnce(t, alice, `Failed password for alice`)
	})

	kbd := e.destPort("alice", e.KbdPort)
	t.Cleanup(func() { _ = ExitMaster(context.Background(), kbd, pw) })

	t.Run("keyboard-interactive only server: one retry", func(t *testing.T) {
		before := len(e.askpassCalls())
		failedBefore := e.Count(failures)
		s, err := EnsureMaster(ctx, kbd, pw)
		if err != nil {
			t.Fatalf("EnsureMaster on the keyboard-interactive port: %v\n%s", err, e.Logs())
		}
		calls := e.askpassCalls()[before:]
		if len(calls) != 1 || !strings.Contains(calls[0], "(alice@127.0.0.1) Password:") {
			t.Fatalf("askpass calls %q, want one keyboard-interactive prompt", calls)
		}
		if out, rc := e.run(kbd, s, "id -un"); rc != 0 || out != "alice" {
			t.Fatalf("exec: %q rc=%d", out, rc)
		}
		if n := e.Count(failures) - failedBefore; n != 0 {
			t.Fatalf("sshd logged %d failures for a correct password", n)
		}
		if err := ExitMaster(ctx, kbd, pw); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("keyboard-interactive only server: wrong password is submitted once", func(t *testing.T) {
		wrongOnce(t, kbd, `Failed keyboard-interactive/pam for alice`)
	})

	t.Run("stale socket after local master kill is rebuilt", func(t *testing.T) {
		pid := masterPID(t, alice, sock)
		itRun(t, "kill", "-9", pid)
		time.Sleep(200 * time.Millisecond)
		if _, err := os.Lstat(sock); err != nil {
			t.Fatalf("expected a stale socket: %v", err)
		}
		before := len(e.askpassCalls())
		if _, err := EnsureMaster(ctx, alice, pw); err != nil {
			t.Fatal(err)
		}
		if n := len(e.askpassCalls()) - before; n != 1 {
			t.Fatalf("askpass called %d times, want 1", n)
		}
		if out, rc := e.run(alice, sock, "echo ok"); rc != 0 || out != "ok" {
			t.Fatalf("exec after rebuild: %q %d", out, rc)
		}
	})

	t.Run("renew", func(t *testing.T) {
		old := masterPID(t, alice, sock)
		before := len(e.askpassCalls())
		// The master was created before this point: renew replaces it.
		time.Sleep(10 * time.Millisecond)
		since := time.Now()
		if _, err := RenewMaster(ctx, alice, pw, since); err != nil {
			t.Fatal(err)
		}
		if masterPID(t, alice, sock) == old || len(e.askpassCalls())-before != 1 {
			t.Fatal("RenewMaster did not replace the master")
		}
		// Renewed after since by someone else: reused.
		cur := masterPID(t, alice, sock)
		if _, err := RenewMaster(ctx, alice, pw, since); err != nil {
			t.Fatal(err)
		}
		if masterPID(t, alice, sock) != cur {
			t.Fatal("RenewMaster replaced a master renewed after since")
		}
	})

	t.Run("forward and cancel", func(t *testing.T) {
		lsock := filepath.Join(e.Base, "r.sock")
		ln, err := net.Listen("unix", lsock)
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()
		go func() {
			for {
				c, err := ln.Accept()
				if err != nil {
					return
				}
				fmt.Fprintln(c, "hello-from-local")
				c.Close()
			}
		}()
		spec := "127.0.0.1:0:" + lsock
		port, err := Forward(ctx, alice, sock, "-R", spec)
		if err != nil || port == 0 {
			t.Fatalf("Forward: %d %v", port, err)
		}
		if out, rc := e.run(alice, sock, fmt.Sprintf("socat -T2 - TCP:127.0.0.1:%d </dev/null", port)); rc != 0 || out != "hello-from-local" {
			t.Fatalf("remote connect to forwarded port: %q %d", out, rc)
		}
		if err := CancelForward(ctx, alice, sock, "-R", fmt.Sprintf("127.0.0.1:%d:%s", port, lsock)); err == nil {
			t.Fatal("cancel by allocated port reported success")
		} else {
			t.Logf("cancel by allocated port: %v", err)
		}
		if err := CancelForward(ctx, alice, sock, "-R", spec); err != nil {
			t.Fatalf("cancel: %v", err)
		}
		if err := CancelForward(ctx, alice, sock, "-R", spec); err == nil {
			t.Fatal("second cancel reported success")
		}
		if _, rc := e.run(alice, sock, fmt.Sprintf("socat -T2 - TCP:127.0.0.1:%d </dev/null", port)); rc == 0 {
			t.Fatal("forwarded port still open after cancel")
		}
	})

	t.Run("identity login and alias", func(t *testing.T) {
		if err := CheckIdentity(ctx, e.Key); err != nil {
			t.Fatal(err)
		}
		before := len(e.askpassCalls())
		s, err := EnsureMaster(ctx, bob, key)
		if err != nil {
			t.Fatalf("EnsureMaster bob: %v\n%s", err, e.Logs())
		}
		if out, rc := e.run(bob, s, "id -un"); rc != 0 || out != "bob" {
			t.Fatalf("exec bob: %q %d", out, rc)
		}
		alias := Dest{Host: "abx-alias"}
		sa, err := EnsureMaster(ctx, alias, key)
		if err != nil {
			t.Fatalf("EnsureMaster alias: %v", err)
		}
		if sa == s {
			t.Fatal("alias and explicit destination share a master")
		}
		if out, rc := e.run(alias, sa, "id -un"); rc != 0 || out != "bob" {
			t.Fatalf("exec alias: %q %d", out, rc)
		}
		if n := len(e.askpassCalls()) - before; n != 0 {
			t.Fatalf("askpass called %d times for key logins", n)
		}
	})

	t.Run("missing master fails at once", func(t *testing.T) {
		if err := ExitMaster(ctx, alice, pw); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Lstat(sock); !os.IsNotExist(err) {
			t.Fatalf("socket left after ExitMaster: %v", err)
		}
		acceptedBefore := e.Count(`Accepted |Failed |Connection from`)
		start := time.Now()
		_, rc := e.run(alice, sock, "id -un")
		if rc != 255 || time.Since(start) > 5*time.Second {
			t.Fatalf("exec without master: rc=%d after %v", rc, time.Since(start))
		}
		// A stale socket file (nobody listening) fails the same way.
		l, err := net.Listen("unix", sock)
		if err != nil {
			t.Fatal(err)
		}
		l.(*net.UnixListener).SetUnlinkOnClose(false)
		l.Close()
		if _, rc := e.run(alice, sock, "id -un"); rc != 255 {
			t.Fatalf("exec with stale socket: rc=%d", rc)
		}
		os.Remove(sock)
		time.Sleep(300 * time.Millisecond)
		if n := e.Count(`Accepted |Failed |Connection from`) - acceptedBefore; n != 0 {
			t.Fatalf("sshd saw %d new connections without a master", n)
		}
	})

	t.Run("changed host key", func(t *testing.T) {
		if err := ExitMaster(ctx, bob, key); err != nil {
			t.Fatal(err)
		}
		other := filepath.Join(e.Base, "otherhost")
		itRun(t, "ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-f", other)
		otherPub, _ := os.ReadFile(other + ".pub")
		f := strings.Fields(string(otherPub))
		entry := fmt.Sprintf("[127.0.0.1]:%s %s %s\n", e.Port, f[0], f[1])
		if err := os.WriteFile(KnownHostsFile(), []byte(entry), 0o600); err != nil {
			t.Fatal(err)
		}
		_, err := EnsureMaster(ctx, bob, key)
		var fl *Failure
		if !errors.As(err, &fl) || fl.Kind != KindHostKey {
			t.Fatalf("EnsureMaster with a changed host key: %v", err)
		}
		want := fmt.Sprintf("ssh-keygen -R '[127.0.0.1]:%s' -f %s", e.Port, KnownHostsFile())
		if !strings.Contains(fl.Detail, want) {
			t.Fatalf("detail %q lacks %q", fl.Detail, want)
		}
		t.Logf("agent message: %s", fl.AgentMessage("db", "cistn02"))
		if kh, _ := os.ReadFile(KnownHostsFile()); string(kh) != entry {
			t.Fatalf("known_hosts modified: %q", kh)
		}
		// Following the hint recovers.
		itRun(t, "ssh-keygen", "-R", "[127.0.0.1]:"+e.Port, "-f", KnownHostsFile())
		if _, err := EnsureMaster(ctx, bob, key); err != nil {
			t.Fatalf("after removing the old entry: %v", err)
		}
	})
}
