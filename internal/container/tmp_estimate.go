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
	"github.com/KeithCoreDumped/agentbox/internal/paths"
	"golang.org/x/sys/unix"
)

type ReplacementEstimate struct {
	Tmp, Other, Snapshot, Space, Free int64
}

func (e ReplacementEstimate) Items() []string {
	return []string{
		fmt.Sprintf("%-24s %s  (moved to the new container)", "/tmp", transferSize(e.Tmp)),
		fmt.Sprintf("%-24s %s", "other changes", transferSize(e.Other)),
		fmt.Sprintf("%-24s %s  (re-read by docker save)", "existing snapshot layer", transferSize(e.Snapshot)),
		fmt.Sprintf("%-24s %s  (free: %s)", "temporary host space", transferSize(e.Space), transferSize(e.Free)),
	}
}

var estimateReplacement = measureReplacement

func measureReplacement(c Info, base string) (ReplacementEstimate, error) {
	var e ReplacementEstimate
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	if err := startTmpSource(c); err != nil {
		return e, err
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
		return e, errors.Join(err, ctx.Err())
	}
	size := strings.Fields(string(out))
	if len(size) != 2 || size[1] != "/tmp" {
		return e, fmt.Errorf("unexpected /tmp size report: %q", out)
	}
	e.Tmp, err = parseDockerBytes([]byte(size[0]))
	if err != nil {
		return e, err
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
		history, err := runDocker("image", "history", "--no-trunc", "--human=false", "--format", "{{.Size}}", ref)
		if err != nil {
			return e, err
		}
		first, _, _ := strings.Cut(string(history), "\n")
		e.Snapshot, err = parseDockerBytes([]byte(first))
		if err != nil {
			return e, err
		}
	}
	// The spool, merged layer and load archive can coexist. A full
	// archive also needs room for the base copies.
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
	e.Space = e.Tmp + 3*(e.Other+e.Snapshot) + (64 << 20)
	if containerdStore() {
		e.Space += 2 * n
	}
	e.Free, err = replacementFreeSpace()
	if err != nil {
		return e, err
	}
	return e, nil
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

func addReplacementPrompt(p *Plan, c Info, st *envstate.File) error {
	base := ""
	if st != nil {
		base = st.BaseImageDigest
		if base == "" {
			base = st.BaseImage
		}
	}
	e, err := estimateReplacement(c, base)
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
