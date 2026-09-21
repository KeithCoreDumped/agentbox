//go:build darwin || linux

package platform

import "syscall"

// ExecReplace replaces the current process with argv[0], forwarding stdio
// fds, process group, signals, and exit code for free. Used for host
// passthrough (design 01 §3). It never returns on success.
func ExecReplace(path string, argv []string, env []string) error {
	return syscall.Exec(path, argv, env)
}

// SupportsSymlinks reports whether the platform can create shim symlinks.
const SupportsSymlinks = true
