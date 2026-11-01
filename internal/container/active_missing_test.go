//go:build darwin || linux

package container

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/KeithCoreDumped/agentbox/internal/envstate"
)

// removeExternally deletes a stub container the way `docker rm` outside
// Agentbox would, leaving environment state untouched.
func removeExternally(t *testing.T, cid string) {
	t.Helper()
	dir := filepath.Dir(dockerBin)
	if err := os.Remove(filepath.Join(dir, "json", cid)); err != nil {
		t.Fatal(err)
	}
	ps, _ := os.ReadFile(filepath.Join(dir, "ps"))
	var keep []string
	for _, line := range strings.Split(strings.TrimSpace(string(ps)), "\n") {
		if line != "" && line != cid {
			keep = append(keep, line)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "ps"), []byte(strings.Join(keep, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestFindReportsActiveMissing(t *testing.T) {
	_, id, c := unifiedFixture(t)
	removeExternally(t, c.ID)
	_, err := Find(id)
	if !errors.Is(err, ErrActiveMissing) || !strings.Contains(err.Error(), "agentbox reset") || !strings.Contains(err.Error(), "was removed outside Agentbox; its writable-layer changes are lost") {
		t.Fatalf("Find = %v", err)
	}
	if err := CheckWritable(id); err != nil {
		t.Fatalf("CheckWritable blocked by missing container: %v", err)
	}
}

// A daemon failure is not a missing container.
func TestFindDaemonErrorIsNotActiveMissing(t *testing.T) {
	_, id, _ := unifiedFixture(t)
	fakeDocker(t, "#!/bin/sh\necho 'Cannot connect to the Docker daemon' >&2\nexit 1\n")
	if _, err := Find(id); err == nil || errors.Is(err, ErrActiveMissing) {
		t.Fatalf("Find = %v", err)
	}
}

func TestRemoveActiveClearsStateWhenContainerMissing(t *testing.T) {
	root, id, c := unifiedFixture(t)
	removeExternally(t, c.ID)
	var out bytes.Buffer
	if err := RemoveActive(root, "default", &out); err != nil {
		t.Fatal(err)
	}
	if st, err := envstate.Load(id); err != nil || st != nil {
		t.Fatalf("state not cleared: %+v %v", st, err)
	}
	if _, err := os.Stat(c.RunDir()); !os.IsNotExist(err) {
		t.Fatalf("run dir kept: %v", err)
	}
	if err := RemoveHome("img:tag", id); err != nil {
		t.Fatalf("home rm blocked: %v", err)
	}
}

func TestRemoveHomeNotBlockedByMissingActive(t *testing.T) {
	_, id, c := unifiedFixture(t)
	removeExternally(t, c.ID)
	if err := RemoveHome("img:tag", id); err != nil {
		t.Fatalf("home rm blocked: %v", err)
	}
}

func TestRemoveActiveMissingRefusesPendingOperation(t *testing.T) {
	root, id, c := unifiedFixture(t)
	st, _ := envstate.Load(id)
	st.Operation = &envstate.Operation{Kind: envstate.OpReplace, Command: "grant apply", Status: envstate.StatusFailed, Phase: envstate.PhaseCreating}
	if err := envstate.Save(id, st); err != nil {
		t.Fatal(err)
	}
	removeExternally(t, c.ID)
	if err := RemoveActive(root, "default", io.Discard); err == nil {
		t.Fatal("removed state with a pending operation")
	}
	if st, _ := envstate.Load(id); st == nil {
		t.Fatal("state cleared")
	}
}

// A container removed outside Agentbox is recreated by reset without a
// confirmation: there is nothing left to lose.
func TestResetRecreatesMissingContainerWithoutConfirmation(t *testing.T) {
	root, id, c := unifiedFixture(t)
	removeExternally(t, c.ID)
	a := Evaluate(root, "default", "img:tag")
	if !a.Blocked || a.Unknown != "container is missing" || !strings.Contains(a.Messages(), "agentbox reset") {
		t.Fatalf("assessment %+v", a)
	}
	got, err := Reset(root, "default", "img:tag", Options{}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if got.ID == c.ID || got.Name != c.Name {
		t.Fatalf("reset = %+v", got)
	}
	st, _ := envstate.Load(id)
	if st == nil || st.ContainerID != got.ID || len(st.Generations) != 1 || st.Operation != nil {
		t.Fatalf("state %+v", st)
	}
	if _, err := os.Stat(c.RunDir()); !os.IsNotExist(err) {
		t.Fatalf("old run dir kept: %v", err)
	}
}
