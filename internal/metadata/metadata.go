// Package metadata defines /run/agentbox/container.json, the file the host
// writes into each container's run directory before create/start.
// See docs/design/02-workspace-and-container.md §10.
package metadata

// Container is written to run/<container>/container.json on the host and
// bind-mounted to /run/agentbox/container.json inside the container.
// Never add secrets, prompts, or conversation content here.
type Container struct {
	SchemaVersion int    `json:"schemaVersion"`
	Managed       bool   `json:"managed"`
	Workspace     string `json:"workspace"`
	WorkspaceID   string `json:"workspaceId"`
	Project       string `json:"project"`
	Profile       string `json:"profile"`
	Image         string `json:"image"`
	HostPlatform  string `json:"hostPlatform"`
	GuestPlatform string `json:"guestPlatform"`
	Sudo          bool   `json:"sudo"`
	CompatEpoch   int    `json:"compatEpoch,omitempty"`
	Revision      int    `json:"revision,omitempty"`
	Generation    int    `json:"generation,omitempty"`
	Environment   string `json:"environment"`
	Source        string `json:"source,omitempty"`
}
