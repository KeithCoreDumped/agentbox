// The per-container reaper (docs/design/session-execution.md §4): a detached host process that
// watches <run dir>/exec/ and kills in-container sessions whose
// shim died without cleaning them up.
//
// It is the guaranteed fallback behind the shim's reverse-kill fast
// path: a SIGKILLed shim cannot run its own cleanup, but the kernel
// releases its exec flock on death, which is exactly what the reaper
// blocks on. One reaper per container, singleton-guarded by
// <run dir>/reaper.lock; it shares the container's lifecycle —
// no launchd plist, no global daemon.
package container

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/KeithCoreDumped/agentbox/internal/auxfiles"
	"github.com/KeithCoreDumped/agentbox/internal/buildid"
	"github.com/KeithCoreDumped/agentbox/internal/paths"
	"github.com/KeithCoreDumped/agentbox/internal/platform"
	"github.com/KeithCoreDumped/agentbox/internal/proxy"
	"github.com/KeithCoreDumped/agentbox/internal/rundir"
)

// GuestExecBin is the in-container wrapper baked into the managed image
// (image/Dockerfile). session.Exec prepends it to the CLI argv; KillExec
// invokes its --kill mode. Always by absolute path — a shim must never
// be hit in-container (docs/design/shim-and-routing.md §4).
const GuestExecBin = "/usr/local/bin/agentbox-exec"

var (
	// reaperPollInterval is how often the reaper rescans the exec dir and
	// re-checks the container state. A var so tests can shorten it.
	reaperPollInterval = 2 * time.Second
	// reaperIdleTimeout lets the reaper exit once the exec dir has stayed
	// empty; the next provisioning call respawns it (docs/design/session-execution.md §4).
	reaperIdleTimeout = 5 * time.Minute
	// killExecTimeout bounds one `docker exec ... --kill` call — it must
	// outlast the wrapper's in-container TERM grace (5 s) plus docker
	// round-trips, but a wedged daemon must not stall the caller forever.
	killExecTimeout = 15 * time.Second
)

// reaperLockFD is the fd number under which a spawned reaper receives
// the already-held reaper.lock: ExtraFiles[0] always lands on fd 3.
// Handing the lock down the double-fork keeps it held continuously from
// the LOCK_NB probe to the running reaper — there is no window in which
// a concurrent ensureReaper could observe it free and spawn a duplicate.
const reaperLockFD = 3

// reaperLockFDEnv marks the inherited fd for the spawn chain.
const reaperLockFDEnv = "AGENTBOX_REAPER_LOCK_FD"

const reaperLockName = "reaper.lock"

// openHostDir opens a handle on the run directory root for host-only files
// such as reaper.lock. In layout 2 the root is not mounted; an older
// container sees the whole root, so the handle keeps a link it planted
// there from being followed.
func openHostDir(c Info) (*rundir.Dir, error) {
	if err := os.MkdirAll(c.RunDir(), 0o700); err != nil {
		return nil, err
	}
	return rundir.Open(c.RunDir())
}

// tryReaperLock probes reaper.lock in the run directory root.
func tryReaperLock(c Info) (*os.File, bool, error) {
	d, err := openHostDir(c)
	if err != nil {
		return nil, false, err
	}
	defer d.Close()
	return d.TryLock(reaperLockName)
}

// reaperTarget resolves the container a reaper watches. The reaper is
// keyed by container ID: replacement renames containers, and the run
// directory comes from the container's labels.
func reaperTarget(containerID string) (Info, error) {
	c, err := inspectByNameOrID(containerID)
	if err != nil {
		return Info{}, err
	}
	if c == nil {
		return Info{}, fmt.Errorf("container not found: %s", displayNameOrID(containerID))
	}
	return *c, nil
}

// spawnReaper launches the detached reaper, handing it the held
// reaper.lock fd. A var so tests can stub out process spawning —
// os.Executable under `go test` is the test binary.
var spawnReaper = func(containerID string, lockFile *os.File) error {
	self, err := os.Executable()
	if err != nil {
		return err
	}
	// Under `go test` the executable is the test binary; exec'ing it as
	// __reaper-spawn would rerun the suite. Tests that need to observe
	// the spawn stub this var instead.
	if strings.HasSuffix(filepath.Base(self), ".test") {
		return nil
	}
	// __reaper-spawn is the first fork: it runs setsid-detached and
	// immediately re-execs __reaper, so the real reaper's parent is
	// init/launchd — never the shim — keeping it out of the shim's
	// process group and out of any descendant snapshot (docs/design/session-execution.md §4).
	cmd := exec.Command(self, "__reaper-spawn", containerID)
	cmd.SysProcAttr = platform.DetachAttr()
	cmd.ExtraFiles = []*os.File{lockFile}
	cmd.Env = append(os.Environ(), reaperLockFDEnv+"="+strconv.Itoa(reaperLockFD))
	if err := cmd.Start(); err != nil {
		return err
	}
	return cmd.Process.Release()
}

// ensureReaper spawns the container's reaper when none is running,
// detected by a LOCK_NB probe on reaper.lock (docs/design/session-execution.md §4). The probe
// fd is passed to the spawned chain rather than released first, so the
// lock is never free between "no reaper found" and "reaper running".
func ensureReaper(c Info) error {
	f, acquired, err := tryReaperLock(c)
	if err != nil {
		return err
	}
	if !acquired {
		return nil // a live reaper holds the lock
	}
	defer f.Close() // after Start, the child holds the lock on its own fd
	id := c.ID
	if id == "" {
		id = c.Name
	}
	return spawnReaper(id, f)
}

// startReaper is Ensure's post-provisioning hook. It first replaces a
// reaper running an earlier build when no session would be cut. Best-
// effort: a spawn failure degrades orphan cleanup but must not fail the
// session, so it is reported on progress only.
func startReaper(c Info, progress io.Writer) {
	refreshReaper(c, progress)
	if err := ensureReaper(c); err != nil {
		fmt.Fprintf(progress, "agentbox: warning: cannot start reaper: %v\n", err)
	}
}

// ReaperSpawn implements `agentbox __reaper-spawn <container>`: the
// intermediate process of the double-fork. It forwards the inherited
// reaper.lock fd, re-execs __reaper, and exits — reparenting the real
// reaper to init/launchd while the lock stays held end to end.
func ReaperSpawn(containerID string) int {
	self, err := os.Executable()
	if err != nil {
		return 1
	}
	var lockFile *os.File
	cmd := exec.Command(self, "__reaper", containerID)
	if f := inheritedReaperLock(); f != nil {
		lockFile = f
		cmd.ExtraFiles = []*os.File{f}
	}
	if err := cmd.Start(); err != nil {
		return 1
	}
	runtime.KeepAlive(lockFile)
	return 0 // exits immediately; the child is reparented
}

// inheritedReaperLock returns the reaper.lock fd handed down by the
// spawn chain, or nil when this process was not spawned as a reaper.
// The lock on it is already held — inheriting the fd inherits the lock
// (same open file description).
func inheritedReaperLock() *os.File {
	if os.Getenv(reaperLockFDEnv) != strconv.Itoa(reaperLockFD) {
		return nil
	}
	f := os.NewFile(reaperLockFD, "reaper.lock")
	if f == nil {
		return nil
	}
	if _, err := f.Stat(); err != nil {
		return nil
	}
	return f
}

// RunReaper implements `agentbox __reaper <container>` (docs/design/session-execution.md §4):
// hold reaper.lock (the singleton guarantee), then poll the exec dir.
// Every <exec-id>.lock gets a goroutine blocked on its flock, which
// returns the moment the holding shim dies — no busy-waiting. The reaper
// exits when the container stops/is removed or the exec dir stays idle.
//
// A reaper that cannot take the lock exits rather than standing by: the
// fd handoff in the spawn path already guarantees exactly one reaper, so
// a contested lock here means a manually invoked duplicate.
func RunReaper(containerID string) int {
	target, err := reaperTarget(containerID)
	if err != nil {
		return 1
	}
	runDir := target.RunDir()
	lockFile := inheritedReaperLock()
	if lockFile == nil {
		f, acquired, err := tryReaperLock(target)
		if err != nil {
			return 1
		}
		if !acquired {
			return 0 // another reaper is running
		}
		lockFile = f
	}
	defer lockFile.Close()

	forwarder, err := newForwardService(target)
	if err != nil {
		return 1
	}
	defer forwarder.close()
	started := buildid.Running()
	// exec/ is container-writable: it is reached only through a handle
	// confined to RunRW, and an exec/ that is not a real directory is
	// skipped rather than followed.
	rw, err := rundir.Open(target.RunRW())
	if err != nil {
		return 1
	}
	defer rw.Close()
	var mu sync.Mutex
	tracked := map[string]bool{}
	idleSince := time.Now()

	for {
		// A stopped/removed container (or an unreachable daemon) ends
		// the reaper; the next provisioning call respawns it.
		live, err := inspectByNameOrID(containerID)
		if err != nil {
			return 0
		} // daemon failure is not proof of container deletion
		if live == nil || !live.Running() {
			_ = os.Remove(forwardPath(runDir))
			return 0
		}
		forwarder.maintain()
		empty := true
		if entries, err := rw.ReadDir(paths.GuestExecDirName); err == nil {
			for _, e := range entries {
				sweepDetached(rw, e)
				id, ok := strings.CutSuffix(e.Name(), ".lock")
				if !ok || id == "" {
					continue
				}
				empty = false
				mu.Lock()
				if !tracked[id] {
					tracked[id] = true
					go func(id string) {
						reapExec(containerID, rw, id)
						mu.Lock()
						delete(tracked, id)
						mu.Unlock()
					}(id)
				}
				mu.Unlock()
			}
		}
		if empty && !forwarder.active() {
			if time.Since(idleSince) > reaperIdleTimeout {
				return 0
			}
		} else {
			idleSince = time.Now()
		}
		// An install replaced the binary: once nothing would be cut,
		// hand the held lock to a reaper running the new file.
		if empty && forwarder.bridgeStreams() == 0 && reaperSuperseded(started) {
			forwarder.close()
			_ = spawnReaper(containerID, lockFile)
			return 0
		}
		select {
		case <-forwarder.quitChan():
			return 0
		case <-time.After(reaperPollInterval):
		}
	}
}

// reaperSuperseded reports a different executable at this reaper's path
// than the one it started from. A var so tests can force it.
var reaperSuperseded = func(started string) bool {
	now := buildid.OnDisk()
	return started != "" && now != "" && now != started
}

// reapExec blocks on one session's flock; acquiring it means the holding
// shim is dead (any exit, SIGKILL included). The session may still be
// initializing — the wrapper publishes its pid file after spawn — so the
// kill always goes through --kill, which waits out the publish window
// in-container rather than concluding "no pid file" means "ended". Both
// files are cleaned up afterwards (docs/design/session-execution.md §4).
//
// Every access goes through rw, confined to the container-writable run
// directory; a lock entry that is not a regular file is skipped.
func reapExec(containerID string, rw *rundir.Dir, execID string) {
	dir := paths.GuestExecDirName + "/"
	lockPath := dir + execID + ".lock"
	if fi, err := rw.Lstat(lockPath); err != nil || !fi.Mode().IsRegular() {
		return
	}
	lock, err := rw.Lock(lockPath)
	if err != nil {
		return
	}
	// Read manifest before removing <execID>.* so we know if ephemeral
	// credentials need residual cleanup after the session is killed.
	manifest, _ := auxfiles.ReadManifest(rw, execID)

	// Proxy grants are keyed by the container name at session time.
	if c, err := reaperTarget(containerID); err == nil {
		proxy.NewStore(paths.ProxyDir()).Revoke(c.Name, execID)
	}
	_ = KillExec(containerID, execID)
	_ = rundir.Unlock(lock)
	_ = rw.Remove(lockPath)
	_ = rw.Remove(dir + execID + ".pid")
	// Any other per-exec file (settings projection, file manifest, …)
	// is named <execID>.* so a rename of one producer cannot leave the
	// reaper silently skipping it (docs/design/agent-config.md §6; docs/design/agent-config.md §3, docs/design/session-execution.md §4). Remove
	// deletes a planted link itself, never its target.
	if entries, err := rw.ReadDir(paths.GuestExecDirName); err == nil {
		for _, e := range entries {
			// The detached-process report outlives the session so
			// `agentbox remote disconnect` can read it; sweepDetached
			// removes it later.
			if strings.HasPrefix(e.Name(), execID+".") && e.Name() != execID+detachedSuffix {
				_ = rw.Remove(dir + e.Name())
			}
		}
	}
	auxfiles.CleanupSnapshot(rw, execID)
	if len(manifest.CleanupPaths) > 0 && manifest.CleanupCLI != "" {
		_ = CleanupResidualExec(containerID, manifest.CleanupCLI, manifest.CleanupPaths)
	}
}

// CleanupResidualExec asks the in-container agentbox-exec wrapper to remove
// ephemeral guestPaths under $HOME if no live session of cli remains.
// Best-effort, bounded by killExecTimeout.
func CleanupResidualExec(nameOrID, cli string, guestPaths []string) error {
	if cli == "" || len(guestPaths) == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), killExecTimeout)
	defer cancel()
	args := make([]string, 0, 5+len(guestPaths))
	args = append(args, "exec", nameOrID, GuestExecBin, "--cleanup-residual", cli)
	args = append(args, guestPaths...)
	var stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, dockerBin, args...)
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return dockerError(err, stderr.String())
	}
	return nil
}

// KillExec asks the in-container agentbox-exec wrapper to terminate the
// process group recorded for execID (docs/design/session-execution.md §4). Used by the shim's
// reverse-kill fast path and by the reaper. Bounded by killExecTimeout:
// the caller is often on a dying shim's exit path.
func KillExec(nameOrID, execID string) error {
	ctx, cancel := context.WithTimeout(context.Background(), killExecTimeout)
	defer cancel()
	var stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, dockerBin, "exec", nameOrID, GuestExecBin, "--kill", execID)
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return dockerError(err, stderr.String())
	}
	return nil
}

// detachedSuffix names the workspace executor's report of processes a disconnected
// bridge session left running: exec/<exec-id>.detached.
const detachedSuffix = ".detached"

// detachedTTL is how long a report stays after its session ended.
var detachedTTL = time.Minute

// sweepDetached removes a detached-process report once its session's
// lock is gone and the report is older than detachedTTL.
func sweepDetached(rw *rundir.Dir, e os.DirEntry) {
	id, ok := strings.CutSuffix(e.Name(), detachedSuffix)
	if !ok || id == "" {
		return
	}
	dir := paths.GuestExecDirName + "/"
	if _, err := rw.Lstat(dir + id + ".lock"); err == nil {
		return
	}
	if fi, err := e.Info(); err == nil && time.Since(fi.ModTime()) > detachedTTL {
		_ = rw.Remove(dir + e.Name())
	}
}
