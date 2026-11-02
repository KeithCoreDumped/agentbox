package cli

import (
	"fmt"
	"os"
	"strings"
	"time"
)

// Identifier display rules (plan 261102-cli-workspace-unit §5): every
// hex identifier is shown as its first 12 characters; profile is never
// shown.

// shortID is the 12-char display form of a workspace or exec ID.
func shortID(id string) string {
	id = strings.TrimPrefix(id, "sha256:")
	if len(id) > 12 {
		return id[:12]
	}
	return id
}

// shortCommit is the 12-char display form of a commit hash (plan §5).
// Only a bare hex hash is shortened; a describe-style version such as
// v2.5.0-3-gabc1234, or "dev", is shown as is.
func shortCommit(s string) string {
	if len(s) <= 12 {
		return s
	}
	for _, r := range s {
		if !strings.ContainsRune("0123456789abcdefABCDEF", r) {
			return s
		}
	}
	return s[:12]
}

// tildePath abbreviates the user's home directory to ~.
func tildePath(p string) string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" || home == "/" {
		return p
	}
	if p == home {
		return "~"
	}
	if strings.HasPrefix(p, home+"/") {
		return "~" + p[len(home):]
	}
	return p
}

// humanBytes renders a size the way list and unmanage show HOME.
func humanBytes(n int64) string {
	const unit = 1000
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit && exp < 4; m /= unit {
		div *= unit
		exp++
	}
	v := float64(n) / float64(div)
	suffix := []string{"kB", "MB", "GB", "TB", "PB"}[exp]
	if v >= 10 {
		return fmt.Sprintf("%.0f %s", v, suffix)
	}
	return fmt.Sprintf("%.1f %s", v, suffix)
}

// shortTime renders a docker or RFC 3339 timestamp as local minutes.
func shortTime(s string) string {
	if s == "" {
		return ""
	}
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil || t.IsZero() || t.Year() < 2000 {
		return ""
	}
	return t.Local().Format("2006-01-02 15:04")
}
