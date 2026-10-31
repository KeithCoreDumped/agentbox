package container

import (
	"os"
	"path/filepath"
	"testing"
)

func makeVenv(t *testing.T, root, name, interpreter, version string) {
	t.Helper()
	dir := filepath.Join(root, name)
	if err := os.MkdirAll(filepath.Join(dir, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := "home = " + filepath.Dir(interpreter) + "\ninclude-system-site-packages = false\nversion_info = " + version + "\n"
	if err := os.WriteFile(filepath.Join(dir, "pyvenv.cfg"), []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(interpreter, filepath.Join(dir, "bin", "python")); err != nil {
		t.Fatal(err)
	}
}

func executable(t *testing.T, p string) {
	t.Helper()
	os.MkdirAll(filepath.Dir(p), 0o755)
	if err := os.WriteFile(p, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
}

// Plan 261029 §2: interpreter location decides two-sided availability.
func TestWorkspaceVenvClassification(t *testing.T) {
	base := t.TempDir()
	root, home := filepath.Join(base, "ws"), filepath.Join(base, "home")
	pyDir := filepath.Join(home, ".local", "share", "uv", "python")
	managed := filepath.Join(pyDir, "cpython-3.12.13-linux-x86_64-gnu", "bin", "python3.12")
	inWorkspace := filepath.Join(root, ".venv-python", "cpython-3.12.13-linux-x86_64-gnu", "bin", "python3.12")
	hostSystem := filepath.Join(base, "usr", "bin", "python3.12")
	for _, p := range []string{managed, inWorkspace, hostSystem} {
		executable(t, p)
	}
	containerHome := filepath.Join(home, ".local", "share", "uv", "other", "python3.12") // only in the HOME volume
	makeVenv(t, root, ".venv", managed, "3.12.13")
	makeVenv(t, root, ".venv-ws", inWorkspace, "3.12.13")
	// Only in the image: a system path that does not exist on this host
	// (the real /usr/bin/python3.13 may, for example on Debian trixie).
	imageOnly := filepath.Join(base, "image", "usr", "bin", "python3.13")
	makeVenv(t, root, ".venv-image", imageOnly, "3.13.5")
	makeVenv(t, root, ".venv-home", containerHome, "3.12.9")
	makeVenv(t, root, ".venv-host", hostSystem, "3.12.3")
	os.MkdirAll(filepath.Join(root, ".venv-python"), 0o755) // an interpreter tree, not a venv
	os.MkdirAll(filepath.Join(root, "venv"), 0o755)
	inContainer := map[string]string{
		filepath.Join(root, ".venv", "bin", "python"):       VenvUsable,
		filepath.Join(root, ".venv-ws", "bin", "python"):    VenvUsable,
		filepath.Join(root, ".venv-image", "bin", "python"): VenvUsable,
		filepath.Join(root, ".venv-home", "bin", "python"):  VenvUsable,
		filepath.Join(root, ".venv-host", "bin", "python"):  VenvMissing,
	}
	want := map[string][3]string{
		".venv":       {"host-python", VenvUsable, VenvUsable},
		".venv-ws":    {"workspace", VenvUsable, VenvUsable},
		".venv-image": {"system", VenvMissing, VenvUsable},
		".venv-home":  {"home", VenvMissing, VenvUsable},
		".venv-host":  {"system", VenvUsable, VenvMissing},
	}
	got := scanVenvs(root, home, pyDir, func(p string) string { return inContainer[p] })
	if len(got) != len(want) {
		t.Fatalf("%+v", got)
	}
	for _, v := range got {
		w := want[v.Name]
		if v.Location != w[0] || v.Host != w[1] || v.Container != w[2] || v.Portable() != (w[1] == VenvUsable && w[2] == VenvUsable) {
			t.Errorf("%s: %+v want %v", v.Name, v, w)
		}
	}
	// A stopped container: only same-path locations are known.
	for _, v := range scanVenvs(root, home, pyDir, nil) {
		switch v.Name {
		case ".venv", ".venv-ws":
			if v.Container != VenvUsable {
				t.Errorf("%s: %+v", v.Name, v)
			}
		default:
			if v.Container != VenvUnknown {
				t.Errorf("%s: %+v", v.Name, v)
			}
		}
	}
	if (VenvReport{Version: "3.12.13"}).Minor() != "3.12" || (VenvReport{Version: "junk"}).Minor() != "" {
		t.Fatal("minor version")
	}
}

func TestWorkspaceVenvIgnoresUnreadableConfig(t *testing.T) {
	root := t.TempDir()
	os.MkdirAll(filepath.Join(root, ".venv"), 0o755)
	os.Mkdir(filepath.Join(root, ".venv", "pyvenv.cfg"), 0o755)
	if got := scanVenvs(root, "/h", "/h/py", nil); len(got) != 0 {
		t.Fatalf("%+v", got)
	}
}

func TestStandardVenvUsesRecordedBaseExecutable(t *testing.T) {
	root := t.TempDir()
	generic := filepath.Join(root, "generic-python")
	if err := os.WriteFile(generic, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	missing := filepath.Join(t.TempDir(), "python3.13")
	makeVenv(t, root, ".venv-system", generic, "3.13.5")
	cfg := filepath.Join(root, ".venv-system", "pyvenv.cfg")
	if err := os.WriteFile(cfg, []byte("home = /usr/bin\nversion = 3.13.5\nexecutable = "+missing+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	got := scanVenvs(root, "/home/test", "/host/python", func(string) string { return VenvUsable })
	if len(got) != 1 || got[0].Portable() || got[0].Host != VenvMissing || got[0].Interpreter != missing {
		t.Fatalf("reports = %+v", got)
	}
}
