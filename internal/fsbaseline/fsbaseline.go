// Package fsbaseline records which paths of a container's writable layer
// Agentbox itself wrote at creation (ensure-user, environment-injected
// certificates, mount points, ...) and decides at replacement whether the
// layer still holds nothing else. A replacement of a container without
// user changes skips docker commit and creates the new container from the
// old one's image.
//
// The host lists the changed paths with `docker diff`; the in-container
// helper (agentbox-exec --fs-digest) describes them: type, mode, owner,
// and the sha256 of regular files or the target of symlinks. The helper
// runs as root inside the container, which can forge its answers; the
// consequence is limited to that container's own changes being dropped.
package fsbaseline

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"sort"
	"strings"
	"syscall"
)

// Version is the format of Baseline written by this package.
const Version = 1

// Change is one line of `docker diff`: Kind is "A", "C" or "D".
type Change struct {
	Kind string
	Path string
}

// Entry describes one changed path inside the container. Kind is the
// `docker diff` kind; the helper leaves it empty.
type Entry struct {
	Path   string `json:"path"`
	Kind   string `json:"kind,omitempty"`
	Type   string `json:"type"`
	Mode   uint32 `json:"mode,omitempty"`
	UID    int    `json:"uid,omitempty"`
	GID    int    `json:"gid,omitempty"`
	Size   int64  `json:"size,omitempty"`
	SHA256 string `json:"sha256,omitempty"`
	Link   string `json:"link,omitempty"`
}

// Entry types.
const (
	TypeFile    = "file"
	TypeDir     = "dir"
	TypeSymlink = "symlink"
	TypeOther   = "other"
	TypeMissing = "missing"
)

// Baseline is the record of a container's writable layer right after
// Agentbox finished provisioning it.
type Baseline struct {
	Version     int     `json:"version"`
	ContainerID string  `json:"containerId"`
	Entries     []Entry `json:"entries"`
}

// ParseDiff parses `docker diff` output.
func ParseDiff(out []byte) ([]Change, error) {
	var changes []Change
	for _, line := range strings.Split(string(out), "\n") {
		if line == "" {
			continue
		}
		kind, p, ok := strings.Cut(line, " ")
		if !ok || (kind != "A" && kind != "C" && kind != "D") || !path.IsAbs(p) {
			return nil, fmt.Errorf("unexpected docker diff line %q", line)
		}
		changes = append(changes, Change{Kind: kind, Path: p})
	}
	return changes, nil
}

// Exclude drops changes at or below any of the excluded paths: /tmp, whose
// content moves separately, and the container's mount points, which a new
// container creates for its own mounts.
func Exclude(changes []Change, excluded []string) []Change {
	var out []Change
	for _, c := range changes {
		if !under(c.Path, excluded) {
			out = append(out, c)
		}
	}
	return out
}

func under(p string, roots []string) bool {
	for _, r := range roots {
		r = path.Clean(r)
		if r == "/" {
			return true
		}
		if p == r || strings.HasPrefix(p, r+"/") {
			return true
		}
	}
	return false
}

// Paths returns the paths of changes, sorted.
func Paths(changes []Change) []string {
	out := make([]string, 0, len(changes))
	for _, c := range changes {
		out = append(out, c.Path)
	}
	sort.Strings(out)
	return out
}

// New builds the baseline of container id from its filtered changes and
// the helper's description of them.
func New(id string, changes []Change, described []Entry) (Baseline, error) {
	byPath := make(map[string]Entry, len(described))
	for _, e := range described {
		byPath[e.Path] = e
	}
	b := Baseline{Version: Version, ContainerID: id}
	for _, c := range changes {
		e, ok := byPath[c.Path]
		if !ok {
			return Baseline{}, fmt.Errorf("helper did not describe %s", c.Path)
		}
		e.Kind = c.Kind
		b.Entries = append(b.Entries, e)
	}
	sort.Slice(b.Entries, func(i, j int) bool { return b.Entries[i].Path < b.Entries[j].Path })
	return b, nil
}

// Covered checks the first condition for "no user changes": every current
// change is in the baseline with the same kind. It returns the paths the
// helper must describe for the second condition, or the first path that
// is not covered.
func (b Baseline) Covered(changes []Change) (describe []string, uncovered string) {
	kinds := make(map[string]string, len(b.Entries))
	for _, e := range b.Entries {
		kinds[e.Path] = e.Kind
	}
	for _, c := range changes {
		if k, ok := kinds[c.Path]; !ok || k != c.Kind {
			return nil, c.Path
		}
		describe = append(describe, c.Path)
	}
	sort.Strings(describe)
	return describe, ""
}

// Matches checks the second condition: the helper's current description
// of the covered paths equals the baseline. It returns the first path
// that differs.
func (b Baseline) Matches(described []Entry, want []string) (bool, string) {
	base := make(map[string]Entry, len(b.Entries))
	for _, e := range b.Entries {
		base[e.Path] = e
	}
	got := make(map[string]Entry, len(described))
	for _, e := range described {
		got[e.Path] = e
	}
	for _, p := range want {
		g, ok := got[p]
		if !ok {
			return false, p
		}
		w := base[p]
		g.Kind = w.Kind
		if g != w {
			return false, p
		}
	}
	return true, ""
}

// EncodePaths writes paths NUL-separated, the helper's input format.
func EncodePaths(paths []string) []byte {
	var b bytes.Buffer
	for _, p := range paths {
		b.WriteString(p)
		b.WriteByte(0)
	}
	return b.Bytes()
}

// DecodePaths reads NUL-separated absolute paths.
func DecodePaths(r io.Reader) ([]string, error) {
	var out []string
	br := bufio.NewReader(r)
	for {
		p, err := br.ReadString(0)
		if err == io.EOF {
			if p != "" {
				return nil, errors.New("unterminated path")
			}
			return out, nil
		}
		if err != nil {
			return nil, err
		}
		p = strings.TrimSuffix(p, "\x00")
		if !path.IsAbs(p) || path.Clean(p) != p {
			return nil, fmt.Errorf("invalid path %q", p)
		}
		out = append(out, p)
	}
}

// Describe reports the state of each path without following a final
// symlink. It runs inside the container (agentbox-exec --fs-digest).
func Describe(paths []string) ([]Entry, error) {
	out := make([]Entry, 0, len(paths))
	for _, p := range paths {
		e, err := describe(p)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", p, err)
		}
		out = append(out, e)
	}
	return out, nil
}

func describe(p string) (Entry, error) {
	e := Entry{Path: p}
	info, err := os.Lstat(p)
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
		e.Type = TypeMissing
		return e, nil
	}
	if err != nil {
		return e, err
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return e, errors.New("no stat data")
	}
	e.Mode = uint32(info.Mode().Perm())
	if info.Mode()&os.ModeSetuid != 0 {
		e.Mode |= 0o4000
	}
	if info.Mode()&os.ModeSetgid != 0 {
		e.Mode |= 0o2000
	}
	if info.Mode()&os.ModeSticky != 0 {
		e.Mode |= 0o1000
	}
	e.UID, e.GID = int(st.Uid), int(st.Gid)
	switch {
	case info.Mode().IsRegular():
		e.Type = TypeFile
		e.Size = info.Size()
		sum, err := hashFile(p, st)
		if err != nil {
			return e, err
		}
		e.SHA256 = sum
	case info.IsDir():
		e.Type = TypeDir
	case info.Mode()&os.ModeSymlink != 0:
		e.Type = TypeSymlink
		e.Mode = 0
		link, err := os.Readlink(p)
		if err != nil {
			return e, err
		}
		e.Link = link
	default:
		e.Type = TypeOther
		e.Mode |= uint32(info.Mode().Type())
	}
	return e, nil
}

func hashFile(p string, want *syscall.Stat_t) (string, error) {
	f, err := os.OpenFile(p, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return "", err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return "", err
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || !info.Mode().IsRegular() || st.Ino != want.Ino || st.Dev != want.Dev {
		return "", errors.New("file changed while hashing")
	}
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
