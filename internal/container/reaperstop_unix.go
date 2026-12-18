//go:build unix

package container

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// reaperProc is one process table row.
type reaperProc struct {
	pid, pgid, uid int
	args           []string
}

// listProcs reads the process table; tests replace it.
var listProcs = func() ([]reaperProc, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "ps", "-eo", "pid=,pgid=,uid=,args=").Output()
	if err != nil {
		return nil, err
	}
	return parseProcs(out), nil
}

// signalGroup signals a process group (pgid > 0) or a process; tests
// replace it.
var signalGroup = func(pgid, pid int, sig syscall.Signal) error {
	if pgid > 0 {
		return syscall.Kill(-pgid, sig)
	}
	return syscall.Kill(pid, sig)
}

func parseProcs(out []byte) []reaperProc {
	var procs []reaperProc
	for _, line := range bytes.Split(out, []byte("\n")) {
		f := strings.Fields(string(line))
		if len(f) < 4 {
			continue
		}
		pid, e1 := strconv.Atoi(f[0])
		pgid, e2 := strconv.Atoi(f[1])
		uid, e3 := strconv.Atoi(f[2])
		if e1 != nil || e2 != nil || e3 != nil {
			continue
		}
		procs = append(procs, reaperProc{pid: pid, pgid: pgid, uid: uid, args: f[3:]})
	}
	return procs
}

// findReaper picks the reaper of c from procs: argv ending in
// `__reaper <container ID or name>`, owned by this user.
func findReaper(procs []reaperProc, c Info) (reaperProc, bool) {
	for _, p := range procs {
		n := len(p.args)
		if p.uid != os.Getuid() || n < 2 || p.args[n-2] != "__reaper" {
			continue
		}
		if id := p.args[n-1]; id != "" && (id == c.ID || id == c.Name) {
			return p, true
		}
	}
	return reaperProc{}, false
}

// signalLegacyReaper stops a reaper that predates OpShutdown. It runs in
// its own session (setsid at spawn), so its process group also holds the
// docker exec tunnel and outer ssh processes; the whole group is
// signalled, TERM first, then KILL.
func signalLegacyReaper(c Info, lock string) error {
	procs, err := listProcs()
	if err != nil {
		return err
	}
	p, ok := findReaper(procs, c)
	if !ok {
		return errors.New("cannot find the outdated reaper process")
	}
	pgid := p.pgid
	// Never signal our own group, or init's.
	if pgid <= 1 || pgid == syscall.Getpgrp() {
		pgid = 0
	}
	if err := signalGroup(pgid, p.pid, syscall.SIGTERM); err != nil && !errors.Is(err, syscall.ESRCH) {
		return err
	}
	if waitLockFree(lock, reaperStopTimeout) {
		return nil
	}
	if err := signalGroup(pgid, p.pid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
		return err
	}
	if waitLockFree(lock, 2*time.Second) {
		return nil
	}
	return errors.New("the outdated reaper did not exit")
}
