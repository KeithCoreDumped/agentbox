package workspace

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestCanonicalizeResolvesSymlinks(t *testing.T) {
	tmp := t.TempDir()
	real := filepath.Join(tmp, "real")
	if err := os.MkdirAll(real, 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(tmp, "link")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	got, err := Canonicalize(filepath.Join(link, ".", "..", "link"))
	if err != nil {
		t.Fatal(err)
	}
	want, err := filepath.EvalSymlinks(real)
	if err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Fatalf("Canonicalize = %q, want %q", got, want)
	}
}

func TestCanonicalizeTilde(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil {
		t.Skip("no home")
	}
	got, err := Canonicalize("~")
	if err != nil {
		t.Fatal(err)
	}
	want, err := filepath.EvalSymlinks(home)
	if err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Fatalf("Canonicalize(~) = %q, want %q", got, want)
	}
}

func TestMatchManagedRoot(t *testing.T) {
	roots := []string{"/a/b", "/a/b/c"}
	if got := MatchManagedRoot("/a/b/c/d", roots); got != "/a/b/c" {
		t.Fatalf("longest prefix should win, got %q", got)
	}
	if got := MatchManagedRoot("/a/bc", roots); got != "" {
		t.Fatalf("path-boundary violation: %q", got)
	}
	if got := MatchManagedRoot("/a/b", roots); got != "/a/b" {
		t.Fatalf("exact match: %q", got)
	}
}

func TestCovers(t *testing.T) {
	for _, tc := range []struct {
		path, target string
		want         bool
	}{
		{"/", "/home/user", true},
		{"/home", "/home/user", true},
		{"/home/user", "/home/user", true},
		{"/home/user/src", "/home/user", false},
		{"/hom", "/home/user", false},
		{"/home/us", "/home/user", false},
	} {
		if got := Covers(tc.path, tc.target); got != tc.want {
			t.Errorf("Covers(%q, %q) = %t, want %t", tc.path, tc.target, got, tc.want)
		}
	}
}

func TestManagedRootsMissingFile(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	roots, err := ManagedRoots()
	if err != nil || roots != nil {
		t.Fatalf("missing file: roots=%v err=%v", roots, err)
	}
}

func TestManagedRootsReadsFile(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("XDG_STATE_HOME", tmp)
	dir := filepath.Join(tmp, "agentbox")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	data, _ := json.Marshal(map[string]any{
		"schemaVersion": 1,
		"workspaces": map[string]any{
			"/Users/alice/src/demo-app": map[string]string{"profile": "default", "managedAt": "2026-09-21T16:00:00+08:00"},
		},
	})
	if err := os.WriteFile(filepath.Join(dir, "workspaces.json"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	roots, err := ManagedRoots()
	if err != nil {
		t.Fatal(err)
	}
	if len(roots) != 1 || roots[0] != "/Users/alice/src/demo-app" {
		t.Fatalf("roots = %v", roots)
	}
}
