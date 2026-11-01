package container

import (
	"errors"
	"fmt"
	"github.com/KeithCoreDumped/agentbox/internal/auxfiles"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/KeithCoreDumped/agentbox/internal/envstate"
	"github.com/KeithCoreDumped/agentbox/internal/grants"
	"github.com/KeithCoreDumped/agentbox/internal/homes"
	"github.com/KeithCoreDumped/agentbox/internal/paths"
	"github.com/KeithCoreDumped/agentbox/internal/workspace"
)

// Rollback switches the active pointer to an existing generation.
func Rollback(root, profile string, generation int, progress io.Writer) (*Info, error) {
	if err := checkWorkspaceDaemon(root, profile); err != nil {
		return nil, err
	}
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

	if err := CheckWritable(id); err != nil {
		return nil, err
	}
	st, err := envstate.Load(id)
	if err != nil {
		return nil, err
	}
	if st == nil {
		return nil, fmt.Errorf("no environment state for %s", root)
	}
	op, err := existingOperation(st, envstate.OpRollback)
	if err != nil {
		return nil, err
	}
	if op != nil {
		if generation != op.TargetGeneration {
			return nil, fmt.Errorf("unfinished rollback to generation %d; pass --generation %d to resume", op.TargetGeneration, op.TargetGeneration)
		}
		generation = op.TargetGeneration
	}
	if generation == st.ActiveGeneration && op == nil {
		return Find(id)
	}
	target, ok := st.Generation(generation)
	if !ok || target.ContainerID == "" {
		return nil, fmt.Errorf("generation %d is not available", generation)
	}
	infos, err := inspect([]string{target.ContainerID})
	if err != nil || len(infos) == 0 {
		return nil, fmt.Errorf("generation %d container %s is missing", generation, target.ContainerID)
	}
	dest := infos[0]
	if target.HelperProtocol > auxfiles.ProtocolVersion || protocolFromLabels(dest.Labels) > auxfiles.ProtocolVersion {
		return nil, fmt.Errorf("generation helper requires a newer Agentbox CLI; install a newer CLI")
	}
	if err := checkRootlessNetwork(dest.Labels[LabelNetwork]); err != nil {
		return nil, err
	}
	if dest.Labels[LabelNetwork] == "proxy" {
		if err := checkProxyTopology(dest); err != nil {
			return nil, err
		}
	}
	// Before the current generation stops, so it keeps running.
	if !dest.Running() {
		if err := checkBindSources(dest); err != nil {
			return nil, err
		}
	}
	// An active container removed outside Agentbox has nothing to stop;
	// switching to a retained generation is the recovery.
	current, findErr := Find(id)
	sourceMissing := errors.Is(findErr, ErrActiveMissing)
	if findErr != nil && !sourceMissing {
		return nil, findErr
	} else if current != nil {
		if held, err := heldExecLocks(current.Name); err != nil {
			return nil, err
		} else if len(held) > 0 {
			return nil, ErrActiveExec
		}
	}
	wasRunning := current != nil && current.Running()
	if op == nil {
		st.Operation = &envstate.Operation{
			Kind:             envstate.OpRollback,
			Status:           envstate.StatusInProgress,
			Phase:            envstate.PhaseSwitching,
			SourceGeneration: st.ActiveGeneration,
			TargetGeneration: generation,
			OldRunning:       wasRunning,
		}
		if err := envstate.Save(id, st); err != nil {
			return nil, err
		}
		wasRunning = st.Operation.OldRunning
	} else {
		wasRunning = op.OldRunning
	}
	if current != nil && current.Running() {
		if err := Stop(current.ID); err != nil {
			return nil, failMaintenance(id, st, current, wasRunning, err)
		}
	}
	if err := Start(dest.ID); err != nil {
		return nil, failMaintenance(id, st, current, wasRunning, err)
	}
	// The source generation's container is gone and cannot be rolled back
	// to; drop its record and run directory. Its snapshot, if any, becomes
	// an orphan that status reports and prune collects.
	source := st.ActiveGeneration
	if sourceMissing && source != generation {
		if g, ok := st.Generation(source); ok && g.Name != "" && filepath.Base(g.Name) == g.Name && g.Name != "." && g.Name != ".." {
			_ = os.RemoveAll(paths.RunDir(g.Name))
		}
		st.DeleteGeneration(source)
		fmt.Fprintf(progress, "agentbox: generation %d's container was removed outside Agentbox; dropped it from workspace state\n", source)
	}
	st.HelperProtocol = target.HelperProtocol
	st.ActiveGeneration = generation
	st.ContainerID = dest.ID
	st.CompatEpoch = target.CompatEpoch
	st.Revision = target.Revision
	st.BaseImageDigest = target.BaseImageDigest
	st.Operation = nil
	if err := envstate.Save(id, st); err != nil {
		return nil, err
	}
	fmt.Fprintf(progress, "agentbox: rolled back to generation %d (%s)\n", generation, dest.Name)
	if g, err := grants.LoadWithConda(root, profile, recordedCondaPrefix(&dest)); err == nil && dest.GPUState() == GPUAll && !g.GPU {
		fmt.Fprintln(progress, "agentbox: warning: this generation still has all GPUs, inconsistent with the current grant")
	}
	dest.State = "running"
	startReaper(dest.Name, progress)
	return &dest, nil
}

// RemoveGeneration deletes a non-active generation's container and run dir.
func RemoveGeneration(root, profile string, generation int, progress io.Writer) error {
	if profile == "" {
		profile = workspace.DefaultProfile
	}
	id := workspace.ID(root, profile)
	unlockM, err := LockExclusive(id)
	if err != nil {
		return err
	}
	defer unlockM()
	unlockP, err := lockProvision(id)
	if err != nil {
		return err
	}
	defer unlockP()

	if err := CheckWritable(id); err != nil {
		return err
	}
	st, err := envstate.Load(id)
	if err != nil {
		return err
	}
	if st == nil {
		return fmt.Errorf("no environment state for %s", root)
	}
	return removeGenerationLocked(id, st, generation, progress)
}

// Prune explicitly collects retained generations, newest first for --keep.
func Prune(root, profile string, keep, generation int, w io.Writer) error {
	if profile == "" {
		profile = workspace.DefaultProfile
	}
	id := workspace.ID(root, profile)
	unlock, err := LockExclusive(id)
	if err != nil {
		return err
	}
	defer unlock()
	unlockP, err := lockProvision(id)
	if err != nil {
		return err
	}
	defer unlockP()
	if err := CheckWritable(id); err != nil {
		return err
	}
	st, err := envstate.Load(id)
	if err != nil {
		return err
	}
	if st == nil {
		return fmt.Errorf("no environment state for %s", root)
	}
	if c, err := Find(id); err != nil && !errors.Is(err, ErrActiveMissing) {
		return err
	} else if c != nil {
		if held, err := heldExecLocks(c.Name); err != nil {
			return err
		} else if len(held) > 0 {
			return ErrActiveExec
		}
	}
	if st.HelperProtocol > auxfiles.ProtocolVersion {
		return fmt.Errorf("container helper requires a newer Agentbox CLI; install a newer CLI")
	}
	if st.Operation != nil {
		if st.Operation.Kind != envstate.OpRemove {
			return pendingOperationError(st)
		}
		if generation != st.Operation.TargetGeneration {
			return pendingOperationError(st)
		}
	}
	if generation > 0 {
		return removeGenerationLocked(id, st, generation, w)
	}
	var gens []int
	for k := range st.Generations {
		n, _ := strconv.Atoi(k)
		if n != st.ActiveGeneration {
			gens = append(gens, n)
		}
	}
	sort.Sort(sort.Reverse(sort.IntSlice(gens)))
	if keep > len(gens) {
		keep = len(gens)
	}
	for _, n := range gens[keep:] {
		if err := removeGenerationLocked(id, st, n, w); err != nil {
			return err
		}
	}
	return pruneOrphanSnapshots(id, w)
}
func removeGenerationLocked(id string, st *envstate.File, generation int, w io.Writer) error {
	if generation == st.ActiveGeneration {
		return fmt.Errorf("refusing to delete active generation %d", generation)
	}
	if st.Operation != nil && (st.Operation.Kind != envstate.OpRemove || st.Operation.TargetGeneration != generation) {
		return pendingOperationError(st)
	}
	g, ok := st.Generation(generation)
	if !ok {
		return fmt.Errorf("generation %d is not recorded", generation)
	}
	if st.Operation == nil {
		st.Operation = &envstate.Operation{Kind: envstate.OpRemove, Status: envstate.StatusInProgress, Phase: envstate.PhaseStopping, TargetGeneration: generation}
		if err := envstate.Save(id, st); err != nil {
			return err
		}
	}
	fail := func(err error) error { return failMaintenance(id, st, nil, false, err) }
	if g.ContainerID != "" {
		c, err := inspectByNameOrID(g.ContainerID)
		if err != nil && !strings.Contains(strings.ToLower(err.Error()), "no such") {
			return fail(err)
		}
		if c != nil {
			if c.WorkspaceID() != id || c.Generation() != generation || c.Labels[LabelManaged] != "true" {
				return fail(fmt.Errorf("refusing to delete container outside this managed generation"))
			}
			if held, err := heldExecLocks(c.Name); err != nil {
				return fail(err)
			} else if len(held) > 0 {
				return fail(ErrActiveExec)
			}
			if err := Remove(c.ID); err != nil {
				return fail(err)
			}
		}
	}
	if g.Name != "" {
		if filepath.Base(g.Name) != g.Name || g.Name == "." || g.Name == ".." {
			return fail(fmt.Errorf("invalid managed generation name"))
		}
		expected := paths.RunDir(g.Name)
		if g.RunDir != "" && g.RunDir != expected {
			return fail(fmt.Errorf("generation run directory is outside managed container directory"))
		}
		if err := os.RemoveAll(expected); err != nil {
			return fail(err)
		}
	}
	if snap := g.SnapshotImageID; snap != "" {
		protected, _, err := snapshotProtected(id, generation, snap, "")
		if err != nil {
			return fail(err)
		}
		if !protected {
			if err := RemoveImage(snap); err != nil && !strings.Contains(strings.ToLower(err.Error()), "no such image") {
				if !dependentImageError(err) {
					return fail(err)
				}
				fmt.Fprintf(w, "agentbox: snapshot %s is a parent of a newer snapshot; kept for a later `agentbox prune`\n", snap)
			}
		}
	}
	st.DeleteGeneration(generation)
	st.Operation = nil
	if err := envstate.Save(id, st); err != nil {
		return err
	}
	fmt.Fprintf(w, "agentbox: pruned generation %d; HOME history, workspace and grants are retained\n", generation)
	return nil
}

// snapshotProtected reports whether snap is still referenced by a live
// container, a generation other than (id, generation), or an operation.
// token is the image's operation label, matched against operations whose
// commit has not recorded an image ID yet. When some state file cannot be
// read, the snapshot is kept and unknown names the reason.
func snapshotProtected(id string, generation int, snap, token string) (protected bool, unknown string, err error) {
	infos, err := List()
	if err != nil {
		return false, "", err
	}
	for _, c := range infos {
		if c.Image == snap || c.ImageID == snap || c.SnapshotImage() == snap {
			return true, "", nil
		}
	}
	files, err := filepath.Glob(filepath.Join(paths.StateDir(), "environments", "*.json"))
	if err != nil {
		return false, "", err
	}
	for _, file := range files {
		other := strings.TrimSuffix(filepath.Base(file), ".json")
		// Another workspace may still await schema migration or come from
		// a newer CLI; read its references without migrating, and keep
		// the snapshot when they cannot be read.
		st, err := envstate.LoadReferences(other)
		if err != nil {
			if unknown == "" {
				unknown = fmt.Sprintf("state %s cannot be read: %v", file, err)
			}
			continue
		}
		if st == nil {
			continue
		}
		for k, g := range st.Generations {
			if other == id && k == strconv.Itoa(generation) {
				continue
			}
			if g.SnapshotImageID == snap || g.BaseImageDigest == snap {
				return true, "", nil
			}
		}
		if op := st.Operation; op != nil && (op.SnapshotImageID == snap || op.TargetImage == snap || (token != "" && op.SnapshotToken == token)) {
			return true, "", nil
		}
	}
	return unknown != "", unknown, nil
}

// RemoveActive removes the active container when it is the only generation.
func RemoveActive(root, profile string, progress io.Writer) error {
	if profile == "" {
		profile = workspace.DefaultProfile
	}
	id := workspace.ID(root, profile)
	unlockM, err := LockExclusive(id)
	if err != nil {
		return err
	}
	defer unlockM()
	unlockP, err := lockProvision(id)
	if err != nil {
		return err
	}
	defer unlockP()

	if err := CheckWritable(id); err != nil {
		return err
	}
	st, err := envstate.Load(id)
	if err != nil {
		return err
	}
	c, err := Find(id)
	missing := errors.Is(err, ErrActiveMissing)
	if err != nil && !missing {
		return err
	}
	if st != nil && st.Operation != nil {
		return pendingOperationError(st)
	}
	if st != nil {
		for k := range st.Generations {
			if k != fmt.Sprintf("%d", st.ActiveGeneration) {
				if missing {
					return fmt.Errorf("active container %s was removed outside Agentbox and retained generations remain; switch to one with `agentbox rollback --generation N`, or remove them with `agentbox prune` before `agentbox rm`", st.ContainerID)
				}
				return fmt.Errorf("stale generations remain; remove them with `agentbox prune --generation N` before `agentbox rm`")
			}
		}
	}
	if missing {
		name := ""
		if g, ok := st.Active(); ok {
			name = g.Name
		}
		if name != "" {
			if filepath.Base(name) != name || name == "." || name == ".." {
				return fmt.Errorf("invalid managed generation name")
			}
			_ = os.RemoveAll(paths.RunDir(name))
		}
		fmt.Fprintf(progress, "agentbox: active container %s was removed outside Agentbox; clearing workspace state\n", st.ContainerID)
	} else if c == nil {
		return fmt.Errorf("no container for %s", root)
	} else {
		if err := Remove(c.ID); err != nil {
			return err
		}
		_ = os.RemoveAll(paths.RunDir(c.Name))
	}
	if st != nil {
		if g, ok := st.Active(); ok && g.SnapshotImageID != "" {
			st.DeleteGeneration(st.ActiveGeneration)
			if !st.SnapshotReferenced(g.SnapshotImageID) {
				_ = RemoveImage(g.SnapshotImageID)
			}
		}
	}
	_ = envstate.Remove(id)
	fmt.Fprintf(progress, "agentbox: CLI history is kept in %s; %s\n", homes.VolumeName, homes.PruneWarning)
	return nil
}

// dependentImageError reports the classic image store refusing to delete
// a snapshot that a later commit was layered on. The snapshot stays
// labelled and is pruned once its children are gone.
func dependentImageError(err error) bool {
	return err != nil && strings.Contains(strings.ToLower(err.Error()), "dependent child images")
}
