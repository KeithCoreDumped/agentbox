// Package uvcache manages the host user's writable view of a read-only uv cache.
package uvcache

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/KeithCoreDumped/agentbox/internal/atomicfile"
	"github.com/KeithCoreDumped/agentbox/internal/grants"
	"github.com/KeithCoreDumped/agentbox/internal/hostinput"
	"github.com/KeithCoreDumped/agentbox/internal/mountspec"
	"github.com/KeithCoreDumped/agentbox/internal/paths"
	"github.com/KeithCoreDumped/agentbox/internal/pkgcfg"
)

const Label = "agentbox.uv"
const GuestRoot = "/opt/agentbox/cache/uv"
const GuestMerged = GuestRoot + "/merged"
const WarningPrefix = "uv-cache-unavailable: "

type State struct {
	Active bool `json:"active"`
	// MountRetained means an unavailable view could not be safely invalidated.
	// Callers must refuse a new managed invocation rather than use that view.
	MountRetained bool `json:"mount_retained,omitempty"`
	// Remount, set only by Status, means the dependencies and lower are usable
	// and only the view is missing or stale: the next Ensure mounts it.
	Remount    bool   `json:"-"`
	Lower      string `json:"lower"`
	LowerID    string `json:"lower_id"`
	UpperBytes int64  `json:"upper_bytes"`
	Reason     string `json:"reason,omitempty"`
}

func MountSpec() string {
	return mountspec.Bind(paths.UVCacheMountDir(), GuestRoot, true, "bind-recursive=writable", "bind-propagation=rslave")
}

// EnsureRoot creates only the fixed mount parent. An unmounted merged remains
// read-only inside the container and cannot silently become a private cache.
func EnsureRoot() error { return os.MkdirAll(filepath.Join(paths.UVCacheMountDir(), "merged"), 0o700) }

func resolveLower(readers ...*hostinput.Reader) (State, error) {
	var s State
	home, err := os.UserHomeDir()
	if err != nil {
		return s, err
	}
	lower := os.Getenv("UV_CACHE_DIR")
	if lower == "" {
		cfg, err := pkgcfg.HostUV(home, readers...)
		if err != nil {
			return s, err
		}
		if v, ok := cfg["cache-dir"]; ok {
			var valid bool
			lower, valid = v.(string)
			if !valid || lower == "" {
				return s, fmt.Errorf("host uv cache-dir must be a nonempty string")
			}
		}
	}
	if lower == "" {
		base := os.Getenv("XDG_CACHE_HOME")
		if base == "" {
			base = filepath.Join(home, ".cache")
		}
		lower = filepath.Join(base, "uv")
	}
	// uv treats config and environment paths literally. Shell expansion, if
	// desired, happens before the value reaches uv (for example UV_CACHE_DIR=~/x).
	lower, err = filepath.Abs(lower)
	if err != nil {
		return s, err
	}
	lower, err = filepath.EvalSymlinks(lower)
	if err != nil {
		return s, fmt.Errorf("host uv cache: %w", err)
	}
	private, err := canonicalCacheRoot(paths.UVCacheDir())
	if err != nil {
		return s, fmt.Errorf("agentbox uv cache root: %w", err)
	}
	if containsPath(lower, private) || containsPath(private, lower) {
		return s, fmt.Errorf("host uv cache overlaps agentbox uv cache root")
	}
	// These delimiters cannot be represented unambiguously in overlay options.
	if strings.ContainsAny(lower+private+paths.UVCacheDir(), ",:\\\n\r") {
		return s, fmt.Errorf("uv cache paths contain unsupported mount-option delimiters")
	}
	fi, err := os.Stat(lower)
	if err != nil {
		return s, err
	}
	if !fi.IsDir() {
		return s, fmt.Errorf("host uv cache is not a directory")
	}
	dev, ino, err := grants.FileIdent(lower)
	if err != nil {
		return s, err
	}
	s.Lower = lower
	s.LowerID = fmt.Sprintf("%x", sha256.Sum256([]byte(fmt.Sprintf("%s\x00%d\x00%d", lower, dev, ino))))[:16]
	return s, nil
}

// The private cache may not exist on first use. Resolve its existing parents
// as well, so an XDG cache path through a symlink cannot hide an overlap.
func canonicalCacheRoot(path string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	resolved, err := filepath.EvalSymlinks(abs)
	if err == nil {
		return resolved, nil
	}
	if !os.IsNotExist(err) || filepath.Dir(abs) == abs {
		return "", err
	}
	parent, err := canonicalCacheRoot(filepath.Dir(abs))
	if err != nil {
		return "", err
	}
	return filepath.Join(parent, filepath.Base(abs)), nil
}

// containsPath includes the root itself and handles filesystem roots without
// constructing a double separator ("//" on Unix).
func containsPath(root, path string) bool {
	rel, err := filepath.Rel(root, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator))
}

func readActive() (State, error) {
	var s State
	b, e := os.ReadFile(filepath.Join(paths.UVCacheDir(), "active.json"))
	if e != nil {
		return s, e
	}
	e = json.Unmarshal(b, &s)
	return s, e
}
func writeActive(s State) error {
	b, e := json.Marshal(s)
	if e != nil {
		return e
	}
	return atomicfile.Write(filepath.Join(paths.UVCacheDir(), "active.json"), b, 0o600)
}

// Only generated hex IDs may be used for destructive cleanup. Never derive a
// removal path from Lower or from container-influenced metadata.
func validID(id string) bool {
	if len(id) != 16 {
		return false
	}
	for _, c := range id {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

// staleIDs lists every generated upper except current. Scanning instead of
// trusting active.json retries a removal that failed after a remount.
func staleIDs(current string) ([]string, error) {
	entries, err := os.ReadDir(paths.UVCacheDir())
	if err != nil {
		return nil, err
	}
	var ids []string
	for _, e := range entries {
		if e.IsDir() && validID(e.Name()) && e.Name() != current {
			ids = append(ids, e.Name())
		}
	}
	return ids, nil
}

func removeStale(current string) error {
	ids, err := staleIDs(current)
	if err != nil {
		return err
	}
	var errs []error
	for _, id := range ids {
		errs = append(errs, os.RemoveAll(filepath.Join(paths.UVCacheDir(), id)))
	}
	return errors.Join(errs...)
}
func unavailable(s State, err error) State { s.Active = false; s.Reason = err.Error(); return s }
