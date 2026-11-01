package testutil

import (
	"path/filepath"
	"testing"
)

// CanonicalTempDir returns t.TempDir() with symlinks resolved. On macOS
// the temp root /var is a symlink to /private/var, and code that insists
// on canonical paths would otherwise reject the fixture.
func CanonicalTempDir(t testing.TB) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return dir
}
