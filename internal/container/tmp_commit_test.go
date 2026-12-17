//go:build darwin || linux

package container

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/KeithCoreDumped/agentbox/internal/envstate"
	"github.com/KeithCoreDumped/agentbox/internal/grants"
	"github.com/KeithCoreDumped/agentbox/internal/homes"
)

// A stopped container whose bind source
// is gone cannot start, so its /tmp is kept in the commit when the
// replacement drops that source.

func rwMountGrant(paths ...string) string {
	var b strings.Builder
	for _, p := range paths {
		fmt.Fprintf(&b, "[[mount]]\npath = %q\nmode = \"rw\"\n", p)
	}
	return b.String()
}

// tmpTransferLog records the /tmp helper staging and actions.
type tmpTransferLog struct{ staged, actions []string }

func recordTmpTransfer(t *testing.T) *tmpTransferLog {
	t.Helper()
	log := &tmpTransferLog{}
	prevHelper, prevExec := tmpHelper, tmpExec
	tmpHelper = func(c Info, image, dir, token string) (string, func(), error) {
		log.staged = append(log.staged, c.ID)
		return prevHelper(c, image, dir, token)
	}
	tmpExec = func(ctx context.Context, c Info, helper, action string, in io.Reader, out io.Writer) (transferStats, error) {
		log.actions = append(log.actions, c.ID+" "+action)
		return prevExec(ctx, c, helper, action, in, out)
	}
	t.Cleanup(func() { tmpHelper, tmpExec = prevHelper, prevExec })
	return log
}

// stoppedWithMissingSource creates a workspace whose container binds the
// rw grant sources, stops it, deletes the first source and rewrites the
// grant to keep. Docker refuses to start the old container, as it does
// without its source.
func stoppedWithMissingSource(t *testing.T, sources int, keep func(all []string) []string) (root, id string, old *Info, all []string) {
	t.Helper()
	root, id, _ = unifiedFixture(t)
	for range sources {
		all = append(all, grantMountFixture(t))
	}
	writeGrantFile(t, root, rwMountGrant(all...))
	old, err := applyGrant(root)
	if err != nil {
		t.Fatal(err)
	}
	if err := Stop(old.ID); err != nil {
		t.Fatal(err)
	}
	if old, err = Find(id); err != nil || old.Running() {
		t.Fatalf("fixture did not stop: %v", err)
	}
	if err := os.RemoveAll(all[0]); err != nil {
		t.Fatal(err)
	}
	writeGrantFile(t, root, rwMountGrant(keep(all)...))
	if err := os.WriteFile(filepath.Join(filepath.Dir(dockerBin), "fail-start-"+old.ID), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	statBindSource = os.Stat
	clearCalls(t)
	return root, id, old, all
}

func dropFirst(all []string) []string { return all[1:] }

// checkFlattenKeepsTmp wraps the flatten stub: the journal is marked
// tmpInCommit when the snapshot is made, and flattening keeps /tmp.
func checkFlattenKeepsTmp(t *testing.T, id string) *int {
	t.Helper()
	n := 0
	prev := flattenImage
	flattenImage = func(commit string, base []string, tag string, labels map[string]string, tr snapshotTransfer) (string, error) {
		n++
		st, err := envstate.Load(id)
		if err != nil || st == nil || st.Operation == nil || !st.Operation.TmpInCommit || st.Operation.TmpToken == "" || st.Operation.TmpCleared {
			t.Errorf("journal at flatten: %v %+v", err, opOf(st))
		}
		if tr.excludeTmp {
			t.Error("flatten excludes /tmp")
		}
		if fi, err := os.Stat(tr.dir); err != nil || !fi.IsDir() {
			t.Errorf("flatten spool directory: %v", err)
		}
		return prev(commit, base, tag, labels, tr)
	}
	t.Cleanup(func() { flattenImage = prev })
	return &n
}

func hasBindSource(c *Info, src string) bool {
	for _, m := range c.HostMounts {
		if m.Type == "bind" && m.Source == src {
			return true
		}
	}
	return false
}

// Acceptance 19 (rw grant source): grant apply drops the missing source and
// replaces the stopped container without starting it.
func TestTmpInCommitWhenDroppedSourceIsMissing(t *testing.T) {
	root, id, old, all := stoppedWithMissingSource(t, 1, dropFirst)
	log := recordTmpTransfer(t)
	flattened := checkFlattenKeepsTmp(t, id)
	var prompts []Prompt
	res, err := ApplyGrant(root, "default", "img:tag", Options{Confirm: func(p Prompt) (bool, error) {
		prompts = append(prompts, p)
		return true, nil
	}}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if len(prompts) != 1 || prompts[0].Estimate == nil || !prompts[0].Estimate.TmpUnknown ||
		!strings.Contains(prompts[0].Text(), "/tmp                     unknown  (container cannot start; saved with other changes)") {
		t.Fatalf("prompts %+v", prompts)
	}
	calls := readCalls(t)
	if strings.Contains(calls, "start "+old.ID) {
		t.Fatalf("old container started:\n%s", calls)
	}
	if !strings.Contains(calls, "commit ") || !strings.Contains(calls, " "+old.ID+"\n") {
		t.Fatalf("old container not committed:\n%s", calls)
	}
	if *flattened != 1 || !strings.Contains(calls, "exclude-tmp=false") {
		t.Fatalf("flatten %d:\n%s", *flattened, calls)
	}
	if len(log.staged) != 0 || len(log.actions) != 0 {
		t.Fatalf("/tmp transfer ran: %+v", log)
	}
	c := onlyContainer(t, root, id)
	if !res.Replaced || c.ID == old.ID || c.Running() || c.SnapshotImage() == "" || hasBindSource(c, all[0]) {
		t.Fatalf("new container %+v", c)
	}
	if _, err := os.Lstat(all[0]); !os.IsNotExist(err) {
		t.Fatalf("missing source was created: %v", err)
	}
	st, _ := envstate.Load(id)
	if st.Operation != nil {
		t.Fatalf("journal left: %+v", st.Operation)
	}
	if entries, _ := os.ReadDir(tmpSpoolRoot(t)); len(entries) != 0 {
		t.Fatalf("temporary files left: %v", entries)
	}
}

// tmpSpoolRoot is the parent of the operation spool directories.
func tmpSpoolRoot(t *testing.T) string {
	t.Helper()
	op := &envstate.Operation{TmpToken: strings.Repeat("0", 32)}
	dir, err := tmpOperationDir(op)
	if err != nil {
		t.Fatal(err)
	}
	return filepath.Dir(dir)
}

// Acceptance 19: the confirmation does not start the container; /tmp is
// unknown and the whole writable layer counts as other changes.
func TestMeasureReplacementTmpInCommit(t *testing.T) {
	fakeDocker(t, `#!/bin/sh
echo "$@" >> "$(dirname "$0")/calls"
case "$1 $2" in
  "container inspect") echo 5000000 ;;
  "image inspect") echo 1000 ;;
esac
`)
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	c := Info{ID: "cid1", Name: "n", State: "exited", ImageID: "sha256:base"}
	e, err := measureReplacement(c, "", true)
	if err != nil {
		t.Fatal(err)
	}
	// The first commit adds the only layer above the base: no flatten, no
	// host space beyond the fixed reserve.
	if !e.TmpUnknown || e.Tmp != 0 || e.Other != 5000000 || e.Flatten || e.Space != 64<<20 {
		t.Fatalf("estimate %+v", e)
	}
	calls, _ := os.ReadFile(filepath.Join(filepath.Dir(dockerBin), "calls"))
	if strings.Contains(string(calls), "start") || strings.Contains(string(calls), "exec") {
		t.Fatalf("container started or entered:\n%s", calls)
	}
	items := e.Items()
	if items[0] != "/tmp                     unknown  (container cannot start; saved with other changes)" ||
		items[1] != "other changes            5.0 MB" {
		t.Fatalf("items %q", items)
	}
	// An --all total that mixes measured and unknown /tmp says so.
	if got := (ReplacementEstimate{Tmp: 2e6, TmpUnknown: true}).Items()[0]; !strings.Contains(got, "2.0 MB + unknown") {
		t.Fatal(got)
	}
	// Not enough space still refuses before the confirmation.
	old := estimateReplacement
	t.Cleanup(func() { estimateReplacement = old })
	estimateReplacement = func(Info, string, bool) (ReplacementEstimate, error) {
		return ReplacementEstimate{Other: 10, Space: 100, Free: 50, TmpUnknown: true}, nil
	}
	p := &Plan{Workspace: "/ws"}
	if err := addReplacementPrompt(p, c, nil, "/ws", grants.Grant{}); err == nil || !strings.Contains(err.Error(), "temporary host space") || len(p.Prompts) != 0 {
		t.Fatalf("space check: %v %+v", err, p.Prompts)
	}
}

// Acceptance 19, 22: only a stopped container whose missing sources are all
// dropped falls back; a source the new container still mounts does not.
func TestTmpCommitFallbackCondition(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	statBindSource = os.Stat
	t.Cleanup(func() { statBindSource = os.Stat })
	root := canonicalTempDir(t)
	kept := canonicalTempDir(t)
	gone := filepath.Join(canonicalTempDir(t), "gone")
	old := Info{ID: "cid1", Name: "n", State: "exited", HostMounts: []homes.Mount{
		{Type: "bind", Source: root, Target: root},
		{Type: "bind", Source: kept, Target: kept},
		{Type: "bind", Source: gone, Target: gone},
	}}
	without := grants.Grant{Mounts: []grants.Mount{{Path: kept, Mode: grants.MountModeRW}}}
	with := grants.Grant{Mounts: []grants.Mount{{Path: kept, Mode: grants.MountModeRW}, {Path: gone, Mode: grants.MountModeRW}}}
	if !tmpCommitFallback(root, old, without, "/run/x") {
		t.Fatal("dropped missing source does not fall back")
	}
	// upgrade, or a grant that keeps the mount: the new container would
	// fail to start as well.
	if tmpCommitFallback(root, old, with, "/run/x") {
		t.Fatal("still planned source falls back")
	}
	running := old
	running.State = "running"
	if tmpCommitFallback(root, running, without, "/run/x") {
		t.Fatal("running container falls back")
	}
	present := old
	present.HostMounts = present.HostMounts[:2]
	if tmpCommitFallback(root, present, without, "/run/x") {
		t.Fatal("container with all sources falls back")
	}
	// The planned missing source keeps the start error of the estimate.
	prev := estimateReplacement
	t.Cleanup(func() { estimateReplacement = prev })
	estimateReplacement = measureReplacement
	p := &Plan{Workspace: root}
	if err := addReplacementPrompt(p, old, nil, root, with); err == nil || !strings.Contains(err.Error(), "bind mount source "+gone+" is missing") || p.tmpInCommit {
		t.Fatalf("estimate with a planned missing source: %v", err)
	}
	if got := checkBindSources(old); got == nil || !strings.Contains(got.Error(), "restore "+gone+", or remove it from the grant and run `agentbox grant apply`") {
		t.Fatalf("start error changed: %v", got)
	}
}

// Acceptance 22: a missing source the grant still mounts fails before
// confirmation (the grant itself no longer validates) and is not saved.
func TestTmpInCommitNotUsedForPlannedSource(t *testing.T) {
	root, id, old, all := stoppedWithMissingSource(t, 2, func(all []string) []string { return all[:1] })
	estimateReplacement = measureReplacement
	asked := false
	_, err := ApplyGrant(root, "default", "img:tag", Options{Confirm: func(Prompt) (bool, error) {
		asked = true
		return true, nil
	}}, io.Discard)
	if err == nil || !strings.Contains(err.Error(), all[0]) {
		t.Fatalf("apply with a planned missing source: %v", err)
	}
	if asked {
		t.Fatal("confirmation asked")
	}
	if calls := readCalls(t); strings.Contains(calls, "start "+old.ID) || strings.Contains(calls, "commit ") {
		t.Fatalf("old container touched:\n%s", calls)
	}
	if st, _ := envstate.Load(id); st.Operation != nil {
		t.Fatalf("journal written: %+v", st.Operation)
	}
	if c := onlyContainer(t, root, id); c.ID != old.ID || c.Running() {
		t.Fatalf("container changed: %+v", c)
	}
}

// Acceptance 22: other start failures keep the error before confirmation.
func TestTmpInCommitNotUsedForOtherStartFailures(t *testing.T) {
	root, id, _ := unifiedFixture(t)
	writeGrantFile(t, root, "shm_size = \"1g\"\n")
	old, err := Find(id)
	if err != nil || Stop(old.ID) != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(filepath.Dir(dockerBin), "fail-start-"+old.ID), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	estimateReplacement = measureReplacement
	clearCalls(t)
	if _, err := applyGrant(root); err == nil || !strings.Contains(err.Error(), "starting stopped container") {
		t.Fatalf("apply with an unstartable container: %v", err)
	}
	if calls := readCalls(t); strings.Contains(calls, "commit ") {
		t.Fatalf("committed:\n%s", calls)
	}
	if st, _ := envstate.Load(id); st.Operation != nil {
		t.Fatalf("journal written: %+v", st.Operation)
	}
}

// Acceptance 21: a failure on the fallback path leaves the old container
// stopped with its /tmp, imports nothing back, and a rerun finishes.
func TestTmpInCommitFailureKeepsSource(t *testing.T) {
	for _, fail := range []string{"fail-commit", "fail-flatten"} {
		t.Run(fail, func(t *testing.T) {
			root, id, old, _ := stoppedWithMissingSource(t, 1, dropFirst)
			log := recordTmpTransfer(t)
			marker := filepath.Join(filepath.Dir(dockerBin), fail)
			if err := os.WriteFile(marker, nil, 0o644); err != nil {
				t.Fatal(err)
			}
			if _, err := applyGrant(root); err == nil {
				t.Fatal("apply succeeded")
			}
			if c := onlyContainer2(t, id); c.ID != old.ID || c.Running() {
				t.Fatalf("old container changed: %+v", c)
			}
			st, _ := envstate.Load(id)
			if st.Operation == nil || !st.Operation.TmpInCommit || st.Operation.TmpCleared || st.Operation.TmpArchive != "" {
				t.Fatalf("journal %+v", st.Operation)
			}
			if err := os.Remove(marker); err != nil {
				t.Fatal(err)
			}
			if _, err := applyGrant(root); err != nil {
				t.Fatal(err)
			}
			if calls := readCalls(t); strings.Contains(calls, "start "+old.ID) {
				t.Fatalf("old container started:\n%s", calls)
			}
			if len(log.staged) != 0 || len(log.actions) != 0 {
				t.Fatalf("/tmp transfer or restore ran: %+v", log)
			}
			if c := onlyContainer(t, root, id); c.ID == old.ID {
				t.Fatal("not replaced")
			}
		})
	}
}

// onlyContainer2 returns the single container of id while a journal may
// still be recorded.
func onlyContainer2(t *testing.T, id string) Info {
	t.Helper()
	infos, err := ListWorkspace(id)
	if err != nil || len(infos) != 1 {
		t.Fatalf("containers %v %+v", err, infos)
	}
	return infos[0]
}

// Acceptance 20: a source that goes missing after planning, before the
// export, switches the resumed journal to tmpInCommit.
func TestTmpInCommitResumeSwitchesBeforeExport(t *testing.T) {
	root, id, _ := unifiedFixture(t)
	mount := grantMountFixture(t)
	writeGrantFile(t, root, rwMountGrant(mount))
	old, err := applyGrant(root)
	if err != nil || Stop(old.ID) != nil {
		t.Fatal(err)
	}
	writeGrantFile(t, root, "")
	// The first attempt stops before exporting /tmp.
	prevHelper := tmpHelper
	tmpHelper = func(Info, string, string, string) (string, func(), error) {
		return "", nil, errors.New("helper interrupted")
	}
	if _, err := applyGrant(root); err == nil || !strings.Contains(err.Error(), "helper interrupted") {
		t.Fatalf("first attempt: %v", err)
	}
	tmpHelper = prevHelper
	st, _ := envstate.Load(id)
	if st.Operation == nil || st.Operation.TmpInCommit || st.Operation.TmpArchive != "" || st.Operation.TmpCleared {
		t.Fatalf("journal after first attempt %+v", st.Operation)
	}
	if old, err = Find(id); err != nil || old.Running() {
		t.Fatalf("old container left running: %v", err)
	}
	if err := os.RemoveAll(mount); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(filepath.Dir(dockerBin), "fail-start-"+old.ID), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	statBindSource = os.Stat
	log := recordTmpTransfer(t)
	flattened := checkFlattenKeepsTmp(t, id)
	clearCalls(t)
	if _, err := applyGrant(root); err != nil {
		t.Fatal(err)
	}
	if calls := readCalls(t); strings.Contains(calls, "start "+old.ID) || *flattened != 1 {
		t.Fatalf("resume did not switch (flatten %d):\n%s", *flattened, calls)
	}
	if len(log.actions) != 0 {
		t.Fatalf("/tmp transfer ran: %+v", log)
	}
	if c := onlyContainer(t, root, id); c.ID == old.ID || hasBindSource(c, mount) {
		t.Fatalf("new container %+v", c)
	}
}

// Acceptance 20: once /tmp was cleared the journal keeps the transfer flow
// and reports the start error; the archive stays for recovery.
func TestTmpInCommitNoSwitchAfterClear(t *testing.T) {
	root, id, old, _ := stoppedWithMissingSource(t, 1, dropFirst)
	st, _ := envstate.Load(id)
	if err := beginReplace(root, "default", id, *old, st, replaceSpec{kind: envstate.OpReplace, command: "grant apply", image: "sha256:deadbeef"}); err != nil {
		t.Fatal(err)
	}
	op := st.Operation
	dir, err := tmpOperationDir(op)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	archive := filepath.Join(dir, "tmp.tar")
	if err := os.WriteFile(archive, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	op.TmpArchive, op.TmpSHA256 = archive, "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
	op.TmpClearing, op.TmpCleared = true, true
	if err := envstate.Save(id, st); err != nil {
		t.Fatal(err)
	}
	log := recordTmpTransfer(t)
	_, err = applyGrant(root)
	if err == nil || !strings.Contains(err.Error(), "recovering /tmp from "+archive) || !strings.Contains(err.Error(), "bind mount source") {
		t.Fatalf("resume after clear: %v", err)
	}
	st, _ = envstate.Load(id)
	if st.Operation == nil || st.Operation.TmpInCommit || !st.Operation.TmpCleared {
		t.Fatalf("journal switched: %+v", st.Operation)
	}
	if _, err := os.Stat(archive); err != nil {
		t.Fatalf("archive removed: %v", err)
	}
	if calls := readCalls(t); strings.Contains(calls, "commit ") || strings.Contains(calls, "start "+old.ID) || len(log.actions) != 0 {
		t.Fatalf("resume acted:\n%s\n%+v", calls, log)
	}
}

// Acceptance 23: an unmarked journal whose container can start keeps the
// /tmp transfer, and the field is optional in the journal.
func TestUnmarkedJournalKeepsTmpTransfer(t *testing.T) {
	root, id, _ := unifiedFixture(t)
	old, err := Find(id)
	if err != nil || Stop(old.ID) != nil {
		t.Fatal(err)
	}
	writeGrantFile(t, root, "shm_size = \"1g\"\n")
	st, _ := envstate.Load(id)
	if err := beginReplace(root, "default", id, *old, st, replaceSpec{kind: envstate.OpReplace, command: "grant apply", image: "sha256:deadbeef"}); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(st.Operation)
	if err != nil || strings.Contains(string(raw), "tmpInCommit") || st.Operation.TmpToken == "" {
		t.Fatalf("journal %s %v", raw, err)
	}
	log := recordTmpTransfer(t)
	clearCalls(t)
	if _, err := applyGrant(root); err != nil {
		t.Fatal(err)
	}
	calls := readCalls(t)
	if !strings.Contains(calls, "start "+old.ID) || !strings.Contains(calls, "exclude-tmp=true") {
		t.Fatalf("transfer flow not used:\n%s", calls)
	}
	want := []string{old.ID + " --tmp-export", old.ID + " --tmp-clear"}
	if len(log.actions) != 3 || log.actions[0] != want[0] || log.actions[1] != want[1] || !strings.HasSuffix(log.actions[2], " --tmp-import") {
		t.Fatalf("actions %q", log.actions)
	}
	onlyContainer(t, root, id)
}

// Acceptance 24: dropping the missing source and adding a new mount in one
// apply succeeds. The content check cannot start the old container, so the
// new mount is listed as not checked instead of refusing.
func TestTmpInCommitAddsMountWithoutShadowCheck(t *testing.T) {
	added := ""
	root, id, old, _ := stoppedWithMissingSource(t, 1, func(all []string) []string {
		added = grantMountFixture(t)
		return append(all[1:], added)
	})
	flattened := checkFlattenKeepsTmp(t, id)
	var prompts []Prompt
	res, err := ApplyGrant(root, "default", "img:tag", Options{Confirm: func(p Prompt) (bool, error) {
		prompts = append(prompts, p)
		return true, nil
	}}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if len(prompts) != 2 || prompts[0].Kind != "shadow" || prompts[1].Estimate == nil || !prompts[1].Estimate.TmpUnknown {
		t.Fatalf("prompts %+v", prompts)
	}
	text := prompts[0].Text()
	if !strings.Contains(text, "Could not check whether new mounts hide existing content in "+old.Name+" because it cannot be started") ||
		!strings.Contains(text, added+" (old - -> new "+added+"): not checked\n") {
		t.Fatalf("shadow prompt:\n%s", text)
	}
	if calls := readCalls(t); strings.Contains(calls, "exec ") && strings.Contains(calls, old.ID) && strings.Contains(calls, "test -e") {
		t.Fatalf("content check ran in the old container:\n%s", calls)
	}
	c := onlyContainer(t, root, id)
	if !res.Replaced || c.ID == old.ID || *flattened != 1 || !hasBindSource(c, added) {
		t.Fatalf("new container %+v flatten %d", c, *flattened)
	}
}

// Without a terminal the not-checked prompt needs --yes like any other
// confirmation; declining it changes nothing.
func TestShadowNotCheckedDeclineChangesNothing(t *testing.T) {
	root, id, old, _ := stoppedWithMissingSource(t, 1, func(all []string) []string {
		return append(all[1:], grantMountFixture(t))
	})
	_, err := ApplyGrant(root, "default", "img:tag", Options{Confirm: func(p Prompt) (bool, error) {
		return p.Kind != "shadow", nil
	}}, io.Discard)
	if !errors.Is(err, ErrDeclined) {
		t.Fatalf("err = %v", err)
	}
	if c := onlyContainer(t, root, id); c.ID != old.ID {
		t.Fatalf("container replaced: %+v", c)
	}
	if strings.Contains(readCalls(t), "commit ") {
		t.Fatal("committed after decline")
	}
}
