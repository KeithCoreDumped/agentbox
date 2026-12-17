//go:build darwin || linux

package container

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/KeithCoreDumped/agentbox/internal/envstate"
	"github.com/KeithCoreDumped/agentbox/internal/fsbaseline"
	"github.com/KeithCoreDumped/agentbox/internal/workspace"
)

// setDiff makes the stub's docker diff of cid print out.
func setDiff(t *testing.T, cid, out string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(filepath.Dir(dockerBin), "diff-"+cid), []byte(out), 0o644); err != nil {
		t.Fatal(err)
	}
}

// fakeFiles models the in-container helper: paths described from a map,
// missing when absent.
type fakeFiles map[string]fsbaseline.Entry

func (f fakeFiles) install(t *testing.T) *int {
	t.Helper()
	calls := 0
	old := describePaths
	describePaths = func(_ context.Context, _ Info, _ string, paths []string) ([]fsbaseline.Entry, error) {
		calls++
		var out []fsbaseline.Entry
		for _, p := range paths {
			e, ok := f[p]
			if !ok {
				e = fsbaseline.Entry{Path: p, Type: fsbaseline.TypeMissing}
			}
			e.Path = p
			out = append(out, e)
		}
		return out, nil
	}
	t.Cleanup(func() { describePaths = old })
	return &calls
}

const provisionDiff = "C /etc\nC /etc/passwd\nC /etc/shadow\nA /usr/sbin/docker-init\nC /usr/sbin\n"

func provisionFiles() fakeFiles {
	return fakeFiles{
		"/etc":                  {Type: fsbaseline.TypeDir, Mode: 0o755},
		"/etc/passwd":           {Type: fsbaseline.TypeFile, Mode: 0o644, Size: 10, SHA256: "p1"},
		"/etc/shadow":           {Type: fsbaseline.TypeFile, Mode: 0o640, Size: 10, SHA256: "s1"},
		"/usr/sbin":             {Type: fsbaseline.TypeDir, Mode: 0o755},
		"/usr/sbin/docker-init": {Type: fsbaseline.TypeFile, Mode: 0o755, Size: 10, SHA256: "i1"},
	}
}

// skipFixture creates a workspace whose container recorded a baseline of
// provisionDiff at creation.
func skipFixture(t *testing.T) (root, id string, old *Info, files fakeFiles) {
	t.Helper()
	files = provisionFiles()
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	fakeReaper(t)
	root = t.TempDir()
	id = startSkipDocker(t, root)
	files.install(t)
	// cid1 is the first container the stub creates.
	setDiff(t, "cid1", provisionDiff)
	c, _, err := Ensure(root, "default", "img:tag", io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(c.RunDir(), writeBaselineName)); err != nil {
		t.Fatalf("baseline not recorded at creation: %v", err)
	}
	return root, id, c, files
}

func startSkipDocker(t *testing.T, root string) string {
	t.Helper()
	id := workspace.ID(root, "default")
	startEnsureDocker(t, id, root)
	return id
}

func TestBaselineRecordedAfterProvisioning(t *testing.T) {
	_, _, c, _ := skipFixture(t)
	b, err := loadWriteBaseline(*c)
	if err != nil {
		t.Fatal(err)
	}
	var paths []string
	for _, e := range b.Entries {
		paths = append(paths, e.Kind+" "+e.Path)
	}
	want := "C /etc,C /etc/passwd,C /etc/shadow,C /usr/sbin,A /usr/sbin/docker-init"
	if got := strings.Join(paths, ","); got != want {
		t.Fatalf("baseline %s, want %s", got, want)
	}
	// The baseline lives in the host-only part of the run directory.
	if filepath.Dir(writeBaselinePath(*c)) != c.RunDir() || strings.HasPrefix(writeBaselinePath(*c), c.RunRW()) {
		t.Fatalf("baseline path %s", writeBaselinePath(*c))
	}
}

func TestBaselineExcludesTmpAndMounts(t *testing.T) {
	_, _, c, _ := skipFixture(t)
	var mount string
	for _, m := range c.LiveMounts() {
		if m.Destination == "/run/agentbox" {
			mount = m.Destination
		}
	}
	if mount == "" {
		t.Fatal("fixture has no run directory mount")
	}
	setDiff(t, c.ID, provisionDiff+"A /tmp/x\nC /tmp\nA /run/agentbox\nA /run/agentbox/exec\nA "+c.Workspace()+"\n")
	changes, err := containerChanges(*c)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(fsbaseline.Paths(changes), ","); got != "/etc,/etc/passwd,/etc/shadow,/usr/sbin,/usr/sbin/docker-init" {
		t.Fatalf("changes %s", got)
	}
}

// grant apply with nothing but provisioning in the writable layer does
// not commit and creates the new container from the old image.
func TestApplyGrantSkipsCommitWithoutChanges(t *testing.T) {
	for _, tc := range []struct {
		name   string
		diff   string
		modify func(fakeFiles)
		skip   bool
	}{
		{"unchanged", provisionDiff, nil, true},
		{"provisioning file removed", "C /etc\nC /etc/passwd\n", nil, true},
		{"tmp and mounts only", provisionDiff + "A /tmp/new\nC /tmp\n", nil, true},
		{"new file", provisionDiff + "A /etc/sudoers.d\nA /etc/sudoers.d/x\n", nil, false},
		{"hash differs", provisionDiff, func(f fakeFiles) {
			e := f["/etc/passwd"]
			e.SHA256 = "p2"
			f["/etc/passwd"] = e
		}, false},
		{"mode differs", provisionDiff, func(f fakeFiles) {
			e := f["/etc/shadow"]
			e.Mode = 0o644
			f["/etc/shadow"] = e
		}, false},
		{"deleted provisioning file recreated", strings.Replace(provisionDiff, "A /usr/sbin/docker-init", "C /usr/sbin/docker-init", 1), nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, id, old, files := skipFixture(t)
			setDiff(t, old.ID, tc.diff)
			if tc.modify != nil {
				tc.modify(files)
			}
			writeGrantFile(t, root, mountGrant(canonicalTempDir(t)))
			clearCalls(t)
			var out bytes.Buffer
			res, err := ApplyGrant(root, "default", "img:tag", Options{Yes: true}, &out)
			if err != nil {
				t.Fatal(err)
			}
			c := res.Container
			onlyContainer(t, root, id)
			calls := readCalls(t)
			committed := strings.Contains(calls, "\ncommit ") || strings.HasPrefix(calls, "commit ")
			if committed == tc.skip {
				t.Fatalf("committed = %v, want %v:\n%s", committed, !tc.skip, out.String())
			}
			if tc.skip {
				if c.SnapshotImage() != "" || c.Image != "sha256:deadbeef" || !strings.Contains(out.String(), "skipping docker commit") {
					t.Fatalf("new container %s (snapshot %q)\n%s", c.Image, c.SnapshotImage(), out.String())
				}
				// The candidate's /tmp from the image is replaced by the archive.
				if !strings.Contains(calls, "diff "+old.ID) {
					t.Fatalf("no docker diff:\n%s", calls)
				}
			} else if c.SnapshotImage() == "" {
				t.Fatal("committed changes not used")
			}
		})
	}
}

// A container created before baselines existed, or whose helper cannot
// describe files, commits.
func TestApplyGrantCommitsWithoutBaseline(t *testing.T) {
	root, _, old, _ := skipFixture(t)
	if err := os.Remove(writeBaselinePath(*old)); err != nil {
		t.Fatal(err)
	}
	writeGrantFile(t, root, mountGrant(canonicalTempDir(t)))
	clearCalls(t)
	if _, err := applyGrant(root); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(readCalls(t), "commit ") {
		t.Fatal("commit skipped without a baseline")
	}

	root, _, old, _ = skipFixture(t)
	failing := describePaths
	describePaths = func(context.Context, Info, string, []string) ([]fsbaseline.Entry, error) {
		return nil, errors.New("agentbox-exec: usage")
	}
	t.Cleanup(func() { describePaths = failing })
	_ = old
	writeGrantFile(t, root, mountGrant(canonicalTempDir(t)))
	clearCalls(t)
	if _, err := applyGrant(root); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(readCalls(t), "commit ") {
		t.Fatal("commit skipped although the helper failed")
	}
}

// Without changes on a container created from a snapshot, the new
// container reuses that snapshot and pruning keeps it.
func TestApplyGrantSkipKeepsSnapshot(t *testing.T) {
	root, id, old, _ := skipFixture(t)
	setDiff(t, old.ID, provisionDiff+"A /opt/data\n")
	// The new container (cid2) records this baseline when created.
	setDiff(t, "cid2", provisionDiff)
	setRootFS(t, "sha256:snapshot1", "sha256:l1", "sha256:l2")
	writeGrantFile(t, root, mountGrant(canonicalTempDir(t)))
	first, err := applyGrant(root)
	if err != nil {
		t.Fatal(err)
	}
	if first.SnapshotImage() != "sha256:snapshot1" {
		t.Fatalf("first apply snapshot %q", first.SnapshotImage())
	}
	fakeSnapshots(t, id, map[string]string{"sha256:snapshot1": `,"io.agentbox.operation":"x"`})
	writeGrantFile(t, root, mountGrant(canonicalTempDir(t), canonicalTempDir(t)))
	clearCalls(t)
	c, err := applyGrant(root)
	if err != nil {
		t.Fatal(err)
	}
	calls := readCalls(t)
	if strings.Contains(calls, "commit ") || c.SnapshotImage() != "sha256:snapshot1" || c.Image != "sha256:snapshot1" {
		t.Fatalf("snapshot %q image %q:\n%s", c.SnapshotImage(), c.Image, calls)
	}
	if strings.Contains(calls, "image rm --no-prune sha256:snapshot1") {
		t.Fatalf("reused snapshot pruned:\n%s", calls)
	}
	st, _ := envstate.Load(id)
	if g, _ := st.Active(); g.SnapshotImageID != "sha256:snapshot1" {
		t.Fatalf("state snapshot %q", g.SnapshotImageID)
	}
}

// A failure after the decision restores the old container, which may
// change again: the rerun decides anew instead of trusting the decision.
func TestSkipDecisionDroppedOnRestore(t *testing.T) {
	root, id, old, _ := skipFixture(t)
	setDiff(t, old.ID, provisionDiff)
	writeGrantFile(t, root, mountGrant(canonicalTempDir(t)))
	dir := filepath.Dir(dockerBin)
	os.WriteFile(filepath.Join(dir, "fail-start-cid2"), nil, 0o600)
	if _, err := applyGrant(root); err == nil {
		t.Fatal("injected failure ignored")
	}
	st, _ := envstate.Load(id)
	if op := st.Operation; op == nil || op.CommitSkipped || op.SnapshotImageID != "" || op.Phase != envstate.PhaseCommit {
		t.Fatalf("journal after restore %+v", st.Operation)
	}
	os.Remove(filepath.Join(dir, "fail-start-cid2"))
	// The user changed the old container in the meantime.
	setDiff(t, old.ID, provisionDiff+"A /opt/new\n")
	clearCalls(t)
	c, err := applyGrant(root)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(readCalls(t), "commit ") || c.SnapshotImage() == "" {
		t.Fatal("rerun reused the stale skip decision")
	}
}

// A CLI killed after the decision (before /tmp reached the new container)
// restores /tmp into the old container on the rerun, which then decides
// again: the old container may have changed after the kill.
func TestSkipDecisionAfterKillDecidesAgain(t *testing.T) {
	for _, changed := range []bool{false, true} {
		root, id, old, _ := skipFixture(t)
		writeGrantFile(t, root, mountGrant(canonicalTempDir(t)))
		st, _ := envstate.Load(id)
		if err := beginReplace(root, "default", id, *old, st, replaceSpec{kind: envstate.OpReplace, command: "grant apply", image: "sha256:deadbeef"}); err != nil {
			t.Fatal(err)
		}
		// Journal as left by SIGKILL after the export, clear and decision.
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
		sum := sha256.Sum256(nil)
		op.TmpArchive, op.TmpSHA256 = archive, hex.EncodeToString(sum[:])
		op.TmpClearing, op.TmpCleared = true, true
		op.CommitSkipped = true
		if err := envstate.Save(id, st); err != nil {
			t.Fatal(err)
		}
		diff := provisionDiff
		if changed {
			diff += "A /opt/after-the-kill\n"
		}
		setDiff(t, old.ID, diff)
		clearCalls(t)
		c, err := applyGrant(root)
		if err != nil {
			t.Fatal(err)
		}
		calls := readCalls(t)
		if strings.Contains(calls, "commit ") != changed {
			t.Fatalf("changed=%v: commit calls:\n%s", changed, calls)
		}
		if !changed && c.Image != "sha256:deadbeef" {
			t.Fatalf("new container image %s", c.Image)
		}
		onlyContainer(t, root, id)
	}
}
