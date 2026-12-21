package buildid

import (
	"os"
	"path/filepath"
)

// Self is the path of the agentbox binary itself, with symlinks resolved.
//
// Use it, not os.Executable, to run this binary again for an internal
// verb (__reaper-spawn, ssh-proxy, an askpass script). The role comes
// from basename(argv[0]) (shim.DetectRole), and exec.Command sets
// argv[0] to the path it runs. On macOS os.Executable returns the path
// the process was started through, so a session started as the claude
// shim link would rerun itself as claude and route the verb to a
// managed session. Linux resolves /proc/self/exe and hides this.
func Self() (string, error) {
	p, err := os.Executable()
	if err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(p)
}
