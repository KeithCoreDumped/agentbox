//go:build darwin || linux

package shim

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// These tests prove host passthrough does not break the real CLI: they
// re-run this test binary as a helper subprocess whose PATH contains a
// fake `claude` script plus shim-dir and rogue-copy traps, and let
// shim.Run syscall.Exec into it.

// TestHelperProcess is the subprocess entrypoint; it exits via Run (or
// via exec replacement into the real CLI).
func TestHelperProcess(t *testing.T) {
	if os.Getenv("AGENTBOX_TEST_HELPER") != "1" {
		return
	}
	var argv []string
	if err := json.Unmarshal([]byte(os.Getenv("AGENTBOX_TEST_ARGV")), &argv); err != nil {
		os.Exit(99)
	}
	os.Exit(Run(Role(os.Getenv("AGENTBOX_TEST_ROLE")), argv))
}

type helperEnv struct {
	home    string // also XDG_STATE_HOME parent
	shimDir string
	path    string
	extra   []string
}

// setupHelper builds a hermetic environment: HOME and XDG_STATE_HOME
// under a temp dir (so logs land there), a private shim dir containing a
// claude symlink to this test binary, a rogue dir with another symlink
// to self (same-file guard), and a real dir with an executable script.
func setupHelper(t *testing.T, script string) helperEnv {
	t.Helper()
	tmp := t.TempDir()
	home := filepath.Join(tmp, "home")
	shimDir := filepath.Join(home, ".local", "lib", "agentbox", "bin")
	rogue := filepath.Join(tmp, "rogue")
	real := filepath.Join(tmp, "real")
	for _, d := range []string{shimDir, rogue, real} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{shimDir, rogue} {
		if err := os.Symlink(self, filepath.Join(dir, "claude")); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(real, "claude"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return helperEnv{
		home:    home,
		shimDir: shimDir,
		path:    strings.Join([]string{shimDir, rogue, real}, string(os.PathListSeparator)),
	}
}

func (h helperEnv) run(t *testing.T, argv []string, extra ...string) (string, string, int) {
	t.Helper()
	encoded, _ := json.Marshal(argv)
	env := []string{
		"AGENTBOX_TEST_HELPER=1",
		"AGENTBOX_TEST_ROLE=claude",
		"AGENTBOX_TEST_ARGV=" + string(encoded),
		"HOME=" + h.home,
		"XDG_STATE_HOME=" + filepath.Join(h.home, "state"),
		"PATH=" + h.path,
	}
	env = append(env, extra...)
	cmd := exec.Command(os.Args[0], "-test.run=TestHelperProcess")
	cmd.Env = env
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	code := 0
	if ee, ok := err.(*exec.ExitError); ok {
		code = ee.ExitCode()
	} else if err != nil {
		t.Fatalf("helper process: %v", err)
	}
	return stdout.String(), stderr.String(), code
}

func (h helperEnv) logFile() string {
	return filepath.Join(h.home, "state", "agentbox", "logs", "agentbox.jsonl")
}

const fakeCLI = `#!/bin/sh
echo "argv:$@"
echo "path:$PATH"
echo "depth:${AGENTBOX_SHIM_DEPTH:-unset}"
echo "mode:${AGENTBOX_MODE:-unset}"
exit 42
`

func TestPassthroughExecsRealCLI(t *testing.T) {
	h := setupHelper(t, fakeCLI)
	stdout, stderr, code := h.run(t, []string{"claude", "--print", "secret prompt"},
		"AGENTBOX_MODE=host", "AGENTBOX_SHIM_DEPTH=2")
	if code != 42 {
		t.Fatalf("exit code = %d, want 42 (stderr: %s)", code, stderr)
	}
	if !strings.Contains(stdout, "argv:--print secret prompt") {
		t.Errorf("argv not forwarded verbatim: %q", stdout)
	}
	if !strings.Contains(stdout, "depth:3") {
		t.Errorf("AGENTBOX_SHIM_DEPTH should increment to 3: %q", stdout)
	}
	if !strings.Contains(stdout, "mode:unset") {
		t.Errorf("AGENTBOX_MODE must not propagate: %q", stdout)
	}
	if strings.Contains(stdout, "path:"+h.shimDir) || strings.Contains(stdout, ":"+h.shimDir) {
		t.Errorf("shim dir must be removed from child PATH: %q", stdout)
	}
	// One passthrough record was written before exec.
	data, err := os.ReadFile(h.logFile())
	if err != nil {
		t.Fatalf("log file: %v", err)
	}
	var e map[string]any
	if err := json.Unmarshal(bytes.TrimSpace(data), &e); err != nil {
		t.Fatalf("log line: %v", err)
	}
	if e["event"] != "passthrough" || e["mode"] != "host" || e["reason"] != "mode-override" {
		t.Errorf("unexpected log record: %s", data)
	}
	shape, _ := e["argShape"].([]any)
	if len(shape) != 2 || shape[0] != "--print" || shape[1] != "<arg>" {
		t.Errorf("argShape must redact the prompt: %v", shape)
	}
	if _, ok := e["errorCategory"]; !ok || e["errorCategory"] != nil {
		t.Errorf("errorCategory should be null: %v", e["errorCategory"])
	}
}

func TestPassthroughVersionProbe(t *testing.T) {
	h := setupHelper(t, fakeCLI)
	stdout, _, code := h.run(t, []string{"claude", "--version"})
	if code != 42 || !strings.Contains(stdout, "argv:--version") {
		t.Fatalf("version probe should passthrough: code=%d out=%q", code, stdout)
	}
	data, err := os.ReadFile(h.logFile())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `"reason":"version-probe"`) {
		t.Errorf("want reason version-probe in log: %s", data)
	}
}

func TestPassthroughCommandNotFound(t *testing.T) {
	tmp := t.TempDir()
	h := helperEnv{
		home:    filepath.Join(tmp, "home"),
		shimDir: filepath.Join(tmp, "shim"),
		path:    filepath.Join(tmp, "empty"),
	}
	os.MkdirAll(h.path, 0o755)
	_, stderr, code := h.run(t, []string{"claude", "chat"})
	if code != 127 {
		t.Fatalf("exit code = %d, want 127", code)
	}
	if strings.TrimSpace(stderr) != "claude: command not found" {
		t.Fatalf("stderr = %q, want shell-style not-found", stderr)
	}
}

func TestRecursionDepthLimit(t *testing.T) {
	h := setupHelper(t, fakeCLI)
	_, stderr, code := h.run(t, []string{"claude"}, "AGENTBOX_SHIM_DEPTH=4")
	if code != 91 {
		t.Fatalf("exit code = %d, want 91", code)
	}
	if !strings.Contains(stderr, "recursion") {
		t.Fatalf("stderr = %q", stderr)
	}
	// Even a rejected invocation leaves a host-side record.
	data, err := os.ReadFile(h.logFile())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `"event":"reject"`) || !strings.Contains(string(data), `"reason":"depth-limit"`) {
		t.Errorf("want reject/depth-limit record: %s", data)
	}
}

func TestManagedModeNotYetImplemented(t *testing.T) {
	h := setupHelper(t, fakeCLI)
	_, stderr, code := h.run(t, []string{"claude"}, "AGENTBOX_MODE=managed")
	if code != 90 {
		t.Fatalf("exit code = %d, want 90", code)
	}
	if !strings.Contains(stderr, "not yet implemented") {
		t.Fatalf("stderr = %q", stderr)
	}
	data, err := os.ReadFile(h.logFile())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `"event":"reject"`) || !strings.Contains(string(data), `"mode":"managed"`) {
		t.Errorf("want reject/managed record: %s", data)
	}
}

func TestUnreadableWorkspaceStateFailsClosed(t *testing.T) {
	h := setupHelper(t, fakeCLI)
	stateDir := filepath.Join(h.home, "state", "agentbox")
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stateDir, "workspaces.json"), []byte("{corrupt"), 0o600); err != nil {
		t.Fatal(err)
	}
	stdout, stderr, code := h.run(t, []string{"claude", "chat"})
	if code != 93 {
		t.Fatalf("exit code = %d, want 93 (must not fall back to host)", code)
	}
	if stdout != "" || !strings.Contains(stderr, "cannot read workspace state") {
		t.Fatalf("must fail closed, stdout=%q stderr=%q", stdout, stderr)
	}
	data, err := os.ReadFile(h.logFile())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `"reason":"state-error"`) {
		t.Errorf("want state-error record: %s", data)
	}
}
