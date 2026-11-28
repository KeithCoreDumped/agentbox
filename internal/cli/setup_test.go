//go:build darwin || linux

package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/KeithCoreDumped/agentbox/internal/paths"
)

func TestSetupLinksShimsAndKeepsConfig(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("PATH", t.TempDir())

	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	self, err = filepath.EvalSymlinks(self)
	if err != nil {
		t.Fatal(err)
	}
	var out, errb bytes.Buffer
	for i := 0; i < 2; i++ {
		out.Reset()
		if code := Run([]string{"setup"}, &out, &errb); code != 0 {
			t.Fatalf("setup run %d exit = %d, stderr = %s", i, code, errb.String())
		}
	}
	for _, name := range managedCLIs {
		got, err := os.Readlink(filepath.Join(paths.ShimDir(), name))
		if err != nil || got != self {
			t.Fatalf("%s -> %q (%v), want %q", name, got, err, self)
		}
	}
	if got, err := os.Readlink(filepath.Join(paths.ShimDir(), "agy")); err != nil || got != self {
		t.Fatalf("agy shim -> %q (%v), want %q", got, err, self)
	}
	if !strings.Contains(out.String(), "already exists") || !strings.Contains(out.String(), "PATH") {
		t.Fatalf("second setup output = %q", out.String())
	}
}

func TestSetupRefusesRegularFileShim(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	if err := os.MkdirAll(paths.ShimDir(), 0o755); err != nil {
		t.Fatal(err)
	}
	real := filepath.Join(paths.ShimDir(), "codex")
	if err := os.WriteFile(real, []byte("real"), 0o755); err != nil {
		t.Fatal(err)
	}
	var out, errb bytes.Buffer
	if code := Run([]string{"setup"}, &out, &errb); code != 1 {
		t.Fatalf("setup exit = %d, want 1", code)
	}
	if data, _ := os.ReadFile(real); string(data) != "real" {
		t.Fatalf("regular file overwritten: %q", data)
	}
}
