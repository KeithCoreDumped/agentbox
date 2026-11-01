//go:build darwin || linux

package container

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/KeithCoreDumped/agentbox/internal/auxfiles"
	"github.com/KeithCoreDumped/agentbox/internal/envstate"
	"github.com/KeithCoreDumped/agentbox/internal/grants"
	"github.com/KeithCoreDumped/agentbox/internal/paths"
	"github.com/KeithCoreDumped/agentbox/internal/release"
	"github.com/KeithCoreDumped/agentbox/internal/workspace"
)

func unifiedFixture(t *testing.T) (string, string, *Info) {
	t.Helper()
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	fakeReaper(t)
	root := t.TempDir()
	id := workspace.ID(root, "default")
	startEnsureDocker(t, id, root)
	c, _, err := Ensure(root, "default", "img:tag", io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	return root, id, c
}

// canonicalTempDir returns a grant-mountable temp dir; macOS TempDir lives
// under the /var -> /private/var symlink.
func canonicalTempDir(t *testing.T) string {
	t.Helper()
	dir, err := workspace.Canonicalize(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return dir
}
func TestUnifiedResetAndPrune(t *testing.T) {
	root, id, old := unifiedFixture(t)
	c, err := Reset(root, "default", "img:tag", RecreateOptions{}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if c.ID == old.ID || c.HomeID() != old.HomeID() {
		t.Fatalf("reset failed to retain HOME and replace layer: %+v", c)
	}
	st, _ := envstate.Load(id)
	if len(st.Generations) != 2 || st.ActiveGeneration != 2 {
		t.Fatalf("reset state %+v", st)
	}
	calls, _ := os.ReadFile(filepath.Join(filepath.Dir(dockerBin), "calls"))
	if strings.Contains(string(calls), "commit ") {
		t.Fatal("reset committed the writable layer")
	}
	if err := Prune(root, "default", 0, 2, io.Discard); err == nil {
		t.Fatal("pruned active generation")
	}
	if err := Prune(root, "default", 0, 1, io.Discard); err != nil {
		t.Fatal(err)
	}
	st, _ = envstate.Load(id)
	if len(st.Generations) != 1 || st.ActiveGeneration != 2 {
		t.Fatalf("prune state %+v", st)
	}
}
func TestUnifiedPruneKeepsNewestAndProtectsOperation(t *testing.T) {
	root, id, _ := unifiedFixture(t)
	for i := 0; i < 3; i++ {
		if _, err := Reset(root, "default", "img:tag", RecreateOptions{}, io.Discard); err != nil {
			t.Fatal(err)
		}
	}
	st, _ := envstate.Load(id)
	st.Operation = &envstate.Operation{Kind: envstate.OpUpgrade, Status: envstate.StatusFailed, SourceGeneration: 1}
	if err := envstate.Save(id, st); err != nil {
		t.Fatal(err)
	}
	if err := Prune(root, "default", 0, 1, io.Discard); err == nil {
		t.Fatal("pruned while upgrade pending")
	}
	st.Operation = nil
	envstate.Save(id, st)
	if err := Prune(root, "default", 1, 0, io.Discard); err != nil {
		t.Fatal(err)
	}
	st, _ = envstate.Load(id)
	if len(st.Generations) != 2 {
		t.Fatalf("keep retained %d generations", len(st.Generations))
	}
	if _, ok := st.Generation(3); !ok {
		t.Fatal("did not keep newest retained generation")
	}
}
func TestUnifiedBusyMaintenanceDoesNotTouchContainers(t *testing.T) {
	root, id, _ := unifiedFixture(t)
	unlock, err := LockSession(id)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	callfile := filepath.Join(filepath.Dir(dockerBin), "calls")
	before, _ := os.ReadFile(callfile)
	if _, err := Reset(root, "default", "img:tag", RecreateOptions{}, io.Discard); err != ErrActiveExec {
		t.Fatalf("reset busy: %v", err)
	}
	if _, err := Upgrade(root, "default", "img:tag", UpgradeOptions{}, io.Discard); err != ErrActiveExec {
		t.Fatalf("upgrade busy: %v", err)
	}
	if err := Prune(root, "default", 0, 0, io.Discard); err != ErrActiveExec {
		t.Fatalf("prune busy: %v", err)
	}
	after, _ := os.ReadFile(callfile)
	if !bytes.Equal(before, after) {
		t.Fatal("busy maintenance called Docker")
	}
	if a := Evaluate(root, "default", "img:tag"); !a.Busy || a.Blocked {
		t.Fatalf("busy workspace assessment %+v", a)
	}
}
func TestUnifiedEvaluationIsReadOnly(t *testing.T) {
	root, id, _ := unifiedFixture(t)
	before, _ := os.ReadFile(paths.EnvStateFile(id))
	callfile := filepath.Join(filepath.Dir(dockerBin), "calls")
	os.WriteFile(callfile, nil, 0600)
	a := Evaluate(root, "default", "img:tag")
	if a.Blocked || a.Recreate {
		t.Fatalf("current environment: %+v", a)
	}
	after, _ := os.ReadFile(paths.EnvStateFile(id))
	if !bytes.Equal(before, after) {
		t.Fatal("evaluation wrote state")
	}
	calls, _ := os.ReadFile(callfile)
	for _, line := range strings.Split(string(calls), "\n") {
		if line != "" && !strings.HasPrefix(line, "image inspect") && !strings.HasPrefix(line, "image ls") {
			t.Fatalf("evaluation mutated Docker: %s", line)
		}
	}
}
func TestUnifiedMetadataMigratesBeforeMissingImage(t *testing.T) {
	root, id, _ := unifiedFixture(t)
	st, _ := envstate.Load(id)
	st.SchemaVersion = 1
	old, _ := json.Marshal(st)
	os.WriteFile(paths.EnvStateFile(id), old, 0600)
	fakeDocker(t, "#!/bin/sh\necho 'Error: No such image' >&2\nexit 1\n")
	if _, err := Upgrade(root, "default", "absent", UpgradeOptions{}, io.Discard); err == nil || !strings.Contains(err.Error(), "agentbox image pull") {
		t.Fatalf("missing image: %v", err)
	}
	migrated, err := envstate.Load(id)
	if err != nil || migrated.SchemaVersion != envstate.SchemaVersion {
		t.Fatalf("metadata not migrated: %+v %v", migrated, err)
	}
	backup, _ := os.ReadFile(paths.EnvStateFile(id) + ".schema1.backup")
	if !bytes.Equal(old, backup) {
		t.Fatal("metadata backup differs")
	}
}
func TestUnifiedFutureProtocolRefusesWrites(t *testing.T) {
	root, id, _ := unifiedFixture(t)
	st, _ := envstate.Load(id)
	st.HelperProtocol = auxfiles.ProtocolVersion + 1
	envstate.Save(id, st)
	before, _ := os.ReadFile(paths.EnvStateFile(id))
	if _, err := Upgrade(root, "default", "img:tag", UpgradeOptions{}, io.Discard); err == nil {
		t.Fatal("upgrade accepted newer protocol")
	}
	if _, err := Reset(root, "default", "img:tag", RecreateOptions{}, io.Discard); err == nil {
		t.Fatal("reset accepted newer protocol")
	}
	if err := Prune(root, "default", 0, 0, io.Discard); err == nil {
		t.Fatal("prune accepted newer protocol")
	}
	if _, _, err := Ensure(root, "default", "img:tag", io.Discard); err == nil {
		t.Fatal("session accepted newer protocol")
	}
	after, _ := os.ReadFile(paths.EnvStateFile(id))
	if !bytes.Equal(before, after) {
		t.Fatal("downgraded CLI wrote state")
	}
}
func TestUnifiedUpgradeCreationParametersPreservesLayer(t *testing.T) {
	root, id, old := unifiedFixture(t)
	mount := canonicalTempDir(t)
	gpath := grants.FilePath(root, "default")
	os.MkdirAll(filepath.Dir(gpath), 0700)
	os.WriteFile(gpath, []byte("workspace = "+strconv.Quote(root)+"\n[[mount]]\npath = "+strconv.Quote(mount)+"\nmode = \"ro\"\n"), 0600)
	a := Evaluate(root, "default", "img:tag")
	if !a.Recreate {
		t.Fatal("grant change not planned")
	}
	c, err := Upgrade(root, "default", "img:tag", UpgradeOptions{}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if c.ID == old.ID || c.SnapshotImage() == "" {
		t.Fatal("grant upgrade did not use snapshot")
	}
	st, _ := envstate.Load(id)
	if len(st.Generations) != 2 {
		t.Fatal("old generation not retained")
	}
	if a := Evaluate(root, "default", "img:tag"); a.Recreate {
		t.Fatalf("creation parameters still differ: %+v", a)
	}
}

func TestUnifiedHelperFailureIsRecoverable(t *testing.T) {
	root, id, _ := unifiedFixture(t)
	st, _ := envstate.Load(id)
	st.HelperProtocol = 1
	envstate.Save(id, st)
	// The stub cannot copy a binary: failure must preserve its helper operation.
	if _, err := Upgrade(root, "default", "img:tag", UpgradeOptions{}, io.Discard); err == nil {
		t.Fatal("empty helper copy succeeded")
	}
	st, _ = envstate.Load(id)
	if st.Operation == nil || st.Operation.Kind != envstate.OpUpgrade || st.Operation.MigrationID != "helper" || st.Operation.Status != envstate.StatusFailed {
		t.Fatalf("missing recovery journal: %+v", st.Operation)
	}
	if a := Evaluate(root, "default", "img:tag"); !a.Blocked || !strings.Contains(a.Messages(), "agentbox upgrade") {
		t.Fatalf("failed helper assessment: %+v", a)
	}
	// Model successful installation followed by interruption before clearing the operation.
	st.HelperProtocol = auxfiles.ProtocolVersion
	envstate.Save(id, st)
	if _, err := Upgrade(root, "default", "img:tag", UpgradeOptions{}, io.Discard); err != nil {
		t.Fatal(err)
	}
	st, _ = envstate.Load(id)
	if st.Operation != nil {
		t.Fatal("helper retry did not clear operation")
	}
}
func TestUnifiedEpochRequiresExplicitRebuild(t *testing.T) {
	root, id, old := unifiedFixture(t)
	dir := filepath.Dir(dockerBin)
	os.WriteFile(filepath.Join(dir, "image-labels.json"), []byte(`{"io.agentbox.helper-protocol":"5","io.agentbox.compat-epoch":"2","io.agentbox.revision":"1"}`), 0600)
	if err := cacheRelease(testPublishedImage, &release.Manifest{SchemaVersion: 1, CompatEpoch: 2, Revision: 1}); err != nil {
		t.Fatal(err)
	}
	if _, err := Upgrade(root, "default", testPublishedImage, UpgradeOptions{}, io.Discard); err == nil || !strings.Contains(err.Error(), "--rebuild") {
		t.Fatalf("implicit epoch rebuild: %v", err)
	}
	c, err := Upgrade(root, "default", testPublishedImage, UpgradeOptions{Rebuild: true}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if c.ID == old.ID || c.SnapshotImage() != "" {
		t.Fatal("epoch rebuild merged old writable layer")
	}
	st, _ := envstate.Load(id)
	if len(st.Generations) != 2 || st.CompatEpoch != 2 {
		t.Fatalf("epoch state %+v", st)
	}
}
func TestUnifiedShadowRequiresExplicitOption(t *testing.T) {
	root, id, _ := unifiedFixture(t)
	dir := filepath.Dir(dockerBin)
	mount := canonicalTempDir(t)
	path := grants.FilePath(root, "default")
	os.MkdirAll(filepath.Dir(path), 0700)
	os.WriteFile(path, []byte("workspace = "+strconv.Quote(root)+"\n[[mount]]\npath = "+strconv.Quote(mount)+"\n"), 0600)
	os.WriteFile(filepath.Join(dir, "exists-yes"), nil, 0600)
	if _, err := Upgrade(root, "default", "img:tag", UpgradeOptions{}, io.Discard); err == nil || !strings.Contains(err.Error(), "--allow-shadow") {
		t.Fatalf("implicit shadow allowed: %v", err)
	}
	st, _ := envstate.Load(id)
	if len(st.Generations) != 1 || st.Operation != nil {
		t.Fatal("shadow rejection allocated a generation")
	}
	if _, err := Upgrade(root, "default", "img:tag", UpgradeOptions{AllowShadow: true}, io.Discard); err != nil {
		t.Fatal(err)
	}
}
func TestUnifiedFutureSchemaRefusesWrites(t *testing.T) {
	root, id, _ := unifiedFixture(t)
	st, _ := envstate.Load(id)
	st.SchemaVersion = envstate.SchemaVersion + 1
	before, _ := json.Marshal(st)
	os.WriteFile(paths.EnvStateFile(id), before, 0600)
	if _, err := Upgrade(root, "default", "img:tag", UpgradeOptions{}, io.Discard); err == nil {
		t.Fatal("future schema upgrade allowed")
	}
	if _, err := Reset(root, "default", "img:tag", RecreateOptions{}, io.Discard); err == nil {
		t.Fatal("future schema reset allowed")
	}
	if err := Prune(root, "default", 0, 0, io.Discard); err == nil {
		t.Fatal("future schema prune allowed")
	}
	if a := Evaluate(root, "default", "img:tag"); !a.Blocked || !strings.Contains(a.Messages(), "newer Agentbox CLI") {
		t.Fatalf("future schema assessment: %+v", a)
	}
	after, _ := os.ReadFile(paths.EnvStateFile(id))
	if !bytes.Equal(before, after) {
		t.Fatal("future schema overwritten")
	}
}

func TestUnifiedPruneFailureCanRetry(t *testing.T) {
	root, id, _ := unifiedFixture(t)
	if _, err := Reset(root, "default", "img:tag", RecreateOptions{}, io.Discard); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Dir(dockerBin)
	body, _ := os.ReadFile(dockerBin)
	body = bytes.Replace(body, []byte("  rm)\n"), []byte("  rm)\n    [ -f \"$dir/fail-remove\" ] && { echo remove-failed >&2; exit 1; }\n"), 1)
	os.WriteFile(dockerBin, body, 0755)
	os.WriteFile(filepath.Join(dir, "fail-remove"), nil, 0600)
	if err := Prune(root, "default", 0, 1, io.Discard); err == nil {
		t.Fatal("remove failure ignored")
	}
	st, _ := envstate.Load(id)
	if st.Operation == nil || st.Operation.Kind != envstate.OpRemove || st.Operation.Status != envstate.StatusFailed {
		t.Fatalf("prune journal %+v", st.Operation)
	}
	if _, err := Reset(root, "default", "img:tag", RecreateOptions{}, io.Discard); err == nil || !strings.Contains(err.Error(), "agentbox prune --generation 1") {
		t.Fatalf("reset overwrote prune operation: %v", err)
	}
	os.Remove(filepath.Join(dir, "fail-remove"))
	if err := Prune(root, "default", 0, 1, io.Discard); err != nil {
		t.Fatal(err)
	}
	st, _ = envstate.Load(id)
	if st.Operation != nil || len(st.Generations) != 1 {
		t.Fatal("prune retry did not finish")
	}
}
func TestUnifiedSnapshotDependenciesAreProtected(t *testing.T) {
	root, id, _ := unifiedFixture(t)
	if _, err := Recreate(root, "default", "img:tag", io.Discard); err != nil {
		t.Fatal(err)
	}
	if _, err := Reset(root, "default", "img:tag", RecreateOptions{}, io.Discard); err != nil {
		t.Fatal(err)
	}
	// Another workspace's interrupted operation references generation 2's snapshot.
	other := &envstate.File{Operation: &envstate.Operation{Kind: envstate.OpUpgrade, Status: envstate.StatusFailed, SnapshotImageID: "sha256:snapshot1"}}
	envstate.Save("other", other)
	callfile := filepath.Join(filepath.Dir(dockerBin), "calls")
	os.WriteFile(callfile, nil, 0600)
	if err := Prune(root, "default", 0, 2, io.Discard); err != nil {
		t.Fatal(err)
	}
	calls, _ := os.ReadFile(callfile)
	if strings.Contains(string(calls), "image rm sha256:snapshot1") {
		t.Fatal("deleted snapshot referenced by another operation")
	}
	st, _ := envstate.Load(id)
	if _, ok := st.Generation(2); ok {
		t.Fatal("container was not pruned")
	}
}

// Real Docker reports the HOME volume as Mode "z"; a freshly created
// container must not look like it needs a recreate, and upgrade must not
// snapshot it.
func TestUnifiedFreshContainerConverges(t *testing.T) {
	root, id, c := unifiedFixture(t)
	st, _ := envstate.Load(id)
	if a := EvaluateExisting(root, "default", "img:tag", c, st); a.Recreate || a.Upgrade {
		t.Fatalf("fresh container reports pending changes: %+v", a.Findings)
	}
	callfile := filepath.Join(filepath.Dir(dockerBin), "calls")
	os.WriteFile(callfile, nil, 0o600)
	got, err := Upgrade(root, "default", "img:tag", UpgradeOptions{}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	calls, _ := os.ReadFile(callfile)
	if strings.Contains(string(calls), "commit ") || got.ID != c.ID {
		t.Fatalf("upgrade recreated a current container: id %s -> %s\n%s", c.ID, got.ID, calls)
	}
}

func TestDeviceGroupsSkipPrimaryAndDuplicates(t *testing.T) {
	primary := os.Getgid()
	other := primary + 1000
	got := deviceGroups([]grants.Device{
		{Path: "/dev/a", GID: primary},
		{Path: "/dev/b", GID: other},
		{Path: "/dev/c", GID: other},
		{Path: "/dev/d", GID: 0},
	})
	if len(got) != 1 || got[0] != other {
		t.Fatalf("deviceGroups = %v, want [%d]", got, other)
	}
}

func TestLiveModeNormalizesDockerMode(t *testing.T) {
	yes, no := true, false
	for _, tc := range []struct {
		m    inspectLiveMount
		want string
	}{
		{inspectLiveMount{Type: "volume", Mode: "z", RW: &yes}, "rw"},
		{inspectLiveMount{Type: "bind", Mode: "", RW: &yes}, "rw"},
		{inspectLiveMount{Type: "bind", Mode: "ro,z", RW: &no}, "ro"},
		{inspectLiveMount{Type: "bind", Mode: "ro,Z"}, "ro"},
		{inspectLiveMount{Type: "volume", Mode: "z"}, "rw"},
	} {
		if got := liveMode(tc.m); got != tc.want {
			t.Errorf("liveMode(%+v) = %s, want %s", tc.m, got, tc.want)
		}
	}
}

// Another workspace still on schema 1 (or from a newer CLI) must not
// make prune fail; its references are honoured or the snapshot is kept.
func TestSnapshotProtectedReadsOtherWorkspaceSchemas(t *testing.T) {
	_, id, _ := unifiedFixture(t)
	// No live container references the snapshot.
	os.WriteFile(filepath.Join(filepath.Dir(dockerBin), "ps"), nil, 0o600)
	for _, tc := range []struct {
		other     string
		protected bool
		unknown   bool
	}{
		{`{"schemaVersion":1,"generations":{"1":{"snapshotImageId":"sha256:snap"}}}`, true, false},
		{`{"schemaVersion":1,"generations":{"1":{"snapshotImageId":"sha256:else"}}}`, false, false},
		{`{"schemaVersion":2,"generations":{"1":{"snapshotImageId":"sha256:snap"}}}`, true, false},
		{`{"schemaVersion":99}`, true, true},
	} {
		if err := os.WriteFile(paths.EnvStateFile("other"), []byte(tc.other), 0o600); err != nil {
			t.Fatal(err)
		}
		got, unknown, err := snapshotProtected(id, 2, "sha256:snap", "")
		if err != nil || got != tc.protected || (unknown != "") != tc.unknown {
			t.Errorf("%s: protected = %v, %q, %v; want %v", tc.other, got, unknown, err, tc.protected)
		}
	}
}

// The classic image store refuses to delete a snapshot with child
// images; prune keeps it and completes instead of failing forever.
func TestUnifiedPruneKeepsParentSnapshot(t *testing.T) {
	root, id, _ := unifiedFixture(t)
	if _, err := Recreate(root, "default", "img:tag", io.Discard); err != nil {
		t.Fatal(err)
	}
	if _, err := Reset(root, "default", "img:tag", RecreateOptions{}, io.Discard); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(filepath.Dir(dockerBin), "rmi-dependent"), nil, 0o600)
	var out bytes.Buffer
	if err := Prune(root, "default", 0, 2, &out); err != nil {
		t.Fatal(err)
	}
	st, _ := envstate.Load(id)
	if st.Operation != nil {
		t.Fatalf("prune left an operation: %+v", st.Operation)
	}
	if _, ok := st.Generation(2); ok || !strings.Contains(out.String(), "kept") {
		t.Fatalf("generation not pruned or snapshot not reported kept:\n%s", out.String())
	}
}

func TestUpgradeHintNamesRequiredFlag(t *testing.T) {
	if h := (Assessment{Upgrade: true}).UpgradeHint(); !strings.HasSuffix(h, "run `agentbox upgrade`") {
		t.Errorf("hint = %q", h)
	}
	if h := (Assessment{Upgrade: true, Rebuild: true}).UpgradeHint(); !strings.Contains(h, "agentbox upgrade --rebuild") {
		t.Errorf("rebuild hint = %q", h)
	}
}
