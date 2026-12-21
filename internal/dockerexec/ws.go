package dockerexec

import (
	"context"
	"io"
	"strings"
	"sync"

	"github.com/KeithCoreDumped/agentbox/internal/sshd"
	"github.com/KeithCoreDumped/agentbox/internal/sshguest"
)

// WS runs sessions in an agentbox workspace container through its
// agentbox-exec (package sshguest): one `docker exec -i [-t] -w ROOT
// <ws> agentbox-exec --sshd-session` per session channel, and
// `--sftp-server` for sftp. Hangups go through `--sshd-hangup`: SIGHUP,
// grace period, and a detached-process report in
// <exec dir>/<ExecID>.detached for the whole connection.
type WS struct {
	// Docker is the docker CLI; "" means "docker".
	Docker string
	// Container is the workspace container's name or ID.
	Container string
	// Dir is the working directory of every session (the workspace
	// root).
	Dir string
	// ExecID is the connection's exec registration; session IDs and
	// report names derive from it.
	ExecID string
	// Helper is agentbox-exec's path in the container.
	Helper string
	// Log receives diagnostics.
	Log io.Writer

	mu sync.Mutex
	n  int
}

var _ sshd.Executor = (*WS)(nil)

func (w *WS) docker() string {
	if w.Docker == "" {
		return "docker"
	}
	return w.Docker
}

func (w *WS) nextID() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.n++
	return sshguest.SessionID(w.ExecID, w.n)
}

// args builds the docker exec argument list for req.
func (w *WS) args(req sshd.Request, sid string) []string {
	a := []string{"exec", "-i"}
	if req.PTY != nil {
		a = append(a, "-t")
	}
	if w.Dir != "" {
		a = append(a, "-w", w.Dir)
	}
	a = append(a, w.Container, w.Helper)
	if req.Subsystem != "" {
		return append(a, sshguest.SFTPFlag)
	}
	spec := sshguest.SessionSpec{ID: sid, Env: sessionEnv(req)}
	if req.PTY != nil {
		spec.Term = req.PTY.Term
	}
	if !req.Shell() {
		c := req.Command
		spec.Command = &c
	}
	return append(append(a, sshguest.SessionFlag), spec.Args()...)
}

// Start implements sshd.Executor.
func (w *WS) Start(_ context.Context, req sshd.Request) (sshd.Process, error) {
	if req.Subsystem != "" && req.Subsystem != "sftp" {
		return nil, &StartError{Msg: "agentbox: unsupported subsystem " + req.Subsystem, Code: 1}
	}
	sid := w.nextID()
	p, err := startClient(w.docker(), w.args(req, sid), req.PTY)
	if err != nil {
		return nil, err
	}
	if req.Subsystem != "" {
		// sftp ends on stdin EOF; nothing to hang up in the container.
		p.hangup = func() { _ = p.stdin.Close() }
		return p, nil
	}
	p.sid = sid
	p.hangup = func() {
		if out, err := control(w.docker(), "exec", w.Container, w.Helper, sshguest.HangupFlag, w.ExecID, sid); err != nil {
			logf(w.Log, "agentbox: ssh-proxy: hangup of %s: %v", sid, err)
		} else if s := strings.TrimSpace(string(out)); s != "" {
			logf(w.Log, "%s", s)
		}
	}
	p.signal = func(name string) error {
		_, err := control(w.docker(), "exec", w.Container, w.Helper, sshguest.SignalFlag, sid, name)
		return err
	}
	return p, nil
}

// Disconnect implements sshd.Executor: one --sshd-hangup for every
// session of the connection, which also writes the merged report (even
// with nothing running, so `agentbox remote disconnect` finds one).
func (w *WS) Disconnect(running []sshd.Process) {
	out, err := control(w.docker(), "exec", w.Container, w.Helper, sshguest.HangupFlag, w.ExecID)
	if err != nil {
		logf(w.Log, "agentbox: ssh-proxy: disconnect: %v", err)
	}
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if line != "" && err == nil {
			logf(w.Log, "%s", line)
		}
	}
	var wg sync.WaitGroup
	for _, rp := range running {
		if p, ok := rp.(*proc); ok {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if p.sid == "" {
					_ = p.stdin.Close()
				}
				p.hangupOnce.Do(p.release)
			}()
		}
	}
	wg.Wait()
}
