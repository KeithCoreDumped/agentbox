//go:build darwin || linux

package container

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/KeithCoreDumped/agentbox/internal/envstate"
)

// setRootFS makes the stub report image's layers.
func setRootFS(t *testing.T, image string, layers ...string) {
	t.Helper()
	dir := filepath.Join(filepath.Dir(dockerBin), "rootfs")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	data, _ := json.Marshal(layers)
	if err := os.WriteFile(filepath.Join(dir, image), data, 0o644); err != nil {
		t.Fatal(err)
	}
}

// setParent makes the stub report image's classic-store parent.
func setParent(t *testing.T, image, parent string) {
	t.Helper()
	dir := filepath.Join(filepath.Dir(dockerBin), "parent")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, image), []byte(parent+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

// A commit within the layer limit is used directly: tagged, labelled with
// the base-layer count, and not removed as an intermediate image.
func TestApplyGrantUsesCommitDirectly(t *testing.T) {
	root, id, old := unifiedFixture(t)
	setRootFS(t, "sha256:snapshot1", "sha256:l1", "sha256:l2")
	writeGrantFile(t, root, mountGrant(canonicalTempDir(t)))
	clearCalls(t)
	var out bytes.Buffer
	res, err := ApplyGrant(root, "default", "img:tag", Options{Yes: true}, &out)
	if err != nil {
		t.Fatal(err)
	}
	c := res.Container
	if c.SnapshotImage() != "sha256:snapshot1" || c.Image != "sha256:snapshot1" {
		t.Fatalf("new container %s snapshot %s", c.Image, c.SnapshotImage())
	}
	calls := readCalls(t)
	for _, want := range []string{
		"--change LABEL io.agentbox.base-layers=1 --change LABEL io.agentbox.flattened= " + old.ID,
		"tag sha256:snapshot1 " + SnapshotTag(id),
	} {
		if !strings.Contains(calls, want) {
			t.Fatalf("calls lack %q:\n%s", want, calls)
		}
	}
	if strings.Contains(calls, "flatten ") || strings.Contains(calls, "image rm --no-prune sha256:snapshot1") {
		t.Fatalf("commit flattened or removed:\n%s", calls)
	}
	if !strings.Contains(out.String(), "container changes saved (base img:tag + 1 layer)") {
		t.Fatalf("output:\n%s", out.String())
	}
}

// Layer counting: the commit is flattened once it has more than
// maxSnapshotLayers layers above the base.
func TestSnapshotLayerThreshold(t *testing.T) {
	for _, tc := range []struct {
		above   int
		flatten bool
	}{{1, false}, {maxSnapshotLayers, false}, {maxSnapshotLayers + 1, true}} {
		root, _, _ := unifiedFixture(t)
		layers := []string{"sha256:l1"}
		for i := 0; i < tc.above; i++ {
			layers = append(layers, "sha256:u"+string(rune('a'+i)))
		}
		setRootFS(t, "sha256:snapshot1", layers...)
		writeGrantFile(t, root, mountGrant(canonicalTempDir(t)))
		clearCalls(t)
		c, err := applyGrant(root)
		if err != nil {
			t.Fatal(err)
		}
		flattened := strings.Contains(readCalls(t), "flatten sha256:snapshot1 base=1")
		if flattened != tc.flatten || (c.SnapshotImage() == "sha256:snapshot1") == tc.flatten {
			t.Fatalf("%d layers: flattened %v, snapshot %s", tc.above, flattened, c.SnapshotImage())
		}
	}
}

// Resuming each journal state of the save step never commits again.
func TestSaveStepResumes(t *testing.T) {
	for _, tc := range []struct {
		name    string
		phase   string
		layers  int
		flatten bool
	}{
		{"committed, not flattened", envstate.PhaseCommit, 2, false},
		{"committed, flatten decided", envstate.PhaseFlatten, 2, true},
		{"committed, over the limit", envstate.PhaseCommit, maxSnapshotLayers + 1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, id, old := unifiedFixture(t)
			writeGrantFile(t, root, mountGrant(canonicalTempDir(t)))
			layers := []string{"sha256:l1"}
			for i := 0; i < tc.layers; i++ {
				layers = append(layers, "sha256:c"+string(rune('a'+i)))
			}
			setRootFS(t, "sha256:committed", layers...)
			fakeSnapshots(t, id, map[string]string{"sha256:committed": `,"io.agentbox.operation":"tok1","io.agentbox.base-layers":"1"`})
			st, _ := envstate.Load(id)
			if err := beginReplace(root, "default", id, *old, st, replaceSpec{kind: envstate.OpReplace, command: "grant apply", image: "sha256:deadbeef"}); err != nil {
				t.Fatal(err)
			}
			op := st.Operation
			op.SnapshotToken, op.CommitImageID, op.Phase = "tok1", "sha256:committed", tc.phase
			if err := envstate.Save(id, st); err != nil {
				t.Fatal(err)
			}
			clearCalls(t)
			c, err := applyGrant(root)
			if err != nil {
				t.Fatal(err)
			}
			calls := readCalls(t)
			if strings.Contains(calls, "commit ") {
				t.Fatalf("committed again:\n%s", calls)
			}
			flattened := strings.Contains(calls, "flatten sha256:committed")
			if flattened != tc.flatten {
				t.Fatalf("flattened = %v:\n%s", flattened, calls)
			}
			if !tc.flatten && c.SnapshotImage() != "sha256:committed" {
				t.Fatalf("snapshot %s", c.SnapshotImage())
			}
			if tc.flatten && !strings.Contains(calls, "image rm --no-prune sha256:committed") {
				t.Fatalf("intermediate commit kept:\n%s", calls)
			}
		})
	}
}

// The decision to flatten is journaled before flattening.
func TestFlattenDecisionJournaled(t *testing.T) {
	root, id, old := unifiedFixture(t)
	writeGrantFile(t, root, mountGrant(canonicalTempDir(t)))
	st, _ := envstate.Load(id)
	if err := beginReplace(root, "default", id, *old, st, replaceSpec{kind: envstate.OpReplace, command: "grant apply", image: "sha256:deadbeef"}); err != nil {
		t.Fatal(err)
	}
	var phase string
	prev := flattenImage
	flattenImage = func(string, []string, string, map[string]string, snapshotTransfer) (string, error) {
		saved, _ := envstate.Load(id)
		phase = saved.Operation.Phase
		return "", errors.New("killed")
	}
	t.Cleanup(func() { flattenImage = prev })
	if _, err := saveContainerChanges(context.Background(), id, st, *old, io.Discard); err == nil {
		t.Fatal("injected failure ignored")
	}
	if phase != envstate.PhaseFlatten {
		t.Fatalf("phase during flatten %q", phase)
	}
}

// Pruning keeps the ancestors of a snapshot in use in the classic store,
// where they cannot be removed; the containerd store records no parent and
// the older snapshot goes. After a flatten nothing references the chain.
func TestPruneSnapshotChains(t *testing.T) {
	for _, tc := range []struct {
		name    string
		classic bool
		inUse   string
		removed []string
		kept    []string
	}{
		{"classic chain in use", true, "sha256:c2", nil, []string{"sha256:f1", "sha256:c1", "sha256:c2"}},
		{"containerd chain in use", false, "sha256:c2", []string{"sha256:f1", "sha256:c1"}, []string{"sha256:c2"}},
		{"classic chain after flatten", true, "sha256:f2", []string{"sha256:f1", "sha256:c1", "sha256:c2"}, []string{"sha256:f2"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, id, c := unifiedFixture(t)
			fakeSnapshots(t, id, map[string]string{"sha256:f1": "", "sha256:c1": "", "sha256:c2": "", "sha256:f2": ""})
			if tc.classic {
				setParent(t, "sha256:c1", "sha256:f1")
				setParent(t, "sha256:c2", "sha256:c1")
				setParent(t, "sha256:f1", "sha256:deadbeef")
			}
			// The workspace's container uses tc.inUse.
			path := filepath.Join(filepath.Dir(dockerBin), "json", c.ID)
			data, _ := os.ReadFile(path)
			var doc []map[string]any
			if err := json.Unmarshal(data, &doc); err != nil {
				t.Fatal(err)
			}
			doc[0]["Image"] = tc.inUse
			data, _ = json.Marshal(doc)
			os.WriteFile(path, data, 0o644)
			clearCalls(t)
			var out bytes.Buffer
			pruneWorkspaceSnapshots(id, &out)
			calls := readCalls(t)
			for _, img := range tc.removed {
				if !strings.Contains(calls, "image rm --no-prune "+img) {
					t.Errorf("%s not removed:\n%s", img, calls)
				}
			}
			for _, img := range tc.kept {
				if strings.Contains(calls, "image rm --no-prune "+img) {
					t.Errorf("%s removed:\n%s", img, calls)
				}
			}
			if strings.Contains(out.String(), "warning") {
				t.Fatalf("warnings: %s", out.String())
			}
		})
	}
}

// The confirmation shows the snapshot's layers and plans host space only
// for a flatten.
func TestMeasureReplacementSnapshotLayers(t *testing.T) {
	for _, tc := range []struct {
		layers  int
		flatten bool
	}{{2, false}, {maxSnapshotLayers, true}} {
		fakeDocker(t, `#!/bin/sh
case "$*" in
  "container inspect --size"*) echo 5000000 ;;
  *"{{json .Config.Labels}}"*) echo '{}' ;;
  *"{{json .RootFS.Layers}}"*) if [ "$5" = sha256:base ]; then echo '["b"]'; else cat "$(dirname "$0")/layers"; fi ;;
  "image history"*) printf '300\n200\n100\n50\n0\n' ;;
  *"{{.Size}}"*) echo 1000 ;;
esac
case "$1" in exec) echo "0 /tmp" ;; esac
`)
		layers := []string{"b"}
		for i := 0; i < tc.layers; i++ {
			layers = append(layers, "s"+string(rune('a'+i)))
		}
		data, _ := json.Marshal(layers)
		os.WriteFile(filepath.Join(filepath.Dir(dockerBin), "layers"), data, 0o644)
		t.Setenv("XDG_STATE_HOME", t.TempDir())
		c := Info{ID: "cid1", Name: "n", State: "running", ImageID: "sha256:snap", Labels: map[string]string{LabelSnapshot: "sha256:snap"}}
		e, err := measureReplacement(c, "sha256:base", false)
		if err != nil {
			t.Fatal(err)
		}
		wantSize := int64(0)
		for i, n := range []int64{300, 200, 100, 50} {
			if i < tc.layers {
				wantSize += n
			}
		}
		if e.SnapshotLayers != tc.layers || e.Snapshot != wantSize || e.Flatten != tc.flatten {
			t.Fatalf("estimate %+v", e)
		}
		if space := int64(64 << 20); tc.flatten && e.Space != space+3*(e.Other+e.Snapshot) || !tc.flatten && e.Space != space {
			t.Fatalf("space %d", e.Space)
		}
		item := e.Items()[2]
		if !strings.Contains(item, "existing snapshot") || !strings.Contains(item, plural(tc.layers, "layer", "layers")) || strings.Contains(item, "re-read") != tc.flatten {
			t.Fatalf("item %q", item)
		}
	}
}
