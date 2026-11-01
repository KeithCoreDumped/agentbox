package container

import (
	"errors"
	"fmt"

	"github.com/KeithCoreDumped/agentbox/internal/envstate"
	"github.com/KeithCoreDumped/agentbox/internal/fslock"
	"github.com/KeithCoreDumped/agentbox/internal/paths"
)

var (
	// ErrActiveExec is returned by exclusive maintenance when a session
	// holds the shared maintain lock (or an exec-id flock).
	ErrActiveExec = errors.New("workspace has an active session; end the session and retry")

	// ErrMaintenance is returned when a session cannot take the shared
	// lock because exclusive maintenance is running.
	ErrMaintenance = errors.New("workspace maintenance is in progress; retry after it finishes")
)

// LockSession takes the shared maintain lock without blocking. The
// caller holds it until the session ends (plan 260927-retain-states).
func LockSession(workspaceID string) (func() error, error) {
	unlock, acquired, err := fslock.TryLockShared(paths.MaintainLock(workspaceID))
	if err != nil {
		return nil, fmt.Errorf("acquiring session lock: %w", err)
	}
	if !acquired {
		return nil, ErrMaintenance
	}
	return unlock, nil
}

// LockExclusive takes the exclusive maintain lock without blocking.
func LockExclusive(workspaceID string) (func() error, error) {
	unlock, acquired, err := fslock.TryLock(paths.MaintainLock(workspaceID))
	if err != nil {
		return nil, fmt.Errorf("acquiring maintenance lock: %w", err)
	}
	if !acquired {
		return nil, ErrActiveExec
	}
	return unlock, nil
}

func lockProvision(workspaceID string) (func() error, error) {
	unlock, err := fslock.Lock(paths.ProvisionLock(workspaceID))
	if err != nil {
		return nil, fmt.Errorf("acquiring provisioning lock: %w", err)
	}
	return unlock, nil
}

func pendingOperationError(st *envstate.File) error {
	if st == nil || st.Operation == nil {
		return nil
	}
	op := st.Operation
	hint := "run the matching maintenance command to retry"
	switch op.Kind {
	case envstate.OpUpgrade:
		hint = "run `agentbox upgrade`"
	case envstate.OpRecreate:
		hint = "run `agentbox upgrade`"
	case envstate.OpRebuild:
		hint = "run `agentbox upgrade --rebuild`"
	case envstate.OpRollback:
		hint = fmt.Sprintf("run `agentbox rollback --generation %d`", op.TargetGeneration)
	case envstate.OpReset:
		hint = "run `agentbox reset`"
	case envstate.OpRemove:
		hint = fmt.Sprintf("run `agentbox prune --generation %d`", op.TargetGeneration)
	case envstate.OpCreate:
		hint = "start any session or run `agentbox exec PATH -- true` to finish creating the container"
	}
	msg := fmt.Sprintf("unfinished %s operation (%s", op.Kind, op.Status)
	if op.Phase != "" {
		msg += ", " + op.Phase
	}
	if op.Error != "" {
		msg += ": " + op.Error
	}
	msg += "); " + hint
	return errors.New(msg)
}
