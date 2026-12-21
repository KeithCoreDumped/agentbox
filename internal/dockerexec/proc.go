// Package dockerexec holds the sshd executors that run session channels
// with `docker exec` (docs/plans/261221-remote.md §3.1): WS for agentbox
// workspaces, whose agentbox-exec provides a per-session subreaper and
// the shim environment, and Generic for any other container, which needs
// nothing but /bin/sh in the target.
//
// Both run on the host (darwin or linux). A PTY session runs `docker
// exec -t` inside a host pty (sshd.StartPTY): the docker client is the
// terminal's foreground process and forwards window changes itself.
package dockerexec

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/KeithCoreDumped/agentbox/internal/sshd"
)

// controlTimeout bounds one helper `docker exec` (hangup, signal,
// cleanup scan).
const controlTimeout = 15 * time.Second

// clientExitWait is how long a session's docker client gets to exit on
// its own after the in-container side was ended, before it is killed.
const clientExitWait = 3 * time.Second

// StartError is a session start failure shown to the client.
type StartError struct {
	Msg  string
	Code int
}

func (e *StartError) Error() string { return e.Msg }

// ExitCode is the exit status the client sees.
func (e *StartError) ExitCode() int { return e.Code }

// proc is a docker exec client running one session program.
type proc struct {
	cmd    *exec.Cmd
	master *sshd.Master
	stdin  io.WriteCloser
	stdout io.Reader
	stderr io.Reader

	done   chan struct{}
	status sshd.ExitStatus

	// pid is the container-side pid of a Generic session (its session
	// ID); sid names a WS session.
	pid int
	sid string

	hangupOnce sync.Once
	hangup     func()
	signal     func(name string) error
}

var _ sshd.Process = (*proc)(nil)

func (p *proc) Stdin() io.WriteCloser { return p.stdin }
func (p *proc) Stdout() io.Reader     { return p.stdout }
func (p *proc) Stderr() io.Reader     { return p.stderr }

func (p *proc) Wait() sshd.ExitStatus {
	<-p.done
	return p.status
}

func (p *proc) exited() bool {
	select {
	case <-p.done:
		return true
	default:
		return false
	}
}

func (p *proc) Resize(cols, rows, width, height uint32) error {
	if p.master == nil {
		return errors.New("no pty")
	}
	return p.master.Resize(cols, rows, width, height)
}

func (p *proc) Signal(name string) error {
	if p.signal == nil {
		return errors.New("signals are not supported for this session")
	}
	if p.exited() {
		return errors.New("session ended")
	}
	return p.signal(name)
}

func (p *proc) Hangup() {
	p.hangupOnce.Do(func() {
		if p.hangup != nil && !p.exited() {
			p.hangup()
		}
		p.release()
	})
}

// release waits briefly for the docker client to exit now that the
// container side is done, then kills it and closes the host ends.
func (p *proc) release() {
	select {
	case <-p.done:
	case <-time.After(clientExitWait):
		_ = p.cmd.Process.Kill()
		<-p.done
	}
}

// startClient starts `docker <args>` as a session program: with pipes, or
// inside a host pty when pt is set.
func startClient(docker string, args []string, pt *sshd.PTY) (*proc, error) {
	cmd := exec.Command(docker, args...)
	cmd.Env = os.Environ()
	p := &proc{cmd: cmd, done: make(chan struct{})}
	if pt != nil {
		m, err := sshd.StartPTY(cmd, *pt)
		if err != nil {
			return nil, startErr(err)
		}
		p.master, p.stdin, p.stdout = m, nopWriteCloser{m}, m
	} else {
		inR, inW, err := os.Pipe()
		if err != nil {
			return nil, err
		}
		outR, outW, err := os.Pipe()
		if err != nil {
			closeAll(inR, inW)
			return nil, err
		}
		errR, errW, err := os.Pipe()
		if err != nil {
			closeAll(inR, inW, outR, outW)
			return nil, err
		}
		cmd.Stdin, cmd.Stdout, cmd.Stderr = inR, outW, errW
		// Own process group: a terminal signal to ssh-proxy is not
		// meant for the docker clients.
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		err = cmd.Start()
		closeAll(inR, outW, errW)
		if err != nil {
			closeAll(inW, outR, errR)
			return nil, startErr(err)
		}
		p.stdin, p.stdout, p.stderr = inW, outR, errR
	}
	go func() {
		err := cmd.Wait()
		p.status = exitStatus(err)
		if p.master != nil {
			// Output was drained before Wait (sshd.Process contract) or
			// is abandoned on a hangup.
			go func() {
				time.Sleep(clientExitWait)
				_ = p.master.Close()
			}()
		}
		close(p.done)
	}()
	return p, nil
}

func startErr(err error) error {
	if errors.Is(err, exec.ErrNotFound) {
		return &StartError{Msg: "agentbox: docker CLI not found on the host", Code: 1}
	}
	return &StartError{Msg: "agentbox: cannot run docker: " + err.Error(), Code: 1}
}

// exitStatus maps the docker client's end to the session's: docker exec
// already reports 128+N for a program killed by signal N.
func exitStatus(err error) sshd.ExitStatus {
	if err == nil {
		return sshd.ExitStatus{}
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		if ws, ok := ee.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
			return sshd.ExitStatus{Code: 128 + int(ws.Signal())}
		}
		if c := ee.ExitCode(); c >= 0 {
			return sshd.ExitStatus{Code: c}
		}
	}
	return sshd.ExitStatus{Code: 255}
}

type nopWriteCloser struct{ io.Writer }

func (nopWriteCloser) Close() error { return nil }

func closeAll(fs ...*os.File) {
	for _, f := range fs {
		if f != nil {
			_ = f.Close()
		}
	}
}

// control runs a short `docker <args>` and returns its combined output.
func control(docker string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), controlTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, docker, args...)
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	err := cmd.Run()
	if err != nil {
		return out.Bytes(), fmt.Errorf("docker %s: %v: %s", args[0], err, strings.TrimSpace(out.String()))
	}
	return out.Bytes(), nil
}

// sessionEnv is what an SSH server adds to every session: the client's
// env requests, then the SSH_* connection variables.
func sessionEnv(req sshd.Request) [][2]string {
	env := append([][2]string{}, req.Env...)
	env = append(env,
		[2]string{"SSH_CLIENT", "127.0.0.1 0 22"},
		[2]string{"SSH_CONNECTION", "127.0.0.1 0 127.0.0.1 22"})
	return env
}

func logf(w io.Writer, format string, args ...any) {
	if w != nil {
		fmt.Fprintf(w, format+"\n", args...)
	}
}
