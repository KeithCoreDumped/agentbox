package container

import (
	"bytes"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/KeithCoreDumped/agentbox/internal/workspace"
)

// regNotFound is the stderr text Claude Code accepts as an answered
// registry read on exit 1.
const regNotFound = "unable to find the specified registry key or value"

func wslRegRoot(t *testing.T, version string) string {
	t.Helper()
	r := t.TempDir()
	if err := os.MkdirAll(filepath.Join(r, "proc"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(r, "proc/version"), []byte(version), 0o644); err != nil {
		t.Fatal(err)
	}
	return r
}

func runWSLRegScript(t *testing.T, r string) string {
	t.Helper()
	out, err := exec.Command("sh", "-c", wslRegStubScript, "sh", r).CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	return string(out)
}

func TestWSLRegStubSkipsOtherKernels(t *testing.T) {
	r := wslRegRoot(t, "Linux version 6.8.0-49-generic (buildd@lcy02-amd64-103) #49-Ubuntu SMP\n")
	if out := runWSLRegScript(t, r); out != "" {
		t.Fatalf("output %q", out)
	}
	if _, err := os.Lstat(filepath.Join(r, "mnt")); !os.IsNotExist(err) {
		t.Fatalf("/mnt created off WSL: %v", err)
	}
	// No /proc/version at all: nothing is installed either.
	r = t.TempDir()
	if out := runWSLRegScript(t, r); out != "" {
		t.Fatalf("output %q", out)
	}
	if _, err := os.Lstat(filepath.Join(r, "mnt")); !os.IsNotExist(err) {
		t.Fatalf("/mnt created without /proc/version: %v", err)
	}
}

func TestWSLRegStubAnswersPolicyQueries(t *testing.T) {
	r := wslRegRoot(t, "Linux version 6.18.33.2-microsoft-standard-WSL2 (root@f1bbfb02316b) #1 SMP\n")
	stub := filepath.Join(r, "mnt/c/Windows/System32/reg.exe")
	if out := runWSLRegScript(t, r); strings.TrimSpace(out) != stub {
		t.Fatalf("output %q", out)
	}
	fi, err := os.Stat(stub)
	if err != nil || fi.Mode().Perm() != 0o755 {
		t.Fatalf("stub %v %v", fi, err)
	}
	if left, _ := filepath.Glob(filepath.Join(r, "mnt/c/Windows/System32/.reg.exe.*")); len(left) != 0 {
		t.Fatalf("temporary files left: %v", left)
	}
	run := func(args ...string) (int, string, string) {
		var stdout, stderr bytes.Buffer
		cmd := exec.Command(stub, args...)
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
		err := cmd.Run()
		var exit *exec.ExitError
		if !errors.As(err, &exit) {
			t.Fatalf("%v: %v", args, err)
		}
		return exit.ExitCode(), stdout.String(), stderr.String()
	}
	for _, key := range []string{`HKLM\SOFTWARE\Policies\ClaudeCode`, `HKCU\SOFTWARE\Policies\ClaudeCode`} {
		code, stdout, stderr := run("query", key, "/v", "Settings")
		if code != 1 || stdout != "" || !strings.Contains(stderr, regNotFound) {
			t.Fatalf("%s: exit %d stdout %q stderr %q", key, code, stdout, stderr)
		}
	}
	for _, args := range [][]string{
		{"query", `HKLM\SOFTWARE\Policies\ClaudeCode`},
		{"query", `HKLM\SOFTWARE\Policies\ClaudeCode`, "/v", "Settings", "/s"},
		{"query", `HKCU\Network\Z`, "/v", "RemotePath"},
		{"add", `HKCU\SOFTWARE\Policies\ClaudeCode`, "/v", "Settings"},
		{},
	} {
		code, _, stderr := run(args...)
		if code != 1 || strings.Contains(stderr, regNotFound) || !strings.Contains(stderr, "stand-in") {
			t.Fatalf("%v: exit %d stderr %q", args, code, stderr)
		}
	}
	// A second run keeps the installed file and prints nothing.
	if err := os.WriteFile(stub, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if out := runWSLRegScript(t, r); out != "" {
		t.Fatalf("second run %q", out)
	}
	if data, _ := os.ReadFile(stub); string(data) != "#!/bin/sh\nexit 0\n" {
		t.Fatalf("existing reg.exe replaced: %q", data)
	}
}

func TestInstallWSLRegStub(t *testing.T) {
	for _, tc := range []struct {
		name, script, want string
	}{
		{"ok", "echo \"$@\" >> \"$(dirname \"$0\")/calls\"\n", ""},
		{"failure", "echo \"$@\" >> \"$(dirname \"$0\")/calls\"\necho boom >&2\nexit 1\n", "warning: could not install the reg.exe stand-in"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			p := filepath.Join(dir, "docker")
			if err := os.WriteFile(p, []byte("#!/bin/sh\n"+tc.script), 0o700); err != nil {
				t.Fatal(err)
			}
			old := dockerBin
			dockerBin = p
			t.Cleanup(func() { dockerBin = old })
			setHostProcVersion(t, "Linux version 6.18.33.2-microsoft-standard-WSL2 (root@f1bbfb02316b) #1 SMP\n")
			var out bytes.Buffer
			installWSLRegStub(Info{ID: "cid"}, &out)
			calls, _ := os.ReadFile(filepath.Join(dir, "calls"))
			if !strings.Contains(string(calls), "exec -u 0 cid sh -c "+wslRegStubScript[:8]) {
				t.Fatalf("calls %s", calls)
			}
			if tc.want == "" && out.Len() != 0 || !strings.Contains(out.String(), tc.want) {
				t.Fatalf("output %q", out.String())
			}
		})
	}
}

func setHostProcVersion(t *testing.T, version string) {
	t.Helper()
	old := hostProcVersion
	hostProcVersion = filepath.Join(t.TempDir(), "version")
	t.Cleanup(func() { hostProcVersion = old })
	if version == "" {
		return
	}
	if err := os.WriteFile(hostProcVersion, []byte(version), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestInstallWSLRegStubSkipsOtherHosts(t *testing.T) {
	for _, tc := range []struct{ name, version string }{
		{"linux", "Linux version 6.8.0-49-generic (buildd@lcy02-amd64-103) #49-Ubuntu SMP\n"},
		{"no-proc", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			p := filepath.Join(dir, "docker")
			if err := os.WriteFile(p, []byte("#!/bin/sh\necho \"$@\" >> \"$(dirname \"$0\")/calls\"\n"), 0o700); err != nil {
				t.Fatal(err)
			}
			old := dockerBin
			dockerBin = p
			t.Cleanup(func() { dockerBin = old })
			setHostProcVersion(t, tc.version)
			var out bytes.Buffer
			installWSLRegStub(Info{ID: "cid"}, &out)
			if _, err := os.Stat(filepath.Join(dir, "calls")); !os.IsNotExist(err) {
				t.Fatalf("docker called off WSL: %v", err)
			}
			if out.Len() != 0 {
				t.Fatalf("output %q", out.String())
			}
		})
	}
}

// A stopped container gets the stand-in when a session starts it; a running
// container is reused without the extra docker exec.
func TestEnsureInstallsWSLRegStubOnStart(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	fakeReaper(t)
	setHostProcVersion(t, "Linux version 6.18.33.2-microsoft-standard-WSL2 (root@f1bbfb02316b) #1 SMP\n")
	root := "/Users/alice/src/demo-app"
	id := workspace.ID(root, "default")
	startEnsureDocker(t, id, root)
	callsPath := filepath.Join(filepath.Dir(dockerBin), "calls")
	stubCalls := func() int {
		calls, _ := os.ReadFile(callsPath)
		return strings.Count(string(calls), "sh -c "+wslRegStubScript[:8])
	}
	if _, _, err := Ensure(root, "default", "img:tag", io.Discard); err != nil {
		t.Fatal(err)
	}
	if n := stubCalls(); n != 1 {
		t.Fatalf("create: %d stand-in runs, want 1", n)
	}
	if _, _, err := Ensure(root, "default", "img:tag", io.Discard); err != nil {
		t.Fatal(err)
	}
	if n := stubCalls(); n != 1 {
		t.Fatalf("running reuse: %d stand-in runs, want 1", n)
	}
	c, err := Find(id)
	if err != nil {
		t.Fatal(err)
	}
	if err := Stop(c.ID); err != nil {
		t.Fatal(err)
	}
	if _, _, err := Ensure(root, "default", "img:tag", io.Discard); err != nil {
		t.Fatal(err)
	}
	if n := stubCalls(); n != 2 {
		t.Fatalf("start: %d stand-in runs, want 2", n)
	}
}
