// Package cli implements the `agentbox` management subcommands.
// See docs/design/04-host-state-and-logging.md §3.
package cli

import (
	"fmt"
	"io"
)

// version is overridden via -ldflags "-X .../cli.version=...".
var version = "dev"

const usage = `agentbox — workspace-aware CLI-to-container runtime for coding agents

Usage:
  agentbox manage [PATH]      mark PATH (default: cwd) as a managed workspace
  agentbox unmanage [PATH]    remove managed state (containers kept)
  agentbox list               list managed workspaces and containers
  agentbox inspect [PATH]     show workspace/container details
  agentbox start [PATH]       create or start the workspace container
  agentbox stop [PATH]        stop the workspace container
  agentbox rm [PATH]          remove the workspace container
  agentbox exec [PATH] -- CMD run a command inside the workspace container
  agentbox image pull|update  pull or update the managed image
  agentbox logs               show execution logs
  agentbox doctor             check environment health
  agentbox version            print version
  agentbox help               show this help
`

// Run executes the agentbox management CLI and returns the exit code.
func Run(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(stderr, usage)
		return 2
	}

	switch args[0] {
	case "help", "--help", "-h":
		fmt.Fprint(stdout, usage)
		return 0
	case "version", "--version":
		fmt.Fprintf(stdout, "agentbox %s\n", version)
		return 0
	case "manage", "unmanage", "list", "inspect",
		"start", "stop", "rm", "exec",
		"image", "logs", "doctor":
		fmt.Fprintf(stderr, "Agentbox: %q is not yet implemented\n", args[0])
		return 90
	default:
		fmt.Fprintf(stderr, "Agentbox: unknown command %q\n\n%s", args[0], usage)
		return 2
	}
}
