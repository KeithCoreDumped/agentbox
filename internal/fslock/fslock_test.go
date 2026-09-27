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

func TestTryLockShared(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x.lock")

	u1, acquired, err := TryLockShared(path)
	if err != nil || !acquired {
		t.Fatalf("first shared = %v, %v", acquired, err)
	}
	u2, acquired, err := TryLockShared(path)
	if err != nil || !acquired {
		t.Fatalf("second shared = %v, %v", acquired, err)
	}
	if _, acquired, err := TryLock(path); err != nil || acquired {
		t.Fatalf("exclusive while shared held = %v, %v; want not acquired", acquired, err)
	}
	if err := u1(); err != nil {
		t.Fatal(err)
	}
	if _, acquired, err := TryLock(path); err != nil || acquired {
		t.Fatalf("exclusive while one shared remains = %v, %v; want not acquired", acquired, err)
	}
	if err := u2(); err != nil {
		t.Fatal(err)
	}
	unlock, acquired, err := TryLock(path)
	if err != nil || !acquired {
		t.Fatalf("exclusive after shared released = %v, %v", acquired, err)
	}
	if _, acquired, err := TryLockShared(path); err != nil || acquired {
		t.Fatalf("shared while exclusive held = %v, %v; want not acquired", acquired, err)
	}
	if err := unlock(); err != nil {
		t.Fatal(err)
	}
}
