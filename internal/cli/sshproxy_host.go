package cli

import (
	"context"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/KeithCoreDumped/agentbox/internal/grants"
	"github.com/KeithCoreDumped/agentbox/internal/hostexec"
	"github.com/KeithCoreDumped/agentbox/internal/logging"
	"github.com/KeithCoreDumped/agentbox/internal/session"
	"github.com/KeithCoreDumped/agentbox/internal/sshbridge"
	"github.com/KeithCoreDumped/agentbox/internal/sshd"
	"github.com/KeithCoreDumped/agentbox/internal/workspace"
)

// hostSession is the OpenSSH master executor of a remote host shell.
type hostSession interface {
	Executor() sshd.Executor
	Forwarder() sshd.Forwarder
	Close() error
}

// Test hooks for `ssh-proxy --host`.
var (
	sshProxyHostExec = func(ctx context.Context, d sshbridge.Dest, a sshbridge.Auth, log io.Writer) (hostSession, error) {
		e, err := hostexec.New(ctx, d, a, log)
		if err != nil {
			return nil, err
		}
		return e, nil
	}
	sshProxyServeHost = func(h hostSession, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
		return serveSSH(h.Executor(), h.Forwarder(), stdin, stdout, stderr)
	}
	sshProxyHostTimeout = 2 * time.Minute
)

// cmdSSHProxyHost implements the internal `agentbox ssh-proxy --host
// --workspace ROOT [--profile P] --name NAME`, which the reaper runs
// locally for a [[remote]] entry with host and no target
// (docs/plans/261221-remote.md §3.2). It re-reads the entry from the
// workspace grant itself, so the password never appears in argv or the
// environment, then serves the SSH server with the OpenSSH master
// executor of the host. The session is recorded under the host state
// directory like a container target.
func cmdSSHProxyHost(a proxyArgs, stdout, stderr io.Writer) int {
	execID := session.NewExecID()
	fail := func(r *sshProxyRefusal) int {
		cat := "agentbox"
		if r.exit == 95 {
			cat = "config"
		}
		_ = logging.Append(logging.Event{Event: "reject", CLI: "ssh", Mode: "host", Reason: "ssh-proxy", Workspace: a.workspace, ExecID: execID, Error: r.Error(), ErrorCategory: &cat})
		fmt.Fprintf(stderr, "agentbox: ssh-proxy: %s\n", r.msg)
		_ = sshbridge.WriteHandshake(stdout, sshbridge.Fail(r.code, r.msg))
		return r.exit
	}
	profile := a.profile
	if profile == "" {
		profile = workspace.DefaultProfile
	}
	entries, err := grants.LoadRemote(a.workspace, profile)
	if err != nil {
		return fail(refuse(sshbridge.CodeConfig, 95, "grant error: %v; run `agentbox grant check`", err))
	}
	g, ok := grants.FindRemote(entries, a.name)
	if !ok || g.Route() != grants.RouteHostShell {
		return fail(refuse(sshbridge.CodeConfig, 95, "the grant of %s has no [[remote]] entry %s for a host shell", a.workspace, a.name))
	}
	d, err := g.Dest()
	if err != nil {
		return fail(refuse(sshbridge.CodeConfig, 95, "[[remote]] %s: %v", g.Name, err))
	}
	ctx, cancel := context.WithTimeout(context.Background(), sshProxyHostTimeout)
	h, err := sshProxyHostExec(ctx, d, g.Auth(), stderr)
	cancel()
	if err != nil {
		return fail(refuse(sshbridge.CodeInternal, 1, "cannot open the ssh master to %s: %v", g.Host, err))
	}
	defer h.Close()
	remove, err := sshbridge.RegisterRemoteInbound(sshbridge.RemoteInbound{
		ID:      execID,
		PID:     os.Getpid(),
		Kind:    "host",
		Target:  g.Host,
		Started: time.Now().UTC(),
	})
	if err != nil {
		return fail(refuse(sshbridge.CodeInternal, 1, "cannot record the session: %v", err))
	}
	defer remove()

	// From here on stdout belongs to the byte stream.
	if err := sshbridge.WriteHandshake(stdout, sshbridge.OK(execID)); err != nil {
		fmt.Fprintf(stderr, "agentbox: ssh-proxy: %v\n", err)
		return 1
	}
	start := time.Now()
	code, err := sshProxyServeHost(h, sshProxyStdin, stdout, stderr)
	event := logging.Event{Event: "session", CLI: "ssh", Mode: "host", Reason: "ssh-proxy", Workspace: a.workspace, ExecID: execID, DurationMs: time.Since(start).Milliseconds()}
	if err != nil {
		cat := session.ExecErrorCategory(err)
		event.ErrorCategory = &cat
		event.Error = err.Error()
	} else {
		event.ExitCode = &code
	}
	_ = logging.Append(event)
	if err != nil {
		fmt.Fprintf(stderr, "agentbox: ssh-proxy: %v\n", err)
		return session.ForwardExit(err)
	}
	return code
}
