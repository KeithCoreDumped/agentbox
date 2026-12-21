// Package auxfiles delivers auxiliary config files into managed
// sessions (docs/design/agent-config.md §3): the host snapshots each configured file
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
	"syscall"

	"github.com/KeithCoreDumped/agentbox/internal/atomicfile"
	"github.com/KeithCoreDumped/agentbox/internal/hostinput"
	"github.com/KeithCoreDumped/agentbox/internal/paths"
	"github.com/KeithCoreDumped/agentbox/internal/rundir"
)

// ProtocolVersion is the complete host↔agentbox-exec helper contract.
// Increment only when helper arguments, files or output become incompatible.
// Builds label images with this number; --aux-protocol self-reports it for CI.
const ProtocolVersion = 10

// ManifestVersion is unchanged by helper commands that do not alter the
// per-session manifest format.
const ManifestVersion = 7

// CleanupProtocol first supports --cleanup-residual.
const CleanupProtocol = 6

// TunnelProtocol is the first helper protocol whose --tunnel uses the 2 MiB
// stream window, so host loopback proxies can be forwarded into the
// container. Protocol 7/8 helpers also serve --tunnel but would reject a
// 2 MiB burst as window overflow, so they must not be used for forwarding
// (docs/plans/261216-ssh-bridge.md §4).
const TunnelProtocol = 9

// BridgeProtocol is the first helper protocol whose tunnel serves ssh
// bridge streams and writes the managed ssh config: what the container
// the agent connects from needs. Unchanged by RemoteProtocol, since
// --ssh-bridge and the tunnel side did not change.
const BridgeProtocol = 9

// RemoteProtocol is the first helper protocol with the entries a host
// ssh-proxy runs in a workspace it serves (--sshd-session, --sshd-hangup,
// --sshd-signal, --sftp-server; the in-container --sshd-stdio server is
// gone): what the workspace an agent connects to needs
// (docs/plans/261221-remote.md §3.1).
const RemoteProtocol = 10

// MinRunnableProtocol is the oldest helper protocol that may still run
// sessions while an upgrade is pending. Protocol 6-8 helpers lack only a
// compatible --tunnel: they keep the old behavior (loopback proxy variables
// are dropped with an upgrade hint), so blocking them would gain nothing.
const MinRunnableProtocol = 6

// SnapshotSubdirName is shared by the host stager and image wrapper.
const SnapshotSubdirName = "snapshots"

// ProtocolFlag is the agentbox-exec argument that prints ProtocolVersion.
const ProtocolFlag = "--aux-protocol"

// protocolCacheName is the per-container cache of the image's protocol,
// stored in the host-only run directory root and dropped on create/start.
const protocolCacheName = "aux-protocol"

// MaxFileSize bounds one auxiliary file; these are small config files,
// not credentials, so the strict auth.json rules do not apply.
const MaxFileSize = 1 << 20

// RequiredFile names one exec-scoped file under GuestExecDir that
// agentbox-exec must install into $HOME before starting the CLI.
// Unlike Install, any failure aborts the session before the CLI runs.
type RequiredFile struct {
	Source string `json:"source"` // single filename under GuestExecDir (e.g. "<execID>.agy-oauth-token")
	Guest  string `json:"guest"`  // $HOME-relative destination path
}

// CleanupSpec describes ephemeral $HOME files of one CLI. agentbox-exec
// removes PreStart before starting the CLI and Paths after it exits, each
// only when no other live session of CLI remains in the container.
type CleanupSpec struct {
	CLI   string
	Paths []string
	// PreStart are the Paths this manifest does not install as Required:
	// residue from an earlier session that this session must not see
	// (for example an OAuth token left behind when agy runs in API key mode).
	PreStart []string
}

// Manifest is the versioned per-exec list of guest paths to install or
// remove. agentbox-exec refuses an unknown Version rather than guessing.
type Manifest struct {
	Version      int            `json:"version"`
	Install      []string       `json:"install,omitempty"`
	Remove       []string       `json:"remove,omitempty"`
	Required     []RequiredFile `json:"required,omitempty"`
	CleanupCLI   string         `json:"cleanupCli,omitempty"`
	CleanupPaths []string       `json:"cleanupPaths,omitempty"`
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

// ValidExecFileName requires a single clean filename under GuestExecDir
// without path separators or dot-directory traversal.
func ValidExecFileName(name string) bool {
	if name == "" || name == "." || name == ".." {
		return false
	}
	if strings.ContainsAny(name, `/\`) {
		return false
	}
	return filepath.Base(name) == name && filepath.Clean(name) == name
}

// Snapshot copies one host file into this exec's snapshot directory.
// A missing host file is a silent skip unless a
// delivery marker exists — that means the host deleted the file, so the
// container copy should go too. The marker stays until the caller
// confirms the delete, so a session that never reached the installer
// retries it. Anything else wrong
// produces a warning and is skipped: auxiliary config must never break
// a session. Host symlinks are followed; the target must be a regular file
// within MaxFileSize. rw is the container-writable run directory: staged
// copies and markers are written only through it.
func Snapshot(hostSpec, guest string, rw *rundir.Dir, execID string, input ...*hostinput.Reader) (action Action, marker string, warning string) {
	if !ValidGuestPath(guest) {
		return ActionNone, "", fmt.Sprintf("guest path %q is not a safe $HOME-relative path; skipped", guest)
	}
	host, err := ExpandHome(hostSpec)
	if err != nil {
		return ActionNone, "", err.Error()
	}
	markerPath, lockPath := markerPaths(guest)
	data, err := hostinput.ReadFile(hostinput.First(input), host, MaxFileSize)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		lock, err := rw.Lock(lockPath)
		if err != nil {
			return ActionNone, "", fmt.Sprintf("cannot check delivery marker for %s: %v", guest, err)
		}
		defer rundir.Unlock(lock)
		data, err := rw.ReadFile(markerPath, 0)
		if err == nil {
			return ActionRemove, string(data), ""
		}
		if errors.Is(err, fs.ErrNotExist) {
			return ActionNone, "", ""
		}
		return ActionNone, "", fmt.Sprintf("cannot read delivery marker for %s: %v", guest, err)
	case err != nil:
		return ActionNone, "", fmt.Sprintf("cannot read %s: %v", host, err)
	}
	if warn := stage(data, guest, rw, execID); warn != "" {
		return ActionNone, "", fmt.Sprintf("cannot stage %s: %s", host, warn)
	}
	return ActionInstall, "", ""
}

// SnapshotData stages data, produced on the host, as guest for this exec
// exactly like Snapshot stages a host file.
func SnapshotData(data []byte, guest string, rw *rundir.Dir, execID string) (Action, string) {
	if !ValidGuestPath(guest) {
		return ActionNone, fmt.Sprintf("guest path %q is not a safe $HOME-relative path; skipped", guest)
	}
	if len(data) > MaxFileSize {
		return ActionNone, fmt.Sprintf("%s is larger than %d bytes; skipped", guest, MaxFileSize)
	}
	if warn := stage(data, guest, rw, execID); warn != "" {
		return ActionNone, "cannot stage " + guest + ": " + warn
	}
	return ActionInstall, ""
}

func stage(data []byte, guest string, rw *rundir.Dir, execID string) string {
	if err := rw.WriteFile(SnapshotDir(execID)+"/"+filepath.ToSlash(guest), data, 0o600); err != nil {
		return err.Error()
	}
	markerPath, lockPath := markerPaths(guest)
	lock, err := rw.Lock(lockPath)
	if err != nil {
		return "cannot mark delivery: " + err.Error()
	}
	defer rundir.Unlock(lock)
	if err := rw.WriteFile(markerPath, []byte(execID), 0o600); err != nil {
		return "cannot mark delivery: " + err.Error()
	}
	return ""
}

// SnapshotDir is the immutable source directory for one exec, relative to
// the container-writable run directory. The wrapper reads only this
// directory, so concurrent sessions cannot replace its input.
func SnapshotDir(execID string) string {
	return paths.GuestFilesDirName + "/" + SnapshotSubdirName + "/" + execID
}

func markerPaths(guest string) (string, string) {
	key := fmt.Sprintf("%x", sha256.Sum256([]byte(guest)))
	dir := paths.GuestFilesDirName + "/markers/"
	return dir + key, dir + key + ".lock"
}

// ConfirmRemove clears only the marker observed by this session. A later
// host snapshot can replace it without an older removal erasing that state.
func ConfirmRemove(rw *rundir.Dir, guest, observed string) error {
	if !ValidGuestPath(guest) {
		return fmt.Errorf("unsafe guest path %q", guest)
	}
	markerPath, lockPath := markerPaths(guest)
	lock, err := rw.Lock(lockPath)
	if err != nil {
		return err
	}
	defer rundir.Unlock(lock)
	data, err := rw.ReadFile(markerPath, 0)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if string(data) == observed {
		return rw.Remove(markerPath)
	}
	return nil
}

// CleanupSnapshot removes one exec's staged input after the wrapper exits.
// It never follows a link the container planted.
func CleanupSnapshot(rw *rundir.Dir, execID string) {
	_ = rw.RemoveAll(SnapshotDir(execID))
}

// ManifestRel is the manifest of execID relative to the run directory.
func ManifestRel(execID string) string {
	return paths.GuestExecDirName + "/" + ManifestName(execID)
}

// WriteManifest writes the versioned guest lists to exec/<execID>.files.json
// of rw and returns its rw-relative name; the caller removes it when the
// session ends. Empty install+remove is a no-op.
func WriteManifest(rw *rundir.Dir, execID string, install, remove []string) (string, error) {
	return WriteManifestSpec(rw, execID, Manifest{
		Install: install,
		Remove:  remove,
	})
}

// WriteManifestSpec writes a full per-exec Manifest to
// exec/<execID>.files.json of rw and returns its rw-relative name. It is a
// no-op when Install, Remove, Required, and CleanupPaths are all empty.
func WriteManifestSpec(rw *rundir.Dir, execID string, spec Manifest) (string, error) {
	if len(spec.Install) == 0 && len(spec.Remove) == 0 && len(spec.Required) == 0 && len(spec.CleanupPaths) == 0 {
		return "", nil
	}
	m := Manifest{
		Version:      ManifestVersion,
		Install:      sortedCopy(spec.Install),
		Remove:       sortedCopy(spec.Remove),
		Required:     append([]RequiredFile(nil), spec.Required...),
		CleanupCLI:   spec.CleanupCLI,
		CleanupPaths: sortedCopy(spec.CleanupPaths),
	}
	data, err := json.Marshal(m)
	if err != nil {
		return "", err
	}
	rel := ManifestRel(execID)
	if err := rw.WriteFile(rel, data, 0o600); err != nil {
		return "", err
	}
	return rel, nil
}

// ReadManifest reads and decodes the manifest of execID in rw.
func ReadManifest(rw *rundir.Dir, execID string) (Manifest, error) {
	rel := ManifestRel(execID)
	data, err := rw.ReadFile(rel, MaxFileSize)
	if err != nil {
		return Manifest{}, err
	}
	var m Manifest
	if err := json.Unmarshal(data, &m); err != nil {
		return Manifest{}, fmt.Errorf("cannot parse %s: %w", rel, err)
	}
	return m, nil
}

func sortedCopy(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	out := append([]string{}, in...)
	sort.Strings(out)
	return out
}

// isGroupAlive reports whether any process in pgid still exists.
// A var so tests can stub process-group liveness without spawning processes.
var isGroupAlive = func(pgid int) bool {
	err := syscall.Kill(-pgid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

// Install is the in-container half (agentbox-exec): it reads the
// manifest at manifestPath, installs Required files from execDir into
// home (failing fast on any error), then copies each Install file from
// srcDir (GuestFilesDir) into home and removes Remove files (best-effort).
// A missing manifest means nothing was staged.
func Install(manifestPath, execDir, srcDir, home string, warn func(string)) (CleanupSpec, error) {
	data, err := os.ReadFile(manifestPath)
	if errors.Is(err, fs.ErrNotExist) {
		return CleanupSpec{}, nil
	}
	if err != nil {
		warn(fmt.Sprintf("cannot read %s: %v", manifestPath, err))
		return CleanupSpec{}, nil
	}
	var m Manifest
	if err := json.Unmarshal(data, &m); err != nil {
		warn(fmt.Sprintf("cannot parse %s", manifestPath))
		return CleanupSpec{}, nil
	}
	if m.Version != ManifestVersion {
		warn(fmt.Sprintf("auxiliary file protocol %d is not supported (wrapper %d); files not installed", m.Version, ProtocolVersion))
		return CleanupSpec{}, nil
	}
	if home == "" {
		if h, herr := os.UserHomeDir(); herr == nil {
			home = h
		}
	}
	if home == "" {
		if len(m.Required) > 0 {
			return CleanupSpec{}, errors.New("no HOME; required files cannot be installed")
		}
		warn("no HOME; auxiliary files not installed")
		return CleanupSpec{}, nil
	}
	for _, req := range m.Required {
		if !ValidExecFileName(req.Source) {
			return CleanupSpec{}, fmt.Errorf("required file has unsafe source name %q", req.Source)
		}
		if !ValidGuestPath(req.Guest) {
			return CleanupSpec{}, fmt.Errorf("required file has unsafe guest path %q", req.Guest)
		}
		src := filepath.Join(execDir, req.Source)
		f, err := os.Open(src)
		if err != nil {
			return CleanupSpec{}, fmt.Errorf("cannot open required file %s for %s: %w", req.Source, req.Guest, err)
		}
		reqData, err := io.ReadAll(io.LimitReader(f, MaxFileSize+1))
		_ = f.Close()
		if err != nil {
			return CleanupSpec{}, fmt.Errorf("cannot read required file %s for %s: %w", req.Source, req.Guest, err)
		}
		if len(reqData) > MaxFileSize {
			return CleanupSpec{}, fmt.Errorf("required file %s for %s exceeds %d bytes", req.Source, req.Guest, MaxFileSize)
		}
		dst := filepath.Join(home, filepath.FromSlash(req.Guest))
		if err := atomicfile.Write(dst, reqData, 0o600); err != nil {
			return CleanupSpec{}, fmt.Errorf("cannot install required file %s: %w", req.Guest, err)
		}
	}
	for _, guest := range m.Install {
		if !ValidGuestPath(guest) {
			warn(fmt.Sprintf("manifest lists unsafe guest path %q; skipped", guest))
			continue
		}
		src := filepath.Join(srcDir, filepath.FromSlash(guest))
		dst := filepath.Join(home, filepath.FromSlash(guest))
		fileData, err := os.ReadFile(src)
		if err != nil {
			warn(fmt.Sprintf("cannot read staged %s: %v", guest, err))
			continue
		}
		if err := atomicfile.Write(dst, fileData, 0o600); err != nil {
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
	return cleanupSpec(m), nil
}

func cleanupSpec(m Manifest) CleanupSpec {
	installed := make(map[string]bool, len(m.Required))
	for _, req := range m.Required {
		installed[req.Guest] = true
	}
	spec := CleanupSpec{CLI: m.CleanupCLI, Paths: m.CleanupPaths}
	for _, p := range m.CleanupPaths {
		if !installed[p] {
			spec.PreStart = append(spec.PreStart, p)
		}
	}
	return spec
}

// CleanupResidual removes guest-relative paths under home if no other live
// session for cli exists in pidDir. Best-effort: invalid paths and removal
// errors are ignored.
func CleanupResidual(pidDir, currentExecID, cli, home string, guestPaths []string) {
	if len(guestPaths) == 0 {
		return
	}
	if home == "" {
		if h, err := os.UserHomeDir(); err == nil {
			home = h
		}
	}
	if home == "" {
		return
	}
	if hasLiveSiblingSession(pidDir, currentExecID, cli) {
		return
	}
	for _, p := range guestPaths {
		if !ValidGuestPath(p) {
			continue
		}
		_ = os.Remove(filepath.Join(home, filepath.FromSlash(p)))
	}
}

func hasLiveSiblingSession(pidDir, currentExecID, cli string) bool {
	if pidDir == "" {
		return false
	}
	entries, err := os.ReadDir(pidDir)
	if err != nil {
		return false
	}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		otherID, ok := strings.CutSuffix(e.Name(), ".pid")
		if !ok || otherID == "" {
			continue
		}
		if currentExecID != "" && otherID == currentExecID {
			continue
		}
		if cli != "" {
			lockData, err := os.ReadFile(filepath.Join(pidDir, otherID+".lock"))
			if err != nil {
				// LockExecAs creates <execID>.lock with cli+"\n" before docker exec
				// starts and removes it on exit. A missing lock means the shim has
				// already exited and this .pid is a stale orphan.
				continue
			}
			if strings.TrimSpace(string(lockData)) != cli {
				continue
			}
		}
		pidData, err := os.ReadFile(filepath.Join(pidDir, e.Name()))
		if err != nil {
			continue
		}
		raw := strings.TrimSpace(string(pidData))
		if raw == "" {
			// Empty .pid with matching .lock means the sibling wrapper is between
			// createPIDFile and Start (initializing live session).
			return true
		}
		pid, err := strconv.Atoi(raw)
		if err != nil || pid <= 1 {
			continue
		}
		if isGroupAlive(pid) {
			return true
		}
	}
	return false
}

// CachedProtocol returns the image aux-protocol cached under runDir. The
// root of an older run directory is container-writable, so the cache is
// read without following links or blocking on a FIFO.
func CachedProtocol(runDir string) (int, bool) {
	data, err := rundir.ReadRegularFile(runDir, protocolCacheName, 64)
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
	d, err := rundir.Open(runDir)
	if err != nil {
		return
	}
	defer d.Close()
	_ = d.WriteFile(protocolCacheName, []byte(strconv.Itoa(v)), 0o600)
}

// DropCachedProtocol removes the cached protocol so the next session
// re-probes (image create/start).
func DropCachedProtocol(runDir string) {
	_ = os.Remove(filepath.Join(runDir, protocolCacheName))
}
