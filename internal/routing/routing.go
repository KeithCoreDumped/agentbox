// Package routing decides whether a shim invocation goes to the host CLI
// or to a managed container. See docs/design/01-shim-and-routing.md §6.
package routing

// Mode is the routing target.
type Mode int

const (
	ModeHost Mode = iota
	ModeManaged
)

func (m Mode) String() string {
	if m == ModeManaged {
		return "managed"
	}
	return "host"
}

// Reason identifies the routing rule that fired; it is recorded in the
// execution log (design 04 §4).
type Reason string

const (
	ReasonManagedEnvGuard Reason = "managed-env-guard" // AGENTBOX_MANAGED=1
	ReasonModeOverride    Reason = "mode-override"     // AGENTBOX_MODE=host|managed
	ReasonHostCommand     Reason = "host-command"      // host-management whitelist
	ReasonVersionProbe    Reason = "version-probe"     // bare --version/-v
	ReasonWorkspaceMatch  Reason = "workspace-match"   // cwd under a managed root
	ReasonNoMatch         Reason = "no-match"
)

// Decision is the outcome of routing.
type Decision struct {
	Mode   Mode
	Reason Reason

	// Managed sessions only: the canonical managed workspace root that
	// matched the cwd (longest prefix wins, design 01 §6).
	Workspace string
}
