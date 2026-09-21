// Package fslock provides advisory file locking used to serialize
// read-modify-write access to host state (workspaces.json, per-workspace
// provisioning, exec-id locks). See docs/design/02 §9 and 04 §2.
//
// Locks are flock-based: they guard against concurrent agentbox
// processes, not against a user editing files by hand.
package fslock
