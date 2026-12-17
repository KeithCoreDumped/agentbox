package container

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/KeithCoreDumped/agentbox/internal/envstate"
	"github.com/KeithCoreDumped/agentbox/internal/grants"
	"github.com/KeithCoreDumped/agentbox/internal/paths"
	"golang.org/x/sys/unix"
)

type ReplacementEstimate struct {
	Tmp, Other, Snapshot, Space, Free int64
	// SnapshotLayers is how many layers the existing snapshot has above
	// the base image; Flatten predicts that the commit of this replacement
	// goes beyond maxSnapshotLayers and is flattened, re-reading Snapshot.
	SnapshotLayers int
	Flatten        bool
	// TmpUnknown marks a stopped container that cannot start: /tmp is not
	// measured and is saved with the other changes (Tmp = 0, Other =
	// SizeRw).
	TmpUnknown bool
}

func (e ReplacementEstimate) Items() []string {
	tmp := fmt.Sprintf("%-24s %s  (moved to the new container)", "/tmp", transferSize(e.Tmp))
	switch {
	case e.TmpUnknown && e.Tmp == 0:
		tmp = fmt.Sprintf("%-24s unknown  (container cannot start; saved with other changes)", "/tmp")
	case e.TmpUnknown:
		tmp = fmt.Sprintf("%-24s %s + unknown  (moved to the new containers; unknown where a container cannot start and /tmp is saved with other changes)", "/tmp", transferSize(e.Tmp))
	}
	return []string{
		tmp,
		fmt.Sprintf("%-24s %s", "other changes", transferSize(e.Other)),
		e.snapshotItem(),
		fmt.Sprintf("%-24s %s  (free: %s)", "temporary host space", transferSize(e.Space), transferSize(e.Free)),
	}
}

func (e ReplacementEstimate) snapshotItem() string {
	if e.SnapshotLayers == 0 && e.Snapshot == 0 {
		return fmt.Sprintf("%-24s %s", "existing snapshot", "none")
	}
	size := transferSize(e.Snapshot)
	if e.SnapshotLayers > 0 {
		size += ", " + plural(e.SnapshotLayers, "layer", "layers")
	}
	note := fmt.Sprintf("kept; flattened beyond %d layers", maxSnapshotLayers)
	if e.Flatten {
		note = "flattened with the new changes: re-read by docker save"
	}
	return fmt.Sprintf("%-24s %s  (%s)", "existing snapshot", size, note)
}

var estimateReplacement = measureReplacement

// measureReplacement measures what saving c's changes moves. With
// tmpInCommit the stopped container cannot start: /tmp stays unmeasured
// inside the writable layer, which is saved in full.
func measureReplacement(c Info, base string, tmpInCommit bool) (ReplacementEstimate, error) {
	e := ReplacementEstimate{TmpUnknown: tmpInCommit}
	if !tmpInCommit {
		tmp, err := measureTmp(c)
		if err != nil {
			return e, err
		}
		e.Tmp = tmp
	}
	writable, err := runDocker("container", "inspect", "--size", "--format", "{{.SizeRw}}", c.ID)
	if err != nil {
		return e, err
	}
	rw, err := parseDockerBytes(writable)
	if err != nil {
		return e, err
	}
	e.Other = max(0, rw-e.Tmp)
	if ref := c.SnapshotImage(); ref != "" {
		e.SnapshotLayers, e.Snapshot, err = SnapshotLayers(ref, base)
		if err != nil {
			// Unknown base layers: the flatten would fail anyway; count
			// the top layer as before and plan for a flatten.
			history, herr := runDocker("image", "history", "--no-trunc", "--human=false", "--format", "{{.Size}}", ref)
			if herr != nil {
				return e, herr
			}
			first, _, _ := strings.Cut(string(history), "\n")
			e.Snapshot, err = parseDockerBytes([]byte(first))
			if err != nil {
				return e, err
			}
			e.SnapshotLayers = maxSnapshotLayers
		}
	}
	e.Flatten = e.SnapshotLayers+1 > maxSnapshotLayers
	// The spool, merged layer and load archive of a flatten can coexist. A
	// full archive also needs room for the base copies. Without a flatten
	// only /tmp passes through the host.
	e.Space = e.Tmp + (64 << 20)
	if !e.Flatten {
		e.Free, err = replacementFreeSpace()
		return e, err
	}
	if base == "" {
		base = c.ImageID
	}
	baseSize, err := runDocker("image", "inspect", "--format", "{{.Size}}", base)
	if err != nil {
		return e, err
	}
	n, err := parseDockerBytes(baseSize)
	if err != nil {
		return e, err
	}
	e.Space += 3 * (e.Other + e.Snapshot)
	if containerdStore() {
		e.Space += 2 * n
	}
	e.Free, err = replacementFreeSpace()
	if err != nil {
		return e, err
	}
	return e, nil
}

// measureTmp reports the apparent size of c's /tmp, starting a stopped
// container for the measurement and stopping it again.
func measureTmp(c Info) (int64, error) {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	if err := startTmpSource(c); err != nil {
		return 0, err
	}
	cmd := exec.CommandContext(ctx, dockerBin, "exec", "-u", "0", c.ID, "du", "-x", "-s", "-B1", "--apparent-size", "/tmp")
	out, err := cmd.CombinedOutput()
	if err != nil {
		err = dockerError(err, string(out))
	}
	if !c.Running() {
		_, stopErr := runDocker("stop", c.ID)
		err = errors.Join(err, stopErr)
	}
	if err != nil || ctx.Err() != nil {
		return 0, errors.Join(err, ctx.Err())
	}
	size := strings.Fields(string(out))
	if len(size) != 2 || size[1] != "/tmp" {
		return 0, fmt.Errorf("unexpected /tmp size report: %q", out)
	}
	return parseDockerBytes([]byte(size[0]))
}

func replacementFreeSpace() (int64, error) {
	dir := filepath.Join(paths.StateDir(), "tmp")
	for {
		var st unix.Statfs_t
		if err := unix.Statfs(dir, &st); err == nil {
			return int64(st.Bavail) * int64(st.Bsize), nil
		} else if !os.IsNotExist(err) || filepath.Dir(dir) == dir {
			return 0, err
		}
		dir = filepath.Dir(dir)
	}
}

// addReplacementPrompt adds the save-container confirmation for replacing
// c with a container created from g. It decides whether /tmp is kept in
// the commit (tmpCommitFallback) and records that in p for beginReplace.
func addReplacementPrompt(p *Plan, c Info, st *envstate.File, root string, g grants.Grant) error {
	p.tmpInCommit = tmpCommitFallback(root, c, g, nextCandidateRunDir(c.WorkspaceID(), c, st))
	base := ""
	if st != nil {
		base = st.BaseImageDigest
		if base == "" {
			base = st.BaseImage
		}
	}
	e, err := estimateReplacement(c, base, p.tmpInCommit)
	if err != nil {
		return fmt.Errorf("estimating replacement of %s: %w", c.Name, err)
	}
	if e.Space > e.Free {
		return fmt.Errorf("saving container changes for %s requires %s of temporary host space (free: %s)", p.Workspace, transferSize(e.Space), transferSize(e.Free))
	}
	p.Prompts = append(p.Prompts, Prompt{
		Kind: "save-container", Workspace: p.Workspace, Estimate: &e,
		Summary: fmt.Sprintf("Saving container changes for %s:", p.Workspace),
		Items:   e.Items(), Question: "Continue?",
	})
	return nil
}

func confirmMaintenance(opts Options, p Prompt, progress io.Writer) error {
	if opts.Yes && p.Estimate != nil {
		fmt.Fprint(progress, p.Text())
	}
	return opts.confirm(p)
}

func needsTmpMigration(op *envstate.Operation) bool {
	return op != nil && op.Kind == envstate.OpReplace && op.TmpToken == "" && !phaseAtLeast(op, envstate.PhaseCreating)
}
