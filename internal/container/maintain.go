package container

import (
	"encoding/json"
	"fmt"

	"github.com/KeithCoreDumped/agentbox/internal/envstate"
	"github.com/KeithCoreDumped/agentbox/internal/release"
)

var phaseOrder = map[string]int{
	envstate.PhaseStopping:  1,
	envstate.PhaseCommit:    2,
	envstate.PhaseCreating:  3,
	envstate.PhaseSwitching: 4,
	envstate.PhaseMigrating: 1,
}

func phaseAtLeast(op *envstate.Operation, phase string) bool {
	if op == nil {
		return false
	}
	return phaseOrder[op.Phase] >= phaseOrder[phase]
}

// existingOperation returns a matching unfinished operation to resume.
// A different kind (or a matching kind the caller is not allowed to
// resume) is refused so a later command cannot overwrite the record.
func existingOperation(st *envstate.File, kind string) (*envstate.Operation, error) {
	if st == nil || st.Operation == nil {
		return nil, nil
	}
	op := st.Operation
	if op.Kind != kind {
		return nil, pendingOperationError(st)
	}
	switch op.Status {
	case envstate.StatusInProgress, envstate.StatusFailed:
		return op, nil
	default:
		return nil, pendingOperationError(st)
	}
}

func setOpPhase(id string, st *envstate.File, phase string) error {
	if st != nil && st.Operation != nil {
		st.Operation.Phase = phase
		st.Operation.Status = envstate.StatusInProgress
		st.Operation.Error = ""
	}
	return envstate.Save(id, st)
}

func failMaintenance(id string, st *envstate.File, old *Info, wasRunning bool, err error) error {
	if old != nil {
		restoreRunning(old.ID, wasRunning)
	}
	if st == nil {
		return err
	}
	if st.Operation != nil {
		st.Operation.Status = envstate.StatusFailed
		if err != nil {
			st.Operation.Error = err.Error()
		}
	}
	if saveErr := envstate.Save(id, st); saveErr != nil {
		if err != nil {
			return fmt.Errorf("%w; persist state: %v", err, saveErr)
		}
		return saveErr
	}
	return err
}

// stopOldForResume stops the source generation when an operation resumes
// past Stopping. A failed attempt restarts it when it was running, so it
// must not be committed while running or left running beside the
// candidate. Failure restores it like any other maintenance failure.
func stopOldForResume(id string, st *envstate.File, old *Info, wasRunning bool) error {
	current, err := inspectByNameOrID(old.ID)
	if err != nil {
		return failMaintenance(id, st, old, wasRunning, err)
	}
	if current == nil || !current.Running() {
		return nil
	}
	if err := Stop(old.ID); err != nil {
		return failMaintenance(id, st, old, wasRunning, err)
	}
	old.State = "exited"
	return nil
}

func attachManifest(op *envstate.Operation, man *release.Manifest) error {
	if op == nil {
		return fmt.Errorf("nil operation")
	}
	if man == nil {
		return fmt.Errorf("nil environment manifest")
	}
	raw, err := json.Marshal(man)
	if err != nil {
		return err
	}
	d, err := release.Digest(man)
	if err != nil {
		return err
	}
	op.TargetManifest = raw
	op.TargetManifestDigest = d
	return nil
}

func manifestForRetry(st *envstate.File, cached *release.Manifest) (*release.Manifest, error) {
	if st == nil || st.Operation == nil {
		return nil, fmt.Errorf("no upgrade to retry")
	}
	op := st.Operation
	if len(op.TargetManifest) > 0 {
		stored, err := release.Parse(op.TargetManifest)
		if err != nil {
			return nil, fmt.Errorf("stored environment manifest: %w", err)
		}
		d, err := release.Digest(stored)
		if err != nil {
			return nil, err
		}
		if op.TargetManifestDigest != "" && d != op.TargetManifestDigest {
			return nil, fmt.Errorf("stored environment manifest digest mismatch")
		}
		return stored, nil
	}
	if op.TargetManifestDigest == "" {
		return nil, fmt.Errorf("upgrade operation is missing the original environment manifest")
	}
	if cached == nil {
		return nil, fmt.Errorf("no environment manifest; run `agentbox upgrade` with network access to fetch it")
	}
	d, err := release.Digest(cached)
	if err != nil {
		return nil, err
	}
	if d != op.TargetManifestDigest {
		return nil, fmt.Errorf("cached environment manifest %s does not match the in-progress upgrade (%s); refusing to use a later image update", d, op.TargetManifestDigest)
	}
	return cached, nil
}

func inspectByNameOrID(nameOrID string) (*Info, error) {
	if nameOrID == "" {
		return nil, nil
	}
	infos, err := inspect([]string{nameOrID})
	if err != nil || len(infos) == 0 {
		return nil, err
	}
	c := infos[0]
	return &c, nil
}
