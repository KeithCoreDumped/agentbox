package grants

import (
	"os"
	"path/filepath"
	"strings"

	"github.com/KeithCoreDumped/agentbox/internal/workspace"
)

// Rejected host sources for [[mount]] (design 02 §15.2). Devices use a
// separate rule set and may live under /dev.
var (
	rejectedExact    = []string{"/"}
	rejectedPrefixes = []string{
		"/etc", "/proc", "/sys", "/dev", "/run", "/var/run", "/boot",
	}
	rejectedHomeNames = []string{
		".ssh", ".claude", ".codex", ".grok", ".config", ".aws", ".gnupg", ".docker", ".kube",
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
	home, err := os.UserHomeDir()
	if err == nil && home != "" {
		if h, err := workspace.Canonicalize(home); err == nil {
			home = h
		} else {
			home = filepath.Clean(home)
		}
		if path == home {
			return "path is the home directory"
		}
		for _, name := range rejectedHomeNames {
			p := filepath.Join(home, name)
			if path == p || strings.HasPrefix(path, p+"/") {
				return "path is under ~/" + name
			}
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
