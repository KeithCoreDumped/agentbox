//go:build darwin || linux

package session

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/KeithCoreDumped/agentbox/internal/rundir"
)

func victimDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "victim"), []byte("host"), 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

func checkVictim(t *testing.T, dir string) {
	t.Helper()
	entries, _ := os.ReadDir(dir)
	b, err := os.ReadFile(filepath.Join(dir, "victim"))
	if len(entries) != 1 || err != nil || string(b) != "host" {
		t.Fatalf("outside directory changed: %v, %q, %v", entries, b, err)
	}
}

// A running container may replace exec/ or the lock name. LockExecAs
// repairs the entry in place and the session proceeds; nothing outside
// the run directory is created, locked or removed.
func TestLockExecRepairsPlantedEntries(t *testing.T) {
	for name, plant := range map[string]func(rw, outside string) error{
		"exec link": func(rw, outside string) error { return os.Symlink(outside, filepath.Join(rw, "exec")) },
		"exec fifo": func(rw, outside string) error { return syscall.Mkfifo(filepath.Join(rw, "exec"), 0o600) },
		"lock link": func(rw, outside string) error {
			if err := os.Mkdir(filepath.Join(rw, "exec"), 0o700); err != nil {
				return err
			}
			return os.Symlink(filepath.Join(outside, "victim"), filepath.Join(rw, "exec", "e1.lock"))
		},
		"lock fifo": func(rw, outside string) error {
			if err := os.Mkdir(filepath.Join(rw, "exec"), 0o700); err != nil {
				return err
			}
			return syscall.Mkfifo(filepath.Join(rw, "exec", "e1.lock"), 0o600)
		},
	} {
		t.Run(name, func(t *testing.T) {
			rw, outside := t.TempDir(), victimDir(t)
			if err := plant(rw, outside); err != nil {
				t.Fatal(err)
			}
			release, err := LockExecAs(rw, "e1", "claude")
			if err != nil {
				t.Fatalf("LockExecAs: %v", err)
			}
			b, err := os.ReadFile(filepath.Join(rw, "exec", "e1.lock"))
			if err != nil || string(b) != "claude\n" {
				t.Fatalf("lock content = %q, %v", b, err)
			}
			release()
			checkVictim(t, outside)
			if fi, err := os.Lstat(filepath.Join(rw, "exec")); err != nil || !fi.IsDir() {
				t.Fatalf("exec = %v, %v", fi, err)
			}
			if _, err := os.Lstat(filepath.Join(rw, "exec", "e1.lock")); !os.IsNotExist(err) {
				t.Fatalf("lock not removed on release: %v", err)
			}
		})
	}
}

// A real directory at the lock name is not deleted; the lock fails with
// an error naming only the entry.
func TestLockExecRefusesDirectoryLock(t *testing.T) {
	rw := t.TempDir()
	if err := os.MkdirAll(filepath.Join(rw, "exec", "e1.lock", "keep"), 0o700); err != nil {
		t.Fatal(err)
	}
	_, err := LockExecAs(rw, "e1", "claude")
	var ee *rundir.EntryError
	if !errors.As(err, &ee) || ee.Entry != "exec/e1.lock" {
		t.Fatalf("LockExecAs = %v; want EntryError for exec/e1.lock", err)
	}
	if _, err := os.Stat(filepath.Join(rw, "exec", "e1.lock", "keep")); err != nil {
		t.Fatal("directory contents removed")
	}
}
