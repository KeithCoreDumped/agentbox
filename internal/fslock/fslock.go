// Package fslock provides advisory file locking used to serialize
// read-modify-write access to host state (workspaces.json, per-workspace
// provisioning, exec-id locks) and to coordinate sessions with
// maintenance (shared vs exclusive). See docs/design/container.md §5 for provisioning,
// docs/design/upgrade-and-migration.md §5 for maintenance, and
// docs/design/host-state-and-logging.md §2 for registration.
//
// Locks are flock-based: they guard against concurrent agentbox
// processes, not against a user editing files by hand.
package fslock
