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

// OperationName is how an unfinished operation is named to the user: the
// command that started it, or its kind. Journals of an earlier Agentbox
// version (recreate/rebuild) read as a container replacement.
func OperationName(op *envstate.Operation) string {
	if op.Command != "" {
		return op.Command
	}
	if kind := map[string]string{
		envstate.OpReplace:  "container replacement",
		envstate.OpRecreate: "container replacement",
		envstate.OpRebuild:  "container replacement",
		envstate.OpRemove:   "removal",
	}[op.Kind]; kind != "" {
		return kind
	}
	return op.Kind
}

// PendingOperationError reports an unfinished operation with the same recovery
// instructions used by sessions and status. It returns nil for settled state.
func PendingOperationError(st *envstate.File) error {
	return pendingOperationError(st)
}

func pendingOperationError(st *envstate.File) error {
	if st == nil || st.Operation == nil {
		return nil
	}
	op := st.Operation
	hint := "run the matching maintenance command to retry"
	switch {
	case op.Phase == envstate.PhaseRestoring:
		hint = "run `agentbox " + op.Command + "` to finish restoring the old container"
	case op.Command != "":
		hint = "run `agentbox " + op.Command + "` to resume it"
	case op.Kind == envstate.OpCreate && op.Status == envstate.StatusFailed:
		// Sessions refuse every open journal; reset resumes a create.
		hint = "run `agentbox reset` to retry creating the container, or `agentbox unmanage` to remove the workspace instead"
	case op.Kind == envstate.OpCreate:
		hint = "run `agentbox reset` to finish creating the container, or `agentbox unmanage` to remove the workspace instead"
	case op.Kind == envstate.OpUpgrade:
		hint = "run `agentbox upgrade` to resume it"
	case op.Kind == envstate.OpRecreate, op.Kind == envstate.OpRebuild, op.Kind == envstate.OpReset,
		op.Kind == envstate.OpRollback, op.Kind == envstate.OpRemove:
		// Journals written by an earlier Agentbox version (§5).
		hint = "it was started by an earlier Agentbox version; run `agentbox upgrade` to settle it"
	}
	msg := fmt.Sprintf("unfinished %s operation (%s", OperationName(op), op.Status)
	if op.Phase != "" {
		msg += ", " + op.Phase
	}
	if op.Error != "" {
		msg += ": " + op.Error
	}
	msg += "); " + hint
	return errors.New(msg)
}
