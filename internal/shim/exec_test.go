//go:build darwin || linux

package shim

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/KeithCoreDumped/agentbox/internal/workspace"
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
	return h.runCwd(t, "", argv, extra...)
}

func (h helperEnv) runCwd(t *testing.T, dir string, argv []string, extra ...string) (string, string, int) {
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
	cmd.Dir = dir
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

// installDockerStub prepends a stub `docker` to the helper's PATH.
func (h *helperEnv) installDockerStub(t *testing.T, script string) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	h.path = dir + string(os.PathListSeparator) + h.path
}

// TestVersionProbeAnswersFromImage is dev-order 4 (design 01 §8): with
// the managed image present, `claude --version` is answered by
// `docker run --rm`, stdout and exit code pass through, and the note
// goes to stderr only.
func TestVersionProbeAnswersFromImage(t *testing.T) {
	h := setupHelper(t, fakeCLI)
	h.installDockerStub(t, `#!/bin/sh
case "$1" in
  image) exit 0 ;;                          # image inspect: present
  run) echo "9.9.9 (Claude Code)"; exit 0 ;;
esac
exit 0
`)
	stdout, stderr, code := h.run(t, []string{"claude", "--version"})
	if code != 0 {
		t.Fatalf("exit code = %d (stderr: %s)", code, stderr)
	}
	if !strings.Contains(stdout, "9.9.9 (Claude Code)") {
		t.Fatalf("image version must reach stdout: %q", stdout)
	}
	if strings.Contains(stdout, "agentbox:") {
		t.Fatalf("explanation line must never touch stdout: %q", stdout)
	}
	if !strings.Contains(stderr, "agentbox: version reported from managed image") {
		t.Fatalf("missing stderr note: %q", stderr)
	}
	data, err := os.ReadFile(h.logFile())
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"event":"probe"`, `"reason":"version-probe"`, `"exitCode":0`} {
		if !strings.Contains(string(data), want) {
			t.Errorf("log missing %s:\n%s", want, data)
		}
	}
}

// TestVersionProbeImageAbsentFallsBack covers rule 3 of design 01 §8:
// without the image locally the probe falls back to host passthrough.
func TestVersionProbeImageAbsentFallsBack(t *testing.T) {
	h := setupHelper(t, fakeCLI)
	h.installDockerStub(t, `#!/bin/sh
if [ "$1" = "image" ]; then
  echo "Error: No such image: x" >&2; exit 1
fi
exit 0
`)
	stdout, _, code := h.run(t, []string{"claude", "--version"})
	if code != 42 || !strings.Contains(stdout, "argv:--version") {
		t.Fatalf("absent image should fall back to host: code=%d out=%q", code, stdout)
	}
	data, err := os.ReadFile(h.logFile())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `"reason":"version-probe"`) {
		t.Errorf("fallback still logs the probe reason: %s", data)
	}
}

// TestVersionProbeDaemonErrorFails: a docker/daemon failure is not
// "image absent" — the probe must fail (exit 92) rather than silently
// downgrade to the host version, which could differ from the managed
// environment AionCore would actually get (design 01 §8).
func TestVersionProbeDaemonErrorFails(t *testing.T) {
	h := setupHelper(t, fakeCLI)
	h.installDockerStub(t, `#!/bin/sh
if [ "$1" = "image" ]; then
  echo "Cannot connect to the Docker daemon" >&2; exit 1
fi
exit 0
`)
	stdout, stderr, code := h.run(t, []string{"claude", "--version"})
	if code != 92 {
		t.Fatalf("daemon error should fail the probe: code=%d stdout=%q", code, stdout)
	}
	if strings.Contains(stdout, "argv:--version") {
		t.Fatalf("must not fall back to host CLI: %q", stdout)
	}
	if !strings.Contains(stderr, "cannot check managed image") {
		t.Fatalf("stderr = %q", stderr)
	}
	data, err := os.ReadFile(h.logFile())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `"errorCategory":"docker"`) {
		t.Errorf("want docker errorCategory in log: %s", data)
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

func TestManagedModeWithoutWorkspaceMatch(t *testing.T) {
	h := setupHelper(t, fakeCLI)
	_, stderr, code := h.run(t, []string{"claude"}, "AGENTBOX_MODE=managed")
	if code != 94 {
		t.Fatalf("exit code = %d, want 94", code)
	}
	if !strings.Contains(stderr, "no managed workspace") {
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

// TestManagedRunsInContainer exercises the full dev-order-3 path: a cwd
// inside a managed workspace routes to docker exec, the container is
// created lazily, and the session is logged.
func TestManagedRunsInContainer(t *testing.T) {
	h := setupHelper(t, fakeCLI)
	ws := t.TempDir()
	canonical, err := workspace.Canonicalize(ws)
	if err != nil {
		t.Fatal(err)
	}
	id := workspace.ID(canonical, "default")
	name := workspace.ContainerName(canonical, "default")

	// Register the workspace.
	stateDir := filepath.Join(h.home, "state", "agentbox")
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		t.Fatal(err)
	}
	registry := fmt.Sprintf(`{"schemaVersion":1,"workspaces":{%q:{"profile":"default","managedAt":"2026-09-21T00:00:00Z"}}}`, canonical)
	if err := os.WriteFile(filepath.Join(stateDir, "workspaces.json"), []byte(registry), 0o600); err != nil {
		t.Fatal(err)
	}

	// docker stub: absent until `create`, running afterwards; records
	// the exec argv. Shell builtins only — the helper's PATH has no
	// system directories.
	inspectJSON := fmt.Sprintf(`[{"Id":"cid123","Name":"/%s","State":{"Status":"running"},"Config":{"Labels":{"agentbox.workspace-id":"%s"}}}]`, name, id)
	stubDir := t.TempDir()
	stub := `#!/bin/sh
dir="` + stubDir + `"
case "$1" in
  ps) [ -f "$dir/created" ] && echo "cid123" ;;
  image) : ;;
  inspect)
    if [ -f "$dir/created" ]; then printf '%s\n' '` + inspectJSON + `'; else exit 1; fi ;;
  create) : > "$dir/created"; echo "cid123" ;;
  start) : ;;
  exec)
    echo "$@" > "$dir/execargs"
    echo "in-container" ;;
esac
exit 0
`
	if err := os.WriteFile(filepath.Join(stubDir, "docker"), []byte(stub), 0o755); err != nil {
		t.Fatal(err)
	}
	h.path = stubDir + string(os.PathListSeparator) + h.path

	stdout, stderr, code := h.runCwd(t, ws, []string{"claude", "--print", "hi"})
	if code != 0 {
		t.Fatalf("exit code = %d, want 0 (stderr: %s)", code, stderr)
	}
	if !strings.Contains(stdout, "in-container") {
		t.Fatalf("session did not reach the container: %q", stdout)
	}

	execArgs, err := os.ReadFile(filepath.Join(stubDir, "execargs"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"-w " + canonical,
		"-e AGENTBOX_EXEC_ID=",
		"cid123 /usr/local/bin/agentbox-exec -- /usr/local/bin/claude --print hi",
	} {
		if !strings.Contains(string(execArgs), want) {
			t.Errorf("docker exec args missing %q:\n%s", want, execArgs)
		}
	}

	data, err := os.ReadFile(h.logFile())
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`"event":"session"`, `"mode":"managed"`, `"reason":"workspace-match"`,
		`"workspaceId":"` + id + `"`, `"container":"` + name + `"`,
		`"containerCreated":true`, `"exitCode":0`,
	} {
		if !strings.Contains(string(data), want) {
			t.Errorf("log missing %s:\n%s", want, data)
		}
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
