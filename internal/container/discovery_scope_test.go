//go:build darwin || linux

package container

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/KeithCoreDumped/agentbox/internal/envstate"
	"github.com/KeithCoreDumped/agentbox/internal/homes"
)

// Install raw inspect output after fakeDocker's build-specific fixture setup,
// so negative cases retain their foreign or missing HOME volume labels.
func scopeDocker(t *testing.T, labels map[string]string, emptyPS bool) {
	t.Helper()
	fakeDocker(t, "#!/bin/sh\nexit 0\n")
	raw := `[{"Id":"same-container","Name":"/same-name","State":{"Status":"running"},"Config":{"Labels":LABELS},"HostConfig":{"Mounts":[{"Type":"volume","Source":"VOLUME","Target":"/home/test","VolumeOptions":{"Subpath":"SUBPATH"}}]}}]`
	b, _ := json.Marshal(labels)
	raw = strings.NewReplacer("LABELS", string(b), "VOLUME", homes.VolumeName, "SUBPATH", homes.HomeRel(strings.Repeat("a", 64))).Replace(raw)
	dir := filepath.Dir(dockerBin)
	os.WriteFile(filepath.Join(dir, "scope.json"), []byte(raw), 0600)
	ps := "echo same-container"
	if emptyPS {
		ps = ":"
	}
	script := "#!/bin/sh\ndir=" + dir + "\necho \"$*\" >> \"$dir/calls\"\ncase \"$1\" in\nps) " + ps + ";;\ninspect) cat \"$dir/scope.json\";;\nimage) if [ \"$2\" = ls ]; then echo same-image; else cat \"$dir/labels.json\"; fi;;\nesac\n"
	os.WriteFile(dockerBin, []byte(script), 0755)
	os.WriteFile(filepath.Join(dir, "labels.json"), b, 0600)
}

func TestDiscoveryScope(t *testing.T) {
	id := strings.Repeat("a", 64)
	for _, volume := range []string{homes.VolumeName, "agentbox-homes-v1-foreign", ""} {
		t.Run("volume="+volume, func(t *testing.T) {
			labels := map[string]string{LabelManaged: "true", LabelWorkspaceID: id, LabelSchema: SchemaV2, LabelGeneration: "1", LabelHomeVolume: volume, labelSnapshotMark: "true"}
			scopeDocker(t, labels, false)
			visible := !isolatedDiscovery || volume == homes.VolumeName
			for _, fn := range []func() ([]Info, error){List, func() ([]Info, error) { return ListWorkspace(id) }} {
				got, err := fn()
				if err != nil || (len(got) == 1) != visible {
					t.Fatalf("discovery=%v err=%v visible=%v", got, err, visible)
				}
			}
			c, err := inspectByNameOrID("same-container")
			if err != nil || (c != nil) != visible {
				t.Fatalf("direct inspect=%v err=%v", c, err)
			}
			ids, _, err := workspaceSnapshots(id)
			if err != nil || (len(ids) == 1) != visible {
				t.Fatalf("snapshots=%v err=%v", ids, err)
			}
			calls := readCalls(t)
			wantFilter := "label=" + LabelHomeVolume + "=" + homes.VolumeName
			if strings.Contains(calls, wantFilter) != isolatedDiscovery {
				t.Fatalf("scope filter mismatch: %s", calls)
			}
			// Even unlabelled external containers mounting the selected HOME prevent removal.
			refs, err := HomeReferrers(id)
			if err != nil || len(refs) != 1 {
				t.Fatalf("HOME referrers=%v err=%v", refs, err)
			}
			running, err := RunningHomeReferrers(id)
			if err != nil || len(running) != 1 {
				t.Fatalf("running HOME referrers=%v err=%v", running, err)
			}
		})
	}
}

func TestDiscoveryScopeStateIDFallback(t *testing.T) {
	id := strings.Repeat("a", 64)
	for _, volume := range []string{homes.VolumeName, "agentbox-homes-v1", ""} {
		t.Run("volume="+volume, func(t *testing.T) {
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			scopeDocker(t, map[string]string{LabelManaged: "true", LabelWorkspaceID: id, LabelSchema: SchemaV2, LabelGeneration: "1", LabelHomeVolume: volume}, true)
			if err := envstate.Save(id, &envstate.File{SchemaVersion: envstate.SchemaVersion, ContainerID: "same-container", ActiveGeneration: 1}); err != nil {
				t.Fatal(err)
			}
			c, err := Find(id)
			visible := !isolatedDiscovery || volume == homes.VolumeName
			if visible {
				if err != nil || c == nil {
					t.Fatalf("Find=%v err=%v", c, err)
				}
			} else if c != nil || !errors.Is(err, ErrActiveMissing) {
				t.Fatalf("foreign state pointer exposed: %v %v", c, err)
			}
		})
	}
}
