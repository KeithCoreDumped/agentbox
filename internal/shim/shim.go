package shim

import (
	"fmt"
	"os"
)

// Run executes a shim invocation: argv[0] is the managed CLI's name and
// args is the full original argv. It returns the process exit code.
//
// TODO(dev-order 1): routing decision (design 01 §6), host passthrough
// (§3), recursion guards (§4), version probe (§8), logging.
func Run(role Role, argv []string) int {
	fmt.Fprintf(os.Stderr, "Agentbox: shim for %q is not yet implemented\n", role)
	return 90
}
