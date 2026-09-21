// Package logging appends one JSON line per invocation to
// ~/.local/state/agentbox/logs/agentbox.jsonl. Privacy rules and field
// list: docs/design/04-host-state-and-logging.md §§4–5.
package logging

// Event is one invocation record. Lines stay under 4 KB so concurrent
// appends are atomic.
type Event struct {
	Time             string   `json:"time"`
	Event            string   `json:"event"` // "session" | "passthrough" | ...
	CLI              string   `json:"cli"`
	Mode             string   `json:"mode"` // "host" | "managed"
	Reason           string   `json:"reason"`
	Cwd              string   `json:"cwd,omitempty"`
	Workspace        string   `json:"workspace,omitempty"`
	WorkspaceID      string   `json:"workspaceId,omitempty"`
	Container        string   `json:"container,omitempty"`
	Profile          string   `json:"profile,omitempty"`
	ContainerCreated bool     `json:"containerCreated,omitempty"`
	ExecID           string   `json:"execId,omitempty"`
	ArgShape         []string `json:"argShape,omitempty"` // redacted argv, whitelist only
	Argc             int      `json:"argc,omitempty"`
	ChildPID         int      `json:"childPid,omitempty"`
	DurationMs       int64    `json:"durationMs,omitempty"`
	ExitCode         *int     `json:"exitCode,omitempty"`
	ErrorCategory    string   `json:"errorCategory"` // agentbox|docker|provisioning|cli|null
}

// TODO(dev-order 1): append with size-based rotation; argShape redaction
// (whitelist flag values, positionals as "<arg>", never log env values).
