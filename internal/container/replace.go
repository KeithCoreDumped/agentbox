package container

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"github.com/KeithCoreDumped/agentbox/internal/envstate"
	"github.com/KeithCoreDumped/agentbox/internal/envver"
	"github.com/KeithCoreDumped/agentbox/internal/grants"
	"github.com/KeithCoreDumped/agentbox/internal/homes"
	"github.com/KeithCoreDumped/agentbox/internal/paths"
	"github.com/KeithCoreDumped/agentbox/internal/replay"
	"github.com/KeithCoreDumped/agentbox/internal/workspace"
)

// Container replacement (docs/design/upgrade-and-migration.md §7).
//
// A replacement creates a new container while the old one keeps its
// running state, then removes the old container and renames the new one
// to <project>-<id12>. Grant apply and state migration first save the
// writable layer (docker commit, flattened to base + 1 layer only beyond
// maxSnapshotLayers, skipped when the layer holds nothing beyond its
// creation baseline); reset and
// a cross-epoch upgrade create the new container from an image. Every
// phase is journaled in the environment state; a failure keeps the old
// container and the journal, and rerunning the same command resumes.

// replaceSpec selects what a replacement creates.
type replaceSpec struct {
	// kind is envstate.OpReplace (keep the writable layer), OpReset or
	// OpRebuild (create from image).
	kind string
	// command resumes the operation, for example "grant apply".
	command string
	// image is the pinned image ID: the image a reset or rebuild creates
	// from, and the helper image for HOME preparation in every kind.
	image string
	// ref is the configured image reference recorded as the base image of
	// a reset or rebuild.
	ref string
	// target is the environment version of a reset or rebuild.
	target envver.Version
	// tmpInCommit keeps /tmp in the commit of an OpReplace whose stopped
	// source cannot start (tmp_commit.go), decided when it was planned.
	tmpInCommit bool
}

// beginReplace records a new replacement operation for old.
func beginReplace(root, profile, id string, old Info, st *envstate.File, spec replaceSpec) error {
	gen := st.AllocateGeneration()
	snapshot := old.SnapshotImage()
	if g, ok := st.Active(); ok && g.SnapshotImageID != "" {
		snapshot = g.SnapshotImageID
	}
	target := spec.target
	if spec.kind == envstate.OpReplace {
		target = st.Version()
	}
	phase := envstate.PhaseCreating
	if spec.kind == envstate.OpReplace {
		phase = envstate.PhaseCommit
	}
	st.Operation = &envstate.Operation{
		Kind:                  spec.kind,
		Command:               spec.command,
		Status:                envstate.StatusInProgress,
		Phase:                 phase,
		SourceGeneration:      old.Generation(),
		SourceID:              old.ID,
		SourceName:            old.Name,
		SourceRunDir:          old.RunDir(),
		SourceSnapshotImageID: snapshot,
		CandidateGeneration:   gen,
		CandidateName:         workspace.CandidateName(root, profile),
		CandidateRunDir:       paths.WorkspaceRunDir(id[:12], gen),
		OldRunning:            old.Running(),
		TargetImage:           spec.image,
		SourceEpoch:           st.CompatEpoch,
		SourceRevision:        st.Revision,
		TargetEpoch:           target.Epoch,
		TargetRevision:        target.Revision,
		TargetRef:             spec.ref,
	}
	if spec.kind == envstate.OpReplace {
		token, err := newSnapshotToken()
		if err != nil {
			return err
		}
		st.Operation.TmpToken = token
		st.Operation.TmpInCommit = spec.tmpInCommit
	}
	return envstate.Save(id, st)
}

// resumeReplace runs (or resumes) the recorded replacement to completion.
// The caller holds the maintenance and provisioning locks and has
// confirmed the replacement. yes (--yes) makes cross-epoch replay
// failures restore the old container without asking (settleReplay).
func resumeReplace(root, profile, id string, st *envstate.File, g grants.Grant, yes bool, progress io.Writer) (*Info, error) {
	op := st.Operation
	if op == nil {
		return nil, fmt.Errorf("no replacement in progress")
	}
	old, err := inspectByNameOrID(op.SourceID)
	if err != nil && !noSuchContainer(err) {
		return nil, err
	}
	if old != nil && (old.WorkspaceID() != id || old.Labels[LabelManaged] != "true") {
		return nil, fmt.Errorf("container %s does not belong to this workspace", old.Name)
	}
	if needsTmpMigration(op) {
		if old == nil {
			return nil, fmt.Errorf("source container %s is missing", op.SourceName)
		}
		if err := migrateTmpJournal(id, st); err != nil {
			return nil, err
		}
	}
	ctx := context.Background()
	if op.TmpToken != "" {
		var cancel context.CancelFunc
		ctx, cancel = signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
		defer cancel()
	}
	if crossEpochReplay(op) && op.Phase == envstate.PhaseRestoring {
		// An interrupted restore after a failed replay: finish it.
		return nil, restoreAfterReplay(id, st, old, nil, progress)
	}
	wasRunning := op.OldRunning
	fail := func(err error) error {
		if op.TmpImported || (op.TmpInCommit && old == nil && phaseAtLeast(op, envstate.PhaseSwitching)) {
			// The candidate owns the imported data, or holds the only
			// copy besides the snapshot once the source was removed.
			// Resume the switch without rolling back the source.
			return failMaintenance(id, st, nil, false, err)
		}
		if restoreErr := restoreTmpSource(context.Background(), id, st, old, progress, false); restoreErr != nil {
			return errors.Join(err, fmt.Errorf("restoring /tmp: %w; archive: %s; rerun agentbox %s %q to retry recovery", restoreErr, op.TmpArchive, op.Command, root))
		}
		return failMaintenance(id, st, old, wasRunning, err)
	}
	final := workspace.ContainerName(root, profile)
	// The new container requests GPUs: check the host before saving the
	// writable layer, the expensive step a missing driver would waste.
	if g.GPU {
		if err := checkGPUHost(g); err != nil {
			return nil, fail(err)
		}
	}

	keep := op.Kind == envstate.OpReplace
	if err := switchToTmpInCommit(root, id, st, old, g, progress); err != nil {
		return nil, fail(err)
	}
	if transferTmp(op) && !op.TmpImported {
		if op.TmpClearing {
			if err := restoreTmpSource(ctx, id, st, old, progress, true); err != nil {
				return nil, fmt.Errorf("recovering /tmp from %s: %w; rerun agentbox %s %q", op.TmpArchive, err, op.Command, root)
			}
		}
		if old == nil {
			return nil, fail(fmt.Errorf("source container %s is missing", op.SourceName))
		}
		if err := prepareTmpTransfer(ctx, id, st, *old, progress); err != nil {
			return nil, fail(err)
		}
		if wasRunning {
			old.State = "running"
		} else {
			old.State = "exited"
		}
	}
	if keep && !phaseAtLeast(op, envstate.PhaseCreating) {
		if op.SnapshotImageID == "" && !op.CommitSkipped {
			if old == nil {
				return nil, fail(fmt.Errorf("container %s to save was removed outside Agentbox; run `agentbox reset`", op.SourceName))
			}
			phase := envstate.PhaseCommit
			if op.Phase == envstate.PhaseFlatten {
				phase = envstate.PhaseFlatten
			}
			if err := setOpPhase(id, st, phase); err != nil {
				return nil, fail(err)
			}
			snap, err := saveContainerChanges(ctx, id, st, *old, progress)
			if err != nil {
				return nil, fail(err)
			}
			op.SnapshotImageID = snap
			if snap == op.CommitImageID {
				// The commit is used directly; it is no intermediate image.
				op.CommitImageID = ""
			}
			if err := envstate.Save(id, st); err != nil {
				return nil, fail(err)
			}
		}
		if op.CommitImageID != "" {
			if err := RemoveImage(op.CommitImageID); err == nil || noSuchImage(err) {
				op.CommitImageID = ""
			}
		}
		if err := setOpPhase(id, st, envstate.PhaseCreating); err != nil {
			return nil, fail(err)
		}
	}

	o, err := replaceCreateOpts(root, profile, id, st, g)
	if err != nil {
		return nil, fail(err)
	}

	var candidate *Info
	if !phaseAtLeast(op, envstate.PhaseSwitching) {
		fmt.Fprintf(progress, "agentbox: creating new container %s\n", final)
		candidate, err = ensureCandidate(st, o, progress)
		if err != nil {
			return nil, fail(err)
		}
		if err := setOpPhase(id, st, envstate.PhaseSwitching); err != nil {
			return nil, fail(err)
		}
	} else {
		candidate, err = inspectByNameOrID(op.CandidateID)
		if err != nil && !noSuchContainer(err) {
			return nil, fail(err)
		}
		if candidate == nil {
			// The new container vanished before the switch completed;
			// create it again on the next attempt.
			if op.TmpImported {
				if old == nil {
					return nil, fmt.Errorf("new container %s is missing after source removal; /tmp archive: %s", op.CandidateName, op.TmpArchive)
				}
				op.TmpImported = false
			}
			op.CandidateID = ""
			op.Phase = envstate.PhaseCreating
			return nil, fail(fmt.Errorf("new container %s is missing", op.CandidateName))
		}
		if candidate.Name == final {
			o.Name = final
		}
		if err := validateCandidate(*candidate, o); err != nil {
			return nil, fail(err)
		}
	}

	if transferTmp(op) && !op.TmpImported {
		// Without a commit the candidate's /tmp is the old image's, which
		// the archive of the full /tmp supersedes.
		if err := importTmpTransfer(ctx, *candidate, op, progress, "importing /tmp", false, op.CommitSkipped); err != nil {
			return nil, fail(err)
		}
		if err := ctx.Err(); err != nil {
			return nil, fail(err)
		}
		op.TmpImported = true
		if err := envstate.Save(id, st); err != nil {
			op.TmpImported = false
			return nil, fail(err)
		}
	}

	if crossEpochReplay(op) && (old == nil || old.ID != candidate.ID) {
		if !op.ReplayDone {
			rep, err := replayIntoCandidate(id, old, *candidate, progress)
			if err != nil {
				return nil, fail(err)
			}
			if err := settleReplay(id, st, old, rep, yes, progress); err != nil {
				var restored *ReplayRestoredError
				if errors.As(err, &restored) {
					return nil, err
				}
				return nil, fail(err)
			}
		} else if err := replay.Accept(replayDir(id), nil); err != nil {
			// An interrupted switch after the replay finished.
			fmt.Fprintf(progress, "agentbox: warning: cannot settle the replay journal: %v\n", err)
		}
	}
	if old != nil && old.ID != candidate.ID {
		if held, err := heldExecLocks(*old); err != nil {
			return nil, fail(err)
		} else if len(held) > 0 {
			return nil, fail(ErrActiveExec)
		}
		fmt.Fprintln(progress, "agentbox: removing old container")
		if err := Remove(old.ID); err != nil && !noSuchContainer(err) {
			return nil, fail(err)
		}
		old = nil
	}
	if candidate.Name != final {
		if other, err := inspectByNameOrID(final); err != nil && !noSuchContainer(err) {
			return nil, fail(err)
		} else if other != nil && other.ID != candidate.ID {
			return nil, fail(fmt.Errorf("container name %s is used by another container (%s); rename or remove it and retry", final, shortImageID(other.ID)))
		}
		if _, err := runDocker("rename", candidate.ID, final); err != nil {
			return nil, fail(err)
		}
		candidate.Name = final
	}
	o.Name = final

	sourceRunDir := op.SourceRunDir
	commitImage := op.CommitImageID
	gen := op.CandidateGeneration
	if op.TmpToken != "" && !wasRunning && candidate.Running() {
		if err := Stop(candidate.ID); err != nil {
			return nil, fail(fmt.Errorf("restoring stopped state of %s: %w", candidate.Name, err))
		}
		candidate.State = "exited"
	}
	if err := discardTmpFiles(op); err != nil {
		return nil, err
	}
	if err := commitActive(id, st, gen, candidate, o); err != nil {
		return nil, err
	}
	for k := range st.Generations {
		if k != strconv.Itoa(gen) {
			delete(st.Generations, k)
		}
	}
	if err := envstate.Save(id, st); err != nil {
		return nil, err
	}
	removeRunDir(sourceRunDir, candidate.RunDir(), progress)
	if commitImage != "" {
		_ = RemoveImage(commitImage)
	}
	pruneWorkspaceSnapshots(id, progress)
	if !wasRunning && candidate.Running() {
		if err := Stop(candidate.ID); err == nil {
			candidate.State = "exited"
		}
	}
	return candidate, nil
}

// replaceCreateOpts builds the create options of the recorded replacement.
func replaceCreateOpts(root, profile, id string, st *envstate.File, g grants.Grant) (createOpts, error) {
	op := st.Operation
	gen := op.CandidateGeneration
	var o createOpts
	var err error
	if op.Kind == envstate.OpReplace {
		o, err = newCreateOpts(root, profile, id, op.TargetImage, st.BaseImageDigest, op.CandidateName, gen, st.Version(), metadataSource(st.Version(), op.SnapshotImageID), op.SnapshotImageID, g)
		if err != nil {
			return o, err
		}
		o.HelperProtocol = st.HelperProtocol
		o.BaseImage = st.BaseImage
		if o.BaseImage == "" {
			o.BaseImage = op.TargetImage
		}
		o.BaseDigest = st.BaseImageDigest
	} else {
		target := envver.Version{Epoch: op.TargetEpoch, Revision: op.TargetRevision}
		o, err = newCreateOpts(root, profile, id, op.TargetImage, ImageDigest(op.TargetImage), op.CandidateName, gen, target, metadataSource(target, ""), "", g)
		if err != nil {
			return o, err
		}
		if op.TargetRef != "" {
			o.BaseImage = op.TargetRef
		}
	}
	if op.CandidateRunDir != "" {
		o.RunDir = op.CandidateRunDir
	}
	return o, nil
}

// removeRunDir deletes a replaced container's run directory. Only
// directories under StateDir()/run are touched, and never keep.
func removeRunDir(dir, keep string, progress io.Writer) {
	if dir == "" || filepath.Clean(dir) == filepath.Clean(keep) {
		return
	}
	runRoot := filepath.Join(paths.StateDir(), "run") + string(filepath.Separator)
	if !strings.HasPrefix(filepath.Clean(dir)+string(filepath.Separator), runRoot) || filepath.Clean(dir) == filepath.Clean(runRoot) {
		fmt.Fprintf(progress, "agentbox: warning: not removing run directory %s outside %s\n", dir, runRoot)
		return
	}
	if err := os.RemoveAll(dir); err != nil {
		fmt.Fprintf(progress, "agentbox: warning: cannot remove old run directory: %v\n", err)
	}
}

// ensureCandidate creates the new container, or adopts the one an
// interrupted attempt created after validating it.
func ensureCandidate(st *envstate.File, o createOpts, progress io.Writer) (*Info, error) {
	op := st.Operation
	create := func() (*Info, error) {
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
		if err := envstate.Save(o.ID, st); err != nil {
			return nil, err
		}
		return candidate, nil
	}
	adopt := func(c *Info) (*Info, error) {
		if op.CandidateID != "" && !c.SameID(op.CandidateID) {
			return nil, fmt.Errorf("container %s does not match the recorded new container %s", c.Name, shortImageID(op.CandidateID))
		}
		if err := validateCandidate(*c, o); err != nil {
			if replacing(op) && c.Name == op.CandidateName && c.WorkspaceID() == o.ID && !c.SameID(op.SourceID) && !isShmError(err) {
				// A new container left by an earlier attempt with other
				// parameters (for example the grant changed again):
				// it never became active, so create it afresh.
				if rmErr := Remove(c.ID); rmErr != nil {
					return nil, fmt.Errorf("%w; removing the stale new container: %v", err, rmErr)
				}
				op.CandidateID = ""
				return create()
			}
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
					return nil, fmt.Errorf("%w; removing failed new container: %v", err, cleanup)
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
		installWSLRegStub(*c, progress)
		recordWriteBaseline(*c)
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
	return create()
}

// crossEpochReplay reports the replacement of a cross-epoch upgrade,
// which replays system changes into the new container.
func crossEpochReplay(op *envstate.Operation) bool {
	return op != nil && op.Kind == envstate.OpRebuild && op.Command == "upgrade"
}

// replacing reports an operation that replaces an existing container.
func replacing(op *envstate.Operation) bool {
	return op != nil && (op.Kind == envstate.OpReplace || op.Kind == envstate.OpReset || op.Kind == envstate.OpRebuild)
}

// shadowPrompt checks whether the grant's mounts would hide content the
// old container has. Unsafe conflicts are errors; mounts that only hide
// existing files need confirmation (formerly --allow-shadow). A stopped
// container is started for the check and stopped again. The content check
// is best effort: when the container cannot be started or a path cannot
// be checked, the paths are listed as not checked instead of refusing,
// because hidden content stays in the saved changes and the grant that
// adds the mount is the user's own.
func shadowPrompt(c Info, g grants.Grant, root string) (*Prompt, error) {
	_, home, err := createHostUser(root)
	if err != nil {
		return nil, err
	}
	if !hasNewMounts(c.LiveMounts(), g, root, c.RunDir(), home) && !newUVPythonMount(c, g) {
		return nil, nil
	}
	wasRunning := c.Running()
	started := false
	defer func() {
		if started {
			restoreRunning(c.ID, wasRunning)
		}
	}()
	var startErr error
	if !c.Running() {
		if err := Start(c.ID); err != nil {
			startErr = err
		} else {
			started = true
		}
	}
	conflicts, err := CheckShadow(c.LiveMounts(), g, root, c.RunDir(), home, func(p string) (bool, error) {
		if startErr != nil {
			return false, errContainerNotStarted
		}
		return pathHasContentIn(c.ID, p)
	})
	if err != nil {
		return nil, err
	}
	hard, soft, unchecked := classifyShadow(conflicts)
	if len(hard) > 0 {
		return nil, fmt.Errorf("refusing to create the new container; a mount would replace HOME, cover its CLI state or cover /run/agentbox: %s", strings.Join(hard, "; "))
	}
	if len(soft) == 0 && len(unchecked) == 0 {
		return nil, nil
	}
	summary := fmt.Sprintf("New mounts would hide existing content in %s (the content stays in the saved changes but is not visible while mounted):", c.Name)
	if len(unchecked) > 0 {
		why := ""
		if startErr != nil {
			why = fmt.Sprintf(" because it cannot be started (%s)", firstLine(startErr.Error()))
		}
		summary = fmt.Sprintf("Could not check whether new mounts hide existing content in %s%s. Hidden content stays in the saved changes and is visible again once the mount is removed:", c.Name, why)
	}
	return &Prompt{
		Kind:      "shadow",
		Workspace: c.WorkspaceID(),
		Summary:   summary,
		Items:     append(soft, unchecked...),
		Question:  "Continue?",
	}, nil
}

// errContainerNotStarted marks paths left unchecked because the old
// container could not be started; the prompt gives the start error once.
var errContainerNotStarted = errors.New("container not started")

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return strings.TrimSpace(s[:i])
	}
	return s
}

// classifyShadow splits conflicts into unsafe ones, which always refuse,
// and ones that only hide existing files, which need confirmation.
func classifyShadow(conflicts []ShadowConflict) (hard, soft, unchecked []string) {
	for _, x := range conflicts {
		switch {
		case isUnsafeShadow(x):
			hard = append(hard, x.String())
		case x.Unchecked && x.Reason == "not checked: "+errContainerNotStarted.Error():
			x.Reason = "not checked"
			unchecked = append(unchecked, x.String())
		case x.Unchecked:
			unchecked = append(unchecked, x.String())
		default:
			soft = append(soft, x.String())
		}
	}
	return hard, soft, unchecked
}

func stateFromContainer(c Info, imageTag string) *envstate.File {
	ver := c.Version()
	st := &envstate.File{
		HelperProtocol:   protocolFromLabels(c.Labels),
		CompatEpoch:      ver.Epoch,
		Revision:         ver.Revision,
		ContainerID:      c.ID,
		BaseImage:        c.Labels[LabelImage],
		BaseImageDigest:  c.Labels[LabelImageDigest],
		ActiveGeneration: c.Generation(),
		Generations:      map[string]envstate.Generation{},
	}
	if st.BaseImage == "" {
		st.BaseImage = imageTag
	}
	if st.ActiveGeneration == 0 {
		st.ActiveGeneration = 1
	}
	st.NextAlloc = st.ActiveGeneration + 1
	st.PutGeneration(st.ActiveGeneration, envstate.Generation{
		ContainerID:     c.ID,
		Name:            c.Name,
		RunDir:          c.RunDir(),
		CompatEpoch:     ver.Epoch,
		Revision:        ver.Revision,
		BaseImageDigest: st.BaseImageDigest,
		SnapshotImageID: c.SnapshotImage(),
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

// lockedMaintenance takes the maintenance and provisioning locks and
// migrates the state schema.
func lockedMaintenance(root, profile string) (id string, unlock func(), err error) {
	if err := checkWorkspaceDaemon(root, profile); err != nil {
		return "", nil, err
	}
	id = workspace.ID(root, profile)
	unlockM, err := LockExclusive(id)
	if err != nil {
		return "", nil, err
	}
	unlockP, err := lockProvision(id)
	if err != nil {
		_ = unlockM()
		return "", nil, err
	}
	unlock = func() { _ = unlockP(); _ = unlockM() }
	if err := envstate.Migrate(id); err != nil {
		unlock()
		return "", nil, err
	}
	return id, unlock, nil
}

// lockedPlanning takes the locks for a read-only plan. It prefers the
// maintenance locks; when sessions hold the workspace it falls back to the
// shared maintain lock plus the provisioning lock, which still keeps
// maintenance out while planning, and reports busy. The state schema is
// only migrated on the exclusive path; a busy plan reports an old schema
// through envstate.Load instead.
func lockedPlanning(root, profile string) (id string, unlock func(), busy bool, err error) {
	id, unlock, err = lockedMaintenance(root, profile)
	if !errors.Is(err, ErrActiveExec) {
		return id, unlock, false, err
	}
	id = workspace.ID(root, profile)
	unlockS, err := LockSession(id)
	if err != nil {
		return "", nil, false, err
	}
	unlockP, err := lockProvision(id)
	if err != nil {
		_ = unlockS()
		return "", nil, false, err
	}
	return id, func() { _ = unlockP(); _ = unlockS() }, true, nil
}

// checkReplaceable refuses replacement of containers this CLI must not
// write to.
func checkReplaceable(c Info) error {
	if c.HomeLayout() != homes.LayoutVersion {
		return fmt.Errorf("legacy shared HOME is not migrated; preserve its volume and follow https://github.com/KeithCoreDumped/agentbox/blob/main/docs/user/migration/fresh-install.md")
	}
	if err := CheckWritable(c.WorkspaceID()); err != nil {
		return err
	}
	if held, err := heldExecLocks(c); err != nil {
		return err
	} else if len(held) > 0 {
		return ErrActiveExec
	}
	return nil
}

// errNeedsUpgrade marks state written by an earlier Agentbox version.
var errNeedsUpgrade = errors.New("workspace state is from an earlier Agentbox version; run `agentbox upgrade` first")

// opOf returns st's operation; st may be nil.
func opOf(st *envstate.File) *envstate.Operation {
	if st == nil {
		return nil
	}
	return st.Operation
}
