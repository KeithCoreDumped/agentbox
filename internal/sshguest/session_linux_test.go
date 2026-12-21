//go:build linux

package sshguest

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// TestMain doubles the test binary as agentbox-exec.
func TestMain(m *testing.M) {
	if len(os.Args) > 1 {
		cfg := Config{Dir: os.Getenv("TEST_EXEC_DIR"), Env: os.Environ(), Grace: 500 * time.Millisecond}
		switch os.Args[1] {
		case SessionFlag:
			os.Exit(SessionMain(cfg, os.Args[2:]))
		case HangupFlag:
			os.Exit(HangupMain(cfg, os.Args[2], os.Args[3:], os.Stdout))
		case SignalFlag:
			os.Exit(SignalMain(cfg, os.Args[2], os.Args[3]))
		case SFTPFlag:
			os.Exit(SFTPMain(os.Stdin, os.Stdout))
		}
	}
	os.Exit(m.Run())
}

func helperCmd(t *testing.T, dir string, args ...string) *exec.Cmd {
	t.Helper()
	cmd := exec.Command(os.Args[0], args...)
	cmd.Env = append(os.Environ(), "TEST_EXEC_DIR="+dir, "SHELL=/bin/sh", "AGENTBOX_EXEC_ID=outer")
	// docker exec starts the helper as a session leader.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	return cmd
}

func runSession(t *testing.T, dir string, spec SessionSpec, stdin string) (string, string, int) {
	t.Helper()
	cmd := helperCmd(t, dir, append([]string{SessionFlag}, spec.Args()...)...)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	cmd.Stdin = strings.NewReader(stdin)
	err := cmd.Run()
	code := 0
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		code = ee.ExitCode()
	} else if err != nil {
		t.Fatal(err)
	}
	return out.String(), errb.String(), code
}

func strp(s string) *string { return &s }

func TestSessionExecEnvAndStatus(t *testing.T) {
	dir := t.TempDir()
	out, errOut, code := runSession(t, dir, SessionSpec{
		ID:      "e1.ssh1",
		Env:     [][2]string{{"FOO_TEST", "bar baz"}},
		Command: strp(`printf '%s|%s|%s|%s' "$FOO_TEST" "${SSH_CONNECTION:+set}" "${SSH_TTY-unset}" "${AGENTBOX_EXEC_ID-unset}"; cat; exit 7`),
	}, "in")
	if out != "bar baz|set|unset|unsetin" || code != 7 {
		t.Fatalf("out %q code %d stderr %q", out, code, errOut)
	}
	if _, err := os.Stat(filepath.Join(dir, "e1.ssh1.pid")); !os.IsNotExist(err) {
		t.Fatalf("pid file left: %v", err)
	}
}

func TestSessionSignalExit(t *testing.T) {
	_, _, code := runSession(t, t.TempDir(), SessionSpec{ID: "e1.ssh1", Command: strp("kill -TERM $$")}, "")
	if code != 128+15 {
		t.Fatalf("code %d", code)
	}
}

func TestSessionReportsDetachedOnExit(t *testing.T) {
	out, errOut, code := runSession(t, t.TempDir(), SessionSpec{ID: "e1.ssh1",
		Command: strp("setsid sleep 31 >/dev/null 2>&1 & sleep 32 >/dev/null 2>&1 & echo started")}, "")
	re := regexp.MustCompile(`agentbox: detached process still running: pid (\d+) `)
	ms := re.FindAllStringSubmatch(errOut, -1)
	for _, m := range ms {
		pid, _ := strconv.Atoi(m[1])
		_ = syscall.Kill(pid, syscall.SIGKILL)
	}
	if out != "started\n" || code != 0 || len(ms) != 2 || !strings.Contains(errOut, DetachedHint) {
		t.Fatalf("out %q code %d stderr %q", out, code, errOut)
	}
}

// startLong starts a session that prints "ready" and keeps running.
func startLong(t *testing.T, dir, sid, script string) (*exec.Cmd, *os.File) {
	t.Helper()
	cmd := helperCmd(t, dir, append([]string{SessionFlag}, SessionSpec{ID: sid, Command: &script}.Args()...)...)
	// A file, not a buffer: detached processes keep stderr open.
	errf, err := os.CreateTemp(dir, "stderr")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = errf.Close() })
	cmd.Stderr = errf
	stdout, _ := cmd.StdoutPipe()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	if line, err := bufio.NewReader(stdout).ReadString('\n'); err != nil || line != "ready\n" {
		t.Fatalf("session did not start: %q %v; stderr in %s", line, err, errf.Name())
	}
	go func() { _, _ = io.Copy(io.Discard, stdout) }()
	return cmd, errf
}

func TestHangupAll(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(dir, "hup")
	c1, _ := startLong(t, dir, "e2.ssh1", "trap 'touch "+marker+"; exit 1' HUP; setsid sh -c 'exec sleep 33' & echo ready; while :; do sleep 0.1; done")
	c2, _ := startLong(t, dir, "e2.ssh2", "trap '' HUP; echo ready; exec sleep 34")
	if !HasSessions(dir, "e2") || HasSessions(dir, "e3") {
		t.Fatal("HasSessions")
	}
	start := time.Now()
	hang := helperCmd(t, dir, HangupFlag, "e2")
	out, err := hang.Output()
	if err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d > 4*time.Second {
		t.Fatalf("hangup took %v", d)
	}
	_ = c1.Wait()
	_ = c2.Wait()
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("session did not get SIGHUP: %v", err)
	}
	b, err := os.ReadFile(filepath.Join(dir, "e2.detached"))
	if err != nil {
		t.Fatal(err)
	}
	var list []DetachedProcess
	if err := json.Unmarshal(b, &list); err != nil {
		t.Fatal(err)
	}
	for _, p := range list {
		defer syscall.Kill(p.PID, syscall.SIGKILL)
	}
	var cmds []string
	for _, p := range list {
		cmds = append(cmds, p.Cmd)
		if err := syscall.Kill(p.PID, 0); err != nil {
			t.Fatalf("detached process %d was killed: %v", p.PID, err)
		}
	}
	if strings.Join(cmds, ",") != "sleep 33,sleep 34" {
		t.Fatalf("detached %s", b)
	}
	if !strings.Contains(string(out), "detached process left running after disconnect: pid "+strconv.Itoa(list[0].PID)) {
		t.Fatalf("hangup output %q", out)
	}
	left, _ := filepath.Glob(filepath.Join(dir, "e2.ssh*"))
	if len(left) != 0 {
		t.Fatalf("files left %v", left)
	}
}

func TestHangupEmptyWritesReport(t *testing.T) {
	dir := t.TempDir()
	if err := helperCmd(t, dir, HangupFlag, "e4").Run(); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(dir, "e4.detached"))
	if err != nil || strings.TrimSpace(string(b)) != "[]" {
		t.Fatalf("%q %v", b, err)
	}
}

func TestHangupOneAndStalePID(t *testing.T) {
	dir := t.TempDir()
	// A stale pid file naming a live process that is no helper.
	if err := os.WriteFile(filepath.Join(dir, "e5.ssh9.pid"), []byte(strconv.Itoa(os.Getpid())+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	c, _ := startLong(t, dir, "e5.ssh1", "echo ready; while :; do sleep 0.1; done")
	if err := helperCmd(t, dir, HangupFlag, "e5", "e5.ssh1").Run(); err != nil {
		t.Fatal(err)
	}
	if err := c.Wait(); err == nil {
		t.Fatal("session exited 0 after hangup")
	}
	if _, err := os.Stat(filepath.Join(dir, "e5.ssh1.detached")); err != nil {
		t.Fatalf("per-session report: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "e5.detached")); !os.IsNotExist(err) {
		t.Fatal("merged report written for a single-session hangup")
	}
	if err := helperCmd(t, dir, HangupFlag, "e5").Run(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "e5.ssh9.pid")); !os.IsNotExist(err) {
		t.Fatal("stale pid file kept")
	}
}

func TestSignal(t *testing.T) {
	dir := t.TempDir()
	c, _ := startLong(t, dir, "e6.ssh1", "trap 'exit 42' USR1; echo ready; while :; do sleep 0.1; done")
	deadline := time.Now().Add(3 * time.Second)
	for {
		if _, cmdPID, ok := sessionPIDs(filepath.Join(dir, "e6.ssh1.pid")); ok && cmdPID > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("command pid not published")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if out, err := helperCmd(t, dir, SignalFlag, "e6.ssh1", "USR1").CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	err := c.Wait()
	var ee *exec.ExitError
	if !errors.As(err, &ee) || ee.ExitCode() != 42 {
		t.Fatalf("err %v", err)
	}
	if err := helperCmd(t, dir, SignalFlag, "e6.ssh1", "USR1").Run(); err == nil {
		t.Fatal("signal to a finished session succeeded")
	}
}
