package grants

import (
	"github.com/KeithCoreDumped/agentbox/internal/workspace"
	"path/filepath"
	"strings"
)

// Rejected host sources for [[mount]] (docs/design/grants.md §2). Devices use a
// separate rule set and may live under /dev.
var (
	rejectedExact    = []string{"/"}
	rejectedPrefixes = []string{
		"/etc", "/proc", "/sys", "/dev", "/run", "/var/run", "/boot",
	}
	rejectedHomeNames = []string{
		".ssh", ".claude", ".codex", ".grok", ".gemini", ".config", ".aws", ".gnupg", ".docker", ".kube", ".agy-powerline",
	}
)

const minMountDepth = 2

func rejectedSource(path string) string {
	for _, p := range rejectedExact {
		if path == p {
			return "path is " + p
		}
	}
	if depth(path) < minMountDepth {
		return "path depth is less than 2"
	}
	for _, p := range rejectedPrefixes {
		if path == p || strings.HasPrefix(path, p+"/") {
			return "path is under " + p
		}
	}
	if filepath.Base(path) == "docker.sock" {
		return "docker.sock cannot be granted"
	}
	// hostHome is already canonical and is the container HOME.
	home, err := hostHome()
	if err == nil && home != "" {
		if path == home {
			return "path is the home directory"
		}
		if dir := SensitiveHomeDir(path, home); dir != "" {
			return "path is under " + dir
		}
	}
	return ""
}

// SensitiveHomeDir returns the matching HOME-relative directory for
// a canonical path, or an empty string when the path is outside the list.
func SensitiveHomeDir(path, home string) string {
	if home == "" {
		return ""
	}
	for _, name := range rejectedHomeNames {
		if workspace.Covers(filepath.Join(home, name), path) {
			return "~/" + name
		}
	}
	return ""
}

func depth(path string) int {
	path = filepath.Clean(path)
	if path == "/" || path == "." {
		return 0
	}
	n := 0
	for _, c := range strings.Split(path, "/") {
		if c != "" {
			n++
		}
	}
	return n
}

func overlap(a, b string) bool {
	return a == b || strings.HasPrefix(a, b+"/") || strings.HasPrefix(b, a+"/")
}

func underAny(path string, dirs []string) bool {
	for _, d := range dirs {
		if path == d || strings.HasPrefix(path, d+"/") {
			return true
		}
	}
	return false
}
