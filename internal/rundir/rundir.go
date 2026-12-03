// Package rundir confines host access to the container-writable part of a
// run directory (container.Info.RunRW). The container can replace any entry
// there with a symlink, FIFO or device, so the host never resolves a path
// under it: every access goes through an *os.Root opened on that directory
// with a relative name, so no symlink can lead outside it (docs/design/container.md §3).
//
// Entries the host creates are repaired in place: a symlink or special file
// where a directory or file belongs is removed (never followed) and
// recreated. A real directory where a file belongs is never deleted; the
// operation fails with an *EntryError instead.
package rundir

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"strings"
	"syscall"
)

// EntryError reports an entry of the run directory that is not the kind
// the host expects: one a repair could not fix, or one found by a
// check that does not repair. It names only the entry, never a target.
type EntryError struct {
	Entry string // slash-separated, relative to the directory
	Want  string // "directory" or "regular file"
}

func (e *EntryError) Error() string {
	return fmt.Sprintf("run directory entry %s is not a %s", e.Entry, e.Want)
}

const (
	wantDir  = "directory"
	wantFile = "regular file"
)

// Dir is a handle confined to one container-writable directory.
type Dir struct {
	root *os.Root
}

// Open opens the confined handle on dir, which must already exist.
func Open(dir string) (*Dir, error) {
	r, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	return &Dir{root: r}, nil
}

// Close releases the directory handle.
func (d *Dir) Close() error { return d.root.Close() }

// Path is the host path of rel, for messages and tests only — never
// for I/O, which would follow links the container planted.
func (d *Dir) Path(rel string) string { return d.root.Name() + "/" + rel }

// afterRepair runs after an entry is repaired and before it is used, so
// tests can re-plant a link in that window.
var afterRepair = func(rel string) {}

func clean(rel string) (string, error) {
	c := path.Clean(rel)
	if rel == "" || path.IsAbs(rel) || c == ".." || strings.HasPrefix(c, "../") || strings.Contains(rel, "\\") {
		return "", fmt.Errorf("invalid run directory entry %q", rel)
	}
	return c, nil
}

func isNotExist(err error) bool { return errors.Is(err, fs.ErrNotExist) }

// EnsureDir makes rel and every parent a real directory (mode 0700),
// replacing a symlink or special file in the way by a new directory.
func (d *Dir) EnsureDir(rel string) error {
	rel, err := clean(rel)
	if err != nil || rel == "." {
		return err
	}
	cur := ""
	for _, part := range strings.Split(rel, "/") {
		cur = path.Join(cur, part)
		if err := d.ensureOneDir(cur); err != nil {
			return err
		}
	}
	return nil
}

func (d *Dir) ensureOneDir(rel string) error {
	fi, err := d.root.Lstat(rel)
	switch {
	case err == nil && fi.IsDir():
		return nil
	case err == nil:
		// Never follow: remove the link or file itself.
		if err := d.root.Remove(rel); err != nil && !isNotExist(err) {
			return &EntryError{rel, wantDir}
		}
		afterRepair(rel)
	case !isNotExist(err):
		return d.explain(rel, err)
	}
	if err := d.root.Mkdir(rel, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return d.explain(rel, err)
	}
	if fi, err := d.root.Lstat(rel); err != nil || !fi.IsDir() {
		return &EntryError{rel, wantDir}
	}
	return nil
}

// CheckDir verifies without repair that rel and its parents are real
// directories. A missing entry returns an fs.ErrNotExist error.
func (d *Dir) CheckDir(rel string) error {
	rel, err := clean(rel)
	if err != nil || rel == "." {
		return err
	}
	cur := ""
	for _, part := range strings.Split(rel, "/") {
		cur = path.Join(cur, part)
		fi, err := d.root.Lstat(cur)
		if err != nil {
			return err
		}
		if !fi.IsDir() {
			return &EntryError{cur, wantDir}
		}
	}
	return nil
}

// explain turns a failed operation into an EntryError when a parent of
// rel is not a real directory, and returns err otherwise.
func (d *Dir) explain(rel string, err error) error {
	if parent := path.Dir(rel); parent != "." {
		var ee *EntryError
		if e := d.CheckDir(parent); errors.As(e, &ee) {
			return ee
		}
	}
	return err
}

// prepareFile repairs the final entry before a file is created there: a
// symlink or special file is removed, a directory is refused.
func (d *Dir) prepareFile(rel string) error {
	fi, err := d.root.Lstat(rel)
	switch {
	case isNotExist(err):
		return nil
	case err != nil:
		return d.explain(rel, err)
	case fi.Mode().IsRegular():
		return nil
	case fi.IsDir():
		return &EntryError{rel, wantFile}
	}
	if err := d.root.Remove(rel); err != nil && !isNotExist(err) {
		return &EntryError{rel, wantFile}
	}
	afterRepair(rel)
	return nil
}

// OpenFile opens rel as a regular file. With O_CREATE the parents and the
// entry itself are repaired first; without it a non-regular entry is an
// EntryError and nothing is changed. FIFOs and devices are never opened
// blocking, and the opened file must be the regular file that was checked.
func (d *Dir) OpenFile(rel string, flag int, perm fs.FileMode) (*os.File, error) {
	rel, err := clean(rel)
	if err != nil {
		return nil, err
	}
	if flag&os.O_CREATE != 0 {
		if err := d.EnsureDir(path.Dir(rel)); err != nil {
			return nil, err
		}
		if err := d.prepareFile(rel); err != nil {
			return nil, err
		}
	}
	flag |= syscall.O_NOFOLLOW | syscall.O_NONBLOCK | syscall.O_NOCTTY
	var f *os.File
	var before fs.FileInfo
	for attempt := 0; ; attempt++ {
		before, err = d.root.Lstat(rel)
		open := flag
		switch {
		case err == nil && !before.Mode().IsRegular():
			return nil, &EntryError{rel, wantFile}
		case err != nil && (flag&os.O_CREATE == 0 || !isNotExist(err)):
			return nil, d.explain(rel, err)
		case err != nil:
			// Create it ourselves: an entry planted meanwhile fails EEXIST
			// and is checked once more instead of being opened.
			before, open = nil, flag|os.O_EXCL
		}
		f, err = d.root.OpenFile(rel, open, perm)
		if err == nil {
			break
		}
		if attempt == 0 && open&os.O_EXCL != 0 && flag&os.O_EXCL == 0 && errors.Is(err, fs.ErrExist) {
			continue
		}
		return nil, d.explain(rel, err)
	}
	fi, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	if !fi.Mode().IsRegular() || before != nil && !os.SameFile(before, fi) {
		f.Close()
		return nil, &EntryError{rel, wantFile}
	}
	return f, nil
}

// ReadFile reads the regular file rel, at most max bytes (0: no limit).
func (d *Dir) ReadFile(rel string, max int64) ([]byte, error) {
	f, err := d.OpenFile(rel, os.O_RDONLY, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if max <= 0 {
		return io.ReadAll(f)
	}
	data, err := io.ReadAll(io.LimitReader(f, max+1))
	if err == nil && int64(len(data)) > max {
		err = fmt.Errorf("run directory entry %s exceeds %d bytes", rel, max)
	}
	return data, err
}

// WriteFile atomically replaces rel with data (mode perm): a unique temp
// file in the same directory, then rename, which replaces a planted link
// rather than following it. Parents are repaired first.
func (d *Dir) WriteFile(rel string, data []byte, perm fs.FileMode) error {
	rel, err := clean(rel)
	if err != nil {
		return err
	}
	dir, base := path.Split(rel)
	if err := d.EnsureDir(path.Clean(dir)); err != nil {
		return err
	}
	if fi, err := d.root.Lstat(rel); err == nil && fi.IsDir() {
		return &EntryError{rel, wantFile}
	}
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return err
	}
	tmp := dir + "." + base + "." + hex.EncodeToString(b[:]) + ".tmp"
	f, err := d.root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return d.explain(rel, err)
	}
	ok := false
	defer func() {
		if !ok {
			_ = d.root.Remove(tmp)
		}
	}()
	if err := f.Chmod(perm); err != nil {
		f.Close()
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := d.root.Rename(tmp, rel); err != nil {
		return d.explain(rel, err)
	}
	ok = true
	return nil
}

// Remove removes rel itself; a symlink is removed, not its target.
func (d *Dir) Remove(rel string) error { return d.root.Remove(rel) }

// RemoveAll removes rel and, for a real directory, its contents; it never
// follows symlinks.
func (d *Dir) RemoveAll(rel string) error { return d.root.RemoveAll(rel) }

// Lstat describes rel without following a final symlink.
func (d *Dir) Lstat(rel string) (fs.FileInfo, error) { return d.root.Lstat(rel) }

// Readlink returns the target of the symlink rel.
func (d *Dir) Readlink(rel string) (string, error) { return d.root.Readlink(rel) }

// Symlink creates newname pointing at oldname. The link is for the
// container's view; host code does not follow it.
func (d *Dir) Symlink(oldname, newname string) error { return d.root.Symlink(oldname, newname) }

// ReadDir lists rel, which must be a real directory (CheckDir).
func (d *Dir) ReadDir(rel string) ([]fs.DirEntry, error) {
	if err := d.CheckDir(rel); err != nil {
		return nil, err
	}
	f, err := d.root.Open(rel)
	if err != nil {
		return nil, d.explain(rel, err)
	}
	defer f.Close()
	if fi, err := f.Stat(); err != nil || !fi.IsDir() {
		return nil, &EntryError{rel, wantDir}
	}
	return f.ReadDir(-1)
}

// Lock takes an exclusive flock on rel, creating it as a regular file.
func (d *Dir) Lock(rel string) (*os.File, error) {
	f, err := d.OpenFile(rel, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

// TryLock is Lock with LOCK_NB: acquired is false when another holder
// has it. The returned file holds the lock until closed.
func (d *Dir) TryLock(rel string) (f *os.File, acquired bool, err error) {
	f, err = d.OpenFile(rel, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, false, err
	}
	err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	if errors.Is(err, syscall.EWOULDBLOCK) {
		f.Close()
		return nil, false, nil
	}
	if err != nil {
		f.Close()
		return nil, false, err
	}
	return f, true, nil
}

// Held probes an existing lock file without creating or repairing
// anything. A missing entry, or one that is not a regular file below real
// directories, is not held.
func (d *Dir) Held(rel string) (bool, error) {
	f, err := d.OpenFile(rel, os.O_RDONLY, 0)
	var ee *EntryError
	if isNotExist(err) || errors.As(err, &ee) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer f.Close()
	err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	if errors.Is(err, syscall.EWOULDBLOCK) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	return false, syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
}

// ReadRegularFile reads the regular file name directly inside dir
// without following a symlink or blocking on a FIFO. It is for host
// files of a run directory root that older containers could write.
func ReadRegularFile(dir, name string, max int64) ([]byte, error) {
	d, err := Open(dir)
	if err != nil {
		return nil, err
	}
	defer d.Close()
	return d.ReadFile(name, max)
}

// Unlock releases a lock taken by Lock or TryLock and closes the file.
func Unlock(f *os.File) error {
	return errors.Join(syscall.Flock(int(f.Fd()), syscall.LOCK_UN), f.Close())
}
