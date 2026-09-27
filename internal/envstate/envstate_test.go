package envstate

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/KeithCoreDumped/agentbox/internal/paths"
)

func TestSaveLoadRoundTrip(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	f := &File{
		CompatEpoch:      3,
		Revision:         18,
		ContainerID:      "cid",
		BaseImage:        "img:tag",
		BaseImageDigest:  "sha256:abc",
		ActiveGeneration: 7,
	}
	f.PutGeneration(7, Generation{ContainerID: "cid", Name: "ws-g7", RunDir: "/run/ws-g7", CompatEpoch: 3, Revision: 18})
	if err := Save("id1", f); err != nil {
		t.Fatal(err)
	}
	got, err := Load("id1")
	if err != nil {
		t.Fatal(err)
	}
	if got.ActiveGeneration != 7 || got.ContainerID != "cid" || got.Revision != 18 {
		t.Fatalf("got %+v", got)
	}
	g, ok := got.Active()
	if !ok || g.Name != "ws-g7" {
		t.Fatalf("active = %+v, %v", g, ok)
	}
	if got.NextGeneration() != 8 {
		t.Fatalf("next = %d", got.NextGeneration())
	}
}

func TestLoadMissingIsNil(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	got, err := Load("missing")
	if err != nil || got != nil {
		t.Fatalf("Load = %v, %v", got, err)
	}
}

func TestLoadRejectsOldSchema(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	path := paths.EnvStateFile("old")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(`{"schemaVersion":0,"container":"x"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := Load("old")
	var old *OldFormatError
	if !errors.As(err, &old) {
		t.Fatalf("err = %v", err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatal("old state file must not be deleted")
	}
}

func TestLoadRejectsUnparseable(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	path := paths.EnvStateFile("bad")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("not-json"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := Load("bad")
	var old *OldFormatError
	if !errors.As(err, &old) {
		t.Fatalf("err = %v", err)
	}
}

func TestNextGenerationNeverReuses(t *testing.T) {
	f := &File{ActiveGeneration: 2, Generations: map[string]Generation{"2": {}, "5": {}}}
	f.Operation = &Operation{CandidateGeneration: 6}
	if f.NextGeneration() != 7 {
		t.Fatalf("next = %d", f.NextGeneration())
	}
}

func TestAllocateGenerationWatermarkSurvivesClearedOperation(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	f := &File{ActiveGeneration: 2, Generations: map[string]Generation{"2": {}}}
	n := f.AllocateGeneration()
	if n != 3 {
		t.Fatalf("first alloc = %d", n)
	}
	f.Operation = &Operation{Kind: OpRecreate, CandidateGeneration: n, Status: StatusFailed}
	if err := Save("ws", f); err != nil {
		t.Fatal(err)
	}
	got, err := Load("ws")
	if err != nil {
		t.Fatal(err)
	}
	got.Operation = nil
	if err := Save("ws", got); err != nil {
		t.Fatal(err)
	}
	got, err = Load("ws")
	if err != nil {
		t.Fatal(err)
	}
	n2 := got.AllocateGeneration()
	if n2 != 4 {
		t.Fatalf("after clearing operation, alloc = %d, want 4 (not reused)", n2)
	}
}

func TestSetAppliedWritesGenerationRevision(t *testing.T) {
	f := &File{ActiveGeneration: 7, CompatEpoch: 1, Revision: 1}
	f.PutGeneration(7, Generation{ContainerID: "c", CompatEpoch: 1, Revision: 1, CreatedAt: "t0"})
	f.SetApplied(1, 2)
	if f.Revision != 2 {
		t.Fatalf("file revision = %d", f.Revision)
	}
	g, ok := f.Generation(7)
	if !ok || g.Revision != 2 || g.CreatedAt != "t0" {
		t.Fatalf("generation = %+v ok=%v", g, ok)
	}
}

func TestBlocksSessions(t *testing.T) {
	if (&File{}).BlocksSessions() {
		t.Fatal("empty should not block")
	}
	f := &File{Operation: &Operation{Status: StatusFailed, Kind: OpUpgrade}}
	if !f.BlocksSessions() {
		t.Fatal("failed upgrade must block")
	}
}

func TestJSONFieldNames(t *testing.T) {
	f := File{SchemaVersion: 1, CompatEpoch: 1, Revision: 2, ContainerID: "c", ActiveGeneration: 1}
	data, _ := json.Marshal(f)
	s := string(data)
	for _, want := range []string{`"schemaVersion"`, `"compatEpoch"`, `"containerId"`, `"activeGeneration"`} {
		if !strings.Contains(s, want) {
			t.Errorf("json missing %s: %s", want, data)
		}
	}
}
