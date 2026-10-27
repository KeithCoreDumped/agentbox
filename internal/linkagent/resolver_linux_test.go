//go:build linux

package linkagent

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func fixture(t *testing.T) (*Resolver, string) {
	t.Helper()
	root := t.TempDir()
	for _, d := range []string{"lower/archive-v0/a", "upper", "workspace", "run"} {
		if e := os.MkdirAll(filepath.Join(root, d), 0755); e != nil {
			t.Fatal(e)
		}
	}
	r := NewResolver(Registration{RunDir: root + "/run", Lower: root + "/lower", Upper: root + "/upper", SourcePrefix: "archive-v0", Targets: []Mapping{{Guest: "/ws", Host: root + "/workspace"}}, UIDs: []IDRange{{uint64(os.Getuid()), 1}}, GIDs: []IDRange{{uint64(os.Getgid()), 1}}})
	write(t, root+"/lower/archive-v0/a/file", "lower", 0644)
	return r, root
}
func write(t *testing.T, p, s string, mode os.FileMode) {
	t.Helper()
	if e := os.MkdirAll(filepath.Dir(p), 0755); e != nil {
		t.Fatal(e)
	}
	if e := os.WriteFile(p, []byte(s), mode); e != nil {
		t.Fatal(e)
	}
}

// bump gives dir a distinct mtime: directory mtimes have coarse granularity, so
// an add/remove alone may leave the preflight invalidation key unchanged.
func bump(t *testing.T, dir string) {
	t.Helper()
	st, e := os.Stat(dir)
	if e != nil {
		t.Fatal(e)
	}
	if e = os.Chtimes(dir, st.ModTime().Add(time.Second), st.ModTime().Add(time.Second)); e != nil {
		t.Fatal(e)
	}
}
func linkRequest(target string) Request { return Request{Source: "archive-v0/a/file", Target: target} }
func TestLinkAndErrno(t *testing.T) {
	r, root := fixture(t)
	if a := r.Link(linkRequest("/ws/dest")); a.Errno != 0 {
		t.Fatal(a)
	}
	a, _ := os.Stat(root + "/lower/archive-v0/a/file")
	b, _ := os.Stat(root + "/workspace/dest")
	if !os.SameFile(a, b) {
		t.Fatal("copy instead of hardlink")
	}
	if a := r.Link(linkRequest("/ws/dest")); a.Errno != int(unix.EEXIST) {
		t.Fatal(a)
	}
}
func TestRejectPathsFlagsAndEscapes(t *testing.T) {
	r, root := fixture(t)
	for _, s := range []string{"/archive-v0/a/file", "archive-v0/../a/file", "archive-v0//a/file", "archive-v0/a/./file", "wheels-v7/a/file", "archive-v0/a/.wh.file", "archive-v0/a/file\x00"} {
		q := linkRequest("/ws/x")
		q.Source = s
		if a := r.Link(q); a.Errno == 0 {
			t.Fatalf("accepted %q", s)
		}
	}
	for _, p := range []string{"/ws/../escape", "/ws//x", "/else/x", "relative", "/ws/.", "/ws/x\x00"} {
		if a := r.Link(linkRequest(p)); a.Errno == 0 {
			t.Fatalf("accepted %q", p)
		}
	}
	q := linkRequest("/ws/x")
	q.Flags = unix.AT_EMPTY_PATH
	if a := r.Link(q); a.Errno != int(unix.EINVAL) {
		t.Fatal(a)
	}
	os.Symlink(root+"/lower", root+"/workspace/symlink")
	if a := r.Link(linkRequest("/ws/symlink/x")); a.Errno != int(unix.ELOOP) {
		t.Fatal(a)
	}
	os.Remove(root + "/lower/archive-v0/a/file")
	os.Symlink("/etc/passwd", root+"/lower/archive-v0/a/file")
	if a := r.Link(linkRequest("/ws/x")); a.Errno == 0 {
		t.Fatal("source symlink accepted")
	}
}
func TestOverlayVisibility(t *testing.T) {
	for _, kind := range []string{"upper", "whiteout", "opaque-file", "opaque-xattr", "lower-added"} {
		t.Run(kind, func(t *testing.T) {
			r, root := fixture(t)
			switch kind {
			case "upper":
				write(t, root+"/upper/archive-v0/a/file", "upper", 0644)
			case "whiteout":
				write(t, root+"/upper/archive-v0/a/.wh.file", "", 0644)
			case "opaque-file":
				write(t, root+"/upper/archive-v0/a/.wh..wh..opq", "", 0644)
			case "opaque-xattr":
				os.MkdirAll(root+"/upper/archive-v0/a", 0755)
				if e := unix.Setxattr(root+"/upper/archive-v0/a", "user.fuseoverlayfs.opaque", []byte("y"), 0); e != nil {
					t.Fatal(e)
				}
			case "lower-added":
				write(t, root+"/lower/archive-v0/a/new", "new", 0644)
			}
			a := r.Link(linkRequest("/ws/x"))
			if kind == "whiteout" || kind == "opaque-file" || kind == "opaque-xattr" {
				if a.Errno != int(unix.ENOENT) {
					t.Fatal(a)
				}
				return
			}
			if a.Errno != 0 {
				t.Fatal(a)
			}
			if kind == "upper" {
				x, _ := os.Stat(root + "/upper/archive-v0/a/file")
				y, _ := os.Stat(root + "/workspace/x")
				if !os.SameFile(x, y) {
					t.Fatal("wrong overlay inode")
				}
			}
		})
	}
}
func TestUnreadableArchiveAndPermissionChange(t *testing.T) {
	r, root := fixture(t)
	write(t, root+"/lower/archive-v0/a/unreadable", "x", 0600)
	if a := r.Link(linkRequest("/ws/x")); a.Errno != int(unix.EACCES) {
		t.Fatal(a)
	}
	if _, e := os.Stat(root + "/workspace/x"); !os.IsNotExist(e) {
		t.Fatal("partial archive linked")
	}
	os.Remove(root + "/lower/archive-v0/a/unreadable")
	bump(t, root+"/lower/archive-v0/a")
	if a := r.Link(linkRequest("/ws/x")); a.Errno != 0 {
		t.Fatal(a)
	}
	// chmod of a child leaves the archive directory key unchanged. The request
	// must still recheck the opened fd while a successful preflight is cached.
	os.Chmod(root+"/lower/archive-v0/a/file", 0600)
	if a := r.Link(linkRequest("/ws/y")); a.Errno != int(unix.EACCES) {
		t.Fatal(a)
	}
}
func TestTargetMountExclusionAndCredentials(t *testing.T) {
	r, root := fixture(t)
	os.Mkdir(root+"/workspace/nested", 0755)
	r.reg.Excluded = []string{"/ws/nested"}
	if a := r.Link(linkRequest("/ws/nested/x")); a.Errno != int(unix.EXDEV) || a.Category != "outside linkable locations" {
		t.Fatal(a)
	}
	// A non-linkable ancestor mount (e.g. a read-only bind of a parent) must not
	// shadow a linkable workspace nested below it.
	r.reg.Targets = []Mapping{{Guest: "/home/u/ws", Host: root + "/workspace"}}
	r.reg.Excluded = []string{"/home", "/home/u/ws/nested"}
	if a := r.Link(linkRequest("/home/u/ws/x")); a.Errno != 0 {
		t.Fatal(a)
	}
	if a := r.Link(linkRequest("/home/u/ws/nested/x")); a.Errno != int(unix.EXDEV) {
		t.Fatal(a)
	}
	if a := r.Link(linkRequest("/home/u/x")); a.Errno != int(unix.EXDEV) || a.Category != "outside linkable locations" {
		t.Fatal(a)
	}
	// Broker membership in a host group must not grant the container access.
	st := unix.Stat_t{Uid: uint32(os.Getuid() + 1), Gid: uint32(os.Getgid() + 1), Mode: 0770}
	if r.writable(st) {
		t.Fatal("host group permissions granted to container")
	}
	st.Mode = 0777
	if !r.writable(st) {
		t.Fatal("other write/execute denied")
	}
	fd, e := openBeneath("/", "proc/self", unix.O_PATH|unix.O_DIRECTORY, true)
	if fd >= 0 {
		unix.Close(fd)
	}
	if !errors.Is(e, unix.EXDEV) {
		t.Fatalf("host submount accepted: %v", e)
	}
}
func TestPreflightExpiryAndConcurrentContract(t *testing.T) {
	old := preflightTTL
	preflightTTL = 50 * time.Millisecond
	defer func() { preflightTTL = old }()
	r, root := fixture(t)
	os.Mkdir(root+"/lower/archive-v0/a/sub", 0755)
	if a := r.Link(linkRequest("/ws/x")); a.Errno != 0 {
		t.Fatal(a)
	}
	// A nested child chmod is intentionally outside the directory invalidation
	// key. Until TTL expiry, unchanged siblings may link, as with native uv
	// racing cache maintenance; the modified file itself is always checked.
	write(t, root+"/lower/archive-v0/a/sub/new", "x", 0600)
	time.Sleep(100 * time.Millisecond)
	if a := r.Link(linkRequest("/ws/y")); a.Errno != int(unix.EACCES) {
		t.Fatal(a)
	}
}
func TestPreflightSerializedPerArchive(t *testing.T) {
	r, root := fixture(t)
	write(t, root+"/lower/archive-v0/b/file", "b", 0644)
	var walks atomic.Int32
	entered, release := make(chan struct{}), make(chan struct{})
	old := preflightWalk
	preflightWalk = func(archive string) {
		if archive == "archive-v0/a" && walks.Add(1) == 1 {
			close(entered)
			<-release
		}
	}
	defer func() { preflightWalk = old }()
	var wg sync.WaitGroup
	errs := make(chan Response, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			errs <- r.Link(linkRequest(fmt.Sprintf("/ws/a%d", i)))
		}(i)
	}
	<-entered
	// Another archive is not blocked by the in-progress walk.
	if a := r.Link(Request{Source: "archive-v0/b/file", Target: "/ws/b"}); a.Errno != 0 {
		t.Fatal(a)
	}
	close(release)
	wg.Wait()
	close(errs)
	for a := range errs {
		if a.Errno != 0 {
			t.Fatal(a)
		}
	}
	if n := walks.Load(); n != 1 {
		t.Fatal("walks", n)
	}
}
func TestMixedUpperLowerPreflight(t *testing.T) {
	r, root := fixture(t)
	write(t, root+"/upper/archive-v0/a/new", "upper", 0600)
	if a := r.Link(linkRequest("/ws/x")); a.Errno != 0 {
		t.Fatal(a)
	}
	// A visible lower file unreadable by the container rejects the first link.
	write(t, root+"/lower/archive-v0/a/bad", "bad", 0600)
	bump(t, root+"/lower/archive-v0/a")
	if a := r.Link(linkRequest("/ws/y")); a.Errno != int(unix.EACCES) {
		t.Fatal(a)
	}
}

func TestHostLinkabilityAndUIDMapping(t *testing.T) {
	own := unix.Stat_t{Uid: uint32(os.Getuid()), Gid: uint32(os.Getgid()), Mode: unix.S_IFREG | 0600}
	if e := hostLinkable(own); e != nil {
		t.Fatal(e)
	}
	foreign := own
	foreign.Uid++
	if e := hostLinkable(foreign); !errors.Is(e, unix.EPERM) {
		t.Fatal(e)
	}
	foreign.Mode = unix.S_IFREG | 0660
	if e := hostLinkable(foreign); e != nil {
		t.Fatal(e)
	}
	foreign.Mode |= unix.S_ISUID
	if e := hostLinkable(foreign); !errors.Is(e, unix.EPERM) {
		t.Fatal(e)
	}
	if mapped(0, []IDRange{{1000, 1}, {100000, 65536}}) || !mapped(1000, []IDRange{{1000, 1}}) || mapped(1001, []IDRange{{1000, 1}}) {
		t.Fatal("uid map boundary")
	}
}

func TestUpperDirectoriesShadowLowerSymlinksAndOpaqueTrees(t *testing.T) {
	for _, opaque := range []bool{false, true} {
		t.Run(fmt.Sprint(opaque), func(t *testing.T) {
			r, root := fixture(t)
			os.Symlink("/etc", root+"/lower/archive-v0/a/sub")
			write(t, root+"/upper/archive-v0/a/sub/file", "upper", 0644)
			if opaque {
				write(t, root+"/upper/archive-v0/a/.wh..wh..opq", "", 0644)
			}
			q := Request{Source: "archive-v0/a/sub/file", Target: "/ws/x"}
			if a := r.Link(q); a.Errno != 0 {
				t.Fatal(a)
			}
			a, _ := os.Stat(root + "/upper/archive-v0/a/sub/file")
			b, _ := os.Stat(root + "/workspace/x")
			if !os.SameFile(a, b) {
				t.Fatal("wrong overlay layer")
			}
		})
	}
}
func TestActualContainerPermissionCheckAndCrossDevicePreflight(t *testing.T) {
	r, root := fixture(t)
	r.reg.UIDs = nil
	r.reg.GIDs = nil
	os.Chmod(root+"/workspace", 0770)
	if a := r.Link(linkRequest("/ws/x")); a.Errno != int(unix.EACCES) {
		t.Fatal(a)
	}
	var st unix.Stat_t
	if e := unix.Stat(root+"/lower/archive-v0/a/file", &st); e != nil {
		t.Fatal(e)
	}
	if n := r.preflight("archive-v0/a", st.Dev+1); n != int(unix.EXDEV) {
		t.Fatal(n)
	}
}
