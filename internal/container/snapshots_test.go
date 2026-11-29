//go:build darwin || linux

package container

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/KeithCoreDumped/agentbox/internal/envstate"
	"github.com/KeithCoreDumped/agentbox/internal/flatten"
	"github.com/KeithCoreDumped/agentbox/internal/homes"
	"github.com/KeithCoreDumped/agentbox/internal/paths"
)

func TestTmpRecoveryWaitsForInterruptedCommit(t *testing.T) {
	fakeDocker(t, `#!/bin/sh
state=running
if [ ! -f "$0.inspected" ]; then
    touch "$0.inspected"
    state=paused
fi
printf '[{"Id":"source","State":{"Status":"%s"},"Config":{"Labels":{"agentbox.home-volume":"%s"}}}]\n' "$state" "$ABX_TEST_HOME_VOLUME"
`)
	t.Setenv("ABX_TEST_HOME_VOLUME", homes.VolumeName)
	var progress bytes.Buffer
	current, err := inspectTmpRestoreSource(context.Background(), "source", true, &progress)
	if err != nil || current == nil || !current.Running() {
		t.Fatalf("source after interrupted commit = %+v, %v", current, err)
	}
	if !strings.Contains(progress.String(), "waiting for Docker to finish") {
		t.Fatalf("missing progress while source was paused: %q", progress.String())
	}
	if err := os.Remove(dockerBin + ".inspected"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := inspectTmpRestoreSource(ctx, "source", true, io.Discard); err != context.Canceled {
		t.Fatalf("canceling the wait = %v", err)
	}
}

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
		labels := `{"agentbox.home-volume":"` + homes.VolumeName + `","io.agentbox.snapshot":"true","agentbox.managed":"true","agentbox.workspace-id":"` + id + `"` + extra + `}`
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

// The token is saved before docker commit and labels the image.
func TestApplyGrantSavesSnapshotTokenBeforeCommit(t *testing.T) {
	root, id, _ := unifiedFixture(t)
	writeGrantFile(t, root, mountGrant(canonicalTempDir(t)))
	dir := filepath.Dir(dockerBin)
	if err := os.WriteFile(filepath.Join(dir, "fail-commit"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := applyGrant(root); err == nil {
		t.Fatal("grant apply succeeded with failing commit")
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

// Resume adopts only the commit image carrying the operation token and
// does not commit again; an older snapshot is ignored. A flattened image
// carrying the token is adopted without flattening again.
func TestApplyGrantResumeAdoptsTokenImages(t *testing.T) {
	for _, tc := range []struct {
		name      string
		labels    string
		flattened bool
	}{
		{"commit", `,"io.agentbox.operation":"tok1"`, false},
		{"commit inherits previous flatten", `,"io.agentbox.operation":"tok1","io.agentbox.flattened":"tok0"`, false},
		{"flattened", `,"io.agentbox.flattened":"tok1"`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, id, old := unifiedFixture(t)
			writeGrantFile(t, root, mountGrant(canonicalTempDir(t)))
			st, _ := envstate.Load(id)
			if err := beginReplace(root, "default", id, *old, st, replaceSpec{kind: envstate.OpReplace, command: "grant apply", image: "sha256:deadbeef"}); err != nil {
				t.Fatal(err)
			}
			st.Operation.SnapshotToken = "tok1"
			st.Operation.Status = envstate.StatusFailed
			if err := envstate.Save(id, st); err != nil {
				t.Fatal(err)
			}
			fakeSnapshots(t, id, map[string]string{
				"sha256:stale":   `,"io.agentbox.operation":"tok0"`,
				"sha256:adopted": tc.labels,
			})
			clearCalls(t)
			c, err := applyGrant(root)
			if err != nil {
				t.Fatal(err)
			}
			calls := readCalls(t)
			if strings.Contains(calls, "commit ") {
				t.Fatalf("resume committed again:\n%s", calls)
			}
			if got := strings.Contains(calls, "flatten sha256:adopted"); got == tc.flattened {
				t.Fatalf("flatten of adopted image = %v:\n%s", got, calls)
			}
			want := "sha256:adopted"
			if !tc.flattened {
				want = "sha256:flat1"
			}
			if c.SnapshotImage() != want {
				t.Fatalf("snapshot %s, want %s", c.SnapshotImage(), want)
			}
		})
	}
}

// Schema 2 files are read without migration and written as the current schema.
func TestSchema2StateIsReadAndRewritten(t *testing.T) {
	_, id, _ := unifiedFixture(t)
	path := paths.EnvStateFile(id)
	data, _ := os.ReadFile(path)
	data = bytes.Replace(data, []byte(fmt.Sprintf(`"schemaVersion": %d`, envstate.SchemaVersion)), []byte(`"schemaVersion": 2`), 1)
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

func TestMatchesFlattenedImage(t *testing.T) {
	r := flatten.Result{ImageID: "sha256:config", ManifestDigest: "sha256:manifest"}
	for _, tc := range []struct {
		id   string
		want bool
	}{{"sha256:config", true}, {"sha256:manifest", true}, {"sha256:other", false}, {"", false}} {
		if got := matchesFlattenedImage(tc.id, r); got != tc.want {
			t.Fatalf("%q: got %v", tc.id, got)
		}
	}
	if matchesFlattenedImage("", flatten.Result{}) {
		t.Fatal("empty IDs accepted")
	}
}
