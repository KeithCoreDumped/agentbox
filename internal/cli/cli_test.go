//go:build darwin || linux

package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/KeithCoreDumped/agentbox/internal/workspace"
)

func TestManageUnmanageList(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	// No docker on PATH: `list` must still print the registry.
	t.Setenv("PATH", t.TempDir())

	dir := t.TempDir()
	canonical, err := workspace.Canonicalize(dir)
	if err != nil {
		t.Fatal(err)
	}

	var out, errb bytes.Buffer
	if code := Run([]string{"manage", dir}, &out, &errb); code != 0 {
		t.Fatalf("manage exit = %d, stderr = %s", code, errb.String())
	}
	if !strings.Contains(out.String(), canonical) {
		t.Fatalf("manage output = %q, want canonical path %q", out.String(), canonical)
	}

	out.Reset()
	if code := Run([]string{"manage", dir}, &out, &errb); code != 0 {
		t.Fatalf("re-manage exit = %d", code)
	}
	if !strings.Contains(out.String(), "already managed") {
		t.Fatalf("re-manage output = %q", out.String())
	}

	out.Reset()
	if code := Run([]string{"list"}, &out, &errb); code != 0 {
		t.Fatalf("list exit = %d", code)
	}
	if !strings.Contains(out.String(), canonical) || !strings.Contains(out.String(), "default") {
		t.Fatalf("list output = %q", out.String())
	}

	out.Reset()
	if code := Run([]string{"unmanage", dir}, &out, &errb); code != 0 {
		t.Fatalf("unmanage exit = %d, stderr = %s", code, errb.String())
	}
	errb.Reset()
	if code := Run([]string{"unmanage", dir}, &out, &errb); code != 1 {
		t.Fatalf("re-unmanage exit = %d, want 1", code)
	}
	if !strings.Contains(errb.String(), "not managed") {
		t.Fatalf("re-unmanage stderr = %q", errb.String())
	}
}

func TestManageSymlinkReportsCanonical(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())

	tmp := t.TempDir()
	real := filepath.Join(tmp, "real")
	if err := os.MkdirAll(real, 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(tmp, "link")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	canonical, err := workspace.Canonicalize(real)
	if err != nil {
		t.Fatal(err)
	}

	var out, errb bytes.Buffer
	if code := Run([]string{"manage", link}, &out, &errb); code != 0 {
		t.Fatalf("manage exit = %d, stderr = %s", code, errb.String())
	}
	// The symlinked input differs from the canonical path, so the user
	// must be told which path was recorded (design 02 §2).
	if !strings.Contains(errb.String(), canonical) {
		t.Fatalf("stderr = %q, want canonical %q", errb.String(), canonical)
	}
}

func TestManageRejectsNonDirectory(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	f := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(f, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	var out, errb bytes.Buffer
	if code := Run([]string{"manage", f}, &out, &errb); code != 1 {
		t.Fatalf("manage file exit = %d, want 1", code)
	}
}
