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
		// The wrapper creates the file empty before Start and fills it
		// in afterwards; wait for the pid itself.
		data, err := os.ReadFile(pidPath)
		if text := strings.TrimSpace(string(data)); err == nil && text != "" {
			pid, _ = strconv.Atoi(text)
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("pid never published")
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
// land in $HOME before the CLI spawns (docs/design/agent-config.md §3).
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
		[]byte(`{"version":7,"install":[".config/x/s.json"]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if code := runWrapped([]string{"sh", "-c", `test -f "$HOME/.config/x/s.json"`}); code != 0 {
		t.Fatalf("runWrapped = %d; aux file not installed", code)
	}
}

func TestAuxProtocolContract(t *testing.T) {
	if auxfiles.ProtocolFlag != "--aux-protocol" || auxfiles.ProtocolVersion != 10 {
		t.Fatalf("protocol contract drifted: %s %d", auxfiles.ProtocolFlag, auxfiles.ProtocolVersion)
	}
}

func TestRunWrappedRequiredFileFailureAborts(t *testing.T) {
	pidDir = t.TempDir()
	home := t.TempDir()
	t.Setenv("AGENTBOX_EXEC_ID", "reqfail1")
	t.Setenv("HOME", home)

	if err := os.WriteFile(filepath.Join(pidDir, "reqfail1.files.json"),
		[]byte(`{"version":7,"required":[{"source":"reqfail1.missing","guest":".gemini/tok"}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	ranMarker := filepath.Join(home, "cli-ran")
	code := runWrapped([]string{"sh", "-c", `touch "` + ranMarker + `"`})
	if code != 90 {
		t.Fatalf("runWrapped = %d, want 90 on required install failure", code)
	}
	if _, err := os.Stat(ranMarker); !os.IsNotExist(err) {
		t.Fatal("CLI was executed despite required file install failure")
	}
	if _, err := os.Stat(filepath.Join(pidDir, "reqfail1.pid")); !os.IsNotExist(err) {
		t.Fatal("pid file not removed after required file install failure")
	}
}

func TestRunWrappedRequiredFileInstallsAndCleansUpOnExit(t *testing.T) {
	pidDir = t.TempDir()
	home := t.TempDir()
	t.Setenv("AGENTBOX_EXEC_ID", "reqok1")
	t.Setenv("HOME", home)

	guest := ".gemini/antigravity-cli/antigravity-oauth-token"
	if err := os.WriteFile(filepath.Join(pidDir, "reqok1.agy-oauth-token"), []byte("tok-body"), 0o600); err != nil {
		t.Fatal(err)
	}
	manifest := `{"version":7,"required":[{"source":"reqok1.agy-oauth-token","guest":"` + guest + `"}],"cleanupCli":"agy","cleanupPaths":["` + guest + `"]}`
	if err := os.WriteFile(filepath.Join(pidDir, "reqok1.files.json"), []byte(manifest), 0o600); err != nil {
		t.Fatal(err)
	}

	code := runWrapped([]string{"sh", "-c", `test "$(cat "$HOME/` + guest + `")" = "tok-body"`})
	if code != 0 {
		t.Fatalf("runWrapped = %d; required file not visible to CLI", code)
	}
	if _, err := os.Stat(filepath.Join(home, filepath.FromSlash(guest))); !os.IsNotExist(err) {
		t.Fatal("ephemeral credential file not deleted after CLI exit")
	}
}

func TestRunWrappedCleanupConcurrentSessions(t *testing.T) {
	const guest = ".gemini/antigravity-cli/antigravity-oauth-token"

	t.Run("same CLI live sibling preserves file", func(t *testing.T) {
		pidDir = t.TempDir()
		home := t.TempDir()
		t.Setenv("AGENTBOX_EXEC_ID", "cur1")
		t.Setenv("HOME", home)

		sibling := exec.Command("sleep", "30")
		sibling.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		if err := sibling.Start(); err != nil {
			t.Fatal(err)
		}
		defer func() {
			_ = syscall.Kill(-sibling.Process.Pid, syscall.SIGKILL)
			_ = sibling.Wait()
		}()
		if err := os.WriteFile(filepath.Join(pidDir, "sib1.pid"), []byte(strconv.Itoa(sibling.Process.Pid)), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(pidDir, "sib1.lock"), []byte("agy\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		if err := os.WriteFile(filepath.Join(pidDir, "cur1.tok"), []byte("tok"), 0o600); err != nil {
			t.Fatal(err)
		}
		manifest := `{"version":7,"required":[{"source":"cur1.tok","guest":"` + guest + `"}],"cleanupCli":"agy","cleanupPaths":["` + guest + `"]}`
		if err := os.WriteFile(filepath.Join(pidDir, "cur1.files.json"), []byte(manifest), 0o600); err != nil {
			t.Fatal(err)
		}

		if code := runWrapped([]string{"true"}); code != 0 {
			t.Fatalf("runWrapped = %d", code)
		}
		target := filepath.Join(home, filepath.FromSlash(guest))
		if _, err := os.Stat(target); err != nil {
			t.Fatalf("file deleted while same-CLI sibling was alive: %v", err)
		}

		// Once the sibling dies, cleanupResidual removes the file.
		_ = syscall.Kill(-sibling.Process.Pid, syscall.SIGKILL)
		_ = sibling.Wait()
		if code := cleanupResidual("agy", []string{guest}); code != 0 {
			t.Fatalf("cleanupResidual = %d", code)
		}
		if _, err := os.Stat(target); !os.IsNotExist(err) {
			t.Fatal("file not deleted after last sibling exited")
		}
	})

	t.Run("different CLI live sibling does not prevent deletion", func(t *testing.T) {
		pidDir = t.TempDir()
		home := t.TempDir()
		t.Setenv("AGENTBOX_EXEC_ID", "cur2")
		t.Setenv("HOME", home)

		sibling := exec.Command("sleep", "30")
		sibling.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		if err := sibling.Start(); err != nil {
			t.Fatal(err)
		}
		defer func() {
			_ = syscall.Kill(-sibling.Process.Pid, syscall.SIGKILL)
			_ = sibling.Wait()
		}()
		if err := os.WriteFile(filepath.Join(pidDir, "sib2.pid"), []byte(strconv.Itoa(sibling.Process.Pid)), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(pidDir, "sib2.lock"), []byte("claude\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		if err := os.WriteFile(filepath.Join(pidDir, "cur2.tok"), []byte("tok"), 0o600); err != nil {
			t.Fatal(err)
		}
		manifest := `{"version":7,"required":[{"source":"cur2.tok","guest":"` + guest + `"}],"cleanupCli":"agy","cleanupPaths":["` + guest + `"]}`
		if err := os.WriteFile(filepath.Join(pidDir, "cur2.files.json"), []byte(manifest), 0o600); err != nil {
			t.Fatal(err)
		}

		if code := runWrapped([]string{"true"}); code != 0 {
			t.Fatalf("runWrapped = %d", code)
		}
		target := filepath.Join(home, filepath.FromSlash(guest))
		if _, err := os.Stat(target); !os.IsNotExist(err) {
			t.Fatal("file not deleted when only a different CLI sibling was alive")
		}
	})
}

// A manifest that declares an ephemeral path without installing it (agy in
// API key mode) drops residue before the CLI starts, unless another live
// session of the same CLI still uses the file.
func TestRunWrappedPreStartCleanup(t *testing.T) {
	const guest = ".gemini/antigravity-cli/antigravity-oauth-token"
	manifest := `{"version":7,"cleanupCli":"agy","cleanupPaths":["` + guest + `"]}`
	setup := func(t *testing.T, id string) (string, string) {
		pidDir = t.TempDir()
		home := t.TempDir()
		t.Setenv("AGENTBOX_EXEC_ID", id)
		t.Setenv("HOME", home)
		target := filepath.Join(home, filepath.FromSlash(guest))
		if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(target, []byte("residual"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(pidDir, id+".files.json"), []byte(manifest), 0o600); err != nil {
			t.Fatal(err)
		}
		return home, target
	}

	t.Run("no live sibling: CLI never sees residue", func(t *testing.T) {
		_, target := setup(t, "key1")
		if code := runWrapped([]string{"sh", "-c", `test ! -e "$1"`, "sh", target}); code != 0 {
			t.Fatalf("CLI saw residual token (exit %d)", code)
		}
		if _, err := os.Stat(target); !os.IsNotExist(err) {
			t.Fatalf("residual token not removed: %v", err)
		}
	})

	t.Run("live OAuth sibling keeps its token", func(t *testing.T) {
		_, target := setup(t, "key2")
		sibling := exec.Command("sleep", "30")
		sibling.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		if err := sibling.Start(); err != nil {
			t.Fatal(err)
		}
		defer func() {
			_ = syscall.Kill(-sibling.Process.Pid, syscall.SIGKILL)
			_ = sibling.Wait()
		}()
		if err := os.WriteFile(filepath.Join(pidDir, "oauth1.pid"), []byte(strconv.Itoa(sibling.Process.Pid)), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(pidDir, "oauth1.lock"), []byte("agy\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if code := runWrapped([]string{"true"}); code != 0 {
			t.Fatalf("runWrapped = %d", code)
		}
		if _, err := os.Stat(target); err != nil {
			t.Fatalf("API key session removed a live OAuth session's token: %v", err)
		}
	})
}

func TestCleanupResidualMode(t *testing.T) {
	pidDir = t.TempDir()
	home := t.TempDir()
	t.Setenv("HOME", home)

	const guest = ".gemini/antigravity-cli/antigravity-oauth-token"
	target := filepath.Join(home, filepath.FromSlash(guest))
	if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(target, []byte("residual"), 0o600); err != nil {
		t.Fatal(err)
	}

	// With a live session of agy, --cleanup-residual preserves the file.
	live := exec.Command("sleep", "30")
	live.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := live.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = syscall.Kill(-live.Process.Pid, syscall.SIGKILL)
		_ = live.Wait()
	}()
	_ = os.WriteFile(filepath.Join(pidDir, "live1.pid"), []byte(strconv.Itoa(live.Process.Pid)), 0o600)
	_ = os.WriteFile(filepath.Join(pidDir, "live1.lock"), []byte("agy\n"), 0o600)

	if code := cleanupResidual("agy", []string{guest}); code != 0 {
		t.Fatalf("cleanupResidual = %d", code)
	}
	if _, err := os.Stat(target); err != nil {
		t.Fatalf("cleanupResidual removed file while live session existed: %v", err)
	}

	// Once idle, --cleanup-residual removes the file.
	_ = syscall.Kill(-live.Process.Pid, syscall.SIGKILL)
	_ = live.Wait()
	if code := cleanupResidual("agy", []string{guest}); code != 0 {
		t.Fatalf("cleanupResidual = %d", code)
	}
	if _, err := os.Stat(target); !os.IsNotExist(err) {
		t.Fatal("cleanupResidual did not remove residual file when idle")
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
// once the pid lands (docs/design/session-execution.md §4).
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
