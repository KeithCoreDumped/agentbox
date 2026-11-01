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
	"github.com/KeithCoreDumped/agentbox/internal/release"
	"github.com/KeithCoreDumped/agentbox/internal/workspace"
)

// A same-epoch upgrade migrates in the existing container: the container ID
// is kept and the applied revision is written.
func TestUpgradeSameEpochKeepsContainer(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	fakeReaper(t)
	root := "/Users/alice/src/demo-app"
	id := workspace.ID(root, "default")
	startEnsureDocker(t, id, root)
	setImageVersion(t, 2)
	old, _, err := Ensure(root, "default", testPublishedImage, io.Discard)
	if err != nil {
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
	c, err := Upgrade(root, "default", testPublishedImage, Options{}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if c.ID != old.ID {
		t.Fatalf("same-epoch upgrade replaced the container: %s -> %s", old.ID, c.ID)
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
	if _, err := Upgrade(root, "default", "img:tag", Options{}, io.Discard); err != nil {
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

func TestApplyGrantRefusesOtherOperation(t *testing.T) {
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
	_, err = ApplyGrant(root, "default", "img:tag", Options{Yes: true}, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "unfinished upgrade") || !strings.Contains(err.Error(), "agentbox upgrade") {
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

// A replacement journal written by an earlier Agentbox version is settled
// by upgrade: its never-activated new container is removed and the active
// container is kept (and restarted when the journal recorded it running).
func TestUpgradeSettlesLegacyReplacementJournal(t *testing.T) {
	for _, kind := range []string{envstate.OpRecreate, envstate.OpRebuild, envstate.OpReset} {
		t.Run(kind, func(t *testing.T) {
			root, id, old := unifiedFixture(t)
			// The earlier CLI created its candidate (cid2) under a
			// generation-suffixed name.
			legacyName := workspace.LegacyContainerName(root, "default") + "-g2"
			dir := filepath.Dir(dockerBin)
			tmpl, _ := os.ReadFile(filepath.Join(dir, "template.json"))
			body := strings.NewReplacer("__CID__", "cid2", "__NAME__", legacyName, "__GEN__", "2", "__STATE__", "exited").Replace(string(tmpl))
			os.WriteFile(filepath.Join(dir, "json", "cid2"), []byte(body), 0o644)
			os.WriteFile(filepath.Join(dir, "names", legacyName), []byte("cid2"), 0o644)
			f, _ := os.OpenFile(filepath.Join(dir, "ps"), os.O_APPEND|os.O_WRONLY, 0o644)
			f.WriteString("cid2\n")
			f.Close()
			os.WriteFile(filepath.Join(dir, "seq"), []byte("2"), 0o644)
			if err := Stop(old.ID); err != nil {
				t.Fatal(err)
			}
			st, _ := envstate.Load(id)
			st.NextAlloc = 3
			st.Operation = &envstate.Operation{Kind: kind, Status: envstate.StatusFailed, Phase: envstate.PhaseCreating,
				SourceGeneration: 1, CandidateGeneration: 2, CandidateID: "cid2", CandidateName: legacyName, OldRunning: true}
			if err := envstate.Save(id, st); err != nil {
				t.Fatal(err)
			}
			a := Evaluate(root, "default", "img:tag")
			if !a.Blocked || !strings.Contains(a.Messages(), "earlier Agentbox version; run `agentbox upgrade`") || strings.Contains(a.Messages(), "recreate") || strings.Contains(a.Messages(), "rebuild") {
				t.Fatalf("assessment %+v", a.Findings)
			}
			if _, err := ApplyGrant(root, "default", "img:tag", Options{Yes: true}, io.Discard); err == nil || !strings.Contains(err.Error(), "agentbox upgrade") {
				t.Fatalf("grant apply over a legacy journal: %v", err)
			}
			c, err := Upgrade(root, "default", "img:tag", Options{}, io.Discard)
			if err != nil {
				t.Fatal(err)
			}
			if c.ID != old.ID {
				t.Fatalf("active container changed: %+v", c)
			}
			if _, err := os.Stat(filepath.Join(dir, "json", "cid2")); !os.IsNotExist(err) {
				t.Fatal("never-activated container kept")
			}
			got := onlyContainer(t, root, id)
			if !got.Running() {
				t.Fatal("active container not restarted")
			}
		})
	}
}

// A failed reset keeps the old container and resumes on the next reset.
func TestResetFailureResumes(t *testing.T) {
	root, id, old := unifiedFixture(t)
	dir := filepath.Dir(dockerBin)
	os.WriteFile(filepath.Join(dir, "fail-start-cid2"), nil, 0o600)
	if _, err := Reset(root, "default", "img:tag", Options{Yes: true}, io.Discard); err == nil {
		t.Fatal("injected start failure ignored")
	}
	st, _ := envstate.Load(id)
	if st.Operation == nil || st.Operation.Command != "reset" || st.ContainerID != old.ID {
		t.Fatalf("journal %+v", st.Operation)
	}
	if c, _ := inspectByNameOrID(old.ID); c == nil || !c.Running() {
		t.Fatal("old container not kept running")
	}
	os.Remove(filepath.Join(dir, "fail-start-cid2"))
	// Resuming needs no new confirmation: it was given when the reset began.
	c, err := Reset(root, "default", "img:tag", Options{}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if got := onlyContainer(t, root, id); got.ID != c.ID || c.ID == old.ID {
		t.Fatalf("resume %+v", c)
	}
}

func TestApplyGrantShadowCheckRestoresStoppedContainer(t *testing.T) {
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
	_, err = ApplyGrant(root, "default", "img:tag", Options{}, io.Discard)
	var need *ConfirmationRequiredError
	if !errors.As(err, &need) || !strings.Contains(err.Error(), "hide") {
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
	meta, err := os.ReadFile(filepath.Join(c.RunDir(), "container.json"))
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
	if _, err := Upgrade(root, "default", "img:tag", Options{}, io.Discard); err == nil || !strings.Contains(err.Error(), "workspace grant") {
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
		{"grant apply", func(root string) error {
			_, err := ApplyGrant(root, "default", "img:tag", Options{Yes: true}, io.Discard)
			return err
		}},
		{"reset", func(root string) error {
			_, err := Reset(root, "default", "img:tag", Options{Yes: true}, io.Discard)
			return err
		}},
		{"upgrade", func(root string) error {
			_, err := Upgrade(root, "default", "img:tag", Options{Yes: true}, io.Discard)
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

// While the grant is invalid every maintenance command refuses, so status
// must point at the grant and config check, never at upgrade or reset.
func TestStatusInvalidGrantDoesNotSuggestUpgrade(t *testing.T) {
	for _, tc := range []struct{ name, grant, want string }{
		{"proxy without config", "network = \"proxy\"\n", "requires [proxy] configuration"},
		{"unparsable grant", "network = [\n", "invalid grant"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, id, c := unifiedFixture(t)
			path := grants.FilePath(root, "default")
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte("workspace = \""+root+"\"\n"+tc.grant), 0o600); err != nil {
				t.Fatal(err)
			}
			st, _ := envstate.Load(id)
			a := EvaluateExisting(root, "default", "img:tag", c, st)
			if !a.Blocked || !strings.Contains(a.Messages(), tc.want) || !strings.Contains(a.Messages(), "agentbox grant check") {
				t.Fatalf("findings = %+v", a.Findings)
			}
			for _, f := range a.Findings {
				if strings.Contains(f.Message, "agentbox upgrade") || strings.Contains(f.Message, "agentbox reset") || strings.Contains(f.Message, "agentbox grant apply") {
					t.Fatalf("suggests maintenance that must fail: %q", f.Message)
				}
			}
			if a.Upgrade || a.Rebuild || a.GrantApply {
				t.Fatalf("upgrade notice requested: %+v", a)
			}
		})
	}
}
