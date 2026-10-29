package uvcache

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func isolate(t *testing.T) string {
	t.Helper()
	h := t.TempDir()
	t.Setenv("HOME", h)
	for _, k := range []string{"XDG_STATE_HOME", "XDG_CONFIG_HOME", "XDG_CACHE_HOME"} {
		t.Setenv(k, filepath.Join(h, k))
	}
	for _, k := range []string{"XDG_DATA_HOME", "UV_PYTHON_INSTALL_DIR"} {
		t.Setenv(k, "")
		os.Unsetenv(k)
	}
	return h
}

func fakeUV(t *testing.T, script string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("shell fixture")
	}
	p := filepath.Join(t.TempDir(), "uv")
	if err := os.WriteFile(p, []byte("#!/bin/sh\n"+script+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestResolvePythonDirRunsFromFixedEmptyDirectory(t *testing.T) {
	isolate(t)
	out := filepath.Join(t.TempDir(), "args")
	uv := fakeUV(t, `pwd > "`+out+`"; echo "$@" >> "`+out+`"; echo "${UV_PYTHON_INSTALL_DIR:-$HOME/.local/share/uv/python}/"`)
	// The caller's cwd (usually the workspace) is container-writable.
	ws := t.TempDir()
	if err := os.WriteFile(filepath.Join(ws, "uv.toml"), []byte("cache-dir = \"/etc\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Chdir(ws)
	dir, err := ResolvePythonDir(uv)
	if err != nil {
		t.Fatal(err)
	}
	if dir != DefaultPythonDir(os.Getenv("HOME")) {
		t.Fatalf("default dir %q", dir)
	}
	b, _ := os.ReadFile(out)
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	cwd, _ := filepath.EvalSymlinks(lines[0])
	empty, _ := filepath.EvalSymlinks(filepath.Join(os.Getenv("XDG_STATE_HOME"), "agentbox", "empty"))
	if cwd != empty || lines[1] != "python dir" {
		t.Fatalf("uv ran in %q with %q", lines[0], lines[1])
	}
	t.Setenv("UV_PYTHON_INSTALL_DIR", "/opt/pythons")
	if dir, err = ResolvePythonDir(uv); err != nil || dir != "/opt/pythons" {
		t.Fatalf("environment override: %q %v", dir, err)
	}
	for _, bad := range []string{"rel", "~/x", "/", "/a,b", "/etc/python", "/run/agentbox"} {
		t.Setenv("UV_PYTHON_INSTALL_DIR", bad)
		if dir, err = ResolvePythonDir(uv); err == nil {
			t.Fatalf("accepted %q as %q", bad, dir)
		}
	}
	if _, err = ResolvePythonDir(""); err == nil {
		t.Fatal("missing host uv accepted")
	}
	if _, err = ResolvePythonDir(fakeUV(t, "echo boom >&2; exit 2")); err == nil || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("uv failure hidden: %v", err)
	}
}

// Real uv semantics: default, UV_PYTHON_INSTALL_DIR and XDG_DATA_HOME. uv has no
// configuration-file key for this directory; a user uv.toml is still read.
func TestResolvePythonDirWithHostUV(t *testing.T) {
	uv, err := exec.LookPath("uv")
	if err != nil {
		t.Skip("uv not installed")
	}
	h := isolate(t)
	if dir, err := ResolvePythonDir(uv); err != nil || dir != DefaultPythonDir(h) {
		t.Fatalf("default: %q %v", dir, err)
	}
	t.Setenv("XDG_DATA_HOME", filepath.Join(h, "data"))
	if dir, err := ResolvePythonDir(uv); err != nil || dir != filepath.Join(h, "data", "uv", "python") {
		t.Fatalf("XDG_DATA_HOME: %q %v", dir, err)
	}
	t.Setenv("UV_PYTHON_INSTALL_DIR", filepath.Join(h, "env"))
	if dir, err := ResolvePythonDir(uv); err != nil || dir != filepath.Join(h, "env") {
		t.Fatalf("UV_PYTHON_INSTALL_DIR: %q %v", dir, err)
	}
	cfg := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "uv")
	if err := os.MkdirAll(cfg, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfg, "uv.toml"), []byte("python-preference = \"only-managed\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if dir, err := ResolvePythonDir(uv); err != nil || dir != filepath.Join(h, "env") {
		t.Fatalf("with user config: %q %v", dir, err)
	}
	// A workspace project file in the caller's cwd must not be consulted.
	ws := t.TempDir()
	if err := os.WriteFile(filepath.Join(ws, "uv.toml"), []byte("not toml ["), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Chdir(ws)
	if _, err := ResolvePythonDir(uv); err != nil {
		t.Fatalf("workspace config was read: %v", err)
	}
}

func TestPythonDirCreationAndOverlap(t *testing.T) {
	h := isolate(t)
	dir := DefaultPythonDir(h)
	if err := EnsurePythonDir(dir); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(dir); err != nil || !fi.IsDir() {
		t.Fatal("directory not created", err)
	}
	file := filepath.Join(h, "file")
	os.WriteFile(file, nil, 0o600)
	if EnsurePythonDir(file) == nil {
		t.Fatal("file accepted as directory")
	}
	if PythonMountSpec(dir) != "type=bind,src="+dir+",dst="+dir+",readonly" {
		t.Fatal(PythonMountSpec(dir))
	}
	binds := []string{"/ws", "/run/agentbox", "/opt/agentbox/tools", filepath.Join(h, ".codex/packages")}
	if err := CheckPythonOverlap(dir, h, binds); err != nil {
		t.Fatal("HOME-nested default rejected:", err)
	}
	for _, bad := range []string{h, filepath.Dir(h), "/ws/.venv-python", "/ws", "/opt/agentbox", filepath.Join(h, ".codex")} {
		if CheckPythonOverlap(bad, h, binds) == nil {
			t.Fatalf("overlap %s accepted", bad)
		}
	}
}
