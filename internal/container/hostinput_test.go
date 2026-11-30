package container

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/KeithCoreDumped/agentbox/internal/grants"
	"github.com/KeithCoreDumped/agentbox/internal/hostinput"
	"github.com/KeithCoreDumped/agentbox/internal/paths"
	"github.com/KeithCoreDumped/agentbox/internal/platform"
	"github.com/KeithCoreDumped/agentbox/internal/testutil"
)

func TestHostInputIncludesRetainedWritableGrant(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", testutil.CanonicalTempDir(t))
	t.Setenv("XDG_CACHE_HOME", testutil.CanonicalTempDir(t))
	base := testutil.CanonicalTempDir(t)
	mount := filepath.Join(base, "mount")
	if err := os.Mkdir(mount, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(base, "settings")
	if err := os.WriteFile(path, []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}

	dir := paths.WorkspaceRunDir("0123456789ab", 1)
	if err := os.MkdirAll(paths.RunRODir(dir), 0700); err != nil {
		t.Fatal(err)
	}
	if err := grants.WriteSnapshot(dir, grants.Grant{Mounts: []grants.Mount{{Path: mount, Mode: grants.MountModeRW}}}); err != nil {
		t.Fatal(err)
	}
	// This link has a different parent than its target and is usable
	// unless the reader recognizes the recorded mount as a boundary.
	link := filepath.Join(mount, "declared-input")
	if err := os.Symlink(path, link); err != nil {
		t.Fatal(err)
	}
	if _, err := hostinput.ReadFile(collectHostInput(nil, nil), link, 1024); err == nil || strings.Contains(err.Error(), path) {
		t.Fatalf("expected a sanitized rejection, got %v", err)
	}
}

func TestHostInputRequiresSplitRun(t *testing.T) {
	err := collectHostInput(nil, []Info{{Name: "old"}}).Check("/fixture", 1024)
	if err == nil || !strings.Contains(err.Error(), "agentbox upgrade") {
		t.Fatalf("legacy run error = %v", err)
	}
}

func TestHostInputReservesNewRunRW(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", testutil.CanonicalTempDir(t))
	t.Setenv("XDG_CACHE_HOME", testutil.CanonicalTempDir(t))
	input := collectHostInput(nil, nil)
	run := paths.WorkspaceRunDir("0123456789ab", 1)
	rw := paths.RunRWDir(run)
	if err := os.MkdirAll(rw, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("..", filepath.Join(rw, "outside")); err != nil {
		t.Fatal(err)
	}
	if err := input.Check(filepath.Join(rw, "outside", "settings"), 1024); err == nil || !strings.Contains(err.Error(), "link escapes") {
		t.Fatalf("new run directory boundary: %v", err)
	}
}

func TestMknodCreateDrift(t *testing.T) {
	t.Setenv("HOME", testutil.CanonicalTempDir(t))
	t.Setenv("XDG_STATE_HOME", testutil.CanonicalTempDir(t))
	_, home, err := platform.HostUser()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		drop *[]string
		want bool
	}{
		{drop: nil},
		{drop: &[]string{}, want: true},
		{drop: &[]string{"NET_RAW"}, want: true},
		{drop: &[]string{"MKNOD"}},
		{drop: &[]string{"CAP_MKNOD"}},
	} {
		c := &Info{CapDrop: tc.drop, Name: "fixture"}
		c.live = plannedMounts(grants.Grant{}, "/fixture", c.RunDir(), home)
		// Supply an otherwise matching configuration.
		if got := createDrift("/fixture", c, grants.Grant{}, "", nil); got != tc.want {
			t.Errorf("CapDrop %v: drift = %v, want %v", tc.drop, got, tc.want)
		}
	}
}
