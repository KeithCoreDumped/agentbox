package container

import (
	"fmt"
	"io"

	"github.com/KeithCoreDumped/agentbox/internal/envstate"
	"github.com/KeithCoreDumped/agentbox/internal/grants"
	"github.com/KeithCoreDumped/agentbox/internal/paths"
	"github.com/KeithCoreDumped/agentbox/internal/pkgcfg"
)

// When a stopped container cannot start because a bind source is gone,
// its /tmp cannot be exported. If the replacement drops every missing
// source, /tmp is instead kept in the docker commit of the stopped
// container (plan 261129-host-input-trust §2.8): no helper, export, clear
// or import, and flattening keeps /tmp. The operation records this as
// TmpInCommit; its TmpToken is still set, so it is never mistaken for a
// journal of an earlier CLI.

// transferTmp reports a replacement that moves /tmp through an archive.
func transferTmp(op *envstate.Operation) bool {
	return op.TmpToken != "" && !op.TmpInCommit
}

// candidateBindSources lists the host bind sources a container created now
// from g would mount: the planned mounts in runDir, and the host CUDA
// Toolkit, conda and uv Python directories resolved afresh as at create.
func candidateBindSources(root string, g grants.Grant, runDir string) (map[string]bool, error) {
	_, home, err := createHostUser(root)
	if err != nil {
		return nil, err
	}
	out := map[string]bool{}
	add := func(mounts []LiveMount) {
		for _, m := range mounts {
			if m.Type == "bind" {
				out[m.Source] = true
			}
		}
	}
	add(plannedMounts(g, root, runDir, home))
	cuda, err := plannedCUDAMounts(g)
	if err != nil {
		return nil, err
	}
	add(cuda)
	if g.Conda {
		info, err := pkgcfg.DetectConda(g.CondaPrefix)
		if err != nil {
			return nil, err
		}
		for _, m := range info.Mounts {
			out[m.Path] = true
		}
	}
	if g.UV {
		dir, err := resolveUVPython()
		if err != nil {
			return nil, err
		}
		out[dir] = true
	}
	return out, nil
}

// tmpCommitFallback reports whether replacing old keeps /tmp in the
// commit: old is stopped, bind sources are missing, and none of them is a
// bind source of the new container created from g in candidateRunDir.
// Anything else, including a failure to resolve the new container's
// mounts, keeps the /tmp transfer, which then reports the start error.
func tmpCommitFallback(root string, old Info, g grants.Grant, candidateRunDir string) bool {
	if old.Running() {
		return false
	}
	missing := missingBindSources(old)
	if len(missing) == 0 {
		return false
	}
	planned, err := candidateBindSources(root, g, candidateRunDir)
	if err != nil {
		return false
	}
	for _, src := range missing {
		if planned[src] {
			return false
		}
	}
	return true
}

// nextCandidateRunDir is the run directory beginReplace will allocate for
// the new container of c.
func nextCandidateRunDir(id string, c Info, st *envstate.File) string {
	if len(id) < 12 {
		return ""
	}
	if st == nil {
		st = stateFromContainer(c, "")
	}
	return paths.WorkspaceRunDir(id[:12], st.NextGeneration())
}

// switchToTmpInCommit moves a resumed replacement to the commit fallback
// when the source can no longer start for the same reason, as long as its
// /tmp has not been exported or touched. A journal that already has an
// archive or started clearing keeps the transfer flow.
func switchToTmpInCommit(root, id string, st *envstate.File, old *Info, g grants.Grant, progress io.Writer) error {
	op := st.Operation
	if op.TmpInCommit || op.TmpToken == "" || old == nil || op.Kind != envstate.OpReplace ||
		op.TmpArchive != "" || op.TmpClearing || op.TmpCleared || op.TmpImported ||
		op.SnapshotImageID != "" || phaseAtLeast(op, envstate.PhaseCreating) {
		return nil
	}
	if !tmpCommitFallback(root, *old, g, op.CandidateRunDir) {
		return nil
	}
	// A partial export left by an interrupted attempt is not needed.
	if err := discardTmpFiles(op); err != nil {
		return err
	}
	op.TmpInCommit = true
	if err := envstate.Save(id, st); err != nil {
		op.TmpInCommit = false
		return err
	}
	fmt.Fprintf(progress, "agentbox: %s cannot start (bind mount source %s is missing); /tmp is saved with the other container changes\n", old.Name, missingBindSources(*old)[0])
	return nil
}
