package container

import (
	"errors"
	"fmt"
	"os/exec"
	"path"
	"path/filepath"
	"strings"

	"github.com/KeithCoreDumped/agentbox/internal/grants"
	"github.com/KeithCoreDumped/agentbox/internal/homes"
	"github.com/KeithCoreDumped/agentbox/internal/paths"
	"github.com/KeithCoreDumped/agentbox/internal/uvcache"
)

// ShadowConflict is a new or changed mount that would hide files the
// old container can see.
type ShadowConflict struct {
	Path      string
	OldSource string
	NewSource string
	Reason    string
	// Unchecked marks a path whose content could not be checked. The
	// check is best effort: such a path is listed, not refused.
	Unchecked bool
}

func (c ShadowConflict) String() string {
	s := c.Path
	if c.OldSource != "" || c.NewSource != "" {
		s += fmt.Sprintf(" (old %s -> new %s)", emptyDash(c.OldSource), emptyDash(c.NewSource))
	}
	if c.Reason != "" {
		s += ": " + c.Reason
	}
	return s
}

func emptyDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

// LiveMount is one bind/volume mount visible inside a container.
type LiveMount struct {
	Type        string
	Source      string
	Destination string
	Mode        string
}

func (m LiveMount) key() string { return path.Clean(m.Destination) }

// CheckShadow compares old container mounts with the mounts a recreate
// would apply. exists reports whether guestPath currently has content; a
// path it cannot check is returned as an Unchecked conflict. The unsafe
// rules only compare paths and always apply.
func CheckShadow(old []LiveMount, g grants.Grant, workspace, runDir, home string, exists func(guestPath string) (bool, error)) ([]ShadowConflict, error) {
	newMounts := plannedMounts(g, workspace, runDir, home)
	packageMounts := map[string]bool{}
	if g.Conda {
		info, err := detectConda(g, workspace, runDir, home)
		if err != nil {
			return nil, err
		}
		for _, m := range info.Mounts {
			newMounts = append(newMounts, LiveMount{Type: "bind", Source: m.Path, Destination: m.Path, Mode: "ro"})
			packageMounts[m.Path] = true
		}
	}
	newMounts = append(newMounts, cudaShadowMounts(old, g)...)
	if g.UV {
		dir, err := resolveUVPython()
		if err != nil {
			return nil, fmt.Errorf("uv = true: %w", err)
		}
		// Nested in the HOME volume by default; the check below still refuses to
		// hide container-installed interpreters at that path without confirmation.
		newMounts = append(newMounts, LiveMount{Type: "bind", Source: dir, Destination: dir, Mode: "ro"})
		packageMounts[path.Clean(dir)] = true
	}
	oldByDest := map[string]LiveMount{}
	newByDest := map[string]LiveMount{}
	for _, m := range newMounts {
		newByDest[m.key()] = m
	}
	for _, m := range old {
		oldByDest[m.key()] = m
	}
	var conflicts []ShadowConflict
	add := func(c ShadowConflict) { conflicts = append(conflicts, c) }

	for _, n := range newMounts {
		dest := n.key()
		if internalRunMount(n, runDir) {
			continue
		}
		if dest == "/etc/resolv.conf" {
			continue
		}
		o, had := oldByDest[dest]
		changed := !had || o.Source != n.Source || o.Type != n.Type
		if !changed {
			continue
		}
		if safety := mountSafety(dest, n, home); safety != "" && !internalToolMount(n, home) && !packageMounts[dest] {
			add(ShadowConflict{Path: dest, OldSource: o.Source, NewSource: n.Source, Reason: safety})
			continue
		}
		ok, err := exists(dest)
		if err != nil {
			add(ShadowConflict{Path: dest, OldSource: o.Source, NewSource: n.Source, Reason: "not checked: " + err.Error(), Unchecked: true})
			continue
		}
		if ok {
			reason := "would hide existing files"
			if !had {
				reason = "new mount would hide existing files"
			} else {
				reason = "changed mount would hide existing files"
			}
			add(ShadowConflict{Path: dest, OldSource: o.Source, NewSource: n.Source, Reason: reason})
		}
	}

	// Parent/child overlap: a new mount at a parent of an old destination
	// hides that subtree unless the old dest is itself being remounted
	// identically.
	for _, n := range newMounts {
		nd := n.key()
		if internalRunMount(n, runDir) {
			continue
		}
		for _, o := range old {
			od := o.key()
			if od == nd {
				continue
			}
			if !isParent(nd, od) {
				continue
			}
			if replacement, ok := newByDest[od]; ok && replacement.Source == o.Source && replacement.Type == o.Type {
				continue
			}
			add(ShadowConflict{
				Path:      od,
				OldSource: o.Source,
				NewSource: n.Source,
				Reason:    "parent mount " + nd + " would hide this path",
			})
		}
	}
	return conflicts, nil
}

func plannedMounts(g grants.Grant, workspace, runDir, home string) []LiveMount {
	out := []LiveMount{
		{Type: "bind", Source: workspace, Destination: workspace},
		{Type: "volume", Source: homes.VolumeName, Destination: home},
	}
	for _, m := range runMounts(runDir) {
		mode := ""
		if m.ReadOnly {
			mode = "ro"
		}
		out = append(out, LiveMount{Type: m.Type, Source: m.Source, Destination: m.Target, Mode: mode})
	}
	out = append(out, toolMounts(home)...)
	if g.UV {
		out = append(out, uvCacheMount())
	}
	if g.Network == "proxy" {
		out = append(out, LiveMount{Type: "bind", Source: filepath.Join(runDir, "resolv.conf"), Destination: "/etc/resolv.conf", Mode: "ro"})
	}
	for _, m := range g.Mounts {
		out = append(out, LiveMount{Type: "bind", Source: m.Path, Destination: m.Path, Mode: m.Mode})
	}
	return out
}

func mountSafety(dest string, n LiveMount, home string) string {
	dest = path.Clean(dest)
	home = path.Clean(home)
	guestRun := path.Clean(paths.GuestRunDir)
	if dest == home && (n.Type != "volume" || n.Source != homes.VolumeName) {
		return "unsafe: replaces workspace HOME"
	}
	// Other HOME subpaths are nested in the volume (CLI HOME plan §4) and
	// go through the content check; only CLI state and the tool update
	// mounts are reserved.
	if dest != home && strings.HasPrefix(dest, home+"/") && homes.CoversCLIState(dest, home) {
		return "unsafe: mount covers CLI state in workspace HOME"
	}
	if dest == guestRun && n.Type != "bind" {
		return "unsafe: replaces /run/agentbox"
	}
	if dest != guestRun && strings.HasPrefix(dest, guestRun+"/") {
		return "unsafe: mount covers /run/agentbox"
	}
	return ""
}

func isUnsafeShadow(c ShadowConflict) bool {
	return strings.HasPrefix(c.Reason, "unsafe:")
}

func isParent(parent, child string) bool {
	parent = path.Clean(parent)
	child = path.Clean(child)
	return child != parent && strings.HasPrefix(child, parent+"/")
}

// hasContentScript exits 1 for a missing path or an empty directory: a
// mount there hides nothing.
const hasContentScript = `test -e "$1" || test -L "$1" || exit 1
if test -d "$1" && ! test -L "$1" && test -z "$(ls -A "$1")"; then exit 1; fi`

func pathHasContentIn(nameOrID, guestPath string) (bool, error) {
	// As root: an unreadable parent must not look like a missing path.
	_, err := runDocker("exec", "--user", "0", nameOrID, "sh", "-c", hasContentScript, "sh", guestPath)
	if err == nil {
		return true, nil
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
		return false, nil
	}
	if strings.Contains(err.Error(), "exit status 1") {
		return false, nil
	}
	return false, err
}

func internalToolMount(n LiveMount, home string) bool {
	if n == uvCacheMount() {
		return true
	}
	for _, m := range toolMounts(home) {
		if n == m {
			return true
		}
	}
	return false
}

func uvCacheMount() LiveMount {
	return LiveMount{Type: "bind", Source: paths.UVCacheMountDir(), Destination: uvcache.GuestRoot, Mode: "ro"}
}
func validUVBind(mounts []inspectMount) bool {
	for _, m := range mounts {
		if m.Target == uvcache.GuestRoot && m.Source == paths.UVCacheMountDir() && m.Type == "bind" && m.ReadOnly && m.BindOptions != nil && m.BindOptions.Propagation == "rslave" && m.BindOptions.ReadOnlyNonRecursive {
			return true
		}
	}
	return false
}

func internalRunMount(m LiveMount, dir string) bool {
	for _, want := range runMounts(dir) {
		if m.Type == want.Type && m.Source == want.Source && m.Destination == want.Target {
			return true
		}
	}
	return false
}
