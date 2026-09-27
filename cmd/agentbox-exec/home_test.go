//go:build darwin || linux

package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/KeithCoreDumped/agentbox/internal/homes"
	"github.com/KeithCoreDumped/agentbox/internal/workspace"
)

func TestHomeEnsureAndList(t *testing.T) {
	root := t.TempDir()
	id := workspace.ID("/ws", "default")
	if code := homeMain([]string{"--home-ensure", root, id, "/ws", "default", homes.LayoutVersion}); code != 0 {
		t.Fatalf("ensure exit %d", code)
	}
	ents, err := homes.ListEntries(root)
	if err != nil {
		t.Fatal(err)
	}
	if len(ents) != 1 || ents[0].ID != id || !ents[0].Home {
		t.Fatalf("list = %+v", ents)
	}
}

func TestHomeEnsureMismatchLeavesData(t *testing.T) {
	root := t.TempDir()
	id := workspace.ID("/ws", "default")
	if code := homeMain([]string{"--home-ensure", root, id, "/ws", "default", homes.LayoutVersion}); code != 0 {
		t.Fatalf("first ensure %d", code)
	}
	marker := filepath.Join(root, filepath.FromSlash(homes.HomeRel(id)), "keep")
	if err := os.WriteFile(marker, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if code := homeMain([]string{"--home-ensure", root, id, "/other", "default", homes.LayoutVersion}); code == 0 {
		t.Fatal("mismatch must fail")
	}
	if b, err := os.ReadFile(marker); err != nil || string(b) != "x" {
		t.Fatalf("data changed: %v %q", err, b)
	}
}
