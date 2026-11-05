//go:build darwin || linux

package container

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/KeithCoreDumped/agentbox/internal/envstate"
	"github.com/KeithCoreDumped/agentbox/internal/paths"
	"github.com/KeithCoreDumped/agentbox/internal/workspace"
)

// A create that failed deterministically (ensure-user) leaves a journal
// that removal finishes: the half-created container and the state go.
// A create still holding the session lock is not raced.
func TestRemoveWorkspaceRemovesFailedCreate(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	fakeReaper(t)
	root := "/home/alice/src/demo-app"
	id := workspace.ID(root, "default")
	startEnsureUserDocker(t, id, root, 1)
	dir := filepath.Dir(dockerBin)
	// The cleanup of the failed create fails too, leaving the container.
	if err := os.WriteFile(filepath.Join(dir, "fail-rm"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := Ensure(root, "default", "img:tag", io.Discard); err == nil || !strings.Contains(err.Error(), "ensure-user") {
		t.Fatalf("Ensure error = %v", err)
	}
	os.Remove(filepath.Join(dir, "fail-rm"))
	st, _ := envstate.Load(id)
	if st == nil || st.Operation == nil || st.Operation.Kind != envstate.OpCreate || st.Operation.Status != envstate.StatusFailed {
		t.Fatalf("state %+v", st)
	}
	if infos, err := ListWorkspace(id); err != nil || len(infos) != 1 {
		t.Fatalf("half-created container = %v %v", infos, err)
	}

	unlock, err := LockSession(id)
	if err != nil {
		t.Fatal(err)
	}
	err = RemoveWorkspace(id, io.Discard, nil)
	unlock()
	if !errors.Is(err, ErrActiveExec) {
		t.Fatalf("RemoveWorkspace under a running create = %v", err)
	}
	if st, _ := envstate.Load(id); st == nil {
		t.Fatal("state removed while the create held the lock")
	}

	if err := RemoveWorkspace(id, io.Discard, nil); err != nil {
		t.Fatal(err)
	}
	if infos, err := ListWorkspace(id); err != nil || len(infos) != 0 {
		t.Fatalf("containers left: %v %v", infos, err)
	}
	if st, err := envstate.Load(id); err != nil || st != nil {
		t.Fatalf("state left: %+v %v", st, err)
	}
	for _, p := range []string{paths.MaintainLock(id), paths.ProvisionLock(id)} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Fatalf("lock file %s left: %v", p, err)
		}
	}
}

// Journals other than create still have to be finished first.
func TestRemoveWorkspaceRefusesOtherJournals(t *testing.T) {
	for _, op := range []envstate.Operation{
		{Kind: envstate.OpUpgrade, Status: envstate.StatusFailed, Phase: envstate.PhaseMigrating},
		{Kind: envstate.OpReplace, Command: "reset", Status: envstate.StatusFailed, Phase: envstate.PhaseRestoring},
		{Kind: envstate.OpRebuild, Status: envstate.StatusInProgress},
	} {
		t.Run(op.Kind, func(t *testing.T) {
			_, id, c := unifiedFixture(t)
			st, _ := envstate.Load(id)
			st.Operation = &op
			if err := envstate.Save(id, st); err != nil {
				t.Fatal(err)
			}
			if err := RemoveWorkspace(id, io.Discard, nil); !errors.Is(err, ErrPendingOperation) {
				t.Fatalf("RemoveWorkspace = %v", err)
			}
			if st, _ := envstate.Load(id); st == nil || st.Operation == nil {
				t.Fatal("journal removed")
			}
			calls, _ := os.ReadFile(filepath.Join(filepath.Dir(dockerBin), "calls"))
			if strings.Contains(string(calls), "rm -f "+c.ID) {
				t.Fatalf("container removed despite the journal:\n%s", calls)
			}
		})
	}
}
