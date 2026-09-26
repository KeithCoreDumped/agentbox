//go:build darwin || linux

package platform

import (
	"fmt"
	"io/fs"
	"os"
	"os/user"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"

	"github.com/KeithCoreDumped/agentbox/internal/workspace"
)

// ExecReplace replaces the current process with argv[0], forwarding stdio
// fds, process group, signals, and exit code for free. Used for host
// passthrough (design 01 §3). It never returns on success.
func ExecReplace(path string, argv []string, env []string) error {
	return syscall.Exec(path, argv, env)
}

// SupportsSymlinks reports whether the platform can create shim symlinks.
const SupportsSymlinks = true

// DetachAttr returns the SysProcAttr that puts a spawned child in a new
// session (setsid), detaching it from the spawning shim's process group.
// Used for the per-container reaper (design 03 §4).
func DetachAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{Setsid: true}
}

// OwnedByCurrentUser reports whether fi belongs to the calling user's
// uid. Used to vet the host Codex auth.json before reading a key from it
// (design 02 §8.1).
func OwnedByCurrentUser(fi fs.FileInfo) bool {
	st, ok := fi.Sys().(*syscall.Stat_t)
	return ok && int(st.Uid) == os.Getuid()
}

var (
	getuid       = os.Getuid
	currentUser  = user.Current
	userHomeDir  = os.UserHomeDir
	usernameRe   = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_.-]*$`)
)

// ContainerUser returns "uid:gid" for docker create --user. Linux and
// macOS both run as the host user so workspace bind-mount ownership and
// the in-container passwd entry match the host (design 02 §6).
func ContainerUser() string {
	return strconv.Itoa(getuid()) + ":" + strconv.Itoa(os.Getgid())
}

// HostUser returns the host username and canonical HOME used as the
// container USER / HOME (design 02 §6). Root is refused: Claude Code
// rejects --dangerously-skip-permissions when euid is 0.
func HostUser() (name, home string, err error) {
	if getuid() == 0 {
		return "", "", fmt.Errorf("agentbox must not run as root")
	}
	u, err := currentUser()
	if err != nil {
		return "", "", fmt.Errorf("current user: %w", err)
	}
	if !usernameRe.MatchString(u.Username) {
		return "", "", fmt.Errorf("host username %q is not a valid container user name", u.Username)
	}
	home, err = userHomeDir()
	if err != nil {
		return "", "", fmt.Errorf("home directory: %w", err)
	}
	if err := checkHostHome(home); err != nil {
		return "", "", err
	}
	home, err = workspace.Canonicalize(home)
	if err != nil {
		return "", "", fmt.Errorf("home directory: %w", err)
	}
	if err := checkHostHome(home); err != nil {
		return "", "", err
	}
	return u.Username, home, nil
}

func checkHostHome(home string) error {
	if !filepath.IsAbs(home) || home == "/" || strings.ContainsAny(home, ":\n") {
		return fmt.Errorf("host home %q is not a usable container HOME", home)
	}
	return nil
}
