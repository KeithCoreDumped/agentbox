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
