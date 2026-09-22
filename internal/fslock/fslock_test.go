//go:build darwin || linux

package fslock

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLockCreatesFileAndRelocks(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sub", "x.lock")

	unlock, err := Lock(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("lock file not created: %v", err)
	}
	if err := unlock(); err != nil {
		t.Fatal(err)
	}

	// After unlock the same file can be locked again.
	unlock2, err := Lock(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := unlock2(); err != nil {
		t.Fatal(err)
	}
}

func TestTryLock(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x.lock")

	unlock, acquired, err := TryLock(path)
	if err != nil || !acquired {
		t.Fatalf("TryLock on free path = %v, %v; want acquired", acquired, err)
	}

	// A second TryLock while held must report not-acquired, not block.
	if _, acquired, err := TryLock(path); err != nil || acquired {
		t.Fatalf("TryLock on held path = %v, %v; want not acquired", acquired, err)
	}

	if err := unlock(); err != nil {
		t.Fatal(err)
	}
	if _, acquired, err := TryLock(path); err != nil || !acquired {
		t.Fatalf("TryLock after unlock = %v, %v; want acquired", acquired, err)
	}
}
