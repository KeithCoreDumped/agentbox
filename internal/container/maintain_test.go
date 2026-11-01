//go:build darwin || linux

package container

import (
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/KeithCoreDumped/agentbox/internal/envstate"
	"github.com/KeithCoreDumped/agentbox/internal/grants"
	"github.com/KeithCoreDumped/agentbox/internal/paths"
	"github.com/KeithCoreDumped/agentbox/internal/release"
	"github.com/KeithCoreDumped/agentbox/internal/workspace"
)

func TestUpgradeWritesGenerationRevision(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	fakeReaper(t)
	root := "/Users/alice/src/demo-app"
	id := workspace.ID(root, "default")
	startEnsureDocker(t, id, root)
	setImageVersion(t, 2)
	if _, _, err := Ensure(root, "default", testPublishedImage, io.Discard); err != nil {
		t.Fatal(err)
	}
	st, err := envstate.Load(id)
	if err != nil || st == nil {
		t.Fatal(err)
	}
	st.SetApplied(1, 1)
	if err := envstate.Save(id, st); err != nil {
		t.Fatal(err)
	}
	if err := cacheRelease(testPublishedImage, &release.Manifest{
		SchemaVersion: 1,
		CompatEpoch:   1,
		Revision:      2,
		Migrations: []release.Migration{{
			From: 1, To: 2, ID: "1to2",
			Steps: []release.Step{{ID: "x", Kind: "command", Apply: []string{"true"}}},
		}},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := Upgrade(root, "default", testPublishedImage, UpgradeOptions{}, io.Discard); err != nil {
		t.Fatal(err)
	}
	st, err = envstate.Load(id)
	if err != nil {
		t.Fatal(err)
	}
	if st.Revision != 2 || st.Operation != nil {
		t.Fatalf("state = %+v", st)
	}
	g, ok := st.Generation(st.ActiveGeneration)
	if !ok || g.Revision != 2 {
		t.Fatalf("generation = %+v ok=%v", g, ok)
	}
}

func TestUpgradeRetryUsesStoredManifest(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	fakeReaper(t)
	root := "/Users/alice/src/demo-app"
	id := workspace.ID(root, "default")
	startEnsureDocker(t, id, root)
	if _, _, err := Ensure(root, "default", "img:tag", io.Discard); err != nil {
		t.Fatal(err)
	}
	st, err := envstate.Load(id)
	if err != nil {
		t.Fatal(err)
	}
	st.SetApplied(1, 1)
	stored := &release.Manifest{
		SchemaVersion: 1,
		CompatEpoch:   1,
		Revision:      2,
		Migrations: []release.Migration{{
			From: 1, To: 2, ID: "1to2",
			Steps: []release.Step{{ID: "x", Kind: "command", Apply: []string{"true"}}},
		}},
	}
	raw, _ := json.Marshal(stored)
	dig, err := release.Digest(stored)
	if err != nil {
		t.Fatal(err)
	}
	st.Operation = &envstate.Operation{
		Kind:                 envstate.OpUpgrade,
		Status:               envstate.StatusFailed,
		Phase:                envstate.PhaseMigrating,
		SourceRevision:       1,
		TargetRevision:       2,
		SourceEpoch:          1,
		TargetEpoch:          1,
		TargetManifest:       raw,
		TargetManifestDigest: dig,
		Error:                "apply x: boom",
	}
	if err := envstate.Save(id, st); err != nil {
		t.Fatal(err)
	}
	if err := release.SaveCached(&release.Manifest{
		SchemaVersion: 1,
		CompatEpoch:   1,
		Revision:      3,
		Migrations:    []release.Migration{{From: 2, To: 3, ID: "2to3"}},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := Upgrade(root, "default", "img:tag", UpgradeOptions{Retry: true}, io.Discard); err != nil {
		t.Fatal(err)
	}
	st, err = envstate.Load(id)
	if err != nil {
		t.Fatal(err)
	}
	if st.Revision != 2 {
		t.Fatalf("retry applied cache revision? got %d", st.Revision)
	}
}

func TestRecreateRefusesOtherOperation(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	fakeReaper(t)
	root := "/Users/alice/src/demo-app"
	id := workspace.ID(root, "default")
	startEnsureDocker(t, id, root)
	if _, _, err := Ensure(root, "default", "img:tag", io.Discard); err != nil {
		t.Fatal(err)
	}
	st, err := envstate.Load(id)
	if err != nil {
		t.Fatal(err)
	}
	st.Operation = &envstate.Operation{Kind: envstate.OpUpgrade, Status: envstate.StatusFailed, Phase: envstate.PhaseMigrating}
	if err := envstate.Save(id, st); err != nil {
		t.Fatal(err)
	}
	_, err = Recreate(root, "default", "img:tag", io.Discard)
	if err == nil || !strings.Contains(err.Error(), "unfinished upgrade") {
		t.Fatalf("err = %v", err)
	}
	st, err = envstate.Load(id)
	if err != nil {
		t.Fatal(err)
	}
	if st.Operation == nil || st.Operation.Kind != envstate.OpUpgrade {
		t.Fatalf("operation overwritten: %+v", st.Operation)
	}
}

func TestRecreateResumesRecordedGeneration(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	fakeReaper(t)
	root := "/Users/alice/src/demo-app"
	id := workspace.ID(root, "default")
	startEnsureDocker(t, id, root)
	if _, _, err := Ensure(root, "default", "img:tag", io.Discard); err != nil {
		t.Fatal(err)
	}
	st, err := envstate.Load(id)
	if err != nil {
		t.Fatal(err)
	}
	st.NextAlloc = 3
	st.Operation = &envstate.Operation{
		Kind:                envstate.OpRecreate,
		Status:              envstate.StatusInProgress,
		Phase:               envstate.PhaseCreating,
		SourceGeneration:    1,
		CandidateGeneration: 2,
		CandidateName:       workspace.GenerationName(root, "default", 2),
		SnapshotImageID:     "sha256:snapshot1",
		OldRunning:          true,
	}
	if err := envstate.Save(id, st); err != nil {
		t.Fatal(err)
	}
	c, err := Recreate(root, "default", "img:tag", io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	want := workspace.GenerationName(root, "default", 2)
	if c.Name != want {
		t.Fatalf("name = %s, want resumed generation 2 (%s)", c.Name, want)
	}
	st, err = envstate.Load(id)
	if err != nil {
		t.Fatal(err)
	}
	if st.ActiveGeneration != 2 || st.NextAlloc != 3 {
		t.Fatalf("active=%d next=%d", st.ActiveGeneration, st.NextAlloc)
	}
}

func TestRecreateShadowRestoresStoppedContainer(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	fakeReaper(t)
	root := "/Users/alice/src/demo-app"
	id := workspace.ID(root, "default")
	startEnsureDocker(t, id, root)
	c, _, err := Ensure(root, "default", "img:tag", io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if err := Stop(c.ID); err != nil {
		t.Fatal(err)
	}
	mount := grantMountFixture(t)
	path := grants.FilePath(root, "default")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	doc := "workspace = \"" + root + "\"\n\n[[mount]]\npath = \"" + mount + "\"\n"
	if err := os.WriteFile(path, []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(filepath.Dir(dockerBin), "exists-yes"), []byte("1"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err = Recreate(root, "default", "img:tag", io.Discard)
	if err == nil || !strings.Contains(err.Error(), "hide") {
		t.Fatalf("err = %v", err)
	}
	calls, err := os.ReadFile(filepath.Join(filepath.Dir(dockerBin), "calls"))
	if err != nil {
		t.Fatal(err)
	}
	s := string(calls)
	startAt := strings.LastIndex(s, "start "+c.ID)
	stopAt := strings.LastIndex(s, "stop "+c.ID)
	if startAt < 0 || stopAt < startAt {
		t.Fatalf("want start then restore-stop of %s:\n%s", c.ID, s)
	}
	got, err := Find(id)
	if err != nil {
		t.Fatal(err)
	}
	if got.Running() {
		t.Fatalf("stopped container left running after shadow precheck")
	}
}

func TestEnsureRewritesMetadataFromState(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	fakeReaper(t)
	root := "/Users/alice/src/demo-app"
	id := workspace.ID(root, "default")
	name := workspace.GenerationName(root, "default", 1)
	startEnsureDocker(t, id, root)
	if _, _, err := Ensure(root, "default", "img:tag", io.Discard); err != nil {
		t.Fatal(err)
	}
	st, err := envstate.Load(id)
	if err != nil {
		t.Fatal(err)
	}
	st.SetApplied(1, 9)
	if err := envstate.Save(id, st); err != nil {
		t.Fatal(err)
	}
	c, err := Find(id)
	if err != nil {
		t.Fatal(err)
	}
	if err := Stop(c.ID); err != nil {
		t.Fatal(err)
	}
	if _, _, err := Ensure(root, "default", "img:tag", io.Discard); err != nil {
		t.Fatal(err)
	}
	meta, err := os.ReadFile(filepath.Join(paths.RunDir(name), "container.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(meta), `"revision": 9`) && !strings.Contains(string(meta), `"Environment": "e1-r9"`) {
		t.Fatalf("container.json used create-time labels:\n%s", meta)
	}
}

func TestUpgradeRejectsInvalidGrantBeforeMaintenance(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	fakeReaper(t)
	root := "/Users/alice/src/demo-app"
	id := workspace.ID(root, "default")
	startEnsureDocker(t, id, root)
	if _, _, err := Ensure(root, "default", "img:tag", io.Discard); err != nil {
		t.Fatal(err)
	}
	path := grants.FilePath(root, "default")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("workspace = \""+root+"\"\nuv = \"invalid\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Upgrade(root, "default", "img:tag", UpgradeOptions{}, io.Discard); err == nil || !strings.Contains(err.Error(), "workspace grant") {
		t.Fatalf("err = %v", err)
	}
}

// network = "proxy" without [proxy] fails before maintenance writes an
// operation, allocates a generation or commits a snapshot.
func TestMaintenanceRejectsProxyGrantWithoutConfig(t *testing.T) {
	for _, tc := range []struct {
		name string
		run  func(root string) error
	}{
		{"recreate", func(root string) error { _, err := Recreate(root, "default", "img:tag", io.Discard); return err }},
		{"reset", func(root string) error {
			_, err := Reset(root, "default", "img:tag", RecreateOptions{}, io.Discard)
			return err
		}},
		{"upgrade", func(root string) error {
			_, err := Upgrade(root, "default", "img:tag", UpgradeOptions{}, io.Discard)
			return err
		}},
		{"rebuild", func(root string) error {
			_, err := Upgrade(root, "default", "img:tag", UpgradeOptions{Rebuild: true}, io.Discard)
			return err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			t.Setenv("XDG_CONFIG_HOME", t.TempDir())
			fakeReaper(t)
			root := "/Users/alice/src/demo-app"
			id := workspace.ID(root, "default")
			startEnsureDocker(t, id, root)
			c, _, err := Ensure(root, "default", "img:tag", io.Discard)
			if err != nil {
				t.Fatal(err)
			}
			before, err := envstate.Load(id)
			if err != nil || before == nil {
				t.Fatal(err)
			}
			path := grants.FilePath(root, "default")
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte("workspace = \""+root+"\"\nnetwork = \"proxy\"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			a := EvaluateExisting(root, "default", "img:tag", c, before)
			if !a.Blocked || !strings.Contains(a.Messages(), "invalid grant: network=proxy requires [proxy] configuration") {
				t.Fatalf("status = %+v", a.Findings)
			}
			err = tc.run(root)
			var proxyErr *ProxyConfigError
			if err == nil || !errors.As(err, &proxyErr) || !strings.Contains(err.Error(), "requires [proxy]") {
				t.Fatalf("err = %v", err)
			}
			st, err := envstate.Load(id)
			if err != nil {
				t.Fatal(err)
			}
			if st.Operation != nil || st.NextAlloc != before.NextAlloc || st.ActiveGeneration != before.ActiveGeneration {
				t.Fatalf("state changed: op=%+v next=%d/%d", st.Operation, st.NextAlloc, before.NextAlloc)
			}
			calls, _ := os.ReadFile(filepath.Join(filepath.Dir(dockerBin), "calls"))
			if strings.Contains(string(calls), "\ncommit ") || strings.Contains(string(calls), "stop "+c.ID) {
				t.Fatalf("maintenance touched the container:\n%s", calls)
			}
		})
	}
}
