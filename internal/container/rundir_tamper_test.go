//go:build darwin || linux

package container

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/KeithCoreDumped/agentbox/internal/fslock"
	"github.com/KeithCoreDumped/agentbox/internal/paths"
	"github.com/KeithCoreDumped/agentbox/internal/rundir"
)

func openRWTest(t *testing.T, dir string) *rundir.Dir {
	t.Helper()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	d, err := rundir.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	return d
}

// outsideDir is a host directory outside every run directory, seeded with
// files the container must not be able to reach.
func outsideDir(t *testing.T, names ...string) string {
	t.Helper()
	dir := t.TempDir()
	for _, n := range names {
		if err := os.WriteFile(filepath.Join(dir, n), []byte("host"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func assertUntouched(t *testing.T, dir string, names ...string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != len(names) {
		t.Fatalf("outside directory changed: %v", entries)
	}
	for _, n := range names {
		if b, err := os.ReadFile(filepath.Join(dir, n)); err != nil || string(b) != "host" {
			t.Fatalf("outside file %s = %q, %v", n, b, err)
		}
	}
}

func splitInfo(t *testing.T) Info {
	t.Helper()
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	id := strings.Repeat("c", 64)
	return Info{ID: "cid", Name: "split", Labels: map[string]string{LabelWorkspaceID: id, LabelRunSerial: "1", LabelRunLayout: RunLayoutSplit}}
}

// A reaper must not follow exec/ planted as a link: it neither locks,
// kills nor removes anything in the link target.
func TestReaperDoesNotFollowPlantedExecLink(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	fakeDocker(t, killRecordingDocker)
	run := paths.RunDir("c")
	if err := os.MkdirAll(run, 0o700); err != nil {
		t.Fatal(err)
	}
	outside := outsideDir(t, "id1.lock", "id1.pid", "id1.files.json")
	if err := os.Symlink(outside, filepath.Join(run, "exec")); err != nil {
		t.Fatal(err)
	}
	rw := openRWTest(t, run)
	if _, err := rw.ReadDir(paths.GuestExecDirName); err == nil {
		t.Fatal("ReadDir listed a planted exec link")
	}
	reapExec("c", rw, "id1")
	assertUntouched(t, outside, "id1.lock", "id1.pid", "id1.files.json")
	if _, err := os.ReadFile(filepath.Join(filepath.Dir(dockerBin), "execcalls")); err == nil {
		t.Fatal("reaper killed a session through a planted link")
	}
}

// A lock entry planted as a FIFO or as a link to a host file is skipped:
// the reaper never blocks on it and never removes the target.
func TestReaperSkipsNonRegularLock(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	fakeDocker(t, killRecordingDocker)
	run := paths.RunDir("c")
	exec := filepath.Join(run, "exec")
	if err := os.MkdirAll(exec, 0o700); err != nil {
		t.Fatal(err)
	}
	outside := outsideDir(t, "victim")
	if err := syscall.Mkfifo(filepath.Join(exec, "fifo.lock"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "victim"), filepath.Join(exec, "link.lock")); err != nil {
		t.Fatal(err)
	}
	rw := openRWTest(t, run)
	reapExec("c", rw, "fifo")
	reapExec("c", rw, "link")
	assertUntouched(t, outside, "victim")
	if _, err := os.ReadFile(filepath.Join(filepath.Dir(dockerBin), "execcalls")); err == nil {
		t.Fatal("reaper killed a session for a non-regular lock")
	}
}

// A snapshot directory planted as a link is removed itself, not its target.
func TestReaperSnapshotCleanupDoesNotFollow(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	fakeDocker(t, killRecordingDocker)
	run := paths.RunDir("c")
	if err := os.MkdirAll(filepath.Join(run, "exec"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(run, "files", "snapshots"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(run, "exec", "id1.lock"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	outside := outsideDir(t, "config.json")
	if err := os.Symlink(outside, filepath.Join(run, "files", "snapshots", "id1")); err != nil {
		t.Fatal(err)
	}
	reapExec("c", openRWTest(t, run), "id1")
	assertUntouched(t, outside, "config.json")
	if _, err := os.Lstat(filepath.Join(run, "files", "snapshots", "id1")); !os.IsNotExist(err) {
		t.Fatalf("planted snapshot link not removed: %v", err)
	}
}

// heldExecLocks never probes locks through an exec/ link.
func TestHeldExecLocksRejectsPlantedExecLink(t *testing.T) {
	c := splitInfo(t)
	if err := prepareRunDir(c.RunDir(), true); err != nil {
		t.Fatal(err)
	}
	outside := outsideDir(t)
	unlock, err := fslock.Lock(filepath.Join(outside, "busy.lock"))
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	exec := filepath.Join(c.RunRW(), "exec")
	if err := os.Remove(exec); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, exec); err != nil {
		t.Fatal(err)
	}
	if held, err := heldExecLocks(c); err != nil || len(held) != 0 {
		t.Fatalf("heldExecLocks = %v, %v; want no locks through the link", held, err)
	}
	if sessions := containerSessions(c); len(sessions) != 0 {
		t.Fatalf("sessions through a planted link: %v", sessions)
	}
}

// A non-regular lock entry is not a held session.
func TestHeldExecLocksSkipsFIFO(t *testing.T) {
	c := splitInfo(t)
	if err := prepareRunDir(c.RunDir(), true); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(c.RunRW(), "exec", "f.lock"), 0o600); err != nil {
		t.Fatal(err)
	}
	held, err := heldExecLocks(c)
	if err != nil || len(held) != 0 {
		t.Fatalf("heldExecLocks = %v, %v", held, err)
	}
}

// prepareRunDir runs while the container is stopped and repairs planted
// entries in rw/ without touching their targets.
func TestPrepareRunDirRepairsPlantedEntries(t *testing.T) {
	c := splitInfo(t)
	rw := c.RunRW()
	if err := os.MkdirAll(filepath.Join(rw, "files"), 0o700); err != nil {
		t.Fatal(err)
	}
	outside := outsideDir(t, "keep")
	for _, rel := range []string{"exec", "files/snapshots", paths.RunRODirName, "tools"} {
		if err := os.Symlink(outside, filepath.Join(rw, rel)); err != nil {
			t.Fatal(err)
		}
	}
	if err := syscall.Mkfifo(filepath.Join(rw, "files", "markers"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(rw, "config"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	// A real directory at a compatibility name only changes the
	// container's own view and is left alone.
	if err := os.MkdirAll(filepath.Join(rw, paths.ToolsJSONName, "sub"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := prepareRunDir(c.RunDir(), true); err != nil {
		t.Fatal(err)
	}
	assertUntouched(t, outside, "keep")
	for _, rel := range []string{"exec", "files", "files/snapshots", "files/markers", paths.RunRODirName} {
		if fi, err := os.Lstat(filepath.Join(rw, rel)); err != nil || !fi.IsDir() {
			t.Errorf("%s = %v, %v; want a real directory", rel, fi, err)
		}
	}
	for _, name := range []string{"tools", "config", paths.ContainerJSONName} {
		if target, err := os.Readlink(filepath.Join(rw, name)); err != nil || target != paths.RunRODirName+"/"+name {
			t.Errorf("compat link %s = %q, %v", name, target, err)
		}
	}
	if fi, err := os.Lstat(filepath.Join(rw, paths.ToolsJSONName, "sub")); err != nil || !fi.IsDir() {
		t.Errorf("real directory at a compat name was removed: %v", err)
	}
}

// A legacy run directory is container-writable as a whole, so a planted
// reaper.lock link must not create or lock a host file.
func TestLegacyReaperLockDoesNotFollow(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	fakeReaper(t)
	c := Info{ID: "cid", Name: "c"}
	if err := os.MkdirAll(c.RunDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	outside := outsideDir(t)
	target := filepath.Join(outside, "created")
	if err := os.Symlink(target, filepath.Join(c.RunDir(), reaperLockName)); err != nil {
		t.Fatal(err)
	}
	if err := ensureReaper(c); err != nil {
		t.Fatal(err)
	}
	assertUntouched(t, outside)
	if fi, err := os.Lstat(filepath.Join(c.RunDir(), reaperLockName)); err != nil || !fi.Mode().IsRegular() {
		t.Fatalf("reaper.lock = %v, %v; want a repaired regular file", fi, err)
	}

	// A FIFO is replaced rather than opened blocking.
	if err := os.Remove(filepath.Join(c.RunDir(), reaperLockName)); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(c.RunDir(), reaperLockName), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := ensureReaper(c); err != nil {
		t.Fatal(err)
	}
}

// Legacy host files in the run dir root are read without following links.
func TestLegacyRootReadsDoNotFollow(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	c := Info{ID: "cid", Name: "c"}
	if err := os.MkdirAll(c.RunDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "f"), []byte(`[{"port":1,"target":"127.0.0.1:1"}]`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "f"), forwardPath(c.RunDir())); err != nil {
		t.Fatal(err)
	}
	if entries, err := ProxyForwards(c.RunDir()); err == nil || len(entries) != 0 {
		t.Fatalf("ProxyForwards followed a planted link: %v, %v", entries, err)
	}
	if err := syscall.Mkfifo(filepath.Join(c.RunDir(), "proxy-route"), 0o600); err != nil {
		t.Fatal(err)
	}
	if b, err := rundir.ReadRegularFile(c.RunDir(), "proxy-route", 64); err == nil {
		t.Fatalf("read a FIFO: %q", b)
	}
}

// In layout 2 a relative link rw/exec -> .. would point at the host-only
// run dir root; the handle confined to rw/ cannot reach it.
func TestSplitRunExecLinkCannotReachRoot(t *testing.T) {
	c := splitInfo(t)
	if err := prepareRunDir(c.RunDir(), true); err != nil {
		t.Fatal(err)
	}
	secret := filepath.Join(c.RunDir(), "secret")
	if err := os.WriteFile(secret, []byte("host"), 0o600); err != nil {
		t.Fatal(err)
	}
	exec := filepath.Join(c.RunRW(), "exec")
	if err := os.Remove(exec); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("..", exec); err != nil {
		t.Fatal(err)
	}
	rw := openRWTest(t, c.RunRW())
	if b, err := rw.ReadFile("exec/secret", 0); err == nil {
		t.Fatalf("read the run dir root through rw/exec: %q", b)
	}
	if _, err := rw.ReadDir("exec"); err == nil {
		t.Fatal("listed the run dir root through rw/exec")
	}
	if held, err := heldExecLocks(c); err != nil || len(held) != 0 {
		t.Fatalf("heldExecLocks through rw/exec -> .. = %v, %v", held, err)
	}
	// Writing repairs exec/ in place; the root file is untouched.
	if err := rw.WriteFile("exec/secret", []byte("guest"), 0o600); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(secret); string(b) != "host" {
		t.Fatalf("root file changed: %q", b)
	}
	if fi, err := os.Lstat(exec); err != nil || !fi.IsDir() {
		t.Fatalf("exec not repaired: %v, %v", fi, err)
	}
}
