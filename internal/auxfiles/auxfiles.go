// Package auxfiles delivers auxiliary config files into managed
// sessions (design 02 §8.4): the host snapshots each configured file
// into run/<container>/files/snapshots/<exec-id>/ before docker exec. A
// per-exec manifest names the guest paths; agentbox-exec installs them
// into $HOME.
//
// The host file is authoritative for paths that currently exist on the
// host: in-container edits are overwritten on the next exec. A host
// file that was previously staged and has since disappeared is removed
// from $HOME (the manifest carries a delete). The delivery marker is
// kept until a session confirms the delete ran. A path the host never
// staged, or one dropped from [[session.files]], is left untouched.
package auxfiles

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/KeithCoreDumped/agentbox/internal/atomicfile"
	"github.com/KeithCoreDumped/agentbox/internal/fslock"
	"github.com/KeithCoreDumped/agentbox/internal/paths"
)

// ProtocolVersion is the complete host↔agentbox-exec helper contract.
// Increment only when helper arguments, files or output become incompatible.
// Builds label images with this number; --aux-protocol self-reports it for CI.
const ProtocolVersion = 4

// SnapshotSubdirName is shared by the host stager and image wrapper.
const SnapshotSubdirName = "snapshots"

// ProtocolFlag is the agentbox-exec argument that prints ProtocolVersion.
const ProtocolFlag = "--aux-protocol"

// protocolCacheName is the per-container cache of the image's protocol,
// stored next to container.json and dropped on create/start.
const protocolCacheName = "aux-protocol"

// MaxFileSize bounds one auxiliary file; these are small config files,
// not credentials, so the strict auth.json rules do not apply.
const MaxFileSize = 1 << 20

// Manifest is the versioned per-exec list of guest paths to install or
// remove. agentbox-exec refuses an unknown Version rather than guessing.
type Manifest struct {
	Version int      `json:"version"`
	Install []string `json:"install,omitempty"`
	Remove  []string `json:"remove,omitempty"`
}

// ManifestName is the per-exec manifest file name under the run dir's
// exec/ directory (in-container: GuestExecDir).
func ManifestName(execID string) string {
	return execID + ".files.json"
}

// Action is what Snapshot decided to do with one configured file.
type Action int

const (
	ActionNone Action = iota
	ActionInstall
	ActionRemove
)

// ExpandHome resolves a leading ~ against the user home directory; a
// path without it must already be absolute, since a relative host path
// has no stable meaning across the shim's working directories.
func ExpandHome(path string) (string, error) {
	switch {
	case path == "~" || strings.HasPrefix(path, "~/"):
		h, err := os.UserHomeDir()
		if err != nil || h == "" {
			return "", fmt.Errorf("cannot expand %q: no home directory", path)
		}
		return filepath.Join(h, path[1:]), nil
	case filepath.IsAbs(path):
		return path, nil
	default:
		return "", fmt.Errorf("host path %q must be absolute or ~-relative", path)
	}
}

// ValidGuestPath requires a non-empty, lexically $HOME-relative path
// without ".." escape. Existing parent symlinks are followed by design.
func ValidGuestPath(guest string) bool {
	if guest == "" || filepath.IsAbs(guest) || strings.HasPrefix(guest, "/") {
		return false
	}
	c := filepath.Clean(filepath.FromSlash(guest))
	return c != "." && c != ".." && !strings.HasPrefix(c, ".."+string(filepath.Separator))
}

// Snapshot copies one host file into this exec's snapshot directory.
// A missing host file is a silent skip unless a
// delivery marker exists — that means the host deleted the file, so the
// container copy should go too. The marker stays until the caller
// confirms the delete, so a session that never reached the installer
// retries it. Anything else wrong
// produces a warning and is skipped: auxiliary config must never break
// a session. Symlinks are followed; the target must be a regular file
// within MaxFileSize.
func Snapshot(hostSpec, guest, runDir, execID string) (action Action, marker string, warning string) {
	if !ValidGuestPath(guest) {
		return ActionNone, "", fmt.Sprintf("guest path %q is not a safe $HOME-relative path; skipped", guest)
	}
	host, err := ExpandHome(hostSpec)
	if err != nil {
		return ActionNone, "", err.Error()
	}
	dst := filepath.Join(SnapshotDir(runDir, execID), filepath.FromSlash(guest))
	markerPath, lockPath := markerPaths(runDir, guest)
	fi, err := os.Stat(host)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		unlock, err := fslock.Lock(lockPath)
		if err != nil {
			return ActionNone, "", fmt.Sprintf("cannot check delivery marker for %s: %v", guest, err)
		}
		defer unlock()
		data, err := os.ReadFile(markerPath)
		if err == nil {
			return ActionRemove, string(data), ""
		}
		if errors.Is(err, fs.ErrNotExist) {
			return ActionNone, "", ""
		}
		return ActionNone, "", fmt.Sprintf("cannot read delivery marker for %s: %v", guest, err)
	case err != nil:
		return ActionNone, "", fmt.Sprintf("cannot stat %s: %v", host, err)
	case !fi.Mode().IsRegular():
		return ActionNone, "", fmt.Sprintf("%s is not a regular file; skipped", host)
	case fi.Size() > MaxFileSize:
		return ActionNone, "", fmt.Sprintf("%s is larger than %d bytes; skipped", host, MaxFileSize)
	}
	src, err := os.Open(host)
	if err != nil {
		return ActionNone, "", fmt.Sprintf("cannot read %s: %v", host, err)
	}
	defer src.Close()
	data, err := io.ReadAll(io.LimitReader(src, MaxFileSize+1))
	if err != nil || len(data) > MaxFileSize {
		return ActionNone, "", fmt.Sprintf("cannot read %s", host)
	}
	if err := atomicfile.Write(dst, data, 0o600); err != nil {
		return ActionNone, "", fmt.Sprintf("cannot stage %s: %v", host, err)
	}
	unlock, err := fslock.Lock(lockPath)
	if err != nil {
		return ActionNone, "", fmt.Sprintf("cannot mark delivery of %s: %v", guest, err)
	}
	defer unlock()
	if err := atomicfile.Write(markerPath, []byte(execID), 0o600); err != nil {
		return ActionNone, "", fmt.Sprintf("cannot mark delivery of %s: %v", guest, err)
	}
	return ActionInstall, "", ""
}

// SnapshotDir is the immutable source directory for one exec. The wrapper
// reads only this directory, so concurrent sessions cannot replace its input.
func SnapshotDir(runDir, execID string) string {
	return filepath.Join(runDir, paths.GuestFilesDirName, SnapshotSubdirName, execID)
}

func markerPaths(runDir, guest string) (string, string) {
	key := fmt.Sprintf("%x", sha256.Sum256([]byte(guest)))
	dir := filepath.Join(runDir, paths.GuestFilesDirName, "markers")
	return filepath.Join(dir, key), filepath.Join(dir, key+".lock")
}

// ConfirmRemove clears only the marker observed by this session. A later
// host snapshot can replace it without an older removal erasing that state.
func ConfirmRemove(runDir, guest, observed string) error {
	if !ValidGuestPath(guest) {
		return fmt.Errorf("unsafe guest path %q", guest)
	}
	markerPath, lockPath := markerPaths(runDir, guest)
	unlock, err := fslock.Lock(lockPath)
	if err != nil {
		return err
	}
	defer unlock()
	data, err := os.ReadFile(markerPath)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if string(data) == observed {
		return os.Remove(markerPath)
	}
	return nil
}

// CleanupSnapshot removes one exec's staged input after the wrapper exits.
func CleanupSnapshot(runDir, execID string) {
	_ = os.RemoveAll(SnapshotDir(runDir, execID))
}

// WriteManifest writes the versioned guest lists to
// runDir/exec/<execID>.files.json and returns the host path; the caller
// removes it when the session ends. Empty install+remove is a no-op.
func WriteManifest(runDir, execID string, install, remove []string) (string, error) {
	if len(install) == 0 && len(remove) == 0 {
		return "", nil
	}
	execDir := filepath.Join(runDir, paths.GuestExecDirName)
	if err := os.MkdirAll(execDir, 0o700); err != nil {
		return "", err
	}
	m := Manifest{
		Version: ProtocolVersion,
		Install: sortedCopy(install),
		Remove:  sortedCopy(remove),
	}
	data, err := json.Marshal(m)
	if err != nil {
		return "", err
	}
	dst := filepath.Join(execDir, ManifestName(execID))
	if err := atomicfile.Write(dst, data, 0o600); err != nil {
		return "", err
	}
	return dst, nil
}

func sortedCopy(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	out := append([]string{}, in...)
	sort.Strings(out)
	return out
}

// Install is the in-container half (agentbox-exec): it reads the
// manifest at manifestPath and copies each listed file from srcDir
// (GuestFilesDir) into home, atomically, then removes any deleted
// host files. A missing manifest means nothing was staged. Problems
// are reported through warn and never abort the session.
func Install(manifestPath, srcDir, home string, warn func(string)) {
	data, err := os.ReadFile(manifestPath)
	if errors.Is(err, fs.ErrNotExist) {
		return
	}
	if err != nil {
		warn(fmt.Sprintf("cannot read %s: %v", manifestPath, err))
		return
	}
	var m Manifest
	if err := json.Unmarshal(data, &m); err != nil {
		warn(fmt.Sprintf("cannot parse %s", manifestPath))
		return
	}
	if m.Version != ProtocolVersion {
		warn(fmt.Sprintf("auxiliary file protocol %d is not supported (wrapper %d); files not installed", m.Version, ProtocolVersion))
		return
	}
	if home == "" {
		if h, herr := os.UserHomeDir(); herr == nil {
			home = h
		}
	}
	if home == "" {
		warn("no HOME; auxiliary files not installed")
		return
	}
	for _, guest := range m.Install {
		if !ValidGuestPath(guest) {
			warn(fmt.Sprintf("manifest lists unsafe guest path %q; skipped", guest))
			continue
		}
		src := filepath.Join(srcDir, filepath.FromSlash(guest))
		dst := filepath.Join(home, filepath.FromSlash(guest))
		data, err := os.ReadFile(src)
		if err != nil {
			warn(fmt.Sprintf("cannot read staged %s: %v", guest, err))
			continue
		}
		if err := atomicfile.Write(dst, data, 0o600); err != nil {
			warn(fmt.Sprintf("cannot install %s: %v", guest, err))
		}
	}
	for _, guest := range m.Remove {
		if !ValidGuestPath(guest) {
			warn(fmt.Sprintf("manifest lists unsafe guest path %q; skipped", guest))
			continue
		}
		_ = os.Remove(filepath.Join(home, filepath.FromSlash(guest)))
	}
}

// CachedProtocol returns the image aux-protocol cached under runDir.
func CachedProtocol(runDir string) (int, bool) {
	data, err := os.ReadFile(filepath.Join(runDir, protocolCacheName))
	if err != nil {
		return 0, false
	}
	v, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil {
		return 0, false
	}
	return v, true
}

// StoreProtocol caches v under runDir for later sessions of this
// container. writeRunMetadata drops the file on create/start.
func StoreProtocol(runDir string, v int) {
	_ = os.WriteFile(filepath.Join(runDir, protocolCacheName), []byte(strconv.Itoa(v)), 0o600)
}

// DropCachedProtocol removes the cached protocol so the next session
// re-probes (image create/start).
func DropCachedProtocol(runDir string) {
	_ = os.Remove(filepath.Join(runDir, protocolCacheName))
}
