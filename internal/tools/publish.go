package tools

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// Current is the per-tool symlink naming the published version directory.
// Container PATH links go through it; managed execs use the version path.
const Current = "current"

const metadataName = ".agentbox-source.json"

// loadVersion accepts an existing version directory only when its metadata and
// every bin/<command> entry are complete. Anything else is staging debris from
// an interrupted publish and is removed so the next publish can recreate it.
func loadVersion(root, name, dir, identity string) (Entry, bool) {
	var e Entry
	dst := filepath.Join(root, name, dir)
	if _, err := os.Lstat(dst); os.IsNotExist(err) {
		return e, false
	}
	b, err := os.ReadFile(filepath.Join(dst, metadataName))
	ok := err == nil && json.Unmarshal(b, &e) == nil && e.Name == name && e.Directory == dir && e.Identity == identity && len(e.Executables) > 0
	for command := range e.Executables {
		if !ok {
			break
		}
		_, err = os.Stat(filepath.Join(dst, "bin", command))
		ok = err == nil && safeVersion(command)
	}
	if !ok {
		_ = os.RemoveAll(dst)
		return Entry{}, false
	}
	return e, true
}

// CurrentEntry returns the last published version of a tool, if complete.
func CurrentEntry(root, name string) (Entry, bool) {
	dir, err := os.Readlink(filepath.Join(root, name, Current))
	if err != nil || !safeVersion(dir) || strings.HasPrefix(dir, ".") {
		return Entry{}, false
	}
	b, err := os.ReadFile(filepath.Join(root, name, dir, metadataName))
	var e Entry
	if err != nil || json.Unmarshal(b, &e) != nil || e.Name != name || e.Directory != dir {
		return Entry{}, false
	}
	for command := range e.Executables {
		if _, err = os.Stat(filepath.Join(root, name, dir, "bin", command)); err != nil {
			return Entry{}, false
		}
	}
	return e, true
}

// publish exposes every command as bin/<command>, makes the staging tree
// durable, renames it into place and switches current. Callers hold the
// per-tool lock.
func publish(root, tmp string, e *Entry) error {
	bin := filepath.Join(tmp, "bin")
	for command, rel := range e.Executables {
		if !safeVersion(command) {
			return fmt.Errorf("unsafe tool command %q", command)
		}
		if rel == "bin/"+command {
			continue
		}
		if fi, err := os.Lstat(bin); err == nil && !fi.IsDir() {
			return errors.New("tool source collides with reserved bin directory")
		} else if err != nil {
			if err = os.Mkdir(bin, 0755); err != nil {
				return err
			}
		}
		if err := removeReserved(bin, command); err != nil {
			return err
		}
		link, err := filepath.Rel(bin, filepath.Join(tmp, filepath.FromSlash(rel)))
		if err != nil {
			return err
		}
		if err = os.Symlink(link, filepath.Join(bin, command)); err != nil {
			return err
		}
	}
	raw, _ := json.Marshal(e)
	if err := removeReserved(tmp, metadataName); err != nil {
		return err
	}
	if err := writeFileSync(filepath.Join(tmp, metadataName), raw, 0644); err != nil {
		return err
	}
	if err := syncDirs(tmp); err != nil {
		return err
	}
	if err := os.Rename(tmp, filepath.Join(root, e.Name, e.Directory)); err != nil {
		return err
	}
	var err error
	e.Warning, err = activate(root, e.Name, e.Directory)
	return err
}

// activate atomically points current at dir and keeps only it and the
// previous version. Linux unlink semantics keep already running processes
// alive; new invocations resolve through current. Once current is durable,
// failing to remove old entries only yields a warning.
func activate(root, name, dir string) (string, error) {
	toolDir := filepath.Join(root, name)
	previous, _ := os.Readlink(filepath.Join(toolDir, Current))
	if previous != dir {
		var random [8]byte
		if _, err := io.ReadFull(rand.Reader, random[:]); err != nil {
			return "", err
		}
		tmp := filepath.Join(toolDir, ".current-"+hex.EncodeToString(random[:]))
		if err := os.Symlink(dir, tmp); err != nil {
			return "", err
		}
		if err := os.Rename(tmp, filepath.Join(toolDir, Current)); err != nil {
			os.Remove(tmp)
			return "", err
		}
	}
	// Also flushes a version directory renamed in under an unchanged current
	// (a corrupt current version rebuilt in place).
	if err := syncDir(toolDir); err != nil {
		return "", err
	}
	entries, err := os.ReadDir(toolDir)
	if err != nil {
		return "", err
	}
	var failed []error
	for _, d := range entries {
		n := d.Name()
		stale := strings.HasPrefix(n, ".tmp-") || strings.HasPrefix(n, ".current-")
		if n == dir || n == previous || n == Current || n == ".lock" || (strings.HasPrefix(n, ".") && !stale) {
			continue
		}
		// With current unchanged the true previous version is unknown, so
		// only staging debris is removed.
		if previous == dir && !stale {
			continue
		}
		if err = os.RemoveAll(filepath.Join(toolDir, n)); err != nil {
			failed = append(failed, err)
		}
	}
	if len(failed) > 0 {
		return fmt.Sprintf("cannot remove old %s versions: %v", name, errors.Join(failed...)), nil
	}
	return "", nil
}

func writeFileSync(p string, data []byte, mode os.FileMode) error {
	f, err := os.OpenFile(p, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	return errors.Join(err, f.Close())
}

// syncDirs flushes the staging directory entries; file contents are synced
// when written or are hardlinks of existing host files.
func syncDirs(root string) error {
	return filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil || !d.IsDir() {
			return err
		}
		return syncDir(p)
	})
}

func syncDir(p string) error {
	f, err := os.Open(p)
	if err != nil {
		return err
	}
	err = f.Sync()
	return errors.Join(err, f.Close())
}
