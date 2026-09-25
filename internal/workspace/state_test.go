//go:build darwin || linux

package workspace

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/KeithCoreDumped/agentbox/internal/paths"
)

func TestManageUnmanageRoundtrip(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())

	created, err := Manage("/Users/alice/src/demo-app", DefaultProfile)
	if err != nil || !created {
		t.Fatalf("Manage = %v, %v; want true, nil", created, err)
	}
	again, err := Manage("/Users/alice/src/demo-app", DefaultProfile)
	if err != nil || again {
		t.Fatalf("re-Manage = %v, %v; want false, nil (idempotent)", again, err)
	}

	entries, err := Entries()
	if err != nil {
		t.Fatal(err)
	}
	e, ok := entries["/Users/alice/src/demo-app"]
	if !ok {
		t.Fatalf("entry missing: %v", entries)
	}
	if e.Profile != "default" || e.ManagedAt == "" {
		t.Fatalf("entry = %+v, want profile + timestamp", e)
	}

	removed, err := Unmanage("/Users/alice/src/demo-app")
	if err != nil || !removed {
		t.Fatalf("Unmanage = %v, %v; want true, nil", removed, err)
	}
	again, err = Unmanage("/Users/alice/src/demo-app")
	if err != nil || again {
		t.Fatalf("re-Unmanage = %v, %v; want false, nil", again, err)
	}

	// The registry file must still be valid JSON after the last delete.
	data, err := os.ReadFile(paths.WorkspacesFile())
	if err != nil {
		t.Fatal(err)
	}
	var s storeFile
	if err := json.Unmarshal(data, &s); err != nil {
		t.Fatal(err)
	}
	if len(s.Workspaces) != 0 || s.SchemaVersion != storeSchemaVersion {
		t.Fatalf("store = %+v", s)
	}
}

func TestManageNFCNormalizesKey(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())

	// é as e + U+0301 (NFD) must land on the same key as U+00E9 (NFC).
	if _, err := Manage("/Users/alice/café", "default"); err != nil {
		t.Fatal(err)
	}
	if _, err := Manage("/Users/alice/café", "default"); err != nil {
		t.Fatal(err)
	}
	roots, err := ManagedRoots()
	if err != nil {
		t.Fatal(err)
	}
	if len(roots) != 1 {
		t.Fatalf("roots = %v, want exactly one entry", roots)
	}
}

func TestManageLeavesNoTempFiles(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("XDG_STATE_HOME", tmp)
	if _, err := Manage("/x", "default"); err != nil {
		t.Fatal(err)
	}
	matches, err := filepath.Glob(filepath.Join(paths.StateDir(), ".workspaces.json.*.tmp"))
	if err != nil || len(matches) != 0 {
		t.Fatalf("leftover temp files: %v (err %v)", matches, err)
	}
}
