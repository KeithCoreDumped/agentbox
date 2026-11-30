//go:build darwin || linux

package hostinput

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/KeithCoreDumped/agentbox/internal/testutil"
)

func TestWorkspaceDotfileLinks(t *testing.T) {
	base := testutil.CanonicalTempDir(t)
	root := filepath.Join(base, "workspace")
	if err := os.Mkdir(root, 0700); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(root, "settings")
	if err := os.WriteFile(file, []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	for path, target := range map[string]string{
		filepath.Join(root, "relative"):    "settings",
		filepath.Join(root, "absolute"):    file,
		filepath.Join(base, "dotfile"):     "workspace/absolute",
		filepath.Join(base, "dotfile-abs"): filepath.Join(root, "relative"),
	} {
		if err := os.Symlink(target, path); err != nil {
			t.Fatal(err)
		}
	}
	r := New([]string{root}, nil)
	for _, p := range []string{"dotfile", "dotfile-abs"} {
		path := filepath.Join(base, p)
		data, err := ReadFile(r, path, 1024)
		if err != nil || string(data) != "fixture" {
			t.Fatalf("ReadFile(%s) = %q, %v", p, data, err)
		}
		if _, _, err := r.Read(path, 1024, Credentials); err == nil {
			t.Fatalf("credentials accepted %s", p)
		}
	}
	if _, err := ReadFile(r, root, 1024); err == nil {
		t.Fatal("accepted directory")
	}
	if _, err := ReadFile(r, file, 1); err == nil {
		t.Fatal("accepted oversized file")
	}
	if _, err := ReadFile(r, filepath.Join(root, "absent"), 1024); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("missing file: %v", err)
	}
}

func TestDeferredReaderFailsClosed(t *testing.T) {
	dir := testutil.CanonicalTempDir(t)
	file := filepath.Join(dir, "settings")
	if err := os.WriteFile(file, []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	unavailable := errors.New("trust roots unavailable")
	calls := 0
	r := Deferred(func() *Reader {
		calls++
		return New(nil, unavailable)
	})
	for range 2 {
		if data, err := ReadFile(r, file, 1024); data != nil || !errors.Is(err, unavailable) {
			t.Fatalf("got %q, %v", data, err)
		}
	}
	if calls != 1 {
		t.Fatalf("computed roots %d times", calls)
	}
}
