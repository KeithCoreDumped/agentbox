//go:build darwin || linux

package rundir

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func setup(t *testing.T) (rw, outside string, d *Dir) {
	t.Helper()
	rw, outside = t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "victim"), []byte("host"), 0o600); err != nil {
		t.Fatal(err)
	}
	d, err := Open(rw)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	return rw, outside, d
}

func untouched(t *testing.T, outside string) {
	t.Helper()
	entries, err := os.ReadDir(outside)
	if err != nil || len(entries) != 1 {
		t.Fatalf("outside directory changed: %v, %v", entries, err)
	}
	if b, err := os.ReadFile(filepath.Join(outside, "victim")); err != nil || string(b) != "host" {
		t.Fatalf("outside file = %q, %v", b, err)
	}
}

func isDir(t *testing.T, p string) {
	t.Helper()
	if fi, err := os.Lstat(p); err != nil || !fi.IsDir() {
		t.Fatalf("%s = %v, %v; want a real directory", p, fi, err)
	}
}

// Each directory on the way is repaired in place: a link (to the outside,
// or inside rw), a FIFO or a file where a directory belongs is removed
// itself and recreated, and the outside target is untouched.
func TestWriteFileRepairsPlantedParents(t *testing.T) {
	for name, plant := range map[string]func(rw, outside, p string) error{
		"outside link": func(rw, outside, p string) error { return os.Symlink(outside, p) },
		"inside link": func(rw, outside, p string) error {
			if err := os.Mkdir(filepath.Join(rw, "elsewhere"), 0o700); err != nil {
				return err
			}
			return os.Symlink("elsewhere", p)
		},
		"dotdot link": func(rw, outside, p string) error { return os.Symlink("..", p) },
		"fifo":        func(rw, outside, p string) error { return syscall.Mkfifo(p, 0o600) },
		"file":        func(rw, outside, p string) error { return os.WriteFile(p, []byte("x"), 0o600) },
	} {
		for _, entry := range []string{"exec", "files", "files/snapshots"} {
			t.Run(name+" "+entry, func(t *testing.T) {
				rw, outside, d := setup(t)
				if err := os.MkdirAll(filepath.Dir(filepath.Join(rw, entry)), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := plant(rw, outside, filepath.Join(rw, entry)); err != nil {
					t.Fatal(err)
				}
				rel := entry + "/e1/victim"
				if err := d.WriteFile(rel, []byte("guest"), 0o600); err != nil {
					t.Fatalf("WriteFile: %v", err)
				}
				untouched(t, outside)
				isDir(t, filepath.Join(rw, entry))
				if b, err := os.ReadFile(filepath.Join(rw, rel)); err != nil || string(b) != "guest" {
					t.Fatalf("written = %q, %v", b, err)
				}
			})
		}
	}
}

// The final name planted as a link or FIFO is replaced, not followed.
func TestWriteFileReplacesPlantedTarget(t *testing.T) {
	rw, outside, d := setup(t)
	if err := os.Mkdir(filepath.Join(rw, "exec"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "victim"), filepath.Join(rw, "exec", "a")); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(rw, "exec", "b"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, rel := range []string{"exec/a", "exec/b"} {
		if err := d.WriteFile(rel, []byte("guest"), 0o600); err != nil {
			t.Fatalf("%s: %v", rel, err)
		}
		if fi, err := os.Lstat(filepath.Join(rw, rel)); err != nil || !fi.Mode().IsRegular() || fi.Mode().Perm() != 0o600 {
			t.Fatalf("%s = %v, %v", rel, fi, err)
		}
	}
	untouched(t, outside)
}

// A real directory where a file belongs is never deleted.
func TestWriteFileRefusesDirectoryTarget(t *testing.T) {
	rw, _, d := setup(t)
	if err := os.MkdirAll(filepath.Join(rw, "exec", "a", "keep"), 0o700); err != nil {
		t.Fatal(err)
	}
	err := d.WriteFile("exec/a", []byte("x"), 0o600)
	var ee *EntryError
	if !errors.As(err, &ee) || ee.Entry != "exec/a" {
		t.Fatalf("WriteFile = %v; want EntryError for exec/a", err)
	}
	if _, err := d.Lock("exec/a"); !errors.As(err, &ee) {
		t.Fatalf("Lock = %v; want EntryError", err)
	}
	isDir(t, filepath.Join(rw, "exec", "a", "keep"))
}

// Lock repairs a planted lock name and never blocks on a FIFO.
func TestLockRepairsPlantedLock(t *testing.T) {
	rw, outside, d := setup(t)
	if err := os.Mkdir(filepath.Join(rw, "exec"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "victim"), filepath.Join(rw, "exec", "l.lock")); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(rw, "exec", "f.lock"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, rel := range []string{"exec/l.lock", "exec/f.lock"} {
		f, err := d.Lock(rel)
		if err != nil {
			t.Fatalf("%s: %v", rel, err)
		}
		if held, err := d.Held(rel); err != nil || !held {
			t.Fatalf("%s held = %v, %v", rel, held, err)
		}
		if err := Unlock(f); err != nil {
			t.Fatal(err)
		}
	}
	untouched(t, outside)
}

// Without O_CREATE nothing is repaired: non-regular entries are refused.
func TestReadFileRefusesNonRegular(t *testing.T) {
	rw, outside, d := setup(t)
	if err := os.Mkdir(filepath.Join(rw, "exec"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "victim"), filepath.Join(rw, "exec", "a")); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(rw, "exec", "f"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, rel := range []string{"exec/a", "exec/f"} {
		var ee *EntryError
		if _, err := d.ReadFile(rel, 0); !errors.As(err, &ee) || ee.Entry != rel {
			t.Fatalf("ReadFile(%s) = %v", rel, err)
		}
		if held, err := d.Held(rel); err != nil || held {
			t.Fatalf("Held(%s) = %v, %v", rel, held, err)
		}
	}
	if _, err := os.Lstat(filepath.Join(rw, "exec", "a")); err != nil {
		t.Fatal("ReadFile removed an entry")
	}
	untouched(t, outside)
}

// ReadDir and CheckDir never list a planted link.
func TestReadDirRefusesLink(t *testing.T) {
	rw, outside, d := setup(t)
	if err := os.Symlink(outside, filepath.Join(rw, "exec")); err != nil {
		t.Fatal(err)
	}
	var ee *EntryError
	if _, err := d.ReadDir("exec"); !errors.As(err, &ee) || ee.Entry != "exec" {
		t.Fatalf("ReadDir = %v", err)
	}
	if err := d.RemoveAll("exec"); err != nil {
		t.Fatal(err)
	}
	untouched(t, outside)
}

// The container may re-plant a link between repair and use; the confined
// handle still refuses to leave rw/, and the operation fails naming only
// the entry.
func TestReplantAfterRepairCannotEscape(t *testing.T) {
	rw, outside, d := setup(t)
	if err := os.Symlink(outside, filepath.Join(rw, "exec")); err != nil {
		t.Fatal(err)
	}
	afterRepair = func(rel string) {
		if rel == "exec" {
			_ = os.Remove(filepath.Join(rw, "exec"))
			_ = os.Symlink(outside, filepath.Join(rw, "exec"))
		}
	}
	t.Cleanup(func() { afterRepair = func(string) {} })
	err := d.WriteFile("exec/victim", []byte("guest"), 0o600)
	var ee *EntryError
	if !errors.As(err, &ee) || ee.Entry != "exec" {
		t.Fatalf("WriteFile after re-plant = %v; want EntryError for exec", err)
	}
	if _, err := d.Lock("exec/e.lock"); err == nil {
		t.Fatal("Lock escaped after re-plant")
	}
	untouched(t, outside)

	// Re-planting the final name after its repair is caught as well.
	afterRepair = func(string) {}
	if err := os.Remove(filepath.Join(rw, "exec")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(rw, "exec"), 0o700); err != nil {
		t.Fatal(err)
	}
	lockPath := filepath.Join(rw, "exec", "r.lock")
	if err := os.Symlink(filepath.Join(outside, "victim"), lockPath); err != nil {
		t.Fatal(err)
	}
	afterRepair = func(rel string) {
		if rel == "exec/r.lock" {
			_ = os.Symlink(filepath.Join(outside, "victim"), lockPath)
		}
	}
	if f, err := d.Lock("exec/r.lock"); err == nil {
		Unlock(f)
		t.Fatal("Lock opened a re-planted link")
	}
	untouched(t, outside)
}

// A Dir on rw/ cannot reach its parent through a relative link.
func TestDotDotLinkCannotReachParent(t *testing.T) {
	parent := t.TempDir()
	rw := filepath.Join(parent, "rw")
	if err := os.Mkdir(rw, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(parent, "reaper.lock"), []byte("host"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("..", filepath.Join(rw, "exec")); err != nil {
		t.Fatal(err)
	}
	d, err := Open(rw)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if _, err := d.ReadFile("exec/reaper.lock", 0); err == nil {
		t.Fatal("read the parent through exec -> ..")
	}
	if held, err := d.Held("exec/reaper.lock"); err != nil || held {
		t.Fatalf("Held through exec -> .. = %v, %v", held, err)
	}
	if b, _ := os.ReadFile(filepath.Join(parent, "reaper.lock")); string(b) != "host" {
		t.Fatalf("parent file changed: %q", b)
	}
}

func TestInvalidNames(t *testing.T) {
	_, _, d := setup(t)
	for _, rel := range []string{"", "/abs", "../x", "a/../../x", `a\b`} {
		if err := d.WriteFile(rel, nil, 0o600); err == nil {
			t.Errorf("WriteFile(%q) succeeded", rel)
		}
	}
}

func TestReadRegularFile(t *testing.T) {
	dir, outside := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "f"), []byte("host"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "f"), filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "ok"), []byte("12"), 0o600); err != nil {
		t.Fatal(err)
	}
	if b, err := ReadRegularFile(dir, "link", 0); err == nil {
		t.Fatalf("followed a link: %q", b)
	}
	if b, err := ReadRegularFile(dir, "ok", 1); err == nil {
		t.Fatalf("read past max: %q", b)
	}
	if b, err := ReadRegularFile(dir, "ok", 2); err != nil || string(b) != "12" {
		t.Fatalf("ReadRegularFile = %q, %v", b, err)
	}
}
