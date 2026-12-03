// Package shim implements the argv[0]-based role detection and the shim
// entrypoint used when agentbox is invoked under a managed CLI's name.
// See docs/design/shim-and-routing.md.
package shim

import (
	"os"
	"path/filepath"
	"strings"
)

// Role is an identity the agentbox binary can run under.
type Role string

const (
	RoleAgentbox Role = "agentbox"
	RoleClaude   Role = "claude"
	RoleCodex    Role = "codex"
	RoleGrok     Role = "grok"
	RoleAgy      Role = "agy"
)

// Known returns true if r is a recognized role.
func (r Role) Known() bool {
	switch r {
	case RoleAgentbox, RoleClaude, RoleCodex, RoleGrok, RoleAgy:
		return true
	}
	return false
}

// DetectRole determines the role for this invocation, per docs/design/shim-and-routing.md §2:
//
//  1. basename(argv[0]), with a login shell's leading '-' stripped;
//  2. if unrecognized, basename(os.Executable());
//  3. if still unrecognized, "agentbox".
func DetectRole(argv []string) Role {
	if len(argv) > 0 {
		name := strings.TrimPrefix(filepath.Base(argv[0]), "-")
		if r := Role(name); r.Known() {
			return r
		}
	}
	if exe, err := os.Executable(); err == nil {
		if r := Role(filepath.Base(exe)); r.Known() {
			return r
		}
	}
	return RoleAgentbox
}
