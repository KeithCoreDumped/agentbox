// Package hostinput reads host files that may be projected into a container.
package hostinput

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"unicode"

	"golang.org/x/text/unicode/norm"

	"github.com/KeithCoreDumped/agentbox/internal/platform"
)

const MaxConfigSize = 16 << 20

type Policy int

const (
	Default Policy = iota
	Credentials
)

// Reader applies an immutable snapshot of container-writable paths.
type Reader struct {
	roots    map[string][]string
	err      error
	resolve  func() *Reader
	once     sync.Once
	resolved *Reader
	dynamic  func(string) bool
	open     func(*os.Root, string) (*os.File, error)
}

// Deferred computes one trust snapshot at the first read.
func Deferred(resolve func() *Reader) *Reader { return &Reader{resolve: resolve} }

func New(roots []string, err error) *Reader {
	return NewWithBoundary(roots, err, nil)
}

// NewWithBoundary also recognizes writable paths reserved for containers
// created after the list of existing mounts was collected.
func NewWithBoundary(roots []string, err error, dynamic func(string) bool) *Reader {
	r := &Reader{roots: make(map[string][]string), err: err, dynamic: dynamic}
	for _, p := range roots {
		if !filepath.IsAbs(p) || filepath.Clean(p) != p {
			r.err = errors.New("invalid container-writable path")
			break
		}
		key := pathKey(p)
		r.roots[key] = append(r.roots[key], p)
	}
	return r
}

func pathKey(p string) string {
	p = norm.NFC.String(p)
	if runtime.GOOS == "darwin" {
		p = strings.Map(func(c rune) rune {
			first := c
			for next := unicode.SimpleFold(c); next != c; next = unicode.SimpleFold(next) {
				first = min(first, next)
			}
			return first
		}, p)
	}
	return p
}

func ReadFile(r *Reader, path string, limit int64) ([]byte, error) {
	data, _, err := r.Read(path, limit, Default)
	return data, err
}

// Read returns the bytes and permission mode of the checked file.
func (r *Reader) Read(path string, limit int64, policy Policy) ([]byte, fs.FileMode, error) {
	return r.read(path, limit, policy, false, platform.OwnedByCurrentUser)
}

func (r *Reader) Check(path string, limit int64) error {
	_, _, err := r.read(path, limit, Default, true, platform.OwnedByCurrentUser)
	return err
}

func (r *Reader) Credential(path string, limit int64, checkOnly bool, owned func(fs.FileInfo) bool) ([]byte, fs.FileMode, error) {
	return r.read(path, limit, Credentials, checkOnly, owned)
}

func (r *Reader) read(path string, limit int64, policy Policy, checkOnly bool, owned func(fs.FileInfo) bool) ([]byte, fs.FileMode, error) {
	fail := func(err error) ([]byte, fs.FileMode, error) {
		return nil, 0, &fs.PathError{Op: "read host input", Path: path, Err: err}
	}
	if r != nil && r.resolve != nil {
		r.once.Do(func() { r.resolved = r.resolve() })
		r = r.resolved
	}
	if r != nil && r.err != nil {
		return fail(r.err)
	}
	if limit <= 0 {
		return fail(errors.New("invalid size limit"))
	}
	abs := path
	if !filepath.IsAbs(abs) {
		cwd, err := os.Getwd()
		if err != nil {
			return fail(errors.New("cannot determine working directory"))
		}
		abs = cwd + "/" + abs
	}
	pending := strings.Split(strings.TrimPrefix(abs, "/"), "/")
	var root *os.Root
	defer func() {
		if root != nil {
			root.Close()
		}
	}()
	var anchor string
	var parts []string
	var links int
	lstat := func(name string) (fs.FileInfo, error) {
		if root != nil {
			return root.Lstat(name)
		}
		return os.Lstat(name)
	}
	readlink := func(name string) (string, error) {
		if root != nil {
			return root.Readlink(name)
		}
		return os.Readlink(name)
	}

	for len(pending) > 0 {
		part := pending[0]
		pending = pending[1:]
		if part == "" || part == "." {
			continue
		}
		if part == ".." {
			if len(parts) > 0 {
				parts = parts[:len(parts)-1]
			} else if root != nil {
				return fail(errEscape)
			}
			continue
		}
		parts = append(parts, part)
		name := resolvedPath(root, parts)
		info, err := lstat(name)
		if err != nil {
			return fail(statError(err))
		}
		writable := root == nil && r.containsRoot(name, info)
		if info.Mode()&os.ModeSymlink != 0 {
			if policy == Credentials {
				return fail(errors.New("is a symlink; refusing to read credentials through it"))
			}
			if writable {
				return fail(errEscape)
			}
			links++
			if links > 40 {
				return fail(errors.New("too many symbolic links"))
			}
			target, err := readlink(name)
			if err != nil {
				return fail(errors.New("cannot resolve symbolic link"))
			}
			parts = parts[:len(parts)-1]
			if filepath.IsAbs(target) {
				parts = nil
				if root != nil {
					target, err = relativeTarget(root, anchor, target)
					if err != nil {
						return fail(err)
					}
				}
			}
			pending = append(strings.Split(target, "/"), pending...)
			continue
		}
		if len(pending) > 0 && !info.IsDir() {
			return fail(errors.New("path component is not a directory"))
		}
		if writable && info.IsDir() {
			root, err = os.OpenRoot(name)
			if err != nil {
				return fail(errors.New("cannot open container-writable root"))
			}
			opened, err := root.Stat(".")
			if err != nil || !os.SameFile(info, opened) {
				return fail(errChanged)
			}
			anchor = name
			parts = nil
		}
	}

	name := resolvedPath(root, parts)
	before, err := lstat(name)
	if err != nil {
		return fail(statError(err))
	}
	if !before.Mode().IsRegular() {
		return fail(errors.New("is not a regular file"))
	}
	if policy == Credentials && !owned(before) {
		return fail(errors.New("is not owned by the current user"))
	}
	tooLarge := fmt.Errorf("is larger than %d bytes", limit)
	if before.Size() > limit {
		return fail(tooLarge)
	}
	open := openRegular
	if r != nil && r.open != nil {
		open = r.open
	}
	f, err := open(root, name)
	if err != nil {
		return fail(errChanged)
	}
	defer f.Close()
	after, err := f.Stat()
	if err != nil || !after.Mode().IsRegular() || !os.SameFile(before, after) {
		return fail(errChanged)
	}
	if policy == Credentials && !owned(after) {
		return fail(errors.New("is not owned by the current user"))
	}
	if after.Size() > limit {
		return fail(tooLarge)
	}
	if checkOnly {
		return nil, after.Mode().Perm(), nil
	}
	if err := setBlocking(f); err != nil {
		return fail(errors.New("cannot prepare file for reading"))
	}
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return fail(errors.New("cannot read file"))
	}
	if int64(len(data)) > limit {
		return fail(tooLarge)
	}
	return data, after.Mode().Perm(), nil
}

var (
	errEscape  = errors.New("link escapes container-writable path")
	errChanged = errors.New("file changed while being read or cannot be opened safely")
)

func statError(err error) error {
	if errors.Is(err, fs.ErrNotExist) {
		return fs.ErrNotExist
	}
	if errors.Is(err, fs.ErrPermission) {
		return fs.ErrPermission
	}
	return errors.New("cannot inspect file within its allowed path")
}

func resolvedPath(root *os.Root, parts []string) string {
	name := strings.Join(parts, "/")
	if root == nil {
		return "/" + name
	}
	if name == "" {
		return "."
	}
	return name
}

func (r *Reader) containsRoot(path string, info fs.FileInfo) bool {
	if r == nil {
		return false
	}
	for _, candidate := range r.roots[pathKey(path)] {
		if candidate == path {
			return true
		}
		if other, err := os.Lstat(candidate); err == nil && os.SameFile(info, other) {
			return true
		}
	}
	return r.dynamic != nil && r.dynamic(path)
}

// Preserve dot segments in the unresolved suffix so leaving and reentering
// the root cannot be disguised by lexical cleaning.
func relativeTarget(root *os.Root, anchor, target string) (string, error) {
	prefix := strings.Split(strings.TrimPrefix(anchor, "/"), "/")
	components := strings.Split(strings.TrimPrefix(target, "/"), "/")
	var actual []string
	for _, part := range prefix {
		for len(components) > 0 && (components[0] == "" || components[0] == ".") {
			components = components[1:]
		}
		if len(components) == 0 || pathKey(components[0]) != pathKey(part) {
			return "", errEscape
		}
		actual = append(actual, components[0])
		components = components[1:]
	}
	if candidate := "/" + strings.Join(actual, "/"); candidate != anchor {
		a, err := root.Stat(".")
		b, pathErr := os.Lstat(candidate)
		if err != nil || pathErr != nil || !os.SameFile(a, b) {
			return "", errEscape
		}
	}
	return strings.Join(components, "/"), nil
}

// First returns the reader supplied by a production caller, if any.
func First(readers []*Reader) *Reader {
	if len(readers) == 0 {
		return nil
	}
	return readers[0]
}
