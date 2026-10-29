package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/KeithCoreDumped/agentbox/internal/container"
	"github.com/KeithCoreDumped/agentbox/internal/uvcache"
)

func TestDoctorWorkspaceVenvHints(t *testing.T) {
	root, home := t.TempDir(), t.TempDir()
	py := filepath.Join(home, ".local", "share", "uv", "python")
	managed := filepath.Join(py, "cpython-3.12.13-linux-x86_64-gnu", "bin", "python3.12")
	os.MkdirAll(filepath.Dir(managed), 0o755)
	os.WriteFile(managed, []byte("#!/bin/sh\n"), 0o755)
	for name, interp := range map[string]string{".venv": managed, ".venv-image": "/usr/bin/python3.13\x1b[31m"} {
		os.MkdirAll(filepath.Join(root, name, "bin"), 0o755)
		os.WriteFile(filepath.Join(root, name, "pyvenv.cfg"), []byte("home = "+filepath.Dir(interp)+"\nversion_info = 3.13.5\n"), 0o644)
		os.Symlink(interp, filepath.Join(root, name, "bin", "python"))
	}
	c := container.Info{Name: "ws-g1", State: "exited", Env: []string{"HOME=" + home},
		Labels: map[string]string{container.LabelWorkspace: root, uvcache.Label: "true", uvcache.PythonLabel: py}}
	var out bytes.Buffer
	d := &doctor{out: &out}
	d.workspaceVenvs(c)
	s := out.String()
	if !strings.Contains(s, "ws-g1 venv .venv: interpreter "+managed+" usable on host and in container") {
		t.Fatal(s)
	}
	if !strings.Contains(s, "venv .venv-image: interpreter /usr/bin/python3.13?[31m (system) is missing on the host and untested in the container") ||
		!strings.Contains(s, "`uv venv --python 3.13 .venv-image`, then `uv sync`") || !strings.Contains(s, "uv pip freeze") {
		t.Fatal(s)
	}
	if !strings.Contains(s, "glibc 2.41") || d.warnN != 1 || d.failN != 0 {
		t.Fatal(d.warnN, d.failN, s)
	}
}
