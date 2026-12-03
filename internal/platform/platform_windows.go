//go:build windows

package platform

import (
	"io/fs"
	"syscall"
)

// ExecReplace cannot replace the process on Windows; it must spawn the
// target, wait, and forward the exit code (docs/design/overview.md §2).
//
// TODO(tier-2): implement spawn + wait + exit-code forwarding.
func ExecReplace(path string, argv []string, env []string) error {
	return errUnsupported
}

// SupportsSymlinks reports whether the platform can create shim symlinks;
// ordinary Windows users cannot, so shims are .exe copies/launchers.
const SupportsSymlinks = false

// DetachAttr is a tier-2 stub: Windows has no setsid; process detachment
// needs CREATE_NEW_PROCESS_GROUP/CREATE_BREAKAWAY_FROM_JOB instead.
func DetachAttr() *syscall.SysProcAttr {
	return nil
}

// TODO(tier-2): Docker Desktop on Windows shareable-path model.
var dockerShareableDirs []string

// hostContainerUser is empty on Windows: Docker Desktop does not take a
// uid:gid --user for Linux containers from Windows hosts.
func hostContainerUser() string { return "" }

// HostUser is a tier-2 stub: Windows hosts are not supported with the
// host-aligned Linux container user (docs/design/container-user.md §1).
func HostUser() (string, string, error) { return "", "", errUnsupported }

// OwnedByCurrentUser is a tier-2 stub that fails closed: Windows file
// ownership is ACL-based and not yet vetted for the Codex auth.json
// bridge (docs/design/agent-config.md §7.1).
func OwnedByCurrentUser(fi fs.FileInfo) bool { return false }
