package container

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/KeithCoreDumped/agentbox/internal/atomicfile"
	"github.com/KeithCoreDumped/agentbox/internal/envstate"
	"github.com/KeithCoreDumped/agentbox/internal/fsbaseline"
)

// Writable-layer baseline (internal/fsbaseline). After Agentbox finishes
// provisioning a new container (ensure-user, CUDA linker cache, GPU
// placeholder cleanup, the WSL stand-in, and what the runtime injects such
// as OrbStack's root certificate), the host records the `docker diff`
// paths and their state in the host-only part of the run directory. A
// replacement that finds no change beyond the baseline skips docker commit
// and creates the new container from the old one's image; the new
// container is provisioned again. Agentbox steps that write the layer for
// good (in-place migrations, image file delivery, helper replacement,
// cross-epoch replay) drop the baseline so the next replacement commits.

// writeBaselineName is the baseline file in the run directory root, which
// the container never sees (docs/design/container.md §3).
const writeBaselineName = "write-baseline.json"

// writeBaselinePath is "" for containers whose run directory root is
// visible inside the container.
func writeBaselinePath(c Info) string {
	if !c.SplitRun() || c.LegacyLayout() {
		return ""
	}
	return filepath.Join(c.RunDir(), writeBaselineName)
}

// baselineExcludes lists what the comparison ignores: /tmp, which moves
// separately, and the container's mount points (grant, workspace, HOME,
// run directory, tools), which every container creates for itself.
func baselineExcludes(c Info) []string {
	out := []string{"/tmp"}
	for _, m := range c.LiveMounts() {
		if m.Destination != "" {
			out = append(out, m.Destination)
		}
	}
	return out
}

// containerChanges lists c's writable-layer changes outside the excluded
// paths.
var containerChanges = func(c Info) ([]fsbaseline.Change, error) {
	out, err := runDocker("diff", c.ID)
	if err != nil {
		return nil, err
	}
	changes, err := fsbaseline.ParseDiff(out)
	if err != nil {
		return nil, err
	}
	return fsbaseline.Exclude(changes, baselineExcludes(c)), nil
}

// describePaths runs helper --fs-digest as root in the running container c.
var describePaths = func(ctx context.Context, c Info, helper string, paths []string) ([]fsbaseline.Entry, error) {
	cmd := exec.CommandContext(ctx, dockerBin, "exec", "-i", "-u", "0", c.ID, helper, "--fs-digest")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	var stdout, stderr bytes.Buffer
	cmd.Stdin = bytes.NewReader(fsbaseline.EncodePaths(paths))
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return nil, dockerError(err, stderr.String())
	}
	var entries []fsbaseline.Entry
	if err := json.Unmarshal(stdout.Bytes(), &entries); err != nil {
		return nil, fmt.Errorf("reading the helper's description: %w", err)
	}
	return entries, nil
}

// recordWriteBaseline records the baseline of a container Agentbox just
// created and provisioned. It is best effort: without a baseline (an
// older image helper, a failed diff) the next replacement commits.
func recordWriteBaseline(c Info) {
	p := writeBaselinePath(c)
	if p == "" {
		return
	}
	if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
		return
	}
	changes, err := containerChanges(c)
	if err != nil {
		return
	}
	entries, err := describePaths(context.Background(), c, GuestExecBin, fsbaseline.Paths(changes))
	if err != nil {
		return
	}
	b, err := fsbaseline.New(c.ID, changes, entries)
	if err != nil {
		return
	}
	data, err := json.MarshalIndent(b, "", "  ")
	if err != nil {
		return
	}
	_ = atomicfile.Write(p, append(data, '\n'), 0o600)
}

// dropWriteBaseline forgets c's baseline before Agentbox writes changes
// into its writable layer that a new container must keep.
func dropWriteBaseline(c Info) error {
	p := writeBaselinePath(c)
	if p == "" {
		return nil
	}
	if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("dropping the writable-layer baseline of %s: %w", c.Name, err)
	}
	return nil
}

func loadWriteBaseline(c Info) (*fsbaseline.Baseline, error) {
	p := writeBaselinePath(c)
	if p == "" {
		return nil, errors.New("run directory layout has no host-only part")
	}
	data, err := os.ReadFile(p)
	if err != nil {
		return nil, err
	}
	var b fsbaseline.Baseline
	if err := json.Unmarshal(data, &b); err != nil {
		return nil, err
	}
	if b.Version != fsbaseline.Version || !c.SameID(b.ContainerID) {
		return nil, fmt.Errorf("baseline belongs to another container or format")
	}
	return &b, nil
}

// unchangedSinceCreate reports whether the running container c holds no
// writable-layer change beyond its baseline, using the staged helper.
// Any failure answers false with the reason; the caller then commits.
func unchangedSinceCreate(ctx context.Context, c Info, helper string) (bool, string) {
	b, err := loadWriteBaseline(c)
	if err != nil {
		if os.IsNotExist(err) {
			return false, "no baseline recorded at creation"
		}
		return false, "baseline: " + err.Error()
	}
	changes, err := containerChanges(c)
	if err != nil {
		return false, "docker diff: " + firstLine(err.Error())
	}
	want, uncovered := b.Covered(changes)
	if uncovered != "" {
		return false, "changed: " + uncovered
	}
	if len(want) == 0 {
		return true, ""
	}
	got, err := describePaths(ctx, c, helper, want)
	if err != nil {
		return false, "helper: " + firstLine(err.Error())
	}
	if ok, p := b.Matches(got, want); !ok {
		return false, "changed: " + p
	}
	return true, ""
}

// skipCommitImage returns the image a new container is created from when
// old's changes are not saved: old's snapshot, or the base image when that
// is also the image the replacement pins. ok is false when the commit is
// needed anyway.
func skipCommitImage(old Info, targetImage string) (snapshot string, ok bool) {
	if snap := old.SnapshotImage(); snap != "" {
		if old.ImageID == snap || old.Image == snap {
			return snap, true
		}
		return "", false
	}
	if old.ImageID != "" && strings.EqualFold(old.ImageID, targetImage) {
		return "", true
	}
	return "", false
}

// decideSkipCommit records in the journal that the replacement saves no
// changes when the source holds nothing beyond its creation baseline. It
// runs during the /tmp transfer, while the source is started and after
// its /tmp was cleared, with the staged helper.
func decideSkipCommit(ctx context.Context, id string, st *envstate.File, old Info, helper string, w io.Writer) error {
	op := st.Operation
	if op.Kind != envstate.OpReplace || op.TmpInCommit || op.CommitSkipped || op.CommitImageID != "" || op.SnapshotImageID != "" || phaseAtLeast(op, envstate.PhaseFlatten) {
		return nil
	}
	snap, ok := skipCommitImage(old, op.TargetImage)
	if !ok {
		return nil
	}
	if unchanged, _ := unchangedSinceCreate(ctx, old, helper); !unchanged {
		return nil
	}
	op.CommitSkipped, op.SnapshotImageID = true, snap
	if err := envstate.Save(id, st); err != nil {
		op.CommitSkipped, op.SnapshotImageID = false, ""
		return err
	}
	fmt.Fprintln(w, "agentbox: no container changes outside /tmp since it was created; skipping docker commit")
	return nil
}
