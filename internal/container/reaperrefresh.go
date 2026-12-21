// Replacing a reaper that runs an earlier agentbox build. The reaper is a
// long-lived host process: an install replaces the file on disk, but a
// reaper kept alive by sessions, proxy registrations or [[remote]] entries
// goes on running the old code. It is replaced only while the container
// has no exec session and no bridge stream, because stopping it drops the
// tunnel and with it proxied connections and bridge streams in flight.
package container

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/KeithCoreDumped/agentbox/internal/buildid"
	"github.com/KeithCoreDumped/agentbox/internal/fslock"
	"github.com/KeithCoreDumped/agentbox/internal/paths"
)

// ErrReaperBusy marks an outdated reaper left running because the
// container has exec sessions or bridge streams.
var ErrReaperBusy = errors.New("the container's reaper runs an earlier agentbox build")

var (
	// currentBuild identifies this executable; tests replace it.
	currentBuild = buildid.Running
	// stopLegacyReaper signals a reaper that predates OpShutdown; tests
	// replace it.
	stopLegacyReaper = signalLegacyReaper
	// reaperStopTimeout bounds the wait for a stopped reaper's lock. A
	// reaper rebuilding its tunnel sees the shutdown only afterwards
	// (one listener rebuild waits up to 10 s); giving up earlier would
	// let the session find the lock held and start without a reaper.
	reaperStopTimeout = 15 * time.Second
)

// replaceOutdatedReaper stops c's reaper when it runs another build and
// nothing would be cut, so the caller's ensureReaper starts this
// executable. It reports whether it stopped one; ErrReaperBusy means it
// left an outdated reaper running. Callers hold c's provisioning lock,
// so no session starts meanwhile.
func replaceOutdatedReaper(c Info) (bool, error) {
	if !c.SplitRun() || !c.Running() || !reaperRunning(c) {
		return false, nil // no control socket, or nothing to replace
	}
	deadline := time.Now().Add(2 * time.Second)
	r, err := reaperControl(c, ControlRequest{Op: OpPing}, deadline)
	legacy := false
	switch {
	case err == nil:
		if r.Build == currentBuild() {
			return false, nil
		}
	case errors.Is(err, ErrReaperTooOld):
		// Before OpPing. A reaper that knows ssh-sessions reports its
		// streams; one that predates the bridge has none.
		legacy = true
		if s, serr := reaperControl(c, ControlRequest{Op: OpSSHSessions}, deadline); serr == nil {
			r.Streams = len(s.Sessions)
		}
	case errors.Is(err, ErrReaperUnavailable):
		return false, nil // exited meanwhile
	default:
		return false, err
	}
	if r.Streams > 0 {
		return false, ErrReaperBusy
	}
	held, _, err := execLocks(c, false)
	if err != nil {
		return false, err
	}
	if len(held) > 0 {
		return false, ErrReaperBusy
	}
	lock := filepath.Join(c.RunDir(), reaperLockName)
	if legacy {
		if err := stopLegacyReaper(c, lock); err != nil {
			return false, err
		}
		return true, nil
	}
	r, err = reaperControl(c, ControlRequest{Op: OpShutdown}, time.Now().Add(2*time.Second))
	if errors.Is(err, ErrReaperUnavailable) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if r.Busy {
		return false, ErrReaperBusy
	}
	if !waitLockFree(lock, reaperStopTimeout) {
		return false, errors.New("the outdated reaper did not exit")
	}
	return true, nil
}

// waitLockFree waits until nothing holds path.
func waitLockFree(path string, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for {
		if held, err := fslock.Held(path); err != nil || !held {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// reaperBusyWarning is the one-line notice for ErrReaperBusy.
func reaperBusyWarning(name string) string {
	return fmt.Sprintf("agentbox: warning: %s: the reaper runs an earlier agentbox build; it is replaced at a session start when no other session or ssh bridge stream is active (or stop the container with `agentbox stop`)", name)
}

// refreshReaper replaces an outdated reaper before a session starts and
// reports why it could not. Best-effort: it never fails the session.
func refreshReaper(c Info, progress io.Writer) {
	_, err := replaceOutdatedReaper(c)
	switch {
	case errors.Is(err, ErrReaperBusy):
		fmt.Fprintln(progress, reaperBusyWarning(c.Name))
	case err != nil:
		fmt.Fprintf(progress, "agentbox: warning: %s: cannot replace the outdated reaper: %v\n", c.Name, err)
	}
}

// RefreshReapers runs after installing a new agentbox binary: every
// running container whose reaper runs an earlier build gets one running
// this executable, unless sessions or bridge streams are active. A
// container whose provisioning lock is taken is skipped; the session
// starting there replaces it. Failures are warnings.
func RefreshReapers(w io.Writer) {
	if !anyReaperRunning() {
		return // no Docker query when no reaper exists
	}
	infos, err := listManaged()
	if err != nil {
		fmt.Fprintf(w, "agentbox: warning: cannot list containers to replace outdated reapers: %v\n", err)
		return
	}
	for _, c := range infos {
		if !c.Running() || !c.SplitRun() || c.WorkspaceID() == "" {
			continue
		}
		unlock, ok, err := fslock.TryLock(paths.ProvisionLock(c.WorkspaceID()))
		if err != nil || !ok {
			continue
		}
		replaced, err := replaceOutdatedReaper(c)
		switch {
		case errors.Is(err, ErrReaperBusy):
			fmt.Fprintln(w, reaperBusyWarning(c.Name))
		case err != nil:
			fmt.Fprintf(w, "agentbox: warning: %s: cannot replace the outdated reaper: %v\n", c.Name, err)
		case replaced:
			if err := ensureReaper(c); err != nil {
				fmt.Fprintf(w, "agentbox: warning: %s: cannot start the reaper: %v\n", c.Name, err)
			}
		}
		unlock()
	}
}

// anyReaperRunning probes the reaper locks under the run root: the
// per-generation run/<id12>/<serial> and older run/<name> layouts.
func anyReaperRunning() bool {
	root := filepath.Join(paths.StateDir(), "run")
	for _, pattern := range []string{"*/*/" + reaperLockName, "*/" + reaperLockName} {
		matches, _ := filepath.Glob(filepath.Join(root, pattern))
		for _, m := range matches {
			if fi, err := os.Lstat(m); err != nil || !fi.Mode().IsRegular() {
				continue
			}
			if held, err := fslock.Held(m); err == nil && held {
				return true
			}
		}
	}
	return false
}
