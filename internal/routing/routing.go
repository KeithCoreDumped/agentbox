// Package routing decides whether a shim invocation goes to the host CLI
// or to a managed container. See docs/design/shim-and-routing.md §6.
package routing

import (
	"strings"

	"github.com/KeithCoreDumped/agentbox/internal/workspace"
)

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
// execution log (docs/design/host-state-and-logging.md §4).
type Reason string

const (
	ReasonManagedEnvGuard Reason = "managed-env-guard" // AGENTBOX_MANAGED=1
	ReasonModeOverride    Reason = "mode-override"     // AGENTBOX_MODE=host|managed
	ReasonHostCommand     Reason = "host-command"      // host-management whitelist
	ReasonVersionProbe    Reason = "version-probe"     // bare --version/-v
	ReasonWorkspaceMatch  Reason = "workspace-match"   // cwd under a managed root
	ReasonNoMatch         Reason = "no-match"

	// The shim logs these when it rejects a call before/around routing;
	// Decide itself never returns them.
	ReasonDepthLimit Reason = "depth-limit" // shim recursion guard tripped
	ReasonStateError Reason = "state-error" // managed-workspace registry unreadable
)

// Decision is the outcome of routing.
type Decision struct {
	Mode   Mode
	Reason Reason

	// Managed sessions only: the canonical managed workspace root that
	// matched the cwd (longest prefix wins, docs/design/shim-and-routing.md §6).
	Workspace string
}

// Decide applies the ordered routing rules of docs/design/shim-and-routing.md §6; the first
// rule that hits wins. args excludes argv[0]. managedRoots are the
// canonical managed workspace roots; hostCommands is the invoking CLI's
// host-management whitelist (config.toml routing.host_commands).
func Decide(cli string, args []string, getenv func(string) string, cwd string, hostCommands, managedRoots []string) Decision {
	// 1. In-container recursion guard: unconditional host.
	if getenv("AGENTBOX_MANAGED") == "1" {
		return Decision{Mode: ModeHost, Reason: ReasonManagedEnvGuard}
	}
	// 2. Explicit override. Unknown values are ignored, not errors.
	switch getenv("AGENTBOX_MODE") {
	case "host":
		return Decision{Mode: ModeHost, Reason: ReasonModeOverride}
	case "managed":
		return Decision{Mode: ModeManaged, Reason: ReasonModeOverride}
	}
	// 3. Host-management whitelist.
	if isHostCommand(args, hostCommands) {
		return Decision{Mode: ModeHost, Reason: ReasonHostCommand}
	}
	// 4. Version probe: bare --version/-v. Routing itself stays pure —
	// the shim intercepts this reason and answers from the managed image
	// when it exists locally, else host passthrough (docs/design/shim-and-routing.md §8).
	if len(args) == 1 && (args[0] == "--version" || args[0] == "-v") {
		return Decision{Mode: ModeHost, Reason: ReasonVersionProbe}
	}
	// 5. Canonical cwd under a managed root.
	if canonical, err := workspace.Canonicalize(cwd); err == nil {
		cwd = canonical
	}
	if root := workspace.MatchManagedRoot(cwd, managedRoots); root != "" {
		return Decision{Mode: ModeManaged, Reason: ReasonWorkspaceMatch, Workspace: root}
	}
	// 6. Everything else runs the real host CLI.
	return Decision{Mode: ModeHost, Reason: ReasonNoMatch}
}

// isHostCommand implements the whitelist match of docs/design/shim-and-routing.md §6: the
// first non-flag argument equals a whitelist entry, or every argument is
// a whitelisted flag. An empty argv is never a host command — bare
// `claude` must still reach the workspace-match rule.
func isHostCommand(args, whitelist []string) bool {
	if len(args) == 0 {
		return false
	}
	set := make(map[string]bool, len(whitelist))
	for _, w := range whitelist {
		set[w] = true
	}
	for _, a := range args {
		if !strings.HasPrefix(a, "-") {
			return set[a]
		}
	}
	// argv consists solely of flags: all must be whitelisted.
	for _, a := range args {
		if !set[a] {
			return false
		}
	}
	return true
}
