package container

import (
	"os"
	"path"
	"path/filepath"
	"strings"
	"testing"

	"github.com/KeithCoreDumped/agentbox/internal/envver"
	"github.com/KeithCoreDumped/agentbox/internal/fslock"
	"github.com/KeithCoreDumped/agentbox/internal/paths"
	"github.com/KeithCoreDumped/agentbox/internal/tools"
)

func runLayoutInfo(t *testing.T, split bool) Info {
	t.Helper()
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	id := strings.Repeat("c", 64)
	labels := map[string]string{LabelWorkspaceID: id, LabelRunSerial: "3"}
	if split {
		labels[LabelRunLayout] = RunLayoutSplit
	}
	return Info{ID: "cid", Name: "n", Labels: labels}
}

func TestRunLayoutHostDirs(t *testing.T) {
	legacy := runLayoutInfo(t, false)
	if legacy.SplitRun() || legacy.RunRW() != legacy.RunDir() || legacy.RunRO() != legacy.RunDir() {
		t.Fatalf("legacy rw %s ro %s, want run root %s", legacy.RunRW(), legacy.RunRO(), legacy.RunDir())
	}
	split := runLayoutInfo(t, true)
	if !split.SplitRun() || split.RunRW() != filepath.Join(split.RunDir(), "rw") || split.RunRO() != filepath.Join(split.RunDir(), "ro") {
		t.Fatalf("split rw %s ro %s under %s", split.RunRW(), split.RunRO(), split.RunDir())
	}
}

// Legacy containers keep running sessions until upgrade replaces them, so
// every host writer must keep their whole-directory positions.
func TestWriteRunMetadataLegacyKeepsRootPositions(t *testing.T) {
	c := runLayoutInfo(t, false)
	dir := c.RunDir()
	if err := writeRunMetadata(dir, c.SplitRun(), "/ws", "default", c.WorkspaceID(), "img", 1, envver.Version{Epoch: 1}, ""); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"container.json", "exec", "files", "tools", "config"} {
		if _, err := os.Stat(filepath.Join(dir, p)); err != nil {
			t.Errorf("legacy %s: %v", p, err)
		}
	}
	for _, p := range []string{"rw", "ro"} {
		if _, err := os.Lstat(filepath.Join(dir, p)); !os.IsNotExist(err) {
			t.Errorf("legacy run directory gained %s", p)
		}
	}
	if got := paths.RunExecDir(c.RunRW()); got != filepath.Join(dir, "exec") {
		t.Errorf("legacy exec dir %s", got)
	}
}

func TestWriteRunMetadataSplitLayout(t *testing.T) {
	c := runLayoutInfo(t, true)
	dir := c.RunDir()
	if err := writeRunMetadata(dir, true, "/ws", "default", c.WorkspaceID(), "img", 1, envver.Version{Epoch: 1}, ""); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"ro/container.json", "rw/exec", "rw/files", "rw/ro", "ro/tools", "ro/config"} {
		if _, err := os.Stat(filepath.Join(dir, p)); err != nil {
			t.Errorf("split %s: %v", p, err)
		}
	}
	if _, err := os.Lstat(filepath.Join(dir, "container.json")); !os.IsNotExist(err) {
		t.Error("split run root received container.json")
	}
	for _, name := range runCompatLinks {
		if got, err := os.Readlink(filepath.Join(c.RunRW(), name)); err != nil || got != "ro/"+name {
			t.Errorf("compat link %s -> %q (%v)", name, got, err)
		}
	}
	// A container-planted link at the ro/ mount point is replaced, not followed.
	mp := filepath.Join(c.RunRW(), "ro")
	if err := os.Remove(mp); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(t.TempDir(), mp); err != nil {
		t.Fatal(err)
	}
	if err := writeRunMetadata(dir, true, "/ws", "default", c.WorkspaceID(), "img", 1, envver.Version{Epoch: 1}, ""); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Lstat(mp); err != nil || !fi.IsDir() {
		t.Fatal("ro mount point is not a real directory", err)
	}
}

// toGuest maps a host path through the split run mounts.
func toGuest(t *testing.T, runDir, host string) string {
	t.Helper()
	best, guest := "", ""
	for _, m := range runMounts(runDir) {
		if (host == m.Source || strings.HasPrefix(host, m.Source+"/")) && len(m.Source) > len(best) {
			best, guest = m.Source, m.Target+strings.TrimPrefix(host, m.Source)
		}
	}
	if best == "" {
		t.Fatalf("%s is not visible in the container", host)
	}
	return guest
}

// The paths host writers use must be the guest paths the image and helper read.
func TestSplitRunGuestPathsMatchHostWriters(t *testing.T) {
	c := runLayoutInfo(t, true)
	dir := c.RunDir()
	if err := prepareRunDir(dir, true); err != nil {
		t.Fatal(err)
	}
	for host, want := range map[string]string{
		filepath.Join(c.RunRO(), paths.ToolsJSONName):     paths.GuestToolsJSON,
		filepath.Join(c.RunRO(), paths.ContainerJSONName): paths.GuestRODir + "/container.json",
		filepath.Join(c.RunRO(), "tools", "bin"):          tools.GuestBin,
		filepath.Join(c.RunRO(), "config"):                paths.GuestConfigDir,
		paths.RunExecDir(c.RunRW()):                       paths.GuestExecDir,
		paths.RunFilesDir(c.RunRW()):                      paths.GuestFilesDir,
		filepath.Join(c.RunRW(), "uv-link.sock"):          "/run/agentbox/uv-link.sock",
	} {
		if got := toGuest(t, dir, host); got != want {
			t.Errorf("host %s is %s in the container, want %s", host, got, want)
		}
	}
	if paths.GuestToolsJSON != "/run/agentbox/ro/tools.json" || tools.GuestBin != "/run/agentbox/ro/tools/bin" {
		t.Fatalf("guest constants %s %s", paths.GuestToolsJSON, tools.GuestBin)
	}
	// Old guest paths resolve through the rw/ compatibility links.
	for _, name := range runCompatLinks {
		target, err := os.Readlink(filepath.Join(c.RunRW(), name))
		if err != nil {
			t.Fatal(err)
		}
		if got := path.Join(paths.GuestRunDir, target); got != path.Join(paths.GuestRODir, name) {
			t.Errorf("old guest path %s resolves to %s", path.Join(paths.GuestRunDir, name), got)
		}
	}
}

func TestToolRecordsAndExecLocksFollowLayout(t *testing.T) {
	for _, split := range []bool{false, true} {
		c := runLayoutInfo(t, split)
		if err := prepareRunDir(c.RunDir(), split); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(c.RunRO(), paths.ToolsJSONName), []byte(`{"uv":{"name":"uv"}}`), 0o644); err != nil {
			t.Fatal(err)
		}
		if got := ToolRecords(c); got["uv"].Name != "uv" {
			t.Errorf("split=%v: ToolRecords = %+v", split, got)
		}
		unlock, err := fslock.Lock(filepath.Join(c.RunRW(), "exec", "s.lock"))
		if err != nil {
			t.Fatal(err)
		}
		held, err := heldExecLocks(c)
		unlock()
		if err != nil || len(held) != 1 || held[0] != "s.lock" {
			t.Errorf("split=%v: held = %v, %v", split, held, err)
		}
	}
}
