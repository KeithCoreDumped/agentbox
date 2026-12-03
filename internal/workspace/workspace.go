// Package workspace handles canonicalization, workspace identity, and
// managed-workspace state. See docs/design/workspace.md §§2–3
// and docs/design/host-state-and-logging.md §2.
package workspace

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"

	"golang.org/x/text/unicode/norm"
)

// idNamespace scopes the identity hash, per docs/design/workspace.md §3.
const idNamespace = "v1\x00"

// ID computes the workspace identity:
//
//	hex(sha256("v1\0" + canonical-path + "\0" + profile-name))
func ID(canonicalPath, profile string) string {
	sum := sha256.Sum256([]byte(idNamespace + normalizeNFC(canonicalPath) + "\x00" + profile))
	return hex.EncodeToString(sum[:])
}

// ShortID is the 12-char prefix of ID used in container names.
func ShortID(canonicalPath, profile string) string {
	return ID(canonicalPath, profile)[:12]
}

// Project returns the sanitized project slug for a canonical workspace
// root — the last path element per docs/design/workspace.md §3. Used in container names
// and labels.
func Project(canonicalPath string) string {
	return SanitizeProject(projectName(canonicalPath))
}

// ContainerName returns "<project>-<short-hash>" where project is the
// sanitized last path element of the canonical root (docs/design/workspace.md §3). A workspace has exactly one container.
func ContainerName(canonicalPath, profile string) string {
	return Project(canonicalPath) + "-" + ShortID(canonicalPath, profile)
}

// CandidateName is the temporary name of a replacement container while the
// old one still exists; it is renamed to ContainerName once the old one is
// removed.
func CandidateName(canonicalPath, profile string) string {
	return ContainerName(canonicalPath, profile) + "-new"
}

// LegacyContainerName is the "<project>-managed-<short-hash>" prefix used
// in the legacy layout. Old containers carry it with a
// "-gN" suffix and are migrated by `agentbox upgrade`.
func LegacyContainerName(canonicalPath, profile string) string {
	return Project(canonicalPath) + "-managed-" + ShortID(canonicalPath, profile)
}

// Hostname returns the display-only container hostname
// "managed-<project>[-<profile>]" (docs/design/workspace.md §3). The profile is appended
// only when it is not the default. The result is a single RFC 1123
// label — no "." so `hostname -s` and bash \h keep the whole name. It
// takes no part in container identity.
func Hostname(canonicalPath, profile string) string {
	h := "managed-" + hostLabel(Project(canonicalPath))
	if profile != DefaultProfile {
		h += "-" + hostLabel(profile)
	}
	if len(h) > 63 {
		h = strings.TrimRight(h[:63], "-")
	}
	return h
}

// hostLabel maps s to [a-z0-9-] with single dashes and no leading or
// trailing dash; empty input becomes "ws".
func hostLabel(s string) string {
	var b strings.Builder
	dash := false
	for _, r := range strings.ToLower(s) {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' {
			b.WriteRune(r)
			dash = false
		} else if !dash {
			b.WriteByte('-')
			dash = true
		}
	}
	if out := strings.Trim(b.String(), "-"); out != "" {
		return out
	}
	return "ws"
}

func projectName(canonicalPath string) string {
	name := strings.TrimRight(canonicalPath, "/")
	if i := strings.LastIndex(name, "/"); i >= 0 {
		name = name[i+1:]
	}
	return name
}

// SanitizeProject maps a directory name to a container-name-safe project
// slug: [a-z0-9_.-], lowercase, at most 32 chars (docs/design/workspace.md §3).
func SanitizeProject(name string) string {
	name = strings.ToLower(name)
	var b strings.Builder
	for _, r := range name {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '_', r == '.', r == '-':
			b.WriteRune(r)
		default:
			b.WriteByte('-')
		}
	}
	s := b.String()
	// Docker requires names to match [a-zA-Z0-9][a-zA-Z0-9_.-]*, so the
	// project slug cannot lead with punctuation — ".hidden" or a root
	// workspace would otherwise produce a name docker create rejects.
	s = strings.TrimLeft(s, "_.-")
	if s == "" {
		s = "ws"
	}
	if len(s) > 32 {
		s = s[:32]
	}
	return s
}

// normalizeNFC applies Unicode NFC normalization before hashing (docs/design/workspace.md §2).
func normalizeNFC(s string) string {
	return norm.NFC.String(s)
}
