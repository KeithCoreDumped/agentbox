//go:build darwin || linux

package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"github.com/KeithCoreDumped/agentbox/internal/auxfiles"
)

// TestMain doubles as the helper processes of the TTY test
// (main_linux_test.go), then pins stdinIsCtty for everything else so the
// terminal `go test` may run under never reaches runWrapped.
var uvTestHelper = func() {}

func TestMain(m *testing.M) {
	uvTestHelper()
	if len(os.Args) == 2 && os.Args[1] == helperCheckFG {
		// Grandchild: exit 0 iff this process group owns the terminal.
		var pgrp int32
		_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, 0, uintptr(syscall.TIOCGPGRP), uintptr(unsafe.Pointer(&pgrp)))
		if errno != 0 || int(pgrp) != syscall.Getpgrp() {
			os.Exit(1)
		}
		os.Exit(0)
	}
	if os.Getenv(helperWrapEnv) == "1" {
		// Child: session leader on a pty, like `docker exec -t`.
		os.Exit(runWrapped([]string{os.Args[0], helperCheckFG}))
	}
	stdinIsCtty = func() bool { return false }
	os.Exit(m.Run())
}

const (
	helperCheckFG = "__agentbox_exec_check_fg"
	helperWrapEnv = "AGENTBOX_EXEC_TEST_WRAP"
)

func TestRunWrappedForwardsExitCode(t *testing.T) {
	pidDir = t.TempDir()
	if code := runWrapped([]string{"sh", "-c", "exit 3"}); code != 3 {
		t.Fatalf("runWrapped = %d, want 3", code)
	}
}

func TestRunWrappedSignalExitCode(t *testing.T) {
	pidDir = t.TempDir()
	// The child dies by SIGTERM: the wrapper must report 128+15.
	if code := runWrapped([]string{"sh", "-c", "kill -TERM $$"}); code != 143 {
		t.Fatalf("runWrapped = %d, want 143", code)
	}
}

func TestRunWrappedWritesAndRemovesPID(t *testing.T) {
	pidDir = t.TempDir()
	t.Setenv("AGENTBOX_EXEC_ID", "testid1")

	done := make(chan int, 1)
	go func() { done <- runWrapped([]string{"sleep", "30"}) }()

	pidPath := filepath.Join(pidDir, "testid1.pid")
	var pid int
	for deadline := time.Now().Add(5 * time.Second); ; {
		data, err := os.ReadFile(pidPath)
		if err == nil {
			pid, _ = strconv.Atoi(strings.TrimSpace(string(data)))
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("pid file never appeared")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if pid <= 1 {
		t.Fatalf("pid file = %d", pid)
	}
	// The child must be its own process-group leader.
	if pgid, err := syscall.Getpgid(pid); err != nil || pgid != pid {
		t.Fatalf("Getpgid(%d) = %d, %v; want pgid == pid", pid, pgid, err)
	}

	if code := killSession("testid1"); code != 0 {
		t.Fatalf("killSession = %d", code)
	}
	if code := <-done; code != 143 {
		t.Fatalf("runWrapped after kill = %d, want 143", code)
	}
	if groupAlive(pid) {
		t.Fatal("process group still alive after killSession")
	}
	if _, err := os.Stat(pidPath); !os.IsNotExist(err) {
		t.Fatal("pid file not removed after child exit")
	}
}

// TestRunWrappedInstallsAuxFiles: the host-staged manifest + snapshot
// land in $HOME before the CLI spawns (design 02 §8.4).
func TestRunWrappedInstallsAuxFiles(t *testing.T) {
	pidDir = t.TempDir()
	origFilesDir := filesDir
	filesDir = t.TempDir()
	t.Cleanup(func() { filesDir = origFilesDir })
	home := t.TempDir()
	t.Setenv("AGENTBOX_EXEC_ID", "inst1")
	t.Setenv("HOME", home)

	staged := filepath.Join(filesDir, "snapshots", "inst1", ".config", "x")
	if err := os.MkdirAll(staged, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(staged, "s.json"), []byte("cfg"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pidDir, "inst1.files.json"),
		[]byte(`{"version":5,"install":[".config/x/s.json"]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if code := runWrapped([]string{"sh", "-c", `test -f "$HOME/.config/x/s.json"`}); code != 0 {
		t.Fatalf("runWrapped = %d; aux file not installed", code)
	}
}

func TestAuxProtocolContract(t *testing.T) {
	if auxfiles.ProtocolFlag != "--aux-protocol" || auxfiles.ProtocolVersion != 5 {
		t.Fatalf("protocol contract drifted: %s %d", auxfiles.ProtocolFlag, auxfiles.ProtocolVersion)
	}
}

func TestKillSessionNoPidFile(t *testing.T) {
	pidDir = t.TempDir()
	pidPublishWait = 100 * time.Millisecond
	if code := killSession("nosuch"); code != 0 {
		t.Fatalf("killSession = %d, want 0 for missing pid file", code)
	}
}

// TestKillSessionWaitsForPublish: a pid file created empty (wrapper
// between createPIDFile and Start) must be waited out — the kill fires
// once the pid lands (design 03 §4).
func TestKillSessionWaitsForPublish(t *testing.T) {
	pidDir = t.TempDir()
	pidPublishWait = 3 * time.Second

	// Spawn a detached process group standing in for the CLI.
	cmd := exec.Command("sleep", "30")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer cmd.Process.Kill()
	go cmd.Wait()

	pidPath := filepath.Join(pidDir, "pending.pid")
	f, err := os.Create(pidPath) // empty: initializing
	if err != nil {
		t.Fatal(err)
	}
	f.Close()
	go func() {
		time.Sleep(100 * time.Millisecond)
		os.WriteFile(pidPath, []byte(strconv.Itoa(cmd.Process.Pid)), 0o600)
	}()

	start := time.Now()
	if code := killSession("pending"); code != 0 {
		t.Fatalf("killSession = %d", code)
	}
	if time.Since(start) < 100*time.Millisecond {
		t.Fatal("killSession did not wait for the pid to be published")
	}
	if groupAlive(cmd.Process.Pid) {
		t.Fatal("process group still alive after killSession")
	}
}

// A pid file containing 1 (or junk) must never result in a signal:
// kill(-1) would target every process in the container.
func TestKillSessionGuardsBadPID(t *testing.T) {
	pidDir = t.TempDir()
	for _, content := range []string{"1", "0", "-1", "garbage"} {
		name := "bad" + strings.NewReplacer("-", "m").Replace(content)
		if err := os.WriteFile(filepath.Join(pidDir, name+".pid"), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		if code := killSession(name); code != 90 {
			t.Fatalf("killSession(pid=%q) = %d, want 90", content, code)
		}
	}
}

func TestValidExecID(t *testing.T) {
	for _, ok := range []string{"a84d21c7e2f1", "exec-1_2.3"} {
		if !validExecID(ok) {
			t.Errorf("validExecID(%q) = false", ok)
		}
	}
	for _, bad := range []string{"", "..", "../x", "a/b", `a\b`, strings.Repeat("x", 200)} {
		if validExecID(bad) {
			t.Errorf("validExecID(%q) = true", bad)
		}
	}
}

func TestSandboxEnv(t *testing.T) {
	for _, tc := range []struct {
		uid  int
		env  []string
		want string
	}{
		{0, []string{"HOME=/home/alice"}, "HOME=/home/alice,IS_SANDBOX=1"},
		{0, []string{"IS_SANDBOX="}, "IS_SANDBOX="},
		{0, []string{"IS_SANDBOX=0"}, "IS_SANDBOX=0"},
		{1000, []string{"HOME=/home/alice"}, "HOME=/home/alice"},
	} {
		if got := strings.Join(sandboxEnv(tc.env, tc.uid), ","); got != tc.want {
			t.Fatalf("sandbox env = %q, want %q", got, tc.want)
		}
	}
}

func TestNormalizeUmask(t *testing.T) {
	orig := syscall.Umask(0o022)
	t.Cleanup(func() { syscall.Umask(orig) })
	for _, tc := range []struct {
		set  int
		want string
	}{{0, "0022"}, {0o077, "0077"}, {0o002, "0002"}} {
		syscall.Umask(tc.set)
		normalizeUmask()
		out, err := exec.Command("sh", "-c", "umask").Output()
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.TrimSpace(string(out)); got != tc.want {
			t.Errorf("umask %04o: child umask = %s, want %s", tc.set, got, tc.want)
		}
	}
}
