//go:build agentbox_e2e_volume && (darwin || linux)

// Docker end-to-end tests for replacements that use the commit directly,
// flatten beyond maxSnapshotLayers and skip the commit when the container
// holds no changes (see e2e_docker_test.go for the environment).
package container

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/KeithCoreDumped/agentbox/internal/envstate"
	"github.com/KeithCoreDumped/agentbox/internal/fsbaseline"
	"github.com/KeithCoreDumped/agentbox/internal/workspace"
)

// helperImage derives an image from the base whose agentbox-exec is built
// from this tree, so the container has the --fs-digest helper.
func (e *e2eEnv) helperImage() string {
	e.t.Helper()
	arch := e.docker("image", "inspect", "--format", "{{.Architecture}}", e.image)
	bin := filepath.Join(e.tmp, "agentbox-exec")
	build := exec.Command("go", "build", "-o", bin, "github.com/KeithCoreDumped/agentbox/cmd/agentbox-exec")
	build.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS=linux", "GOARCH="+arch)
	if out, err := build.CombinedOutput(); err != nil {
		e.t.Fatalf("building agentbox-exec: %v\n%s", err, out)
	}
	// Not started; no entrypoint override, so the commit keeps the image config.
	c := e.docker("create", "--name", e.prefix+"-helper", e.image)
	e.containers = append(e.containers, c)
	e.docker("cp", bin, c+":"+GuestExecBin)
	id := e.commit(c)
	tag := e.prefix + ":helper"
	e.docker("tag", id, tag)
	e.images = append(e.images, tag)
	return tag
}

// labelledImages lists every image (including untagged parents) labelled
// with the workspace ID.
func (e *e2eEnv) labelledImages(id string) []string {
	e.t.Helper()
	out := e.docker("image", "ls", "--all", "-q", "--no-trunc", "--filter", "label="+LabelWorkspaceID+"="+id)
	imgs := strings.Fields(out)
	sort.Strings(imgs)
	return imgs
}

func (e *e2eEnv) apply(root, image string) (Info, string) {
	e.t.Helper()
	var out strings.Builder
	res, err := ApplyGrant(root, "default", image, Options{Yes: true}, &out)
	if err != nil {
		e.t.Fatalf("grant apply: %v\n%s", err, out.String())
	}
	if !res.Replaced {
		e.t.Fatalf("grant apply did not replace the container:\n%s", out.String())
	}
	e.t.Logf("grant apply:\n%s", out.String())
	return e.only(root), out.String()
}

const skipLine = "skipping docker commit"

func TestE2EApplySpeedup(t *testing.T) {
	e := e2eSetup(t)
	image := e.helperImage()
	root := e.agentbox()
	id := workspace.ID(root, "default")
	base, err := imageRootFS(image)
	if err != nil {
		t.Fatal(err)
	}
	c, created, err := Ensure(root, "default", image, io.Discard)
	if err != nil || !created {
		t.Fatalf("create: %v", err)
	}

	// The baseline lives in the host-only run directory and leaves out
	// /tmp and the container's mount points.
	data, err := os.ReadFile(filepath.Join(c.RunDir(), writeBaselineName))
	if err != nil {
		t.Fatalf("no baseline after creation: %v", err)
	}
	var b fsbaseline.Baseline
	if err := json.Unmarshal(data, &b); err != nil {
		t.Fatal(err)
	}
	var listed []string
	for _, en := range b.Entries {
		listed = append(listed, en.Kind+" "+en.Path+" "+en.Type)
		for _, x := range baselineExcludes(*c) {
			if en.Path == x || strings.HasPrefix(en.Path, x+"/") {
				t.Fatalf("baseline lists excluded %s", en.Path)
			}
		}
	}
	t.Logf("baseline after creation:\n%s", strings.Join(listed, "\n"))

	writeTmp := func(c string, tag string) {
		e.py(c, fmt.Sprintf(`
import os
os.makedirs('/tmp/keep', exist_ok=True)
p = '/tmp/keep/%[1]s'
open(p, 'w').write('%[1]s')
os.chown(p, 1234, 2345)
os.chmod(p, 0o640)
os.setxattr(p, 'user.abx', b'%[1]s')
os.link(p, p + '.hard')
`, tag))
	}
	writeTmp(c.ID, "a")
	tmpBefore := e.py(c.ID, tmpListing)

	// 1. No changes: the commit is skipped and the new container uses the
	// same image; /tmp still moves.
	mounts := []string{e.mountDir("m1")}
	e.grant(root, mounts...)
	got, out := e.apply(root, image)
	if !strings.Contains(out, skipLine) || strings.Contains(out, "agentbox: docker commit\n") {
		t.Fatalf("expected a skipped commit:\n%s", out)
	}
	if ImageDigest(got.Image) != ImageDigest(c.Image) || got.SnapshotImage() != "" {
		t.Fatalf("skipped commit changed the image: %s -> %s (snapshot %q)", c.Image, got.Image, got.SnapshotImage())
	}
	if after := e.py(got.ID, tmpListing); after != tmpBefore {
		t.Fatalf("/tmp differs:\n%s", manifestDiff(tmpBefore, after))
	}
	if imgs := e.labelledImages(id); len(imgs) != 0 {
		t.Fatalf("images after a skipped commit: %v", imgs)
	}

	// 2. A stopped container is checked in the start used for /tmp.
	if err := Stop(got.ID); err != nil {
		t.Fatal(err)
	}
	mounts = append(mounts, e.mountDir("m2"))
	e.grant(root, mounts...)
	prev := got
	got, out = e.apply(root, image)
	if !strings.Contains(out, skipLine) || got.Image != prev.Image || got.Running() {
		t.Fatalf("stopped container: image %s -> %s running=%v\n%s", prev.Image, got.Image, got.Running(), out)
	}
	if err := rawStart(got.ID); err != nil {
		t.Fatal(err)
	}
	if after := e.py(got.ID, tmpListing); after != tmpBefore {
		t.Fatalf("/tmp differs after the stopped replacement:\n%s", manifestDiff(tmpBefore, after))
	}

	// 3. Rewriting a file the baseline lists leaves docker diff unchanged;
	// the content hash finds it. A container created from the base image
	// lists the files its provisioning rewrote.
	bl, err := loadWriteBaseline(got)
	if err != nil {
		t.Fatalf("baseline: %v", err)
	}
	var listedFile string
	for _, en := range bl.Entries {
		if en.Type == "file" && en.Kind == "C" && !strings.HasPrefix(en.Path, "/opt/agentbox") {
			listedFile = en.Path
			break
		}
	}
	if listedFile == "" {
		t.Fatalf("no changed regular file in the baseline: %+v", bl.Entries)
	}
	e.py(got.ID, fmt.Sprintf("open(%q, 'a').write('\\n# abx\\n')", listedFile))
	mounts = append(mounts, e.mountDir("m3"))
	e.grant(root, mounts...)
	got, out = e.apply(root, image)
	if strings.Contains(out, skipLine) {
		t.Fatalf("change to %s skipped:\n%s", listedFile, out)
	}
	e.requireBasePlus(got.Image, base, 1)
	if s := e.docker("exec", got.ID, "tail", "-n", "1", listedFile); s != "# abx" {
		t.Fatalf("%s lost the change: %q", listedFile, s)
	}

	// 4. A root change outside /tmp is committed and kept.
	e.py(got.ID, "open('/etc/abx-change', 'w').write('1')")
	mounts = append(mounts, e.mountDir("m4"))
	e.grant(root, mounts...)
	got, out = e.apply(root, image)
	if strings.Contains(out, skipLine) || !strings.Contains(out, "container changes saved (base") {
		t.Fatalf("expected a commit:\n%s", out)
	}
	e.requireBasePlus(got.Image, base, 2)
	e.docker("exec", got.ID, "test", "-f", "/etc/abx-change")

	var before string

	// 5. Consecutive changed applies add one layer each up to the limit;
	// the next one flattens to base + 1 with the filesystem unchanged.
	for i := 3; i <= maxSnapshotLayers+1; i++ {
		e.py(got.ID, fmt.Sprintf(`
import os, shutil
open('/opt/abx-%[1]d', 'w').write('%[1]d')
if %[1]d == 3:
    os.makedirs('/opt/abx-dir/sub'); open('/opt/abx-dir/sub/f', 'w').write('x')
    os.chown('/opt/abx-dir/sub/f', 1234, 2345); os.chmod('/opt/abx-dir/sub/f', 0o4750)
    os.link('/opt/abx-dir/sub/f', '/opt/abx-dir/link')
if %[1]d == 4:
    shutil.rmtree('/opt/abx-dir/sub')
    os.mkdir('/opt/abx-dir/sub'); open('/opt/abx-dir/sub/g', 'w').write('opaque')
    os.remove('/etc/abx-change')
`, i))
		writeTmp(got.ID, fmt.Sprint(i))
		tmpBefore = e.py(got.ID, tmpListing)
		before = e.agentboxManifest(got, mounts...)
		mounts = append(mounts, e.mountDir(fmt.Sprintf("m%d", i+2)))
		e.grant(root, mounts...)
		got, out = e.apply(root, image)
		want := i
		if i > maxSnapshotLayers {
			want = 1
			if !strings.Contains(out, "flattening") {
				t.Fatalf("apply %d did not flatten:\n%s", i, out)
			}
		} else if strings.Contains(out, "flattening") {
			t.Fatalf("apply %d flattened:\n%s", i, out)
		}
		e.requireBasePlus(got.Image, base, want)
		if d := manifestDiff(withoutUserXattrs(before), withoutUserXattrs(e.agentboxManifest(got, mounts...))); d != "" {
			t.Fatalf("apply %d changed the filesystem:\n%s", i, d)
		}
		if after := e.py(got.ID, tmpListing); after != tmpBefore {
			t.Fatalf("/tmp differs after apply %d:\n%s", i, manifestDiff(tmpBefore, after))
		}
	}
	if snaps, _, _ := workspaceSnapshots(id); len(snaps) != 1 {
		t.Fatalf("snapshots after flattening: %v", snaps)
	}

	// 6. SIGKILL after the commit, with the flatten decision journaled:
	// the rerun flattens the journaled commit without committing again.
	for i := 2; i <= maxSnapshotLayers; i++ {
		e.py(got.ID, fmt.Sprintf("open('/opt/abx-k%d', 'w').write('k')", i))
		mounts = append(mounts, e.mountDir(fmt.Sprintf("k%d", i)))
		e.grant(root, mounts...)
		got, _ = e.apply(root, image)
	}
	e.requireBasePlus(got.Image, base, maxSnapshotLayers)
	e.py(got.ID, "open('/opt/abx-flatten-kill', 'w').write('k')")
	before = e.agentboxManifest(got, mounts...)
	mounts = append(mounts, e.mountDir("kill-flatten"))
	e.grant(root, mounts...)
	note := e.killWhen(root, image, "the flatten phase", func(op *envstate.Operation) (bool, string) {
		return op.Phase == envstate.PhaseFlatten && op.CommitImageID != "", "commit " + shortImageID(op.CommitImageID)
	})
	t.Logf("killed in the flatten phase (%s)", note)
	st, _ := envstate.Load(id)
	if st.Operation == nil || st.Operation.Phase != envstate.PhaseFlatten || st.Operation.CommitImageID == "" {
		t.Fatalf("journal after the kill: %+v", st.Operation)
	}
	commit := st.Operation.CommitImageID
	got, out = e.apply(root, image)
	if strings.Contains(out, "agentbox: docker commit\n") || !strings.Contains(out, "flattening") {
		t.Fatalf("resume committed again or did not flatten:\n%s", out)
	}
	e.requireBasePlus(got.Image, base, 1)
	if ok, _ := ImagePresent(commit); ok {
		t.Fatalf("journaled commit %s kept after flattening", commit)
	}
	if d := manifestDiff(withoutUserXattrs(before), withoutUserXattrs(e.agentboxManifest(got, mounts...))); d != "" {
		t.Fatalf("resumed flatten changed the filesystem:\n%s", d)
	}

	// 7. SIGKILL after a direct commit (creating the new container): the
	// rerun uses the saved commit.
	e.py(got.ID, "open('/opt/abx-create-kill', 'w').write('k')")
	mounts = append(mounts, e.mountDir("kill-create"))
	e.grant(root, mounts...)
	note = e.killWhen(root, image, "the creating phase", func(op *envstate.Operation) (bool, string) {
		return op.Phase == envstate.PhaseCreating && op.SnapshotImageID != "", "snapshot " + shortImageID(op.SnapshotImageID)
	})
	t.Logf("killed in the creating phase (%s)", note)
	st, _ = envstate.Load(id)
	if st.Operation == nil || st.Operation.SnapshotImageID == "" {
		t.Fatalf("journal after the kill: %+v", st.Operation)
	}
	snap := st.Operation.SnapshotImageID
	got, out = e.apply(root, image)
	if strings.Contains(out, "agentbox: docker commit\n") {
		t.Fatalf("resume committed again:\n%s", out)
	}
	if got.Image != snap {
		t.Fatalf("resume created from %s, journal saved %s", got.Image, snap)
	}
	e.requireBasePlus(got.Image, base, 2)
	e.docker("exec", got.ID, "test", "-f", "/opt/abx-create-kill")

	// 8. SIGKILL with a skipped commit journaled: the rerun still moves
	// /tmp and keeps the image.
	writeTmp(got.ID, "skip-kill")
	tmpBefore = e.py(got.ID, tmpListing)
	// The new container's baseline was recorded after creation; give the
	// replacement nothing to save.
	mounts = append(mounts, e.mountDir("kill-skip"))
	e.grant(root, mounts...)
	prev = got
	note = e.killWhen(root, image, "a skipped commit", func(op *envstate.Operation) (bool, string) {
		return op.CommitSkipped, "phase " + op.Phase
	})
	t.Logf("killed with the skip journaled (%s)", note)
	got, out = e.apply(root, image)
	if got.Image != prev.Image || strings.Contains(out, "agentbox: docker commit\n") {
		t.Fatalf("resume after a skipped commit: image %s -> %s\n%s", prev.Image, got.Image, out)
	}
	if after := e.py(got.ID, tmpListing); after != tmpBefore {
		t.Fatalf("/tmp differs after the resumed skip:\n%s", manifestDiff(tmpBefore, after))
	}

	// 9. Only the current snapshot (and on the classic store its parents)
	// remains; removing the workspace leaves no image.
	imgs := e.labelledImages(id)
	t.Logf("workspace images: %v", imgs)
	if snaps, _, _ := workspaceSnapshots(id); len(snaps) > 2 || (containerdStore() && len(snaps) != 1) {
		t.Fatalf("snapshots left: %v", snaps)
	}
	if err := RemoveWorkspace(id, io.Discard, nil); err != nil {
		t.Fatal(err)
	}
	if imgs := e.labelledImages(id); len(imgs) != 0 {
		t.Fatalf("images left after removing the workspace: %v", imgs)
	}
}
