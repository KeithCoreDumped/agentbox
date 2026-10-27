// Command agentbox is the single host-side binary for Agentbox.
//
// It doubles as the shim for managed CLIs: when invoked as `claude` or
// `codex` (via symlinks in the private shim directory) it routes the call;
// when invoked as `agentbox` it runs the management CLI. See
// docs/design/01-shim-and-routing.md §2.
package main

import (
	"os"

	"github.com/KeithCoreDumped/agentbox/internal/cli"
	"github.com/KeithCoreDumped/agentbox/internal/linkagent"
	"github.com/KeithCoreDumped/agentbox/internal/shim"
)

func main() {
	if len(os.Args) == 2 && os.Args[1] == "__link-agent" {
		os.Exit(linkagent.RunDaemon())
	}
	role := shim.DetectRole(os.Args)
	if role == shim.RoleAgentbox {
		os.Exit(cli.Run(os.Args[1:], os.Stdout, os.Stderr))
	}
	os.Exit(shim.Run(role, os.Args))
}
