// Package fslock provides advisory file locking used to serialize
// read-modify-write access to host state (workspaces.json, per-workspace
// provisioning, exec-id locks) and to coordinate sessions with
// maintenance (shared vs exclusive). See docs/design/02 §9, 04 §2,
// and docs/plans/260927-retain-states.md.
//
// Locks are flock-based: they guard against concurrent agentbox
// processes, not against a user editing files by hand.
package fslock
