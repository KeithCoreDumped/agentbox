//go:build linux

package uvcache

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/KeithCoreDumped/agentbox/internal/paths"
	"golang.org/x/sys/unix"
)

func isolated(t *testing.T) string {
	t.Helper()
	h := t.TempDir()
	for _, kv := range [][2]string{{"HOME", h}, {"XDG_CACHE_HOME", filepath.Join(h, "cache")}, {"XDG_STATE_HOME", filepath.Join(h, "state")}, {"XDG_CONFIG_HOME", filepath.Join(h, "config")}, {"XDG_CONFIG_DIRS", filepath.Join(h, "etc")}, {"UV_CACHE_DIR", ""}} {
		t.Setenv(kv[0], kv[1])
	}
	return h
}
func mkdir(t *testing.T, p string) {
	t.Helper()
	if e := os.MkdirAll(p, 0o700); e != nil {
		t.Fatal(e)
	}
}
func put(t *testing.T, p, s string) {
	t.Helper()
	mkdir(t, filepath.Dir(p))
	if e := os.WriteFile(p, []byte(s), 0o600); e != nil {
		t.Fatal(e)
	}
}

func TestLowerResolution(t *testing.T) {
	h := isolated(t)
	// An empty system fixture takes precedence over /etc/uv/uv.toml.
	put(t, filepath.Join(h, "etc", "uv", "uv.toml"), "")
	def := filepath.Join(h, "cache", "uv")
	mkdir(t, def)
	s, e := resolveLower()
	if e != nil || s.Lower != def || !validID(s.LowerID) {
		t.Fatalf("%+v %v", s, e)
	}
	configured := filepath.Join(h, "configured")
	mkdir(t, configured)
	put(t, filepath.Join(h, "config", "uv", "uv.toml"), "cache-dir = '"+configured+"'\n")
	s, e = resolveLower()
	if e != nil || s.Lower != configured {
		t.Fatalf("%+v %v", s, e)
	}
	t.Setenv("UV_CACHE_DIR", def)
	s, e = resolveLower()
	if e != nil || s.Lower != def {
		t.Fatalf("%+v %v", s, e)
	}
	// An env override still works with malformed host configuration.
	put(t, filepath.Join(h, "config", "uv", "uv.toml"), "invalid = [")
	if _, e = resolveLower(); e != nil {
		t.Fatal(e)
	}
	alias := filepath.Join(h, "alias")
	if e = os.Symlink(def, alias); e != nil {
		t.Fatal(e)
	}
	t.Setenv("UV_CACHE_DIR", alias)
	other, e := resolveLower()
	if e != nil || other.LowerID != s.LowerID {
		t.Fatalf("canonical identity: %+v %v", other, e)
	}
	t.Chdir(h)
	literal := filepath.Join(h, "~", "$CACHE", "uv")
	mkdir(t, literal)
	t.Setenv("UV_CACHE_DIR", "~/$CACHE/uv")
	t.Setenv("CACHE", "expanded")
	if got, err := resolveLower(); err != nil || got.Lower != literal {
		t.Fatalf("uv paths must stay literal: %+v %v", got, err)
	}
	t.Setenv("UV_CACHE_DIR", paths.UVCacheDir())
	mkdir(t, paths.UVCacheDir())
	if _, e = resolveLower(); e == nil {
		t.Fatal("recursive lower accepted")
	}
	t.Setenv("UV_CACHE_DIR", h)
	if _, e = resolveLower(); e == nil {
		t.Fatal("ancestor lower accepted")
	}
	t.Setenv("UV_CACHE_DIR", "/")
	if _, e = resolveLower(); e == nil {
		t.Fatal("root lower accepted")
	}
	rootAlias := filepath.Join(h, "root-alias")
	if e = os.Symlink("/", rootAlias); e != nil {
		t.Fatal(e)
	}
	t.Setenv("UV_CACHE_DIR", rootAlias)
	if _, e = resolveLower(); e == nil {
		t.Fatal("symlink to root lower accepted")
	}
	sibling := paths.UVCacheDir() + "-sibling"
	mkdir(t, sibling)
	t.Setenv("UV_CACHE_DIR", sibling)
	if _, e = resolveLower(); e != nil {
		t.Fatalf("non-overlapping sibling rejected: %v", e)
	}
	t.Setenv("UV_CACHE_DIR", filepath.Join(h, "absent"))
	if _, e = resolveLower(); e == nil {
		t.Fatal("missing lower accepted")
	}
	t.Setenv("UV_CACHE_DIR", filepath.Join(h, "file"))
	put(t, filepath.Join(h, "file"), "")
	if _, e = resolveLower(); e == nil {
		t.Fatal("file lower accepted")
	}
}

func TestEnsureInvalidatesUnavailableView(t *testing.T) {
	for _, tc := range []struct {
		name, reason string
		retained     bool
	}{
		{"missing-lower", "host uv cache", false},
		{"root-lower", "overlaps", false},
		{"missing-fuse", "/dev/fuse unavailable", false},
		{"missing-overlay-helper", "fuse-overlayfs unavailable", false},
		{"missing-unmount-helper", "fusermount3 unavailable", true},
		{"unmount-failed", "unmount denied", true},
		{"unmount-no-effect", "still mounted", true},
		{"metadata-write-failed", "active.json", false},
		{"lock-failed", "uvcache.lock", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := isolated(t)
			lower := filepath.Join(h, "lower")
			mkdir(t, lower)
			t.Setenv("UV_CACHE_DIR", lower)
			oldRoot, oldLook, oldRun, oldProbe, oldDevice := rootless, lookPath, runCommand, probeMount, fuseDevice
			t.Cleanup(func() {
				rootless, lookPath, runCommand, probeMount, fuseDevice = oldRoot, oldLook, oldRun, oldProbe, oldDevice
			})
			rootless = func() (bool, error) { return true, nil }
			lookPath = func(s string) (string, error) { return s, nil }
			fuseDevice = "/dev/null"
			mounted, live := false, false
			unmounts := 0
			runCommand = func(name string, args ...string) error {
				if name == "fusermount3" {
					unmounts++
					if tc.name == "unmount-failed" || tc.name == "missing-unmount-helper" {
						return errors.New("unmount denied")
					}
					if tc.name == "unmount-no-effect" {
						return nil
					}
					mounted, live = false, false
				} else {
					mounted, live = true, true
				}
				return nil
			}
			probeMount = func() (bool, bool) { return mounted, live }
			if s := Ensure(); !s.Active {
				t.Fatalf("initial mount: %+v", s)
			}
			switch tc.name {
			case "missing-fuse":
				fuseDevice = filepath.Join(h, "missing-device")
			case "missing-overlay-helper", "missing-unmount-helper":
				missing := "fuse-overlayfs"
				if tc.name == "missing-unmount-helper" {
					missing = "fusermount3"
				}
				lookPath = func(name string) (string, error) {
					if name == missing {
						return "", os.ErrNotExist
					}
					return name, nil
				}
			case "root-lower":
				t.Setenv("UV_CACHE_DIR", "/")
			case "metadata-write-failed":
				active := filepath.Join(paths.UVCacheDir(), "active.json")
				if err := os.Remove(active); err != nil {
					t.Fatal(err)
				}
				mkdir(t, active)
				live = false
			case "lock-failed":
				if err := os.Remove(filepath.Join(paths.LocksDir(), "uvcache.lock")); err != nil {
					t.Fatal(err)
				}
				mkdir(t, filepath.Join(paths.LocksDir(), "uvcache.lock"))
			default:
				t.Setenv("UV_CACHE_DIR", filepath.Join(h, "missing-lower"))
			}
			s := Ensure()
			if s.Active || s.MountRetained != tc.retained || mounted != tc.retained || !strings.Contains(s.Reason, tc.reason) {
				t.Fatalf("state=%+v mounted=%v unmounts=%d", s, mounted, unmounts)
			}
			if tc.name == "lock-failed" && unmounts != 0 {
				t.Fatal("unmounted without lifecycle lock")
			}
			if !tc.retained {
				if unmounts == 0 {
					t.Fatal("previous view was not unmounted")
				}
				// Restoring the original inputs must recover the same cache.
				t.Setenv("UV_CACHE_DIR", lower)
				fuseDevice = "/dev/null"
				lookPath = func(s string) (string, error) { return s, nil }
				if tc.name == "metadata-write-failed" {
					if err := os.Remove(filepath.Join(paths.UVCacheDir(), "active.json")); err != nil {
						t.Fatal(err)
					}
				}
				if recovered := Ensure(); !recovered.Active || recovered.MountRetained {
					t.Fatalf("recovery: %+v", recovered)
				}
			}
		})
	}
}
func TestRestoreWhiteouts(t *testing.T) {
	upper := t.TempDir()
	outside := t.TempDir()
	put(t, filepath.Join(outside, ".wh.safe"), "safe")
	for _, p := range []string{".wh.deleted", "sub/.wh..wh..opq", "sub/keep"} {
		put(t, filepath.Join(upper, p), "")
	}
	if e := os.Symlink(outside, filepath.Join(upper, "link")); e != nil {
		t.Fatal(e)
	}
	if e := unix.Setxattr(filepath.Join(upper, "sub"), "user.fuseoverlayfs.opaque", []byte("y"), 0); e != nil {
		t.Fatal(e)
	}
	if e := restoreWhiteouts(upper); e != nil {
		t.Fatal(e)
	}
	for _, p := range []string{".wh.deleted", "sub/.wh..wh..opq"} {
		if _, e := os.Lstat(filepath.Join(upper, p)); !os.IsNotExist(e) {
			t.Fatalf("whiteout retained: %s %v", p, e)
		}
	}
	if _, e := os.Stat(filepath.Join(outside, ".wh.safe")); e != nil {
		t.Fatal("followed symlink", e)
	}
	if _, e := os.Stat(filepath.Join(upper, "sub/keep")); e != nil {
		t.Fatal(e)
	}
	if _, e := unix.Getxattr(filepath.Join(upper, "sub"), "user.fuseoverlayfs.opaque", nil); !errors.Is(e, unix.ENODATA) {
		t.Fatal("opaque retained", e)
	}
}

func TestLowerOverlapThroughUncreatedPrivateRoot(t *testing.T) {
	h := isolated(t)
	lower := filepath.Join(h, "lower")
	mkdir(t, lower)
	alias := filepath.Join(h, "cache-alias")
	if err := os.Symlink(lower, alias); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_CACHE_HOME", alias)
	t.Setenv("UV_CACHE_DIR", lower)
	if _, err := resolveLower(); err == nil || !strings.Contains(err.Error(), "overlaps") {
		t.Fatalf("private cache hidden through symlink ancestor: %v", err)
	}
	if _, err := os.Stat(paths.UVCacheDir()); !os.IsNotExist(err) {
		t.Fatalf("resolution created private root: %v", err)
	}
	// A delimiter in the alias is still used by the actual mount command,
	// even if the canonical target has no delimiters.
	outside := filepath.Join(h, "outside")
	mkdir(t, outside)
	alias = filepath.Join(h, "cache,alias")
	if err := os.Symlink(outside, alias); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_CACHE_HOME", alias)
	if _, err := resolveLower(); err == nil || !strings.Contains(err.Error(), "delimiters") {
		t.Fatalf("raw mount path delimiter accepted: %v", err)
	}
}
func TestEnsureLifecycle(t *testing.T) {
	h := isolated(t)
	lower := filepath.Join(h, "lower")
	mkdir(t, lower)
	t.Setenv("UV_CACHE_DIR", lower)
	oldRoot, oldLook, oldRun, oldProbe, oldDevice := rootless, lookPath, runCommand, probeMount, fuseDevice
	t.Cleanup(func() {
		rootless, lookPath, runCommand, probeMount, fuseDevice = oldRoot, oldLook, oldRun, oldProbe, oldDevice
	})
	rootless = func() (bool, error) { return true, nil }
	lookPath = func(s string) (string, error) { return s, nil }
	fuseDevice = "/dev/null"
	mounted, live := false, false
	probeMount = func() (bool, bool) { return mounted, live }
	calls := []string{}
	runCommand = func(name string, args ...string) error {
		calls = append(calls, name+" "+strings.Join(args, " "))
		if name == "fusermount3" {
			mounted = false
			live = false
		} else {
			mounted = true
			live = true
		}
		return nil
	}
	s := Ensure()
	if !s.Active || len(calls) != 1 || !strings.Contains(calls[0], "timeout=0") {
		t.Fatalf("%+v %v", s, calls)
	}
	if got, e := readActive(); e != nil || got.LowerID != s.LowerID {
		t.Fatalf("%+v %v", got, e)
	}
	if next := Ensure(); !next.Active || len(calls) != 1 {
		t.Fatalf("healthy mount restarted: %+v %v", next, calls)
	}
	put(t, filepath.Join(paths.UVCacheDir(), s.LowerID, "upper", ".wh.deleted"), "")
	live = false
	if next := Ensure(); !next.Active || len(calls) != 3 {
		t.Fatalf("dead mount not recovered: %+v %v", next, calls)
	}
	lower2 := filepath.Join(h, "lower2")
	mkdir(t, lower2)
	t.Setenv("UV_CACHE_DIR", lower2)
	next := Ensure()
	if !next.Active || next.LowerID == s.LowerID || len(calls) != 5 {
		t.Fatalf("lower not switched: %+v %v", next, calls)
	}
	if _, e := os.Stat(filepath.Join(paths.UVCacheDir(), s.LowerID)); !os.IsNotExist(e) {
		t.Fatal("old upper not removed", e)
	}
	// A failed removal keeps the healthy view and is retried on the next call.
	stale := filepath.Join(paths.UVCacheDir(), s.LowerID)
	mkdir(t, filepath.Join(stale, "upper", "locked"))
	put(t, filepath.Join(stale, "upper", "locked", "f"), "")
	if e := os.Chmod(filepath.Join(stale, "upper", "locked"), 0o500); e != nil {
		t.Fatal(e)
	}
	if again := Ensure(); os.Geteuid() != 0 && (!again.Active || !strings.Contains(again.Reason, "remove previous upper") || len(calls) != 5) {
		t.Fatalf("stale removal failure changed view: %+v %v", again, calls)
	}
	if status := Status(); os.Geteuid() != 0 && (!status.Active || !strings.Contains(status.Reason, "previous upper not removed: "+s.LowerID)) {
		t.Fatalf("status hides stale upper: %+v", status)
	}
	if e := os.Chmod(filepath.Join(stale, "upper", "locked"), 0o700); e != nil {
		t.Fatal(e)
	}
	if again := Ensure(); !again.Active || again.Reason != "" || len(calls) != 5 {
		t.Fatalf("%+v %v", again, calls)
	}
	if _, e := os.Stat(stale); !os.IsNotExist(e) {
		t.Fatal("stale upper not retried", e)
	}
	before := len(calls)
	if status := Status(); !status.Active || status.Reason != "" || len(calls) != before {
		t.Fatalf("status changed mount: %+v", status)
	}
	mounted = false
	live = false
	// Only the view is gone: the next Ensure remounts it.
	if status := Status(); status.Active || !status.Remount {
		t.Fatalf("inactive view not remountable: %+v", status)
	}
	runCommand = func(string, ...string) error { return errors.New("fixture mount failure") }
	if s = Ensure(); s.Active || !strings.Contains(s.Reason, "mount failed") {
		t.Fatalf("%+v", s)
	}
	lookPath = func(string) (string, error) { return "", os.ErrNotExist }
	if s = Ensure(); s.Active || !strings.Contains(s.Reason, "fuse-overlayfs unavailable") {
		t.Fatalf("%+v", s)
	}
	if status := Status(); status.Active || status.Remount {
		t.Fatalf("missing dependency reported as remountable: %+v", status)
	}
	rootless = func() (bool, error) { return false, nil }
	if s = Ensure(); s.Active || !strings.Contains(s.Reason, "rootless") {
		t.Fatalf("%+v", s)
	}
}
func TestCleanupDoesNotTrustMetadataID(t *testing.T) {
	h := isolated(t)
	sentinel := filepath.Join(h, "safe")
	put(t, sentinel, "safe")
	root := paths.UVCacheDir()
	current, stale := "0000000000000000", "0123456789abcdef"
	kept := []string{"mnt/merged", current + "/upper", "ABCDEF0123456789/upper", "0123/upper"}
	for _, d := range append(kept, stale+"/upper") {
		mkdir(t, filepath.Join(root, d))
	}
	put(t, filepath.Join(root, "active.json"), `{"lower_id":"../../safe"}`)
	if e := os.Symlink(h, filepath.Join(root, "fedcba9876543210")); e != nil {
		t.Fatal(e)
	}
	if e := removeStale(current); e != nil {
		t.Fatal(e)
	}
	if _, e := os.Stat(filepath.Join(root, stale)); !os.IsNotExist(e) {
		t.Fatal("stale upper kept", e)
	}
	for _, d := range append(kept, "active.json", "fedcba9876543210") {
		if _, e := os.Lstat(filepath.Join(root, d)); e != nil {
			t.Fatal("unsafe cleanup", d, e)
		}
	}
	if b, e := os.ReadFile(sentinel); e != nil || string(b) != "safe" {
		t.Fatal("unsafe cleanup", e)
	}
}

// Mounted follows the FUSE probe, not the merged directory: EnsureRoot
// creates the directory without mounting anything.
func TestMountedChecksTheMount(t *testing.T) {
	isolated(t)
	old := probeMount
	t.Cleanup(func() { probeMount = old })
	if err := EnsureRoot(); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ mounted, live bool }{{false, false}, {true, false}, {true, true}} {
		probeMount = func() (bool, bool) { return tc.mounted, tc.live }
		if got := Mounted(); got != tc.mounted {
			t.Fatalf("Mounted() = %v with probe %+v", got, tc)
		}
	}
	probeMount = old
	if Mounted() {
		t.Fatal("an unmounted merged directory reported as mounted")
	}
}
