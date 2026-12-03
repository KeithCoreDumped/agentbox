package grants

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// Bounds for the doctor-only escaping-symlink walk (docs/design/grants.md §7).
const (
	SymlinkScanMaxDepth   = 6
	SymlinkScanMaxEntries = 5000
	SymlinkScanMaxReport  = 8
)

// EscapingSymlinks walks root (a grant mount directory) and returns
// symlink paths whose targets leave that tree: absolute targets outside
// root, or relative targets that escape via `..`. The walk is bounded
// and does not follow links.
func EscapingSymlinks(root string) []string {
	var out []string
	var entries int
	root = filepath.Clean(root)
	_ = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		entries++
		if entries > SymlinkScanMaxEntries || len(out) >= SymlinkScanMaxReport {
			return fs.SkipAll
		}
		rel, relErr := filepath.Rel(root, path)
		if relErr != nil {
			return nil
		}
		if rel != "." && depth(rel)+1 > SymlinkScanMaxDepth {
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if d.Type()&os.ModeSymlink == 0 {
			return nil
		}
		target, err := os.Readlink(path)
		if err != nil {
			return nil
		}
		if symlinkEscapes(filepath.Dir(path), target, root) {
			out = append(out, path)
		}
		return nil
	})
	return out
}

func symlinkEscapes(dir, target, root string) bool {
	var dest string
	if filepath.IsAbs(target) {
		dest = filepath.Clean(target)
	} else {
		dest = filepath.Clean(filepath.Join(dir, target))
	}
	return dest != root && !strings.HasPrefix(dest, root+string(os.PathSeparator))
}
