// Package container wraps the `docker` CLI: label-based discovery,
// create/start/stop/rm, and provisioning. See
// docs/design/02-workspace-and-container.md §§4,6,9,14.
//
// Docker output is always parsed as JSON (`--format '{{json .}}'`), never
// human-readable formats. Labels are the authoritative metadata; no local
// duplicate container state is kept.
package container

// Labels applied at docker create; agentbox.workspace-id is the discovery
// key (design 02 §4).
const (
	LabelManaged     = "agentbox.managed"
	LabelSchema      = "agentbox.schema"
	LabelWorkspace   = "agentbox.workspace"
	LabelWorkspaceID = "agentbox.workspace-id"
	LabelProject     = "agentbox.project"
	LabelProfile     = "agentbox.profile"
	LabelImage       = "agentbox.image"
	LabelImageDigest = "agentbox.image-digest"
	LabelCreatedBy   = "agentbox.created-by"
)

// TODO(dev-order 2-3): docker ps -a --filter label=agentbox.workspace-id,
// docker create/start with the flags from design 02 §6, image presence
// check, pull with stderr progress.
