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
	"strconv"
	"strings"
	"testing"

	"github.com/KeithCoreDumped/agentbox/internal/auxfiles"
	"github.com/KeithCoreDumped/agentbox/internal/envstate"
	"github.com/KeithCoreDumped/agentbox/internal/grants"
	"github.com/KeithCoreDumped/agentbox/internal/paths"
	"github.com/KeithCoreDumped/agentbox/internal/release"
	"github.com/KeithCoreDumped/agentbox/internal/replay"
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

// applyGrant runs grant apply accepting every confirmation.
func applyGrant(root string) (*Info, error) {
	res, err := ApplyGrant(root, "default", "img:tag", Options{Yes: true}, io.Discard)
	if err != nil {
		return nil, err
	}
	return res.Container, nil
}

func writeGrantFile(t *testing.T, root, body string) {
	t.Helper()
	path := grants.FilePath(root, "default")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("workspace = "+strconv.Quote(root)+"\n"+body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func mountGrant(paths ...string) string {
	var b strings.Builder
	for _, p := range paths {
		b.WriteString("[[mount]]\npath = " + strconv.Quote(p) + "\nmode = \"ro\"\n")
	}
	return b.String()
}

func readCalls(t *testing.T) string {
	t.Helper()
	calls, _ := os.ReadFile(filepath.Join(filepath.Dir(dockerBin), "calls"))
	return string(calls)
}

func clearCalls(t *testing.T) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(filepath.Dir(dockerBin), "calls"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
}

// onlyContainer asserts the workspace has exactly one container, the
// active one, named <project>-<id12>, and one state record.
func onlyContainer(t *testing.T, root, id string) *Info {
	t.Helper()
	infos, err := ListWorkspace(id)
	if err != nil {
		t.Fatal(err)
	}
	st, _ := envstate.Load(id)
	if len(infos) != 1 || st == nil || len(st.Generations) != 1 || st.Operation != nil || !infos[0].SameID(st.ContainerID) {
		t.Fatalf("want exactly one active container: %d containers, state %+v", len(infos), st)
	}
	if want := workspace.ContainerName(root, "default"); infos[0].Name != want {
		t.Fatalf("container name %s, want %s", infos[0].Name, want)
	}
	return &infos[0]
}

func TestResetDiscardsWritableLayerAfterConfirmation(t *testing.T) {
	root, id, old := unifiedFixture(t)
	clearCalls(t)
	// Non-interactive without --yes: refused before anything changes.
	_, err := Reset(root, "default", "img:tag", Options{}, io.Discard)
	var need *ConfirmationRequiredError
	if !errors.As(err, &need) || need.Prompt.Kind != "reset" {
		t.Fatalf("reset without confirmation = %v", err)
	}
	declined := Options{Confirm: func(Prompt) (bool, error) { return false, nil }}
	if _, err := Reset(root, "default", "img:tag", declined, io.Discard); !errors.Is(err, ErrDeclined) {
		t.Fatalf("declined reset = %v", err)
	}
	for _, line := range strings.Split(readCalls(t), "\n") {
		if strings.HasPrefix(line, "create ") || strings.HasPrefix(line, "rm ") || strings.HasPrefix(line, "commit ") {
			t.Fatalf("unconfirmed reset changed Docker: %s", line)
		}
	}
	if st, _ := envstate.Load(id); st.Operation != nil || st.ContainerID != old.ID {
		t.Fatalf("unconfirmed reset changed state: %+v", st)
	}
	c, err := Reset(root, "default", "img:tag", Options{Yes: true}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if c.ID == old.ID || c.HomeID() != old.HomeID() || c.SnapshotImage() != "" {
		t.Fatalf("reset did not create a clean container with the same HOME: %+v", c)
	}
	got := onlyContainer(t, root, id)
	if got.ID != c.ID {
		t.Fatalf("active %s, want %s", got.ID, c.ID)
	}
	calls := readCalls(t)
	if strings.Contains(calls, "commit ") || !strings.Contains(calls, "rm -f "+old.ID) {
		t.Fatalf("reset calls:\n%s", calls)
	}
	if _, err := os.Stat(old.RunDir()); !os.IsNotExist(err) {
		t.Fatalf("old run dir kept: %v", err)
	}
	if c.RunDir() == old.RunDir() || !strings.HasPrefix(c.RunDir(), paths.WorkspaceRunRoot(id[:12])) {
		t.Fatalf("run dir %s (old %s)", c.RunDir(), old.RunDir())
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
	if _, err := Reset(root, "default", "img:tag", Options{Yes: true}, io.Discard); err != ErrActiveExec {
		t.Fatalf("reset busy: %v", err)
	}
	if _, err := Upgrade(root, "default", "img:tag", Options{Yes: true}, io.Discard); err != ErrActiveExec {
		t.Fatalf("upgrade busy: %v", err)
	}
	if _, err := ApplyGrant(root, "default", "img:tag", Options{Yes: true}, io.Discard); err != ErrActiveExec {
		t.Fatalf("grant apply busy: %v", err)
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
	if a.Blocked || a.GrantApply || a.Migrate {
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
	if _, err := Upgrade(root, "default", "absent", Options{}, io.Discard); err == nil || !strings.Contains(err.Error(), "agentbox upgrade") {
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
	if _, err := Upgrade(root, "default", "img:tag", Options{Yes: true}, io.Discard); err == nil {
		t.Fatal("upgrade accepted newer protocol")
	}
	if _, err := Reset(root, "default", "img:tag", Options{Yes: true}, io.Discard); err == nil {
		t.Fatal("reset accepted newer protocol")
	}
	writeGrantFile(t, root, mountGrant(canonicalTempDir(t)))
	if _, err := ApplyGrant(root, "default", "img:tag", Options{Yes: true}, io.Discard); err == nil {
		t.Fatal("grant apply accepted newer protocol")
	}
	if _, _, err := Ensure(root, "default", "img:tag", io.Discard); err == nil {
		t.Fatal("session accepted newer protocol")
	}
	after, _ := os.ReadFile(paths.EnvStateFile(id))
	if !bytes.Equal(before, after) {
		t.Fatal("downgraded CLI wrote state")
	}
}

// grant apply saves the writable layer as base + 1 layer, creates the new
// container under a temporary name, removes the old one and renames the
// new one; upgrade does not apply grant changes.
func TestApplyGrantReplacesContainerKeepingWritableLayer(t *testing.T) {
	root, id, old := unifiedFixture(t)
	mount := canonicalTempDir(t)
	writeGrantFile(t, root, mountGrant(mount))
	a := Evaluate(root, "default", "img:tag")
	if !a.GrantApply || !strings.Contains(findingsText(a), "agentbox grant apply") || strings.Contains(findingsText(a), "agentbox upgrade") {
		t.Fatalf("grant change not reported for grant apply: %+v", a.Findings)
	}
	if c, err := Upgrade(root, "default", "img:tag", Options{}, io.Discard); err != nil || c.ID != old.ID {
		t.Fatalf("upgrade applied the grant: %v %+v", err, c)
	}
	clearCalls(t)
	var out bytes.Buffer
	res, err := ApplyGrant(root, "default", "img:tag", Options{Yes: true}, &out)
	if err != nil {
		t.Fatal(err)
	}
	c := res.Container
	if !res.Replaced || c.ID == old.ID || c.SnapshotImage() != "sha256:flat1" || c.Image != "sha256:flat1" {
		t.Fatalf("grant apply did not create from the flattened snapshot: %+v", c)
	}
	onlyContainer(t, root, id)
	calls := readCalls(t)
	commit := strings.Index(calls, "commit ")
	flat := strings.Index(calls, "flatten sha256:snapshot1 base=1 tag="+SnapshotTag(id))
	create := strings.Index(calls, "create --name "+workspace.CandidateName(root, "default"))
	rm := strings.Index(calls, "rm -f "+old.ID)
	rename := strings.Index(calls, "rename ")
	if commit < 0 || flat < commit || create < flat || rm < create || rename < rm {
		t.Fatalf("replacement order wrong:\n%s", calls)
	}
	for _, line := range strings.Split(calls, "\n") {
		if strings.HasPrefix(line, "stop "+old.ID) {
			t.Fatalf("old container was stopped before the new one was ready:\n%s", calls)
		}
	}
	text := out.String()
	for _, want := range []string{"applying grant ", "1 mount added", "saving container changes (base img:tag + 1 layer)", "creating new container " + old.Name, "removing old container", "grant applied"} {
		if !strings.Contains(text, want) {
			t.Fatalf("output lacks %q:\n%s", want, text)
		}
	}
	for _, banned := range []string{"recreat", "rebuil", "generation"} {
		if strings.Contains(strings.ToLower(text), banned) {
			t.Fatalf("output mentions %q:\n%s", banned, text)
		}
	}
	if a := Evaluate(root, "default", "img:tag"); a.GrantApply {
		t.Fatalf("creation parameters still differ: %+v", a.Findings)
	}
	// Nothing left to apply: no Docker changes.
	clearCalls(t)
	res, err = ApplyGrant(root, "default", "img:tag", Options{}, io.Discard)
	if err != nil || res.Replaced || strings.Contains(readCalls(t), "commit ") {
		t.Fatalf("second grant apply: %v %+v\n%s", err, res, readCalls(t))
	}
}

// Only session-level keys changed: the container is left alone.
func TestApplyGrantPermissionOnlyKeepsContainer(t *testing.T) {
	root, _, old := unifiedFixture(t)
	writeGrantFile(t, root, "permission = \"ask\"\n")
	clearCalls(t)
	res, err := ApplyGrant(root, "default", "img:tag", Options{}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if res.Replaced || res.Container.ID != old.ID || strings.Contains(readCalls(t), "create ") {
		t.Fatalf("permission change replaced the container: %+v\n%s", res, readCalls(t))
	}
}

func TestApplyGrantNotCreated(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	root := t.TempDir()
	id := workspace.ID(root, "default")
	startEnsureDocker(t, id, root)
	var out bytes.Buffer
	res, err := ApplyGrant(root, "default", "img:tag", Options{}, &out)
	if err != nil || !res.NotCreated || res.Container != nil || !strings.Contains(out.String(), "applies when the container is created") {
		t.Fatalf("not created: %+v %v\n%s", res, err, out.String())
	}
}

// Failures keep the old container running and the journal; rerunning the
// same command resumes.
func TestApplyGrantFailureResumes(t *testing.T) {
	for _, tc := range []struct{ name, flag, phase string }{
		{"commit", "fail-commit", envstate.PhaseCommit},
		{"flatten", "fail-flatten", envstate.PhaseCommit},
		{"creating", "fail-start-" + "cid2", envstate.PhaseCreating},
		{"rename", "fail-rename", envstate.PhaseSwitching},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, id, old := unifiedFixture(t)
			writeGrantFile(t, root, mountGrant(canonicalTempDir(t)))
			dir := filepath.Dir(dockerBin)
			os.WriteFile(filepath.Join(dir, tc.flag), nil, 0o600)
			if _, err := applyGrant(root); err == nil {
				t.Fatal("injected failure ignored")
			}
			st, _ := envstate.Load(id)
			if st.Operation == nil || st.Operation.Kind != envstate.OpReplace || st.Operation.Command != "grant apply" || st.Operation.Status != envstate.StatusFailed || st.Operation.Phase != tc.phase {
				t.Fatalf("journal %+v", st.Operation)
			}
			if tc.phase != envstate.PhaseSwitching {
				if c, err := inspectByNameOrID(old.ID); err != nil || c == nil || !c.Running() || st.ContainerID != old.ID {
					t.Fatalf("old container not kept running: %+v %v", c, err)
				}
			}
			a := Evaluate(root, "default", "img:tag")
			if !a.Blocked || !strings.Contains(a.Messages(), "agentbox grant apply") {
				t.Fatalf("assessment %+v", a.Findings)
			}
			if _, _, err := Ensure(root, "default", "img:tag", io.Discard); err == nil || !strings.Contains(err.Error(), "agentbox grant apply") {
				t.Fatalf("session during failed grant apply: %v", err)
			}
			if _, err := Upgrade(root, "default", "img:tag", Options{Yes: true}, io.Discard); err == nil {
				t.Fatal("upgrade overwrote the grant apply journal")
			}
			os.Remove(filepath.Join(dir, tc.flag))
			c, err := applyGrant(root)
			if err != nil {
				t.Fatal(err)
			}
			got := onlyContainer(t, root, id)
			if got.ID != c.ID || c.SnapshotImage() == "" {
				t.Fatalf("resume result %+v", c)
			}
		})
	}
}

func TestApplyGrantShadowNeedsConfirmation(t *testing.T) {
	root, id, old := unifiedFixture(t)
	dir := filepath.Dir(dockerBin)
	mount := canonicalTempDir(t)
	writeGrantFile(t, root, "[[mount]]\npath = "+strconv.Quote(mount)+"\n")
	os.WriteFile(filepath.Join(dir, "exists-yes"), nil, 0600)
	_, err := ApplyGrant(root, "default", "img:tag", Options{}, io.Discard)
	var need *ConfirmationRequiredError
	if !errors.As(err, &need) || need.Prompt.Kind != "shadow" || len(need.Prompt.Items) != 1 || !strings.Contains(need.Prompt.Items[0], mount) || need.Prompt.Question != "Continue?" {
		t.Fatalf("shadow without confirmation: %v", err)
	}
	st, _ := envstate.Load(id)
	if len(st.Generations) != 1 || st.Operation != nil || st.ContainerID != old.ID {
		t.Fatal("unconfirmed shadow changed state")
	}
	asked := 0
	opts := Options{Confirm: func(p Prompt) (bool, error) { asked++; return p.Kind == "shadow", nil }}
	if _, err := ApplyGrant(root, "default", "img:tag", opts, io.Discard); err != nil || asked != 1 {
		t.Fatalf("confirmed shadow: %v (asked %d)", err, asked)
	}
}

func TestUnifiedHelperFailureIsRecoverable(t *testing.T) {
	root, id, _ := unifiedFixture(t)
	st, _ := envstate.Load(id)
	st.HelperProtocol = 1
	envstate.Save(id, st)
	// The stub cannot copy a binary: failure must preserve its helper operation.
	if _, err := Upgrade(root, "default", "img:tag", Options{}, io.Discard); err == nil {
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
	if _, err := Upgrade(root, "default", "img:tag", Options{}, io.Discard); err != nil {
		t.Fatal(err)
	}
	st, _ = envstate.Load(id)
	if st.Operation != nil {
		t.Fatal("helper retry did not clear operation")
	}
}

// Across epochs upgrade discards the writable layer, so it asks first.
// stubReplay replaces the cross-epoch replay with a plan of one apt
// package; failed makes the replay report it as failed.
func stubReplay(t *testing.T, failed bool) *int {
	t.Helper()
	oldP, oldR := replayPrepare, replayRun
	t.Cleanup(func() { replayPrepare, replayRun = oldP, oldR })
	runs := 0
	replayPrepare = func(_ context.Context, in replay.PlanInput) (*replay.Plan, error) {
		return &replay.Plan{Version: 1, Source: in.Source, AptInstall: []replay.AptChange{{Name: "htop"}}}, nil
	}
	replayRun = func(_ context.Context, in replay.RunInput) (*replay.Report, error) {
		runs++
		if j, err := replay.LoadJournal(in.Dir); err != nil || j == nil || j.Source != in.Source || len(j.Plan.AptInstall) != 1 {
			t.Errorf("replay journal %+v %v for source %s", j, err, in.Source)
		}
		item := replay.Item{Name: "htop"}
		if failed {
			return &replay.Report{Failed: []replay.Item{item}}, nil
		}
		return &replay.Report{Restored: []replay.Item{item}}, nil
	}
	return &runs
}

func crossEpochFixture(t *testing.T) (string, string, *Info) {
	t.Helper()
	root, id, old := unifiedFixture(t)
	dir := filepath.Dir(dockerBin)
	os.WriteFile(filepath.Join(dir, "image-labels.json"), []byte(`{"io.agentbox.helper-protocol":"5","io.agentbox.compat-epoch":"2","io.agentbox.revision":"1"}`), 0600)
	if err := cacheRelease(testPublishedImage, &release.Manifest{SchemaVersion: 1, CompatEpoch: 2, Revision: 1}); err != nil {
		t.Fatal(err)
	}
	return root, id, old
}

// A failed replay keeps the old container and the journal; the rerun
// replays again and only then removes the old container.
func TestCrossEpochReplayFailureKeepsOldContainer(t *testing.T) {
	runs := stubReplay(t, true)
	root, id, old := crossEpochFixture(t)
	if _, err := Upgrade(root, "default", testPublishedImage, Options{Yes: true}, io.Discard); err == nil || !strings.Contains(err.Error(), "rerun `agentbox upgrade`") {
		t.Fatalf("failed replay: %v", err)
	}
	if c, _ := inspectByNameOrID(old.ID); c == nil {
		t.Fatal("failed replay removed the old container")
	}
	if st, _ := envstate.Load(id); st.Operation == nil || st.ContainerID != old.ID {
		t.Fatalf("failed replay state: %+v", st)
	}
	*runs = 0
	runs = stubReplay(t, false)
	c, err := Upgrade(root, "default", testPublishedImage, Options{}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if *runs != 1 || c.ID == old.ID {
		t.Fatalf("resumed replay runs=%d container=%s", *runs, c.ID)
	}
	onlyContainer(t, root, id)
}

func TestCrossEpochUpgradeAsksBeforeDiscarding(t *testing.T) {
	runs := stubReplay(t, false)
	root, id, old := unifiedFixture(t)
	dir := filepath.Dir(dockerBin)
	os.WriteFile(filepath.Join(dir, "image-labels.json"), []byte(`{"io.agentbox.helper-protocol":"5","io.agentbox.compat-epoch":"2","io.agentbox.revision":"1"}`), 0600)
	if err := cacheRelease(testPublishedImage, &release.Manifest{SchemaVersion: 1, CompatEpoch: 2, Revision: 1}); err != nil {
		t.Fatal(err)
	}
	if a := Evaluate(root, "default", testPublishedImage); !a.Upgrade || !a.Rebuild || strings.Contains(findingsText(a), "--rebuild") {
		t.Fatalf("assessment %+v", a.Findings)
	}
	_, err := Upgrade(root, "default", testPublishedImage, Options{}, io.Discard)
	var need *ConfirmationRequiredError
	if !errors.As(err, &need) || need.Prompt.Kind != "cross-epoch" || !strings.Contains(need.Prompt.Summary, "creates a new system environment") || !strings.Contains(need.Prompt.Summary, "Will try to restore: 1 apt package") {
		t.Fatalf("implicit cross-epoch upgrade: %v", err)
	}
	if st, _ := envstate.Load(id); st.Operation != nil || st.ContainerID != old.ID {
		t.Fatalf("unconfirmed upgrade changed state: %+v", st)
	}
	c, err := Upgrade(root, "default", testPublishedImage, Options{Yes: true}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if c.ID == old.ID || c.SnapshotImage() != "" {
		t.Fatal("cross-epoch upgrade merged the old writable layer")
	}
	if *runs != 1 {
		t.Fatalf("replay ran %d times", *runs)
	}
	onlyContainer(t, root, id)
	st, _ := envstate.Load(id)
	if st.CompatEpoch != 2 || st.BaseImage != testPublishedImage {
		t.Fatalf("epoch state %+v", st)
	}
	if strings.Contains(readCalls(t), "commit ") {
		t.Fatal("cross-epoch upgrade committed the writable layer")
	}
}
func TestUnifiedFutureSchemaRefusesWrites(t *testing.T) {
	root, id, _ := unifiedFixture(t)
	st, _ := envstate.Load(id)
	st.SchemaVersion = envstate.SchemaVersion + 1
	before, _ := json.Marshal(st)
	os.WriteFile(paths.EnvStateFile(id), before, 0600)
	if _, err := Upgrade(root, "default", "img:tag", Options{Yes: true}, io.Discard); err == nil {
		t.Fatal("future schema upgrade allowed")
	}
	if _, err := Reset(root, "default", "img:tag", Options{Yes: true}, io.Discard); err == nil {
		t.Fatal("future schema reset allowed")
	}
	if _, err := ApplyGrant(root, "default", "img:tag", Options{Yes: true}, io.Discard); err == nil {
		t.Fatal("future schema grant apply allowed")
	}
	if a := Evaluate(root, "default", "img:tag"); !a.Blocked || !strings.Contains(a.Messages(), "newer Agentbox CLI") {
		t.Fatalf("future schema assessment: %+v", a)
	}
	after, _ := os.ReadFile(paths.EnvStateFile(id))
	if !bytes.Equal(before, after) {
		t.Fatal("future schema overwritten")
	}
}

// After a replacement only images still referenced survive: the previous
// snapshot goes, the new one and other workspaces' references stay.
func TestReplacementPrunesUnreferencedSnapshots(t *testing.T) {
	root, id, _ := unifiedFixture(t)
	writeGrantFile(t, root, mountGrant(canonicalTempDir(t)))
	if _, err := applyGrant(root); err != nil {
		t.Fatal(err)
	}
	// Another workspace's interrupted operation references sha256:other.
	envstate.Save("other", &envstate.File{Operation: &envstate.Operation{Kind: envstate.OpReplace, Status: envstate.StatusFailed, SnapshotImageID: "sha256:other"}})
	fakeSnapshots(t, id, map[string]string{"sha256:flat1": "", "sha256:flat2": "", "sha256:other": ""})
	writeGrantFile(t, root, mountGrant(canonicalTempDir(t), canonicalTempDir(t)))
	clearCalls(t)
	c, err := applyGrant(root)
	if err != nil {
		t.Fatal(err)
	}
	if c.SnapshotImage() != "sha256:flat2" {
		t.Fatalf("snapshot %s", c.SnapshotImage())
	}
	calls := readCalls(t)
	if !strings.Contains(calls, "image rm sha256:flat1") || strings.Contains(calls, "image rm sha256:flat2") || strings.Contains(calls, "image rm sha256:other") {
		t.Fatalf("pruned the wrong images:\n%s", calls)
	}
}

// Real Docker reports the HOME volume as Mode "z"; a freshly created
// container must not look like it needs grant apply, and upgrade must not
// save it.
func TestUnifiedFreshContainerConverges(t *testing.T) {
	root, id, c := unifiedFixture(t)
	st, _ := envstate.Load(id)
	if a := EvaluateExisting(root, "default", "img:tag", c, st); a.GrantApply || a.Upgrade {
		t.Fatalf("fresh container reports pending changes: %+v", a.Findings)
	}
	callfile := filepath.Join(filepath.Dir(dockerBin), "calls")
	os.WriteFile(callfile, nil, 0o600)
	got, err := Upgrade(root, "default", "img:tag", Options{}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	calls, _ := os.ReadFile(callfile)
	if strings.Contains(string(calls), "commit ") || got.ID != c.ID {
		t.Fatalf("upgrade replaced a current container: id %s -> %s\n%s", c.ID, got.ID, calls)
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
// make pruning fail; its references are honoured or the snapshot is kept.
func TestSnapshotProtectedReadsOtherWorkspaceSchemas(t *testing.T) {
	unifiedFixture(t)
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
		{`{"schemaVersion":4,"operation":{"kind":"replace","commitImageId":"sha256:snap"}}`, true, false},
		{`{"schemaVersion":99}`, true, true},
	} {
		if err := os.WriteFile(paths.EnvStateFile("other"), []byte(tc.other), 0o600); err != nil {
			t.Fatal(err)
		}
		got, unknown, err := snapshotProtected("sha256:snap", "")
		if err != nil || got != tc.protected || (unknown != "") != tc.unknown {
			t.Errorf("%s: protected = %v, %q, %v; want %v", tc.other, got, unknown, err, tc.protected)
		}
	}
}

// The classic image store refuses to delete an image with child images;
// pruning retries child first and gives up with a warning, not an error.
func TestPruneKeepsImagesWithChildren(t *testing.T) {
	_, id, _ := unifiedFixture(t)
	os.WriteFile(filepath.Join(filepath.Dir(dockerBin), "ps"), nil, 0o600)
	fakeSnapshots(t, id, map[string]string{"sha256:parent": "", "sha256:child": ""})
	os.WriteFile(filepath.Join(filepath.Dir(dockerBin), "rmi-dependent"), nil, 0o600)
	var out bytes.Buffer
	pruneWorkspaceSnapshots(id, &out)
	if !strings.Contains(out.String(), "2 old images are still used by other images and were kept") {
		t.Fatalf("output:\n%s", out.String())
	}
}

func TestUpgradeHintNamesOneCommand(t *testing.T) {
	if h := (Assessment{Upgrade: true}).UpgradeHint(); !strings.HasSuffix(h, "run `agentbox upgrade`") {
		t.Errorf("hint = %q", h)
	}
	if h := (Assessment{GrantApply: true}).UpgradeHint(); !strings.HasSuffix(h, "run `agentbox grant apply`") {
		t.Errorf("grant hint = %q", h)
	}
	if h := (Assessment{Upgrade: true, Rebuild: true}).UpgradeHint(); strings.Contains(h, "--rebuild") {
		t.Errorf("rebuild hint = %q", h)
	}
}
