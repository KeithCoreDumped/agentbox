package cli

import (
	"fmt"
	"github.com/KeithCoreDumped/agentbox/internal/grants"
	"github.com/KeithCoreDumped/agentbox/internal/workspace"
	"io"
)

func cmdGrant(args []string, stdout, stderr io.Writer) int {
	if len(args) < 1 || args[0] != "init" || len(args) > 2 {
		fmt.Fprintln(stderr, "usage: agentbox grant init [PATH]")
		return 2
	}
	target := "."
	if len(args) == 2 {
		target = args[1]
	}
	canonical, err := workspace.Canonicalize(target)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	path, created, err := grants.Init(canonical, workspace.DefaultProfile)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	if created {
		fmt.Fprintf(stdout, "created %s\n", path)
	} else {
		fmt.Fprintf(stdout, "%s already exists\n", path)
	}
	return 0
}
