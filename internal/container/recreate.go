package container

import (
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/KeithCoreDumped/agentbox/internal/envstate"
	"github.com/KeithCoreDumped/agentbox/internal/grants"
	"github.com/KeithCoreDumped/agentbox/internal/homes"
	"github.com/KeithCoreDumped/agentbox/internal/paths"
	"github.com/KeithCoreDumped/agentbox/internal/workspace"
)

// RecreateOptions controls snapshot recreate.
type RecreateOptions struct {
	AllowShadow bool
}

// Recreate snapshot-recreates the active container so create-option
// changes apply without discarding the writable layer.
func Recreate(root, profile, imageTag string, progress io.Writer) (*Info, error) {
	return RecreateOpts(root, profile, imageTag, RecreateOptions{}, progress)
}

// RecreateOpts is Recreate with explicit options.
func RecreateOpts(root, profile, imageTag string, opts RecreateOptions, progress io.Writer) (*Info, error) {
	if profile == "" {
		profile = workspace.DefaultProfile
	}
	id := workspace.ID(root, profile)
	unlockM, err := LockExclusive(id)
	if err != nil {
		return nil, err
	}
	defer unlockM()
	unlockP, err := lockProvision(id)
	if err != nil {
		return nil, err
	}
	defer unlockP()
	return recreateLocked(root, profile, id, imageTag, opts, progress)
}

func recreateLocked(root, profile, id, imageTag string, opts RecreateOptions, progress io.Writer) (*Info, error) {
	st, err := envstate.Load(id)
	if err != nil {
		return nil, err
	}
	c, err := Find(id)
	if err != nil {
		return nil, err
	}
	if c == nil {
		g, err := prepareCreate(root, profile, imageTag, progress)
		if err != nil {
			return nil, err
		}
		info, _, err := createFirst(root, profile, id, imageTag, g, st, progress)
		return info, err
	}
	held, err := heldExecLocks(c.Name)
	if err != nil {
		return nil, err
	}
	if len(held) > 0 {
		return nil, ErrActiveExec
	}
	g, err := prepareCreate(root, profile, imageTag, progress)
	if err != nil {
		return nil, err
	}
	if _, _, err := createHostUser(root); err != nil {
		return nil, err
	}

	op, err := existingOperation(st, envstate.OpRecreate)
	if err != nil {
		return nil, err
	}
	if op != nil {
		opts.AllowShadow = opts.AllowShadow || op.AllowShadow
	}
	if err := checkRecreateShadow(*c, g, root, opts.AllowShadow); err != nil {
		return nil, err
	}
	if op == nil {
		recreateLegacyHomeNote(*c, profile, progress)
		if st == nil {
			st = stateFromContainer(*c, imageTag)
		}
		gen := st.AllocateGeneration()
		name := workspace.GenerationName(root, profile, gen)
		wasRunning := c.Running()
		st.Operation = &envstate.Operation{
			Kind:                envstate.OpRecreate,
			AllowShadow:         opts.AllowShadow,
			TargetImage:         imageTag,
			Status:              envstate.StatusInProgress,
			Phase:               envstate.PhaseStopping,
			SourceGeneration:    c.Generation(),
			CandidateGeneration: gen,
			CandidateName:       name,
			OldRunning:          wasRunning,
			SourceEpoch:         st.CompatEpoch,
			SourceRevision:      st.Revision,
			TargetEpoch:         st.CompatEpoch,
			TargetRevision:      st.Revision,
		}
		if err := envstate.Save(id, st); err != nil {
			return nil, err
		}
	}

	return resumeRecreate(root, profile, id, imageTag, *c, st, g, progress)
}

func resumeRecreate(root, profile, id, imageTag string, old Info, st *envstate.File, g grants.Grant, progress io.Writer) (*Info, error) {
	op := st.Operation
	wasRunning := op.OldRunning
	gen := op.CandidateGeneration
	name := op.CandidateName
	if name == "" {
		name = workspace.GenerationName(root, profile, gen)
		op.CandidateName = name
	}

	if !phaseAtLeast(op, envstate.PhaseCommit) {
		if err := setOpPhase(id, st, envstate.PhaseStopping); err != nil {
			return nil, err
		}
		if old.Running() {
			if err := Stop(old.ID); err != nil {
				return nil, failMaintenance(id, st, &old, wasRunning, err)
			}
		}
		if err := setOpPhase(id, st, envstate.PhaseCommit); err != nil {
			return nil, failMaintenance(id, st, &old, wasRunning, err)
		}
	} else if err := stopOldForResume(id, st, &old, wasRunning); err != nil {
		return nil, err
	}

	if !phaseAtLeast(op, envstate.PhaseCreating) {
		if op.SnapshotImageID == "" {
			fmt.Fprintln(progress, "agentbox: saving writable-layer snapshot (this may take several minutes)")
			started := time.Now()
			snap, err := Commit(old.ID)
			fmt.Fprintf(progress, "agentbox: snapshot phase took %s\n", time.Since(started).Round(time.Second))
			if err != nil {
				return nil, failMaintenance(id, st, &old, wasRunning, err)
			}
			st.Operation.SnapshotImageID = snap
			if err := envstate.Save(id, st); err != nil {
				return nil, failMaintenance(id, st, &old, wasRunning, err)
			}
		}
		if err := setOpPhase(id, st, envstate.PhaseCreating); err != nil {
			return nil, failMaintenance(id, st, &old, wasRunning, err)
		}
	}

	fmt.Fprintf(progress, "agentbox: recreating %s from snapshot; writable-layer state is kept in generation %d\n", old.Name, gen)

	o, err := newCreateOpts(root, profile, id, imageTag, st.BaseImageDigest, name, gen, st.Version(), "snapshot", st.Operation.SnapshotImageID, g)
	if err != nil {
		return nil, failMaintenance(id, st, &old, wasRunning, err)
	}
	o.HelperProtocol = st.HelperProtocol
	o.BaseImage = st.BaseImage
	if o.BaseImage == "" {
		o.BaseImage = imageTag
	}
	o.BaseDigest = st.BaseImageDigest
	o.Version = st.Version()
	o.Source = "snapshot"

	candidate, err := ensureCandidate(st, o, progress)
	if err != nil {
		return nil, failMaintenance(id, st, &old, wasRunning, err)
	}
	if err := setOpPhase(id, st, envstate.PhaseSwitching); err != nil {
		return nil, failMaintenance(id, st, &old, wasRunning, err)
	}
	if err := commitActive(id, st, gen, candidate, o); err != nil {
		return nil, failMaintenance(id, st, &old, wasRunning, err)
	}
	return candidate, nil
}

func ensureCandidate(st *envstate.File, o createOpts, progress io.Writer) (*Info, error) {
	op := st.Operation
	adopt := func(c *Info) (*Info, error) {
		if op.CandidateID != "" && !c.SameID(op.CandidateID) {
			return nil, fmt.Errorf("candidate container %s does not match recorded ID %s", c.Name, op.CandidateID)
		}
		if err := validateCandidate(*c, o); err != nil {
			err = discardShmCandidate(*c, err)
			if isShmError(err) {
				op.CandidateID = ""
				if saveErr := envstate.Save(o.ID, st); saveErr != nil {
					return nil, fmt.Errorf("%w; saving cleared candidate: %v", err, saveErr)
				}
			}
			return nil, err
		}
		if !c.Running() {
			if err := Start(c.ID); err != nil {
				if cleanup := Remove(c.ID); cleanup != nil {
					return nil, fmt.Errorf("%w; removing failed candidate: %v", err, cleanup)
				}
				op.CandidateID = ""
				return nil, err
			}
			c.State = "running"
		}
		if err := ensureContainerUser(c.ID, progress); err != nil {
			_ = Stop(c.ID)
			return nil, err
		}
		refreshCUDALinker(*c, progress)
		cleanGPUPlaceholders(*c, o, progress)
		op.CandidateID = c.ID
		return c, nil
	}
	if op.CandidateID != "" {
		if c, err := inspectByNameOrID(op.CandidateID); err == nil && c != nil {
			return adopt(c)
		}
	}
	if op.CandidateName != "" {
		if c, err := inspectByNameOrID(op.CandidateName); err == nil && c != nil {
			return adopt(c)
		}
	}
	candidate, err := createGeneration(o, progress)
	if err != nil {
		if isShmError(err) {
			op.CandidateID = ""
			if saveErr := envstate.Save(o.ID, st); saveErr != nil {
				return nil, fmt.Errorf("%w; saving cleared candidate: %v", err, saveErr)
			}
		}
		return nil, err
	}
	op.CandidateID = candidate.ID
	return candidate, nil
}

func checkRecreateShadow(c Info, g grants.Grant, root string, allowShadow bool) error {
	_, home, err := createHostUser(root)
	if err != nil {
		return err
	}
	if !hasNewMounts(c.LiveMounts(), g, root, paths.RunDir(c.Name), home) && !newUVPythonMount(c, g) {
		return nil
	}
	wasRunning := c.Running()
	started := false
	defer func() {
		if started {
			restoreRunning(c.ID, wasRunning)
		}
	}()
	if !c.Running() {
		if err := Start(c.ID); err != nil {
			return fmt.Errorf("cannot inspect mounts: %w", err)
		}
		started = true
	}
	conflicts, err := CheckShadow(c.LiveMounts(), g, root, paths.RunDir(c.Name), home, func(p string) (bool, error) {
		return pathHasContentIn(c.ID, p)
	})
	if err != nil {
		return err
	}
	return shadowConflictError(conflicts, allowShadow)
}

// shadowConflictError refuses unsafe conflicts outright; --allow-shadow
// accepts only mounts that hide existing files.
func shadowConflictError(conflicts []ShadowConflict, allowShadow bool) error {
	var hard, soft []ShadowConflict
	for _, x := range conflicts {
		if isUnsafeShadow(x) {
			hard = append(hard, x)
		} else {
			soft = append(soft, x)
		}
	}
	if len(hard) > 0 {
		return shadowError("refusing recreate; mount would replace HOME, cover its CLI state or cover /run/agentbox", hard)
	}
	if len(soft) > 0 && !allowShadow {
		return shadowError("refusing recreate; new mounts would hide existing files (pass --allow-shadow to accept)", soft)
	}
	return nil
}

func shadowError(prefix string, cs []ShadowConflict) error {
	parts := make([]string, 0, len(cs))
	for _, c := range cs {
		parts = append(parts, c.String())
	}
	return fmt.Errorf("%s: %s", prefix, strings.Join(parts, "; "))
}

func stateFromContainer(c Info, imageTag string) *envstate.File {
	ver := c.Version()
	st := &envstate.File{
		HelperProtocol:   protocolFromLabels(c.Labels),
		CompatEpoch:      ver.Epoch,
		Revision:         ver.Revision,
		ContainerID:      c.ID,
		BaseImage:        imageTag,
		BaseImageDigest:  c.Labels[LabelImageDigest],
		ActiveGeneration: c.Generation(),
		Generations:      map[string]envstate.Generation{},
	}
	if st.ActiveGeneration == 0 {
		st.ActiveGeneration = 1
	}
	st.NextAlloc = st.ActiveGeneration + 1
	st.PutGeneration(st.ActiveGeneration, envstate.Generation{
		ContainerID:     c.ID,
		Name:            c.Name,
		RunDir:          paths.RunDir(c.Name),
		CompatEpoch:     ver.Epoch,
		Revision:        ver.Revision,
		BaseImageDigest: st.BaseImageDigest,
	})
	return st
}

func restoreRunning(nameOrID string, wasRunning bool) {
	if wasRunning {
		_ = Start(nameOrID)
		return
	}
	_ = Stop(nameOrID)
}

// Recreate still refuses legacy shared HOME until the user rebuilds onto
// the isolated volume; snapshot recreate would keep the old volume.
func recreateLegacyHomeNote(c Info, profile string, progress io.Writer) {
	if c.HomeLayout() == "" || c.HomeLayout() != homes.LayoutVersion {
		fmt.Fprintf(progress, "agentbox: old shared HOME history will not appear after a rebuild; remove the old %s volume separately when no old containers use it\n", homes.LegacyVolumeName(profile))
	}
}
