package container

import (
	"fmt"
	"io"

	"github.com/KeithCoreDumped/agentbox/internal/auxfiles"
	"github.com/KeithCoreDumped/agentbox/internal/envstate"
	"github.com/KeithCoreDumped/agentbox/internal/homes"
	"github.com/KeithCoreDumped/agentbox/internal/workspace"
)

// Reset retains the old generation and creates a clean writable layer.
func Reset(root, profile, image string, opts RecreateOptions, w io.Writer) (*Info, error) {
	if err := checkWorkspaceDaemon(root, profile); err != nil {
		return nil, err
	}
	if profile == "" {
		profile = workspace.DefaultProfile
	}
	id := workspace.ID(root, profile)
	unlock, err := LockExclusive(id)
	if err != nil {
		return nil, err
	}
	defer unlock()
	provision, err := lockProvision(id)
	if err != nil {
		return nil, err
	}
	defer provision()
	st, err := envstate.Load(id)
	if err != nil {
		return nil, err
	}
	op, err := existingOperation(st, envstate.OpReset)
	if err != nil {
		return nil, err
	}
	if op != nil && op.TargetImage != "" {
		image = op.TargetImage
	}
	if err := RequireLocalImage(image); err != nil {
		return nil, err
	}
	image = ImageDigest(image)
	if image == "" {
		return nil, fmt.Errorf("target image missing; run `agentbox upgrade` to pull it")
	}
	old, err := Find(id)
	if err != nil {
		return nil, err
	}
	g, err := prepareCreate(root, profile, image, w)
	if err != nil {
		return nil, err
	}
	if old == nil {
		c, _, err := createFirst(root, profile, id, image, g, st, w)
		return c, err
	}
	if old.HomeLayout() != homes.LayoutVersion {
		return nil, fmt.Errorf("legacy shared HOME is not migrated; preserve its volume and follow docs/install-fresh.md")
	}
	p, err := AppliedProtocol(*old)
	if err != nil {
		return nil, err
	}
	if p > auxfiles.ProtocolVersion {
		return nil, fmt.Errorf("container helper requires a newer Agentbox CLI; install a newer CLI")
	}
	if held, err := heldExecLocks(old.Name); err != nil {
		return nil, err
	} else if len(held) > 0 {
		return nil, ErrActiveExec
	}
	if op != nil {
		opts.AllowShadow = opts.AllowShadow || op.AllowShadow
	}
	if err := checkRecreateShadow(*old, g, root, opts.AllowShadow); err != nil {
		return nil, err
	}
	if op == nil {
		if st == nil {
			st = stateFromContainer(*old, image)
		}
		gen := st.AllocateGeneration()
		target := ImageVersion(image)
		st.Operation = &envstate.Operation{Kind: envstate.OpReset, AllowShadow: opts.AllowShadow, Status: envstate.StatusInProgress, Phase: envstate.PhaseStopping, SourceGeneration: old.Generation(), CandidateGeneration: gen, CandidateName: workspace.GenerationName(root, profile, gen), OldRunning: old.Running(), TargetEpoch: target.Epoch, TargetRevision: target.Revision, TargetImage: image}
		if err := envstate.Save(id, st); err != nil {
			return nil, err
		}
	}
	c, err := resumeRebuild(root, profile, id, image, *old, st, w)
	if err == nil {
		reportRetained(id, w)
	}
	return c, err
}
