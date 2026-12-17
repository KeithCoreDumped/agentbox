//go:build linux

package main

import (
	"archive/tar"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"strconv"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

const tmpResolve = unix.RESOLVE_BENEATH | unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_NO_XDEV

type tmpStats struct {
	Entries, Bytes, Sockets, Mounts int64
	SkippedDevices                  int64
	// KeptExisting counts imported non-directory entries skipped because
	// the target already had an entry there: a newer version kept in the
	// snapshot when /tmp was written between clearing and docker commit.
	KeptExisting int64
}

// errTmpKept marks an imported entry skipped because the target already
// has one at that path.
var errTmpKept = errors.New("existing entry kept")

var errTmpDeviceSkipped = errors.New("device node could not be created")

var mknodTmpEntry = unix.Mknodat

func tmpMain(action string) int {
	if err := transferTmp(action); err != nil {
		fmt.Fprintln(os.Stderr, "agentbox-exec:", err)
		return 1
	}
	return 0
}

func transferTmp(action string) error {
	parent, err := unix.Open("/", unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer unix.Close(parent)
	root, err := openTmpAt(parent, "tmp", unix.O_RDONLY|unix.O_DIRECTORY)
	if err != nil {
		return fmt.Errorf("opening container /tmp: %w", err)
	}
	defer unix.Close(root)
	var stats tmpStats
	switch action {
	case "--tmp-export":
		w := tar.NewWriter(os.Stdout)
		rootFD, err := openTmpAt(root, ".", unix.O_PATH)
		if err != nil {
			return err
		}
		f := os.NewFile(uintptr(rootFD), "/tmp")
		info, err := f.Stat()
		links := make(map[[2]uint64]string)
		if err == nil {
			err = writeTmpEntry(root, ".", ".", rootFD, info, w, links, &stats)
		}
		f.Close()
		if err != nil {
			return err
		}
		_, err = walkTmp(root, "", w, links, &stats)
		if err != nil {
			return err
		}
		if err := w.Close(); err != nil {
			return err
		}
	case "--tmp-clear":
		_, err = walkTmp(root, "", nil, nil, &stats)
	case "--tmp-import", "--tmp-restore":
		err = importTmp(root, tar.NewReader(os.Stdin), &stats, action == "--tmp-restore")
	default:
		return fmt.Errorf("unknown /tmp operation %s", action)
	}
	if err == nil {
		fmt.Fprintf(os.Stderr, "tmp entries=%d bytes=%d sockets=%d mounts=%d skipped_devices=%d kept_existing=%d\n", stats.Entries, stats.Bytes, stats.Sockets, stats.Mounts, stats.SkippedDevices, stats.KeptExisting)
	}
	return err
}

func openTmpAt(dir int, name string, flags int) (int, error) {
	return unix.Openat2(dir, name, &unix.OpenHow{
		Flags: uint64(flags | unix.O_CLOEXEC | unix.O_NOFOLLOW), Resolve: tmpResolve,
	})
}

func tmpFDPath(fd int) string { return "/proc/self/fd/" + strconv.Itoa(fd) }

// walkTmp pins each directory before inspecting its children. A mount,
// including a bind mount on the same device, makes openat2 return EXDEV.
func walkTmp(dir int, prefix string, w *tar.Writer, links map[[2]uint64]string, stats *tmpStats) (bool, error) {
	scan, err := openTmpAt(dir, ".", unix.O_RDONLY|unix.O_DIRECTORY)
	if err != nil {
		return false, err
	}
	f := os.NewFile(uintptr(scan), prefix)
	names, err := f.Readdirnames(-1)
	f.Close()
	if err != nil {
		return false, err
	}
	hasMount := false
	for _, name := range names {
		mounted, err := visitTmp(dir, name, path.Join(prefix, name), w, links, stats)
		if err != nil {
			return false, fmt.Errorf("%s: %w", path.Join(prefix, name), err)
		}
		hasMount = hasMount || mounted
	}
	return hasMount, nil
}

func visitTmp(dir int, name, rel string, w *tar.Writer, links map[[2]uint64]string, stats *tmpStats) (bool, error) {
	fd, err := openTmpAt(dir, name, unix.O_PATH)
	if errors.Is(err, unix.EXDEV) {
		stats.Mounts++
		return true, nil
	}
	if err != nil {
		return false, err
	}
	f := os.NewFile(uintptr(fd), rel)
	// The file owns the fd from this point, including on error.
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return false, err
	}
	if w != nil {
		if info.Mode()&os.ModeSocket != 0 {
			stats.Sockets++
		} else if err := writeTmpEntry(dir, name, rel, fd, info, w, links, stats); err != nil {
			return false, err
		}
	}
	if info.IsDir() {
		mounted, err := walkTmp(fd, rel, w, links, stats)
		if err != nil || mounted || w != nil {
			return mounted, err
		}
		return false, unix.Unlinkat(dir, name, unix.AT_REMOVEDIR)
	}
	if w == nil {
		return false, unix.Unlinkat(dir, name, 0)
	}
	return false, nil
}

func writeTmpEntry(dir int, name, rel string, fd int, info os.FileInfo, w *tar.Writer, links map[[2]uint64]string, stats *tmpStats) error {
	link := ""
	isLink := info.Mode()&os.ModeSymlink != 0
	if isLink {
		buf := make([]byte, 4096)
		n, err := unix.Readlinkat(fd, "", buf)
		if err != nil {
			return err
		}
		link = string(buf[:n])
	}
	h, err := tar.FileInfoHeader(info, link)
	if err != nil {
		return err
	}
	h.Name = rel
	h.Format = tar.FormatPAX
	st := info.Sys().(*syscall.Stat_t)
	if !info.IsDir() && st.Nlink > 1 {
		key := [2]uint64{uint64(st.Dev), st.Ino}
		if previous, ok := links[key]; ok {
			h.Typeflag, h.Linkname, h.Size = tar.TypeLink, previous, 0
		} else {
			links[key] = rel
		}
	}
	if h.Typeflag != tar.TypeLink {
		xpath := tmpFDPath(fd)
		if isLink {
			xpath = tmpFDPath(dir) + "/" + name
		}
		h.Xattrs, err = readTmpXattrs(xpath, isLink)
		if err != nil {
			return err
		}
	}
	if err := w.WriteHeader(h); err != nil {
		return err
	}
	if h.Typeflag == tar.TypeReg {
		f, err := os.Open(tmpFDPath(fd))
		if err != nil {
			return err
		}
		_, err = io.CopyN(w, f, h.Size)
		f.Close()
		if err != nil {
			return err
		}
	}
	stats.Entries++
	stats.Bytes += h.Size
	return nil
}

func readTmpXattrs(p string, symlink bool) (map[string]string, error) {
	list, get := unix.Listxattr, unix.Getxattr
	if symlink {
		list, get = unix.Llistxattr, unix.Lgetxattr
	}
	buf := make([]byte, 65536)
	n, err := list(p, buf)
	if errors.Is(err, unix.ENOTSUP) {
		return nil, nil
	}
	if err != nil || n == 0 {
		return nil, err
	}
	names := strings.Split(string(buf[:n-1]), "\x00")
	attrs := make(map[string]string, len(names))
	for _, name := range names {
		n, err := get(p, name, buf)
		if err != nil {
			return nil, err
		}
		attrs[name] = string(buf[:n])
	}
	return attrs, nil
}

func tmpArchivePath(p string) bool {
	if p == "" || strings.HasPrefix(p, "/") || strings.ContainsRune(p, 0) {
		return false
	}
	for _, component := range strings.Split(p, "/") {
		if component == "." || component == ".." || component == "" {
			return false
		}
	}
	return true
}

func importTmp(root int, r *tar.Reader, stats *tmpStats, restore bool) error {
	created := make(map[string]bool)
	seen := make(map[string]bool)
	skipped := make(map[string]bool)
	kept := make(map[string]bool)
	var dirs []tar.Header
	for {
		h, err := r.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		if h.Name == "." && h.Typeflag == tar.TypeDir && stats.Entries == 0 {
			dirs = append(dirs, *h)
			stats.Entries++
			continue
		}
		if !tmpArchivePath(h.Name) || (h.Typeflag == tar.TypeLink && !tmpArchivePath(h.Linkname)) {
			return fmt.Errorf("invalid /tmp archive path %q", h.Name)
		}
		if seen[h.Name] {
			return fmt.Errorf("duplicate /tmp archive path %q", h.Name)
		}
		seen[h.Name] = true
		var added bool
		switch {
		case h.Typeflag == tar.TypeLink && skipped[h.Linkname]:
			err = errTmpDeviceSkipped
		case h.Typeflag == tar.TypeLink && kept[h.Linkname]:
			// Linking to the newer file would change its content.
			err = errTmpKept
		default:
			added, err = importTmpEntry(root, r, h, created, restore)
		}
		if errors.Is(err, errTmpDeviceSkipped) {
			skipped[h.Name] = true
			stats.SkippedDevices++
		} else if errors.Is(err, errTmpKept) {
			kept[h.Name] = true
			stats.KeptExisting++
		} else if err != nil {
			return fmt.Errorf("importing %q: %w", h.Name, err)
		}
		if added {
			created[h.Name] = true
			if h.Typeflag == tar.TypeDir {
				dirs = append(dirs, *h)
			}
		}
		stats.Entries++
		stats.Bytes += h.Size
	}
	for i := len(dirs) - 1; i >= 0; i-- {
		h := &dirs[i]
		dir, err := openTmpAt(root, path.Dir(h.Name), unix.O_PATH|unix.O_DIRECTORY)
		if err != nil {
			return err
		}
		err = setTmpMetadata(dir, path.Base(h.Name), h)
		unix.Close(dir)
		if err != nil {
			return err
		}
	}
	return nil
}

func importTmpEntry(root int, r io.Reader, h *tar.Header, created map[string]bool, restore bool) (bool, error) {
	dir, err := openTmpAt(root, path.Dir(h.Name), unix.O_PATH|unix.O_DIRECTORY)
	if errors.Is(err, unix.EXDEV) || errors.Is(err, unix.ENOTDIR) || errors.Is(err, unix.ELOOP) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer unix.Close(dir)
	name := path.Base(h.Name)
	existing, err := openTmpAt(dir, name, unix.O_PATH)
	if err == nil {
		defer unix.Close(existing)
		if restore {
			var st unix.Stat_t
			if err := unix.Fstat(existing, &st); err != nil {
				return false, err
			}
			if h.Typeflag == tar.TypeDir && st.Mode&unix.S_IFMT == unix.S_IFDIR {
				return true, nil
			}
			if h.Typeflag != tar.TypeDir && st.Mode&unix.S_IFMT != unix.S_IFDIR {
				return true, nil
			}
		}
		if !restore && h.Typeflag != tar.TypeDir {
			return false, errTmpKept
		}
		return false, nil
	}
	if errors.Is(err, unix.EXDEV) {
		return false, nil
	}
	if !errors.Is(err, unix.ENOENT) {
		return false, err
	}
	switch h.Typeflag {
	case tar.TypeReg:
		return true, writeImportedTmpFile(dir, name, r, h)

	case tar.TypeDir:
		return true, unix.Mkdirat(dir, name, 0700)
	case tar.TypeSymlink:
		if err := unix.Symlinkat(h.Linkname, dir, name); err != nil {
			return false, err
		}
	case tar.TypeLink:
		if !created[h.Linkname] {
			return false, fmt.Errorf("hard link target %q was not imported", h.Linkname)
		}
		src, err := openTmpAt(root, h.Linkname, unix.O_PATH)
		if err != nil {
			return false, err
		}
		defer unix.Close(src)
		var st unix.Stat_t
		if err := unix.Fstat(src, &st); err != nil {
			return false, err
		}
		if st.Mode&unix.S_IFMT == unix.S_IFDIR {
			return false, fmt.Errorf("hard link target is a directory")
		}
		return true, unix.Linkat(unix.AT_FDCWD, tmpFDPath(src), dir, name, unix.AT_SYMLINK_FOLLOW)
	case tar.TypeFifo, tar.TypeChar, tar.TypeBlock:
		mode := uint32(unix.S_IFIFO)
		if h.Typeflag == tar.TypeChar {
			mode = unix.S_IFCHR
		} else if h.Typeflag == tar.TypeBlock {
			mode = unix.S_IFBLK
		}
		if err := mknodTmpEntry(dir, name, mode|0600, int(unix.Mkdev(uint32(h.Devmajor), uint32(h.Devminor)))); err != nil {
			if h.Typeflag != tar.TypeFifo && errors.Is(err, unix.EPERM) {
				return false, errTmpDeviceSkipped
			}
			return false, err
		}
	default:
		return false, fmt.Errorf("unsupported tar entry type %d", h.Typeflag)
	}
	return true, setTmpMetadata(dir, name, h)
}

// Publish regular files after writing their data and metadata so a failed
// restore can safely retry without mistaking a truncated file for a survivor.
func writeImportedTmpFile(dir int, name string, r io.Reader, h *tar.Header) error {
	var token [16]byte
	if _, err := rand.Read(token[:]); err != nil {
		return err
	}
	temp := ".agentbox-tmp-" + hex.EncodeToString(token[:])
	fd, err := unix.Openat(dir, temp, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0600)
	if err != nil {
		return err
	}
	defer unix.Unlinkat(dir, temp, 0)
	f := os.NewFile(uintptr(fd), temp)
	_, copyErr := io.CopyN(f, r, h.Size)
	if err := errors.Join(copyErr, f.Close()); err != nil {
		return err
	}
	if err := setTmpMetadata(dir, temp, h); err != nil {
		return err
	}
	return unix.Renameat2(dir, temp, dir, name, unix.RENAME_NOREPLACE)
}

func setTmpMetadata(dir int, name string, h *tar.Header) error {
	fd, err := openTmpAt(dir, name, unix.O_PATH)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	if err := unix.Fchownat(fd, "", h.Uid, h.Gid, unix.AT_EMPTY_PATH|unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return err
	}
	p := tmpFDPath(fd)
	set := unix.Setxattr
	if h.Typeflag == tar.TypeSymlink {
		p = tmpFDPath(dir) + "/" + name
		set = unix.Lsetxattr
	} else if err := unix.Chmod(p, uint32(h.Mode)&07777); err != nil {
		return err
	}
	for key, value := range h.Xattrs {
		if err := set(p, key, []byte(value), 0); err != nil {
			return err
		}
	}
	return unix.UtimesNanoAt(fd, "", []unix.Timespec{
		{Nsec: unix.UTIME_OMIT}, unix.NsecToTimespec(h.ModTime.UnixNano()),
	}, unix.AT_EMPTY_PATH|unix.AT_SYMLINK_NOFOLLOW)
}
