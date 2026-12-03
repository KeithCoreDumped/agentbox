package workspace

import (
	"os"
	"path/filepath"
	"strings"
)

// Canonicalize resolves p to its canonical form (docs/design/workspace.md §2):
// leading ~ expanded, made absolute, symlinks resolved through the
// filesystem (realpath semantics — so macOS /tmp becomes /private/tmp),
// each component respelled with the on-disk case, and the result
// NFC-normalized.
func Canonicalize(p string) (string, error) {
	abs, err := AbsClean(p)
	if err != nil {
		return "", err
	}
	resolved, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", err
	}
	return normalizeNFC(onDiskCase(resolved)), nil
}

// AbsClean expands a leading ~ and returns the lexical absolute form of
// p without resolving symlinks. `manage` compares it against the
// canonical result to tell the user which path was actually recorded
// (docs/design/workspace.md §2).
func AbsClean(p string) (string, error) {
	if p == "~" || strings.HasPrefix(p, "~/") {
		if home, err := os.UserHomeDir(); err == nil {
			p = filepath.Join(home, p[1:])
		}
	}
	return filepath.Abs(p)
}

// onDiskCase respells each path component with the case the filesystem
// reports, so on case-insensitive volumes (default macOS APFS)
// /Users/Alice and /Users/alice canonicalize identically. Components are
// guaranteed to exist because EvalSymlinks already succeeded.
func onDiskCase(p string) string {
	vol := filepath.VolumeName(p)
	rest := p[len(vol):]
	if !filepath.IsAbs(p) {
		return p
	}
	cur := vol + string(filepath.Separator)
	for _, comp := range strings.Split(rest, string(filepath.Separator)) {
		if comp == "" {
			continue
		}
		spelling := comp
		if entries, err := os.ReadDir(cur); err == nil {
			exact := false
			for _, e := range entries {
				if e.Name() == comp {
					spelling = e.Name()
					exact = true
					break
				}
			}
			if !exact {
				// No exact match: on a case-insensitive filesystem the
				// entry exists under a different case.
				for _, e := range entries {
					if strings.EqualFold(e.Name(), comp) {
						spelling = e.Name()
						break
					}
				}
			}
		}
		cur = filepath.Join(cur, spelling)
	}
	return cur
}

// Covers reports whether path is target or an ancestor of target on
// path-element boundaries. Used to refuse a workspace at $HOME or above
// it, which would collide with the home volume (docs/design/grants.md).
func Covers(path, target string) bool {
	if path == "/" {
		return filepath.IsAbs(target)
	}
	return path == target || strings.HasPrefix(target, path+"/")
}

// MatchManagedRoot returns the longest managed root containing cwd
// (docs/design/shim-and-routing.md §6: longest prefix wins, nested roots allowed), or "".
// Both cwd and roots are expected canonical; matching respects path
// boundaries so /foo/bar never matches /foo/barbaz.
func MatchManagedRoot(cwd string, roots []string) string {
	best := ""
	for _, r := range roots {
		if r == cwd || r == string(filepath.Separator) ||
			strings.HasPrefix(cwd, r+string(filepath.Separator)) {
			if len(r) > len(best) {
				best = r
			}
		}
	}
	return best
}
