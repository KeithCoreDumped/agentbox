package container

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/KeithCoreDumped/agentbox/internal/envstate"
)

// staleJournal records a pre-creation replacement as an earlier CLI wrote
// it: no /tmp token, pinned to an image with helper protocol 7, and a
// commit image carrying its snapshot token.
func staleJournal(t *testing.T, root, id string, old *Info, command, phase string) {
	t.Helper()
	st, _ := envstate.Load(id)
	if err := beginReplace(root, "default", id, *old, st, replaceSpec{kind: envstate.OpReplace, command: command, image: "sha256:old"}); err != nil {
		t.Fatal(err)
	}
	op := st.Operation
	op.TmpToken = ""
	op.SnapshotToken = "tok1"
	op.Phase = phase
	op.Status = envstate.StatusFailed
	if err := envstate.Save(id, st); err != nil {
		t.Fatal(err)
	}
	fakeSnapshots(t, id, map[string]string{"sha256:withtmp": `,"io.agentbox.operation":"tok1"`})
	dir := filepath.Dir(dockerBin)
	if err := os.WriteFile(filepath.Join(dir, "image-labels", "sha256:old"), []byte(`{"io.agentbox.helper-protocol":"7","io.agentbox.compat-epoch":"1"}`), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestApplyGrantDiscardsStaleJournal(t *testing.T) {
	root, id, old := unifiedFixture(t)
	writeGrantFile(t, root, mountGrant(canonicalTempDir(t)))
	staleJournal(t, root, id, old, "grant apply", envstate.PhaseCommit)
	plan, err := PlanApplyGrant(root, "default", "img:tag")
	if err != nil {
		t.Fatal(err)
	}
	if plan.staleJournal == nil || plan.Actions[0] != staleApplyAction || len(plan.Prompts) == 0 {
		t.Fatalf("plan %+v", plan)
	}
	if st, _ := envstate.Load(id); st.Operation == nil {
		t.Fatal("planning discarded the journal")
	}
	clearCalls(t)
	c, err := applyGrant(root)
	if err != nil {
		t.Fatal(err)
	}
	calls := readCalls(t)
	if !strings.Contains(calls, "image rm --no-prune sha256:withtmp") {
		t.Fatalf("stale commit image kept:\n%s", calls)
	}
	if !strings.Contains(calls, "commit ") {
		t.Fatalf("container changes not saved again:\n%s", calls)
	}
	if st, _ := envstate.Load(id); st.Operation != nil || c == nil || c.ID == old.ID {
		t.Fatalf("grant apply not completed: %+v %+v", st.Operation, c)
	}
}

func TestUpgradeDiscardsStaleJournal(t *testing.T) {
	root, id, old := unifiedFixture(t)
	staleJournal(t, root, id, old, "upgrade", envstate.PhaseCommit)
	plan, err := PlanUpgrade(root, "default", "img:tag")
	if err != nil {
		t.Fatal(err)
	}
	if plan.staleJournal == nil || plan.resumeOnly || !strings.Contains(strings.Join(plan.Actions, "\n"), "discard the unfinished upgrade") {
		t.Fatalf("plan %+v", plan)
	}
	clearCalls(t)
	if _, err := Upgrade(root, "default", "img:tag", Options{Yes: true}, io.Discard); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(readCalls(t), "image rm --no-prune sha256:withtmp") {
		t.Fatal("stale commit image kept")
	}
	if st, _ := envstate.Load(id); st.Operation != nil {
		t.Fatalf("journal kept: %+v", st.Operation)
	}
}

// A journal past creation cannot restart; it names the way out instead of
// asking to pull an image.
func TestUpgradeExplainsJournalWithOlderHelper(t *testing.T) {
	root, id, old := unifiedFixture(t)
	staleJournal(t, root, id, old, "upgrade", envstate.PhaseCreating)
	_, err := Upgrade(root, "default", "img:tag", Options{Yes: true}, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "finish it with that CLI version") || !strings.Contains(err.Error(), "helper protocol 7") {
		t.Fatalf("err = %v", err)
	}
	if st, _ := envstate.Load(id); st.Operation == nil {
		t.Fatal("journal dropped")
	}
}
