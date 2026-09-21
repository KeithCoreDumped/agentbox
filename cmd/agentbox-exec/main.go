// Command agentbox-exec is the in-container session wrapper.
//
// It is baked into the managed image as a static Linux binary and invoked
// via `docker exec ... agentbox-exec -- <real cli> <args...>`. It places the
// real CLI in its own process group, records the child PID under
// /run/agentbox/exec/<exec-id>.pid, and forwards the exit code. The
// `--kill <exec-id>` mode terminates a session's process group on behalf of
// the host-side reaper. See docs/design/03-session-execution.md §4.
package main

import (
	"fmt"
	"os"
)

func main() {
	// TODO(dev-order 5): implement setpgid spawn, pid file, exit-code
	// forwarding, and --kill mode.
	fmt.Fprintln(os.Stderr, "agentbox-exec: not yet implemented")
	os.Exit(90)
}
