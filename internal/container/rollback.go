package container

import (
	"fmt"
	"io"
	"os"

	"github.com/KeithCoreDumped/agentbox/internal/envstate"
	"github.com/KeithCoreDumped/agentbox/internal/homes"
	"github.com/KeithCoreDumped/agentbox/internal/paths"
	"github.com/KeithCoreDumped/agentbox/internal/workspace"
)

// Rollback switches the active pointer to an existing generation.
func Rollback(root, profile string, generation int, progress io.Writer) (*Info, error) {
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
	current, _ := Find(id)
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

	st, err := envstate.Load(id)
	if err != nil {
		return err
	}
	if st == nil {
		return fmt.Errorf("no environment state for %s", root)
	}
	if generation == st.ActiveGeneration {
		return fmt.Errorf("refusing to delete the active container (generation %d)", generation)
	}
	g, ok := st.Generation(generation)
	if !ok {
		return fmt.Errorf("generation %d is not recorded", generation)
	}
	if g.ContainerID != "" {
		_ = Stop(g.ContainerID)
		if err := Remove(g.ContainerID); err != nil {
			return err
		}
	}
	if g.RunDir != "" {
		_ = os.RemoveAll(g.RunDir)
	} else if g.Name != "" {
		_ = os.RemoveAll(paths.RunDir(g.Name))
	}
	snap := g.SnapshotImageID
	st.DeleteGeneration(generation)
	if err := envstate.Save(id, st); err != nil {
		return err
	}
	if snap != "" && !st.SnapshotReferenced(snap) {
		_ = RemoveImage(snap)
	}
	fmt.Fprintf(progress, "agentbox: removed generation %d; HOME, workspace and grants were not deleted\n", generation)
	fmt.Fprintf(progress, "agentbox: CLI history is kept in %s; %s\n", homes.VolumeName, homes.PruneWarning)
	return nil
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

	st, err := envstate.Load(id)
	if err != nil {
		return err
	}
	c, err := Find(id)
	if err != nil {
		return err
	}
	if st != nil {
		for k := range st.Generations {
			if k != fmt.Sprintf("%d", st.ActiveGeneration) {
				return fmt.Errorf("stale generations remain; remove them with `agentbox container remove --generation N` before `agentbox rm`")
			}
		}
	}
	if c == nil {
		return fmt.Errorf("no container for %s", root)
	}
	if err := Remove(c.ID); err != nil {
		return err
	}
	_ = os.RemoveAll(paths.RunDir(c.Name))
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
