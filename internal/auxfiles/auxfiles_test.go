//go:build darwin || linux

package auxfiles

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/KeithCoreDumped/agentbox/internal/paths"
	"github.com/KeithCoreDumped/agentbox/internal/rundir"
)

func TestValidGuestPath(t *testing.T) {
	for _, ok := range []string{".config/ccstatusline/settings.json", "a", ".claude.json"} {
		if !ValidGuestPath(ok) {
			t.Errorf("ValidGuestPath(%q) = false", ok)
		}
	}
	for _, bad := range []string{"", ".", "..", "../x", "a/../../b", "/abs", "a//../.."} {
		if ValidGuestPath(bad) {
			t.Errorf("ValidGuestPath(%q) = true", bad)
		}
	}
}

func TestExpandHome(t *testing.T) {
	home, _ := os.UserHomeDir()
	if got, err := ExpandHome("~/x/y"); err != nil || got != filepath.Join(home, "x", "y") {
		t.Errorf("ExpandHome = %q, %v", got, err)
	}
	if got, err := ExpandHome("/abs/x"); err != nil || got != "/abs/x" {
		t.Errorf("ExpandHome = %q, %v", got, err)
	}
	if _, err := ExpandHome("relative/x"); err == nil {
		t.Error("relative host path accepted")
	}
}

func TestSnapshotStagesFile(t *testing.T) {
	src := filepath.Join(t.TempDir(), "s.json")
	if err := os.WriteFile(src, []byte(`{"a":1}`), 0o600); err != nil {
		t.Fatal(err)
	}
	runDir := t.TempDir()
	action, _, warn := snapshotT(t, src, ".config/x/s.json", runDir, "e1")
	if action != ActionInstall || warn != "" {
		t.Fatalf("Snapshot = %v, %q", action, warn)
	}
	data, err := os.ReadFile(filepath.Join(snapDir(runDir, "e1"), ".config", "x", "s.json"))
	if err != nil || string(data) != `{"a":1}` {
		t.Fatalf("staged content = %q, %v", data, err)
	}
}

func TestSnapshotSkipsAndWarns(t *testing.T) {
	runDir := t.TempDir()
	// Missing host file with no prior snapshot: silent skip.
	if action, _, warn := snapshotT(t, "/nonexistent-auxfile-x", "a", runDir, "e1"); action != ActionNone || warn != "" {
		t.Errorf("missing file: action=%v warn=%q", action, warn)
	}
	// Directory: warned skip.
	if action, _, warn := snapshotT(t, t.TempDir(), "a", runDir, "e1"); action != ActionNone || !strings.Contains(warn, "regular file") {
		t.Errorf("directory: action=%v warn=%q", action, warn)
	}
	// Bad guest: warned skip.
	if action, _, warn := snapshotT(t, "/x", "../escape", runDir, "e1"); action != ActionNone || warn == "" {
		t.Errorf("bad guest: action=%v warn=%q", action, warn)
	}
	// Oversized: warned skip.
	big := filepath.Join(t.TempDir(), "big")
	if err := os.WriteFile(big, make([]byte, MaxFileSize+1), 0o600); err != nil {
		t.Fatal(err)
	}
	if action, _, warn := snapshotT(t, big, "a", runDir, "e1"); action != ActionNone || !strings.Contains(warn, "larger") {
		t.Errorf("oversized: action=%v warn=%q", action, warn)
	}
	// Relative host spec: warned skip.
	if action, _, warn := snapshotT(t, "rel/x", "a", runDir, "e1"); action != ActionNone || warn == "" {
		t.Errorf("relative host: action=%v warn=%q", action, warn)
	}
}

func TestSnapshotHostDeleteRemovesStaged(t *testing.T) {
	src := filepath.Join(t.TempDir(), "s.json")
	if err := os.WriteFile(src, []byte("v"), 0o600); err != nil {
		t.Fatal(err)
	}
	runDir := t.TempDir()
	if action, _, warn := snapshotT(t, src, "a.json", runDir, "e1"); action != ActionInstall || warn != "" {
		t.Fatalf("first Snapshot = %v, %q", action, warn)
	}
	if err := os.Remove(src); err != nil {
		t.Fatal(err)
	}
	action, marker, warn := snapshotT(t, src, "a.json", runDir, "e2")
	if action != ActionRemove || warn != "" {
		t.Fatalf("deleted host: action=%v warn=%q", action, warn)
	}
	// Until ConfirmRemove confirms delivery,
	// every session re-emits the remove.
	if action, _, _ := snapshotT(t, src, "a.json", runDir, "e3"); action != ActionRemove {
		t.Fatalf("remove not retried before ConfirmRemove: action=%v", action)
	}
	if err := confirmRemoveT(t, runDir, "a.json", marker); err != nil {
		t.Fatal(err)
	}
	if action, _, _ := snapshotT(t, src, "a.json", runDir, "e4"); action != ActionNone {
		t.Fatalf("after ConfirmRemove: action=%v", action)
	}
}

func TestSnapshotsStayIsolatedAcrossExecs(t *testing.T) {
	runDir := t.TempDir()
	src := filepath.Join(t.TempDir(), "source.json")
	home1, home2 := t.TempDir(), t.TempDir()
	for _, step := range []struct{ id, value string }{{"e1", "first"}, {"e2", "second"}} {
		if err := os.WriteFile(src, []byte(step.value), 0o600); err != nil {
			t.Fatal(err)
		}
		if action, _, warn := snapshotT(t, src, "config.json", runDir, step.id); action != ActionInstall || warn != "" {
			t.Fatalf("%s: action=%v warning=%q", step.id, action, warn)
		}
	}
	for _, step := range []struct{ id, value, home string }{{"e1", "first", home1}, {"e2", "second", home2}} {
		manifest, err := writeManifestT(t, runDir, step.id, []string{"config.json"}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := Install(manifest, filepath.Join(runDir, paths.GuestExecDirName), snapDir(runDir, step.id), step.home, func(w string) { t.Error(w) }); err != nil {
			t.Fatal(err)
		}
		got, err := os.ReadFile(filepath.Join(step.home, "config.json"))
		if err != nil || string(got) != step.value {
			t.Fatalf("%s installed %q, %v; want %q", step.id, got, err, step.value)
		}
	}
}

func TestOldRemoveDoesNotClearNewDeliveryMarker(t *testing.T) {
	runDir := t.TempDir()
	src := filepath.Join(t.TempDir(), "source.json")
	if err := os.WriteFile(src, []byte("first"), 0o600); err != nil {
		t.Fatal(err)
	}
	if action, _, warn := snapshotT(t, src, "config.json", runDir, "e1"); action != ActionInstall || warn != "" {
		t.Fatalf("first snapshot: %v %s", action, warn)
	}
	if err := os.Remove(src); err != nil {
		t.Fatal(err)
	}
	if action, marker, _ := snapshotT(t, src, "config.json", runDir, "e2"); action != ActionRemove {
		t.Fatalf("remove action=%v", action)
	} else {
		if err := os.WriteFile(src, []byte("new"), 0o600); err != nil {
			t.Fatal(err)
		}
		if action, _, warn := snapshotT(t, src, "config.json", runDir, "e3"); action != ActionInstall || warn != "" {
			t.Fatalf("new snapshot: %v %s", action, warn)
		}
		if err := confirmRemoveT(t, runDir, "config.json", marker); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(src); err != nil {
			t.Fatal(err)
		}
		if action, marker, _ := snapshotT(t, src, "config.json", runDir, "e4"); action != ActionRemove || marker != "e3" {
			t.Fatalf("new delivery marker lost: action=%v marker=%q", action, marker)
		}
	}
}

func TestInstallFollowsHomeDirectorySymlink(t *testing.T) {
	runDir := t.TempDir()
	outside := t.TempDir()
	home := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(home, ".config")); err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(t.TempDir(), "source.json")
	if err := os.WriteFile(src, []byte("expected"), 0o600); err != nil {
		t.Fatal(err)
	}
	if action, _, warn := snapshotT(t, src, ".config/config.json", runDir, "e1"); action != ActionInstall || warn != "" {
		t.Fatalf("snapshot: %v %s", action, warn)
	}
	manifest, err := writeManifestT(t, runDir, "e1", []string{".config/config.json"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Install(manifest, filepath.Join(runDir, paths.GuestExecDirName), snapDir(runDir, "e1"), home, func(w string) { t.Error(w) }); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(filepath.Join(outside, "config.json")); err != nil || string(got) != "expected" {
		t.Fatalf("symlink target = %q, %v", got, err)
	}
}

func TestManifestRoundTripAndInstall(t *testing.T) {
	runDir := t.TempDir()
	srcDir := snapDir(runDir, "e1")
	if err := os.MkdirAll(filepath.Join(srcDir, ".config", "x"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, ".config", "x", "s.json"), []byte("staged"), 0o600); err != nil {
		t.Fatal(err)
	}
	manifest, err := writeManifestT(t, runDir, "e1", []string{".config/x/s.json"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Base(manifest) != "e1.files.json" {
		t.Fatalf("manifest = %q", manifest)
	}
	var m Manifest
	data, _ := os.ReadFile(manifest)
	if err := json.Unmarshal(data, &m); err != nil || m.Version != ManifestVersion {
		t.Fatalf("manifest body = %s, %v", data, err)
	}

	home := t.TempDir()
	var warns []string
	if _, err := Install(manifest, filepath.Join(runDir, paths.GuestExecDirName), srcDir, home, func(w string) { warns = append(warns, w) }); err != nil {
		t.Fatal(err)
	}
	if len(warns) != 0 {
		t.Fatalf("warnings = %v", warns)
	}
	got, err := os.ReadFile(filepath.Join(home, ".config", "x", "s.json"))
	if err != nil || string(got) != "staged" {
		t.Fatalf("installed content = %q, %v", got, err)
	}
}

func TestWriteManifestEmptyIsNoop(t *testing.T) {
	p, err := writeManifestT(t, t.TempDir(), "e1", nil, nil)
	if err != nil || p != "" {
		t.Fatalf("empty manifest = %q, %v", p, err)
	}
}

func TestInstallNoManifestIsNoop(t *testing.T) {
	var warns []string
	if _, err := Install(filepath.Join(t.TempDir(), "none.files.json"), t.TempDir(), t.TempDir(), t.TempDir(),
		func(w string) { warns = append(warns, w) }); err != nil {
		t.Fatal(err)
	}
	if len(warns) != 0 {
		t.Fatalf("warnings = %v", warns)
	}
}

func TestInstallSkipsUnsafeGuest(t *testing.T) {
	runDir := t.TempDir()
	manifest, err := writeManifestT(t, runDir, "e1", []string{"../escape"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	var warns []string
	if _, err := Install(manifest, filepath.Join(runDir, paths.GuestExecDirName), filepath.Join(runDir, paths.GuestFilesDirName), t.TempDir(),
		func(w string) { warns = append(warns, w) }); err != nil {
		t.Fatal(err)
	}
	if len(warns) != 1 || !strings.Contains(warns[0], "unsafe") {
		t.Fatalf("warnings = %v", warns)
	}
}

func TestInstallRemovesDeleted(t *testing.T) {
	runDir := t.TempDir()
	home := t.TempDir()
	target := filepath.Join(home, "gone.json")
	if err := os.WriteFile(target, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	manifest, err := writeManifestT(t, runDir, "e1", nil, []string{"gone.json"})
	if err != nil {
		t.Fatal(err)
	}
	var warns []string
	if _, err := Install(manifest, filepath.Join(runDir, paths.GuestExecDirName), filepath.Join(runDir, paths.GuestFilesDirName), home,
		func(w string) { warns = append(warns, w) }); err != nil {
		t.Fatal(err)
	}
	if len(warns) != 0 {
		t.Fatalf("warnings = %v", warns)
	}
	if _, err := os.Stat(target); !os.IsNotExist(err) {
		t.Fatal("container copy not removed")
	}
}

func TestInstallRejectsUnknownVersion(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "e1.files.json")
	if err := os.WriteFile(p, []byte(`{"version":99,"install":["a"]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	var warns []string
	if _, err := Install(p, dir, dir, t.TempDir(), func(w string) { warns = append(warns, w) }); err != nil {
		t.Fatal(err)
	}
	if len(warns) != 1 || !strings.Contains(warns[0], "protocol 99") {
		t.Fatalf("warnings = %v", warns)
	}
}

func TestProtocolCache(t *testing.T) {
	dir := t.TempDir()
	if _, ok := CachedProtocol(dir); ok {
		t.Fatal("empty cache reported a value")
	}
	StoreProtocol(dir, ProtocolVersion)
	v, ok := CachedProtocol(dir)
	if !ok || v != ProtocolVersion {
		t.Fatalf("CachedProtocol = %d, %v", v, ok)
	}
}

func TestValidExecFileName(t *testing.T) {
	for _, ok := range []string{"e1.agy-oauth-token", "foo", ".hidden"} {
		if !ValidExecFileName(ok) {
			t.Errorf("ValidExecFileName(%q) = false", ok)
		}
	}
	for _, bad := range []string{"", ".", "..", "a/b", `a\b`, "../x", "/abs"} {
		if ValidExecFileName(bad) {
			t.Errorf("ValidExecFileName(%q) = true", bad)
		}
	}
}

func TestWriteManifestSpecAndReadManifest(t *testing.T) {
	runDir := t.TempDir()
	if p, err := writeManifestSpecT(t, runDir, "empty", Manifest{}); err != nil || p != "" {
		t.Fatalf("empty WriteManifestSpec = %q, %v", p, err)
	}
	spec := Manifest{
		Install:      []string{"b.json", "a.json"},
		Remove:       []string{"z.json", "y.json"},
		Required:     []RequiredFile{{Source: "e1.token", Guest: ".gemini/antigravity-cli/antigravity-oauth-token"}},
		CleanupCLI:   "agy",
		CleanupPaths: []string{"b", "a"},
	}
	if _, err := writeManifestSpecT(t, runDir, "e1", spec); err != nil {
		t.Fatal(err)
	}
	got, err := ReadManifest(openRW(t, runDir), "e1")
	if err != nil {
		t.Fatal(err)
	}
	if got.Version != ManifestVersion || got.CleanupCLI != "agy" {
		t.Fatalf("ReadManifest = %+v", got)
	}
	if strings.Join(got.Install, ",") != "a.json,b.json" ||
		strings.Join(got.Remove, ",") != "y.json,z.json" ||
		strings.Join(got.CleanupPaths, ",") != "a,b" ||
		len(got.Required) != 1 || got.Required[0].Source != "e1.token" {
		t.Fatalf("ReadManifest mismatch: %+v", got)
	}
}

func TestInstallRequiredSuccessAndCleanupSpec(t *testing.T) {
	runDir := t.TempDir()
	execDir := filepath.Join(runDir, paths.GuestExecDirName)
	if err := os.MkdirAll(execDir, 0o700); err != nil {
		t.Fatal(err)
	}
	secret := `{"token":"super-secret-value"}`
	if err := os.WriteFile(filepath.Join(execDir, "e1.agy-oauth-token"), []byte(secret), 0o600); err != nil {
		t.Fatal(err)
	}
	guest := ".gemini/antigravity-cli/antigravity-oauth-token"
	manifest, err := writeManifestSpecT(t, runDir, "e1", Manifest{
		Required:     []RequiredFile{{Source: "e1.agy-oauth-token", Guest: guest}},
		CleanupCLI:   "agy",
		CleanupPaths: []string{guest},
	})
	if err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	cs, err := Install(manifest, execDir, snapDir(runDir, "e1"), home, func(w string) { t.Errorf("unexpected warn: %s", w) })
	if err != nil {
		t.Fatalf("Install error: %v", err)
	}
	if cs.CLI != "agy" || len(cs.Paths) != 1 || cs.Paths[0] != guest || len(cs.PreStart) != 0 {
		t.Fatalf("CleanupSpec = %+v (an installed path must not be pre-start cleaned)", cs)
	}
	got, err := os.ReadFile(filepath.Join(home, filepath.FromSlash(guest)))
	if err != nil || string(got) != secret {
		t.Fatalf("installed required = %q, %v", got, err)
	}
}

func TestInstallRequiredFailures(t *testing.T) {
	t.Run("missing source", func(t *testing.T) {
		runDir := t.TempDir()
		manifest, err := writeManifestSpecT(t, runDir, "e1", Manifest{
			Required: []RequiredFile{{Source: "e1.missing", Guest: ".gemini/tok"}},
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := Install(manifest, filepath.Join(runDir, paths.GuestExecDirName), t.TempDir(), t.TempDir(), func(string) {}); err == nil {
			t.Fatal("expected error for missing required source")
		}
	})
	t.Run("unsafe source name", func(t *testing.T) {
		runDir := t.TempDir()
		manifest, err := writeManifestSpecT(t, runDir, "e1", Manifest{
			Required: []RequiredFile{{Source: "../escape", Guest: ".gemini/tok"}},
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := Install(manifest, filepath.Join(runDir, paths.GuestExecDirName), t.TempDir(), t.TempDir(), func(string) {}); err == nil {
			t.Fatal("expected error for unsafe source name")
		}
	})
	t.Run("unsafe guest path", func(t *testing.T) {
		runDir := t.TempDir()
		manifest, err := writeManifestSpecT(t, runDir, "e1", Manifest{
			Required: []RequiredFile{{Source: "e1.tok", Guest: "../escape"}},
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := Install(manifest, filepath.Join(runDir, paths.GuestExecDirName), t.TempDir(), t.TempDir(), func(string) {}); err == nil {
			t.Fatal("expected error for unsafe guest path")
		}
	})
	t.Run("oversized source", func(t *testing.T) {
		runDir := t.TempDir()
		execDir := filepath.Join(runDir, paths.GuestExecDirName)
		if err := os.MkdirAll(execDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(execDir, "e1.big"), make([]byte, MaxFileSize+1), 0o600); err != nil {
			t.Fatal(err)
		}
		manifest, err := writeManifestSpecT(t, runDir, "e1", Manifest{
			Required: []RequiredFile{{Source: "e1.big", Guest: ".gemini/tok"}},
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := Install(manifest, execDir, t.TempDir(), t.TempDir(), func(string) {}); err == nil {
			t.Fatal("expected error for oversized required source")
		}
	})
}

func TestCleanupResidual(t *testing.T) {
	origAlive := isGroupAlive
	t.Cleanup(func() { isGroupAlive = origAlive })

	const guest = ".gemini/antigravity-cli/antigravity-oauth-token"
	setup := func(t *testing.T) (pidDir, home, target string) {
		t.Helper()
		pidDir = t.TempDir()
		home = t.TempDir()
		target = filepath.Join(home, filepath.FromSlash(guest))
		if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(target, []byte("tok"), 0o600); err != nil {
			t.Fatal(err)
		}
		return pidDir, home, target
	}

	t.Run("removes when idle", func(t *testing.T) {
		isGroupAlive = func(int) bool { return false }
		pidDir, home, target := setup(t)
		CleanupResidual(pidDir, "cur", "agy", home, []string{guest})
		if _, err := os.Stat(target); !os.IsNotExist(err) {
			t.Fatal("residual file not removed when idle")
		}
	})

	t.Run("skips currentExecID", func(t *testing.T) {
		isGroupAlive = func(pid int) bool { return pid == 100 }
		pidDir, home, target := setup(t)
		_ = os.WriteFile(filepath.Join(pidDir, "cur.pid"), []byte("100"), 0o600)
		_ = os.WriteFile(filepath.Join(pidDir, "cur.lock"), []byte("agy\n"), 0o600)
		CleanupResidual(pidDir, "cur", "agy", home, []string{guest})
		if _, err := os.Stat(target); !os.IsNotExist(err) {
			t.Fatal("residual file not removed when only currentExecID is present")
		}
	})

	t.Run("preserves when same CLI sibling alive", func(t *testing.T) {
		isGroupAlive = func(pid int) bool { return pid == 200 }
		pidDir, home, target := setup(t)
		_ = os.WriteFile(filepath.Join(pidDir, "other.pid"), []byte("200"), 0o600)
		_ = os.WriteFile(filepath.Join(pidDir, "other.lock"), []byte("agy\n"), 0o600)
		CleanupResidual(pidDir, "cur", "agy", home, []string{guest})
		if _, err := os.Stat(target); err != nil {
			t.Fatalf("residual file deleted despite live sibling: %v", err)
		}
	})

	t.Run("preserves when same CLI sibling initializing", func(t *testing.T) {
		isGroupAlive = func(int) bool { return false }
		pidDir, home, target := setup(t)
		_ = os.WriteFile(filepath.Join(pidDir, "other.pid"), nil, 0o600)
		_ = os.WriteFile(filepath.Join(pidDir, "other.lock"), []byte("agy\n"), 0o600)
		CleanupResidual(pidDir, "cur", "agy", home, []string{guest})
		if _, err := os.Stat(target); err != nil {
			t.Fatalf("residual file deleted despite initializing sibling: %v", err)
		}
	})

	t.Run("removes when different CLI sibling alive", func(t *testing.T) {
		isGroupAlive = func(pid int) bool { return pid == 300 }
		pidDir, home, target := setup(t)
		_ = os.WriteFile(filepath.Join(pidDir, "other.pid"), []byte("300"), 0o600)
		_ = os.WriteFile(filepath.Join(pidDir, "other.lock"), []byte("claude\n"), 0o600)
		CleanupResidual(pidDir, "cur", "agy", home, []string{guest})
		if _, err := os.Stat(target); !os.IsNotExist(err) {
			t.Fatal("residual file not removed when only different CLI sibling is alive")
		}
	})

	t.Run("removes when sibling lock missing (stale orphan)", func(t *testing.T) {
		isGroupAlive = func(pid int) bool { return pid == 400 }
		pidDir, home, target := setup(t)
		_ = os.WriteFile(filepath.Join(pidDir, "other.pid"), []byte("400"), 0o600)
		CleanupResidual(pidDir, "cur", "agy", home, []string{guest})
		if _, err := os.Stat(target); !os.IsNotExist(err) {
			t.Fatal("residual file not removed for stale orphan without lock")
		}
	})
}

func TestInstallCleanupSpecPreStart(t *testing.T) {
	runDir := t.TempDir()
	guest := ".gemini/antigravity-cli/antigravity-oauth-token"
	manifest, err := writeManifestSpecT(t, runDir, "e1", Manifest{CleanupCLI: "agy", CleanupPaths: []string{guest}})
	if err != nil {
		t.Fatal(err)
	}
	cs, err := Install(manifest, filepath.Join(runDir, paths.GuestExecDirName), t.TempDir(), t.TempDir(), func(w string) { t.Errorf("unexpected warn: %s", w) })
	if err != nil {
		t.Fatal(err)
	}
	if cs.CLI != "agy" || len(cs.PreStart) != 1 || cs.PreStart[0] != guest {
		t.Fatalf("CleanupSpec = %+v, want PreStart [%s]", cs, guest)
	}
}

func openRW(t *testing.T, dir string) *rundir.Dir {
	t.Helper()
	d, err := rundir.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	return d
}

func snapDir(runDir, execID string) string { return filepath.Join(runDir, SnapshotDir(execID)) }

func snapshotT(t *testing.T, host, guest, runDir, execID string) (Action, string, string) {
	return Snapshot(host, guest, openRW(t, runDir), execID)
}

func confirmRemoveT(t *testing.T, runDir, guest, observed string) error {
	return ConfirmRemove(openRW(t, runDir), guest, observed)
}

func writeManifestSpecT(t *testing.T, runDir, execID string, spec Manifest) (string, error) {
	rel, err := WriteManifestSpec(openRW(t, runDir), execID, spec)
	if rel == "" || err != nil {
		return rel, err
	}
	return filepath.Join(runDir, rel), nil
}

func writeManifestT(t *testing.T, runDir, execID string, install, remove []string) (string, error) {
	return writeManifestSpecT(t, runDir, execID, Manifest{Install: install, Remove: remove})
}

// Planted links at files/snapshots, a snapshot directory and the marker
// lock never lead staging or cleanup outside the run directory.
func TestSnapshotDoesNotFollowPlantedEntries(t *testing.T) {
	src := filepath.Join(t.TempDir(), "s.json")
	if err := os.WriteFile(src, []byte("data"), 0o600); err != nil {
		t.Fatal(err)
	}
	runDir, outside := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "keep"), []byte("host"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(runDir, "files", "markers"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(runDir, "files", "snapshots")); err != nil {
		t.Fatal(err)
	}
	_, lock := markerPaths("a.json")
	if err := syscall.Mkfifo(filepath.Join(runDir, filepath.FromSlash(lock)), 0o600); err != nil {
		t.Fatal(err)
	}
	if action, _, warn := snapshotT(t, src, "a.json", runDir, "e1"); action != ActionInstall || warn != "" {
		t.Fatalf("Snapshot = %v, %q", action, warn)
	}
	if b, err := os.ReadFile(filepath.Join(snapDir(runDir, "e1"), "a.json")); err != nil || string(b) != "data" {
		t.Fatalf("staged = %q, %v", b, err)
	}
	// A snapshot directory replaced by a link is removed itself.
	if err := os.RemoveAll(snapDir(runDir, "e2")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, snapDir(runDir, "e2")); err != nil {
		t.Fatal(err)
	}
	CleanupSnapshot(openRW(t, runDir), "e2")
	if _, err := os.Lstat(snapDir(runDir, "e2")); !os.IsNotExist(err) {
		t.Fatalf("planted snapshot link kept: %v", err)
	}
	entries, _ := os.ReadDir(outside)
	if b, _ := os.ReadFile(filepath.Join(outside, "keep")); len(entries) != 1 || string(b) != "host" {
		t.Fatalf("outside directory changed: %v", entries)
	}
}

// A manifest name planted as a FIFO is replaced and never blocks.
func TestWriteManifestReplacesFIFO(t *testing.T) {
	runDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(runDir, "exec"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(runDir, "exec", ManifestName("e1")), 0o600); err != nil {
		t.Fatal(err)
	}
	p, err := writeManifestT(t, runDir, "e1", []string{"a"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Lstat(p); err != nil || !fi.Mode().IsRegular() {
		t.Fatalf("manifest = %v, %v", fi, err)
	}
	if m, err := ReadManifest(openRW(t, runDir), "e1"); err != nil || len(m.Install) != 1 {
		t.Fatalf("ReadManifest = %+v, %v", m, err)
	}
}
