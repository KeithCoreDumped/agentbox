//go:build darwin || linux

package container

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/KeithCoreDumped/agentbox/internal/envstate"
	"github.com/KeithCoreDumped/agentbox/internal/paths"
	"github.com/KeithCoreDumped/agentbox/internal/workspace"
)

// fakeSnapshots makes the stub list snapshot images with per-image labels.
func fakeSnapshots(t *testing.T, id string, images map[string]string) {
	t.Helper()
	dir := filepath.Dir(dockerBin)
	if err := os.MkdirAll(filepath.Join(dir, "image-labels"), 0o755); err != nil {
		t.Fatal(err)
	}
	var list []string
	for snap, extra := range images {
		list = append(list, snap)
		labels := `{"io.agentbox.snapshot":"true","agentbox.managed":"true","agentbox.workspace-id":"` + id + `"` + extra + `}`
		if err := os.WriteFile(filepath.Join(dir, "image-labels", snap), []byte(labels), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "image-ls"), []byte(strings.Join(list, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

func findingsText(a Assessment) string {
	var ss []string
	for _, f := range a.Findings {
		ss = append(ss, f.Message)
	}
	return strings.Join(ss, "\n")
}

// Docker 29 hides untagged images unless --all is passed, so a snapshot
// left by a crash during commit was invisible to status and prune.
func TestOrphanSnapshotFromInterruptedCommitIsReportedAndPruned(t *testing.T) {
	root, id, _ := unifiedFixture(t)
	if _, err := Recreate(root, "default", "img:tag", io.Discard); err != nil {
		t.Fatal(err)
	}
	fakeSnapshots(t, id, map[string]string{
		"sha256:snapshot1": `,"agentbox.generation":"1"`,
		"sha256:orphan":    `,"agentbox.generation":"1"`,
	})
	a := Evaluate(root, "default", "img:tag")
	if a.Snapshots != 1 || !strings.Contains(findingsText(a), "reclaimable: 1 generations, 1 snapshots") {
		t.Fatalf("orphan not reported: snapshots=%d\n%s", a.Snapshots, findingsText(a))
	}
	var out bytes.Buffer
	if err := Prune(root, "default", 0, 0, &out); err != nil {
		t.Fatal(err)
	}
	calls, _ := os.ReadFile(filepath.Join(filepath.Dir(dockerBin), "calls"))
	if !strings.Contains(string(calls), "image rm sha256:orphan") || strings.Contains(string(calls), "image rm sha256:snapshot1") {
		t.Fatalf("prune removed the wrong snapshots:\n%s\n%s", out.String(), calls)
	}
}

// An unreadable state file keeps the snapshot, and status says so.
func TestUndeterminedSnapshotsAreReported(t *testing.T) {
	root, id, _ := unifiedFixture(t)
	fakeSnapshots(t, id, map[string]string{"sha256:orphan": ""})
	if err := os.WriteFile(paths.EnvStateFile("other"), []byte(`{"schemaVersion":99}`), 0o600); err != nil {
		t.Fatal(err)
	}
	a := Evaluate(root, "default", "img:tag")
	text := findingsText(a)
	if a.Snapshots != 0 || !strings.Contains(text, "1 snapshots cannot be classified and are kept") || !strings.Contains(text, "other.json") {
		t.Fatalf("undetermined snapshot not reported: snapshots=%d\n%s", a.Snapshots, text)
	}
	var out bytes.Buffer
	if err := Prune(root, "default", 0, 0, &out); err != nil {
		t.Fatal(err)
	}
	calls, _ := os.ReadFile(filepath.Join(filepath.Dir(dockerBin), "calls"))
	if strings.Contains(string(calls), "image rm sha256:orphan") || !strings.Contains(out.String(), "cannot be classified") {
		t.Fatalf("undetermined snapshot pruned or not reported:\n%s", out.String())
	}
}

// The token is saved before docker commit and labels the image.
func TestRecreateSavesSnapshotTokenBeforeCommit(t *testing.T) {
	root, id, _ := unifiedFixture(t)
	dir := filepath.Dir(dockerBin)
	if err := os.WriteFile(filepath.Join(dir, "fail-commit"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Recreate(root, "default", "img:tag", io.Discard); err == nil {
		t.Fatal("recreate succeeded with failing commit")
	}
	st, _ := envstate.Load(id)
	if st.Operation == nil || st.Operation.SnapshotToken == "" || st.Operation.SnapshotImageID != "" {
		t.Fatalf("token not persisted: %+v", st.Operation)
	}
	calls, _ := os.ReadFile(filepath.Join(dir, "calls"))
	if !strings.Contains(string(calls), "--change LABEL io.agentbox.operation="+st.Operation.SnapshotToken+" ") {
		t.Fatalf("commit not labelled with the token:\n%s", calls)
	}
}

// Resume adopts only the image carrying the operation token and does not
// commit again; an older snapshot of the same generation is ignored.
func TestRecreateResumeAdoptsTokenSnapshot(t *testing.T) {
	root, id, old := unifiedFixture(t)
	st, _ := envstate.Load(id)
	gen := st.AllocateGeneration()
	st.Operation = &envstate.Operation{
		Kind: envstate.OpRecreate, Status: envstate.StatusInProgress, Phase: envstate.PhaseCommit,
		TargetImage: "img:tag", SourceGeneration: 1, CandidateGeneration: gen,
		CandidateName: workspace.GenerationName(root, "default", gen),
		SourceEpoch:   st.CompatEpoch, TargetEpoch: st.CompatEpoch, SnapshotToken: "tok1",
	}
	if err := envstate.Save(id, st); err != nil {
		t.Fatal(err)
	}
	if err := Stop(old.ID); err != nil {
		t.Fatal(err)
	}
	fakeSnapshots(t, id, map[string]string{
		"sha256:stale":   `,"agentbox.generation":"1"`,
		"sha256:adopted": `,"agentbox.generation":"1","io.agentbox.operation":"tok1"`,
	})
	dir := filepath.Dir(dockerBin)
	os.WriteFile(filepath.Join(dir, "calls"), nil, 0o600)
	c, err := Recreate(root, "default", "img:tag", io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	calls, _ := os.ReadFile(filepath.Join(dir, "calls"))
	if strings.Contains(string(calls), "commit ") {
		t.Fatalf("resume committed again:\n%s", calls)
	}
	st, _ = envstate.Load(id)
	g, _ := st.Active()
	if st.ActiveGeneration != gen || g.SnapshotImageID != "sha256:adopted" || c.SnapshotImage() != "sha256:adopted" {
		t.Fatalf("adopted wrong snapshot: active=%d %+v", st.ActiveGeneration, g)
	}
}

// Schema 2 files are read without migration and written as schema 3.
func TestSchema2StateIsReadAndRewritten(t *testing.T) {
	_, id, _ := unifiedFixture(t)
	path := paths.EnvStateFile(id)
	data, _ := os.ReadFile(path)
	data = bytes.Replace(data, []byte(`"schemaVersion": 3`), []byte(`"schemaVersion": 2`), 1)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	st, err := envstate.Load(id)
	if err != nil || st.SchemaVersion != 2 {
		t.Fatalf("schema 2 not readable: %+v %v", st, err)
	}
	if err := envstate.Migrate(id); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path + ".schema1.backup"); err == nil {
		t.Fatal("schema 2 needs no migration backup")
	}
	if err := envstate.Save(id, st); err != nil {
		t.Fatal(err)
	}
	if st, _ = envstate.Load(id); st.SchemaVersion != envstate.SchemaVersion {
		t.Fatalf("schema = %d", st.SchemaVersion)
	}
}
