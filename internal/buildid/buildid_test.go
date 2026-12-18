package buildid

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestRunningMatchesOnDisk(t *testing.T) {
	r := Running()
	if r == "" || r != OnDisk() {
		t.Fatalf("Running %q, OnDisk %q", r, OnDisk())
	}
}

func TestKeyChangesWhenFileReplaced(t *testing.T) {
	p := filepath.Join(t.TempDir(), "agentbox")
	if err := os.WriteFile(p, []byte("old"), 0o755); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	old := key(fi)
	// install.sh moves a new file into place: same size, new inode/mtime.
	tmp := p + ".new"
	if err := os.WriteFile(tmp, []byte("new"), 0o755); err != nil {
		t.Fatal(err)
	}
	later := time.Now().Add(time.Second)
	if err := os.Chtimes(tmp, later, later); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, p); err != nil {
		t.Fatal(err)
	}
	if fi, err = os.Stat(p); err != nil {
		t.Fatal(err)
	}
	if key(fi) == old {
		t.Fatalf("key unchanged after replacement: %s", old)
	}
}
