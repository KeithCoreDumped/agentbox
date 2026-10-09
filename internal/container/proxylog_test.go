package container

import (
	"os"
	"path/filepath"
	"testing"
)

func TestKeeperLogRotatesDuringLifetime(t *testing.T) {
	path := filepath.Join(t.TempDir(), "keeper.log")
	w := keeperLog{path: path, limit: 8}
	for _, p := range []string{"first\n", "second\n", "third\n"} {
		if _, err := w.Write([]byte(p)); err != nil {
			t.Fatal(err)
		}
	}
	for file, want := range map[string]string{path: "third\n", path + ".1": "second\n"} {
		b, e := os.ReadFile(file)
		if e != nil || string(b) != want {
			t.Fatalf("%s = %q, %v", file, b, e)
		}
		fi, e := os.Stat(file)
		if e != nil || fi.Mode().Perm() != 0600 {
			t.Fatal("log permissions", e)
		}
	}
}
