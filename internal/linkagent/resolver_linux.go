//go:build linux

package linkagent

import (
	"errors"
	"fmt"
	"os"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/KeithCoreDumped/agentbox/internal/overlay"
	"golang.org/x/sys/unix"
)

type Resolver struct {
	reg   Registration
	mu    sync.Mutex
	cache map[string]*cached
}

// cached serializes walks per (archive, target device); other archives proceed.
type cached struct {
	mu    sync.Mutex
	key   string
	until time.Time
	errno int
}

var preflightTTL = 30 * time.Second
var preflightWalk = func(string) {}

func NewResolver(r Registration) *Resolver { return &Resolver{reg: r, cache: map[string]*cached{}} }
func inside(root, p string) bool {
	return p == root || strings.HasPrefix(p, strings.TrimSuffix(root, "/")+"/")
}
func canonical(p string) bool {
	return path.IsAbs(p) && path.Clean(p) == p && !strings.ContainsRune(p, 0)
}
func relative(p string) bool {
	if p == "" || path.IsAbs(p) || path.Clean(p) != p || p == "." || strings.ContainsRune(p, 0) {
		return false
	}
	for _, s := range strings.Split(p, "/") {
		if s == ".." || s == "" || strings.HasPrefix(s, ".wh.") {
			return false
		}
	}
	return true
}
func errno(e error) int {
	if e == nil {
		return 0
	}
	var n unix.Errno
	if errors.As(e, &n) {
		return int(n)
	}
	return int(unix.EIO)
}
func openBeneath(root, p string, flags int, noxdev bool) (int, error) {
	fd, e := unix.Open(root, unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if e != nil {
		return -1, e
	}
	defer unix.Close(fd)
	resolve := uint64(unix.RESOLVE_BENEATH | unix.RESOLVE_NO_SYMLINKS)
	if noxdev {
		resolve |= unix.RESOLVE_NO_XDEV
	}
	return unix.Openat2(fd, p, &unix.OpenHow{Flags: uint64(flags | unix.O_CLOEXEC), Resolve: resolve})
}
func statFD(fd int) (unix.Stat_t, error) { var s unix.Stat_t; e := unix.Fstat(fd, &s); return s, e }
func (r *Resolver) source(rel string) (int, bool, error) {
	// Resolve each overlay component without following any host symlink. Once an
	// upper directory is opaque, lower candidates remain invisible below it.
	lower := true
	parts := strings.Split(rel, "/")
	for i, name := range parts {
		parent := "."
		if i > 0 {
			parent = strings.Join(parts[:i], "/")
		}
		udir, e := openBeneath(r.reg.Upper, parent, unix.O_RDONLY|unix.O_DIRECTORY, false)
		if e == nil {
			opaque, err := overlay.Opaque(udir)
			if err != nil {
				unix.Close(udir)
				return -1, false, err
			}
			var st unix.Stat_t
			if unix.Fstatat(udir, ".wh..wh..opq", &st, unix.AT_SYMLINK_NOFOLLOW) == nil && overlay.WhiteoutStat(".wh..wh..opq", st.Mode, st.Rdev) {
				opaque = true
			}
			if opaque {
				lower = false
			}
			if unix.Fstatat(udir, ".wh."+name, &st, unix.AT_SYMLINK_NOFOLLOW) == nil && overlay.WhiteoutStat(".wh."+name, st.Mode, st.Rdev) {
				unix.Close(udir)
				return -1, false, unix.ENOENT
			}
			unix.Close(udir)
		} else if !errors.Is(e, unix.ENOENT) {
			return -1, false, e
		}
		p := strings.Join(parts[:i+1], "/")
		fd, e := openBeneath(r.reg.Upper, p, unix.O_PATH, false)
		upper := e == nil
		if e != nil {
			if !errors.Is(e, unix.ENOENT) {
				return -1, false, e
			}
			if !lower {
				return -1, false, unix.ENOENT
			}
			fd, e = openBeneath(r.reg.Lower, p, unix.O_PATH, false)
		}
		if e != nil {
			return -1, false, e
		}
		st, e := statFD(fd)
		if e != nil {
			unix.Close(fd)
			return -1, false, e
		}
		if overlay.WhiteoutStat(name, st.Mode, st.Rdev) {
			unix.Close(fd)
			return -1, false, unix.ENOENT
		}
		if i == len(parts)-1 {
			return fd, upper, nil
		}
		unix.Close(fd)
		if st.Mode&unix.S_IFMT != unix.S_IFDIR {
			return -1, false, unix.ENOTDIR
		}
		if !upper && st.Mode&0001 == 0 {
			return -1, false, unix.EACCES
		}
	}
	return -1, false, unix.ENOENT
}
func mapped(id uint32, rs []IDRange) bool {
	for _, r := range rs {
		if uint64(id) >= r.Start && uint64(id)-r.Start < r.Count {
			return true
		}
	}
	return false
}
func (r *Resolver) writable(s unix.Stat_t) bool {
	return mapped(s.Uid, r.reg.UIDs) && mapped(s.Gid, r.reg.GIDs) || s.Mode&0003 == 0003
}
func (r *Resolver) readable(s unix.Stat_t, upper bool) bool {
	if upper && s.Uid == uint32(os.Getuid()) {
		return true
	}
	return s.Mode&0004 != 0
}
func (r *Resolver) target(p string) (int, string, error) {
	if !canonical(p) || p == "/" {
		return -1, "", unix.EINVAL
	}
	parent, base := path.Dir(p), path.Base(p)
	chosen := r.mapping(parent)
	if chosen == nil {
		return -1, "", unix.EXDEV
	}
	rel := strings.TrimPrefix(strings.TrimPrefix(parent, chosen.Guest), "/")
	if rel == "" {
		rel = "."
	}
	fd, e := openBeneath(chosen.Host, rel, unix.O_PATH|unix.O_DIRECTORY, true)
	if e != nil {
		return -1, "", e
	}
	// Check all traversed directories with the container's credentials, including
	// the mapped root; the broker's supplementary groups grant no extra access.
	components := []string{"."}
	if rel != "." {
		for i := range strings.Split(rel, "/") {
			components = append(components, strings.Join(strings.Split(rel, "/")[:i+1], "/"))
		}
	}
	for _, p := range components {
		f, err := openBeneath(chosen.Host, p, unix.O_PATH|unix.O_DIRECTORY, true)
		if err != nil {
			unix.Close(fd)
			return -1, "", err
		}
		s, err := statFD(f)
		unix.Close(f)
		if err != nil {
			unix.Close(fd)
			return -1, "", err
		}
		if !(mapped(s.Uid, r.reg.UIDs) && mapped(s.Gid, r.reg.GIDs)) && s.Mode&0001 == 0 {
			unix.Close(fd)
			return -1, "", unix.EACCES
		}
	}
	s, e := statFD(fd)
	if e != nil || !r.writable(s) {
		unix.Close(fd)
		if e == nil {
			e = unix.EACCES
		}
		return -1, "", e
	}
	return fd, base, nil
}

// mapping picks the innermost target containing parent. Excluded mounts only
// apply inside it: a read-only ancestor of a workspace does not shadow it.
func (r *Resolver) mapping(parent string) *Mapping {
	var chosen *Mapping
	for i, m := range r.reg.Targets {
		if inside(m.Guest, parent) && (chosen == nil || len(m.Guest) > len(chosen.Guest)) {
			chosen = &r.reg.Targets[i]
		}
	}
	if chosen == nil {
		return nil
	}
	for _, x := range r.reg.Excluded {
		if inside(x, parent) && len(x) >= len(chosen.Guest) {
			return nil
		}
	}
	return chosen
}
func hostLinkable(s unix.Stat_t) error {
	if s.Mode&unix.S_IFMT != unix.S_IFREG {
		return unix.EXDEV
	}
	if s.Uid == uint32(os.Getuid()) {
		return nil
	}
	if s.Mode&unix.S_ISUID != 0 || s.Mode&unix.S_ISGID != 0 && s.Mode&0010 != 0 {
		return unix.EPERM
	}
	bits := uint32(s.Mode & 7)
	groups, _ := os.Getgroups()
	groups = append(groups, os.Getgid())
	for _, g := range groups {
		if uint32(g) == s.Gid {
			bits = (s.Mode >> 3) & 7
			break
		}
	}
	if bits&6 != 6 {
		return unix.EPERM
	}
	return nil
}
func linkableFD(fd int, s unix.Stat_t) error {
	if e := hostLinkable(s); e != nil {
		return e
	}
	if s.Uid != uint32(os.Getuid()) {
		if e := unix.Faccessat2(fd, "", unix.R_OK|unix.W_OK, unix.AT_EMPTY_PATH|unix.AT_EACCESS); e != nil {
			return unix.EPERM
		}
	}
	return nil
}
func archiveKey(root, archive string) string {
	fd, e := openBeneath(root, archive, unix.O_PATH|unix.O_DIRECTORY, false)
	if e != nil {
		return fmt.Sprint(e)
	}
	defer unix.Close(fd)
	s, e := statFD(fd)
	return fmt.Sprintf("%v:%d:%d:%d:%d:%d", e, s.Dev, s.Ino, s.Mode, s.Mtim.Sec, s.Mtim.Nsec)
}

// An opaque upper ancestor removes the entire corresponding lower subtree,
// including from preflight enumeration (not merely from individual lookups).
func (r *Resolver) lowerParticipates(p string) (bool, error) {
	parts := strings.Split(p, "/")
	for i := 0; i <= len(parts); i++ {
		rel := "."
		if i > 0 {
			rel = strings.Join(parts[:i], "/")
		}
		fd, e := openBeneath(r.reg.Upper, rel, unix.O_RDONLY|unix.O_DIRECTORY, false)
		if errors.Is(e, unix.ENOENT) {
			continue
		}
		if e != nil {
			return false, e
		}
		opaque, e := overlay.Opaque(fd)
		var st unix.Stat_t
		marker := unix.Fstatat(fd, ".wh..wh..opq", &st, unix.AT_SYMLINK_NOFOLLOW) == nil && overlay.WhiteoutStat(".wh..wh..opq", st.Mode, st.Rdev)
		unix.Close(fd)
		if e != nil {
			return false, e
		}
		if opaque || marker {
			return false, nil
		}
	}
	return true, nil
}

func (r *Resolver) preflight(archive string, dev uint64) int {
	ck := archive + ":" + strconv.FormatUint(dev, 10)
	r.mu.Lock()
	c := r.cache[ck]
	if c == nil {
		if len(r.cache) >= 1024 {
			clear(r.cache)
		}
		c = &cached{}
		r.cache[ck] = c
	}
	r.mu.Unlock()
	c.mu.Lock()
	defer c.mu.Unlock()
	key := archiveKey(r.reg.Upper, archive) + "/" + archiveKey(r.reg.Lower, archive)
	if c.key == key && time.Now().Before(c.until) {
		return c.errno
	}
	preflightWalk(archive)
	var walk func(string) error
	walk = func(p string) error {
		fd, upper, e := r.source(p)
		if e != nil {
			return e
		}
		defer unix.Close(fd)
		s, e := statFD(fd)
		if e != nil {
			return e
		}
		if s.Mode&unix.S_IFMT != unix.S_IFDIR {
			if !r.readable(s, upper) {
				return unix.EACCES
			}
			if s.Dev != dev {
				return unix.EXDEV
			}
			return linkableFD(fd, s)
		}
		names := map[string]bool{}
		lowerVisible, e := r.lowerParticipates(p)
		if e != nil {
			return e
		}
		// Directory reads use the host layers, never the FUSE merged tree.
		for _, root := range []string{r.reg.Upper, r.reg.Lower} {
			if root == r.reg.Lower && !lowerVisible {
				continue
			}
			f, e := openBeneath(root, p, unix.O_RDONLY|unix.O_DIRECTORY, false)
			if errors.Is(e, unix.ENOENT) {
				continue
			}
			if root == r.reg.Lower && upper && (errors.Is(e, unix.ENOTDIR) || errors.Is(e, unix.ELOOP)) {
				continue // Upper directories completely replace lower nondirectories.
			}
			if e != nil {
				return e
			}
			file := os.NewFile(uintptr(f), p)
			entries, e := file.ReadDir(-1)
			file.Close()
			if e != nil {
				return e
			}
			for _, d := range entries {
				if !strings.HasPrefix(d.Name(), ".wh.") {
					names[d.Name()] = true
				}
			}
		}
		for n := range names {
			child := p + "/" + n
			f, _, e := r.source(child)
			if errors.Is(e, unix.ENOENT) {
				continue
			}
			if e != nil {
				return e
			}
			unix.Close(f)
			if e = walk(child); e != nil {
				return e
			}
		}
		return nil
	}
	c.errno = errno(walk(archive))
	c.key, c.until = key, time.Now().Add(preflightTTL)
	return c.errno
}
func (r *Resolver) Link(q Request) Response {
	fail := func(e error, cat string) Response { return Response{errno(e), cat} }
	if q.Flags != 0 && q.Flags != unix.AT_SYMLINK_FOLLOW {
		return fail(unix.EINVAL, "unsupported flags")
	}
	parts := strings.Split(q.Source, "/")
	if !relative(q.Source) || len(parts) < 3 || parts[0] != r.reg.SourcePrefix {
		return fail(unix.EXDEV, "unsupported source layout")
	}
	dst, base, e := r.target(q.Target)
	if e != nil {
		category := "target"
		if errors.Is(e, unix.EACCES) || errors.Is(e, unix.EPERM) {
			category = "permission"
		} else if errors.Is(e, unix.EXDEV) {
			category = "outside linkable locations"
			parent := path.Dir(q.Target)
			for _, m := range r.reg.Targets {
				if inside(m.Guest, parent) {
					category = "cross filesystem"
				}
			}
			for _, x := range r.reg.Excluded {
				if inside(x, parent) {
					category = "outside linkable locations"
				}
			}
		}
		return fail(e, category)
	}
	defer unix.Close(dst)
	ds, e := statFD(dst)
	if e != nil {
		return fail(e, "target")
	}
	if n := r.preflight(strings.Join(parts[:2], "/"), ds.Dev); n != 0 {
		return Response{n, "archive inconsistent"}
	}
	src, upper, e := r.source(q.Source)
	if e != nil {
		return fail(e, "source")
	}
	defer unix.Close(src)
	s, e := statFD(src)
	if e != nil {
		return fail(e, "source")
	}
	if !r.readable(s, upper) {
		return fail(unix.EACCES, "permission")
	}
	if e = linkableFD(src, s); e != nil {
		return fail(e, "permission")
	}
	if s.Dev != ds.Dev {
		return fail(unix.EXDEV, "cross filesystem")
	}
	e = unix.Linkat(unix.AT_FDCWD, "/proc/self/fd/"+strconv.Itoa(src), dst, base, unix.AT_SYMLINK_FOLLOW)
	category := ""
	if e != nil {
		category = "link failed"
		if errors.Is(e, unix.EXDEV) {
			category = "cross filesystem"
		} else if errors.Is(e, unix.EPERM) || errors.Is(e, unix.EACCES) {
			category = "permission"
		}
	}
	return fail(e, category)
}
