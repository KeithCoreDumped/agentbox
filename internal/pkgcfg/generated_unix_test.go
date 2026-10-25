//go:build linux || darwin

package pkgcfg

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func TestWriteChangedReplacesFIFOWithoutBlocking(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "uv.toml")
	if e := syscall.Mkfifo(p, 0o600); e != nil {
		t.Fatal(e)
	}
	root, e := os.OpenRoot(dir)
	if e != nil {
		t.Fatal(e)
	}
	defer root.Close()
	done := make(chan error, 1)
	go func() { done <- writeChanged(root, "uv.toml", []byte("index-url='https://safe.example/simple'\n")) }()
	select {
	case e := <-done:
		if e != nil {
			t.Fatal(e)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("blocked reading container-created FIFO")
	}
	fi, e := os.Lstat(p)
	if e != nil || !fi.Mode().IsRegular() {
		t.Fatalf("FIFO not replaced: %v %v", fi, e)
	}
}
