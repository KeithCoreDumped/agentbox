//go:build linux

package netrelay

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"time"

	"github.com/KeithCoreDumped/agentbox/internal/buildid"
)

func nsenterUsable() bool {
	_, err := exec.LookPath("nsenter")
	return err == nil
}

// startNsenter runs the host agentbox under nsenter in the target's user
// and network namespaces. State.Pid is trusted only for a target the
// daemon reports running, and the launch is checked afterwards: the
// target's PID, StartedAt and netns must be unchanged and the relay must
// be in that netns, otherwise the PID may have been reused or the target
// restarted, and errTargetChanged is returned.
func (l *Launcher) startNsenter(ctx context.Context, st State, idle time.Duration) (*Session, State, error) {
	bin, err := exec.LookPath("nsenter")
	if err != nil {
		return nil, st, &nsenterError{err}
	}
	if st.Pid <= 0 {
		return nil, st, &nsenterError{errors.New("no host PID for target")}
	}
	self := l.Self
	if self == "" {
		if self, err = buildid.Self(); err != nil {
			return nil, st, &nsenterError{err}
		}
	}
	pid := strconv.Itoa(st.Pid)
	netns := "/proc/" + pid + "/ns/net"
	before, err := os.Readlink(netns)
	if err != nil {
		return nil, st, &nsenterError{err}
	}
	if _, err := os.Readlink("/proc/" + pid + "/ns/user"); err != nil {
		return nil, st, &nsenterError{err}
	}
	cmd := exec.Command(bin, "--preserve-credentials", "-U", "-n", "-t", pid, self, HostCommand)
	s, p, err := startProcessPID(ctx, cmd, idle)
	if err != nil {
		if ctx.Err() != nil {
			return nil, st, err
		}
		// Recheck before blaming nsenter: a target that exited makes the
		// setns fail too.
		now, ierr := Inspect(ctx, l.Container)
		switch {
		case ierr == nil && !now.Running:
			return nil, now, ErrNotRunning
		case ierr == nil && !now.Same(st):
			return nil, now, errTargetChanged
		}
		return nil, st, &nsenterError{err}
	}
	after, err := Inspect(ctx, l.Container)
	if err != nil {
		s.Close()
		return nil, st, err
	}
	if !after.Same(st) {
		s.Close()
		if !after.Running {
			return nil, after, ErrNotRunning
		}
		return nil, after, errTargetChanged
	}
	if now, err := os.Readlink(netns); err != nil || now != before {
		s.Close()
		return nil, st, errTargetChanged
	}
	relay, err := os.Readlink(fmt.Sprintf("/proc/%d/ns/net", p.cmd.Process.Pid))
	if err == nil && relay != before {
		s.Close()
		return nil, st, errTargetChanged
	}
	return s, st, nil
}
