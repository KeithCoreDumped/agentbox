// Package paths locates Agentbox's host-side state, config, and shim
// directories. The layout is XDG-style on every platform, including
// macOS. See docs/design/host-state-and-logging.md §1.
package paths

import (
	"os"
	"path/filepath"
	"strconv"
)

func home() string {
	h, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return h
}

func xdg(envKey, fallbackUnderHome string) string {
	if v := os.Getenv(envKey); v != "" {
		return v
	}
	return filepath.Join(home(), fallbackUnderHome)
}

// ConfigDir is ~/.config/agentbox ($XDG_CONFIG_HOME/agentbox).
func ConfigDir() string {
	return filepath.Join(xdg("XDG_CONFIG_HOME", ".config"), "agentbox")
}

// WorkspacesConfigDir is ConfigDir()/workspaces, the per-workspace grant
// files (docs/design/grants.md, docs/design/host-state-and-logging.md §1).
func WorkspacesConfigDir() string {
	return filepath.Join(ConfigDir(), "workspaces")
}

// StateDir is ~/.local/state/agentbox ($XDG_STATE_HOME/agentbox).
func StateDir() string {
	return filepath.Join(xdg("XDG_STATE_HOME", filepath.Join(".local", "state")), "agentbox")
}

// ShimDir is the private shim directory ~/.local/lib/agentbox/bin. It is
// deliberately not under a normal PATH-managed location: confining the
// claude/codex links here is a recursion-guard prerequisite
// (docs/design/shim-and-routing.md §1).
func ShimDir() string {
	return filepath.Join(home(), ".local", "lib", "agentbox", "bin")
}

// WorkspacesFile is StateDir()/workspaces.json, the managed-workspace
// registry (docs/design/host-state-and-logging.md §2).
func WorkspacesFile() string {
	return filepath.Join(StateDir(), "workspaces.json")
}

// LocksDir holds provisioning and maintenance locks, StateDir()/locks
// (docs/design/container.md §5).
func LocksDir() string {
	return filepath.Join(StateDir(), "locks")
}

// ProvisionLock is the exclusive flock serializing find/create/start
// for one workspace (docs/design/container.md §5).
func ProvisionLock(workspaceID string) string {
	return filepath.Join(LocksDir(), workspaceID+".lock")
}

// MaintainLock is the shared/exclusive flock covering sessions versus
// upgrade/recreate/rollback.
func MaintainLock(workspaceID string) string {
	return filepath.Join(LocksDir(), workspaceID+".maintain.lock")
}

// EnvStateFile is the per-workspace environment state (active
// generation, applied revision, in-flight operations).
func EnvStateFile(workspaceID string) string {
	return filepath.Join(StateDir(), "environments", workspaceID+".json")
}

// ReleaseManifest is the cached GHCR environment manifest.
func ReleaseManifest() string {
	return filepath.Join(StateDir(), "release", "manifest.json")
}

// In-container layout of the host run dir (docs/design/container.md §3, docs/design/host-state-and-logging.md §1). These
// names are the host↔image contract: agentbox-exec is baked into the
// image and reads GuestExecDir / GuestFilesDir / GuestToolsJSON.
//
// A run dir of layout 2 (container label agentbox.run-layout=2) is never
// mounted itself: RunRWDir is mounted read-write at GuestRunDir and
// RunRODir read-only at GuestRODir, while host-only files (reaper control,
// proxy registrations, caches) stay in the run dir root. Older containers
// mount the whole run dir at GuestRunDir, so the rw and ro content sits in
// the root at the same relative names.
const (
	GuestRunDir       = "/run/agentbox"
	GuestExecDirName  = "exec"
	GuestFilesDirName = "files"
	GuestExecDir      = GuestRunDir + "/" + GuestExecDirName
	GuestFilesDir     = GuestRunDir + "/" + GuestFilesDirName

	RunRWDirName = "rw"
	RunRODirName = "ro"
	// GuestRODir is where RunRODir is mounted; its mount point is the
	// directory RunRODirName inside RunRWDir.
	GuestRODir = GuestRunDir + "/" + RunRODirName

	// ToolsJSONName and ContainerJSONName are files of the read-only part.
	ToolsJSONName     = "tools.json"
	ContainerJSONName = "container.json"
	// GuestToolsJSON is the tool report the in-container uv wrapper reads.
	GuestToolsJSON = GuestRODir + "/" + ToolsJSONName
	// GuestConfigDir holds generated uv.toml, pip.conf and condarc.
	GuestConfigDir = GuestRODir + "/config"
	// GuestToolsBin is the tool layer PATH entry.
	GuestToolsBin = GuestRODir + "/tools/bin"
)

// RunDir is StateDir()/run/<container>, the run directory layout used by
// containers with the legacy layout. Only
// legacy containers (without a run-serial label) still use it.
func RunDir(container string) string {
	return filepath.Join(StateDir(), "run", container)
}

// WorkspaceRunDir is StateDir()/run/<id12>/<serial>, the host run
// directory of one container generation. serial is an internal counter
// recorded in the environment state, so renaming a container never moves
// its bind source. See GuestRunDir for what is mounted.
func WorkspaceRunDir(id12 string, serial int) string {
	return filepath.Join(StateDir(), "run", id12, strconv.Itoa(serial))
}

// WorkspaceRunRoot is StateDir()/run/<id12>, the parent of every run
// directory of one workspace.
func WorkspaceRunRoot(id12 string) string {
	return filepath.Join(StateDir(), "run", id12)
}

// RunRWDir is runDir/rw, mounted at GuestRunDir (layout 2).
func RunRWDir(runDir string) string {
	return filepath.Join(runDir, RunRWDirName)
}

// RunRODir is runDir/ro, mounted read-only at GuestRODir (layout 2).
func RunRODir(runDir string) string {
	return filepath.Join(runDir, RunRODirName)
}

// RunExecDir is guestRW/exec, seen at GuestExecDir. guestRW is the host
// directory mounted at GuestRunDir (container.Info.RunRW).
func RunExecDir(guestRW string) string {
	return filepath.Join(guestRW, GuestExecDirName)
}

// RunFilesDir is guestRW/files, seen at GuestFilesDir.
func RunFilesDir(guestRW string) string {
	return filepath.Join(guestRW, GuestFilesDirName)
}

// LogFile is StateDir()/logs/agentbox.jsonl (docs/design/host-state-and-logging.md §4).
func LogFile() string {
	return filepath.Join(StateDir(), "logs", "agentbox.jsonl")
}

// CanonicalDir resolves a directory path to its canonical spelling —
// symlinks evaluated via the filesystem, then made absolute and clean —
// so PATH entries can be compared without symlinked aliases slipping
// through (docs/design/shim-and-routing.md §3).
func CanonicalDir(dir string) string {
	if r, err := filepath.EvalSymlinks(dir); err == nil {
		dir = r
	}
	if a, err := filepath.Abs(dir); err == nil {
		dir = a
	}
	return filepath.Clean(dir)
}

func ProxyDir() string  { return filepath.Join(StateDir(), "proxy") }
func ProxyLock() string { return filepath.Join(LocksDir(), "proxy.lock") }

// ToolsDir is the persistent data root shared read-only with containers.
func ToolsDir() string {
	return filepath.Join(xdg("XDG_DATA_HOME", ".local/share"), "agentbox", "tools")
}

// EmptyDir supplies read-only empty mounts over CLI updater destinations.
func EmptyDir() string { return filepath.Join(StateDir(), "empty") }

// CacheDir holds disposable host caches, separate from persistent state.
func CacheDir() string        { return filepath.Join(xdg("XDG_CACHE_HOME", ".cache"), "agentbox") }
func UVCacheDir() string      { return filepath.Join(CacheDir(), "uv") }
func UVCacheMountDir() string { return filepath.Join(UVCacheDir(), "mnt") }
