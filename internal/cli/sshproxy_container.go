package cli

import (
	"context"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/KeithCoreDumped/agentbox/internal/config"
	"github.com/KeithCoreDumped/agentbox/internal/dockerexec"
	"github.com/KeithCoreDumped/agentbox/internal/logging"
	"github.com/KeithCoreDumped/agentbox/internal/netrelay"
	"github.com/KeithCoreDumped/agentbox/internal/session"
	"github.com/KeithCoreDumped/agentbox/internal/sshbridge"
	"github.com/KeithCoreDumped/agentbox/internal/sshd"
)

// Test hooks for container targets.
var (
	sshProxyInspect        = inspectSSHTarget
	sshProxyServeContainer = serveContainer
	// sshProxyProbe probes a container for `ssh-proxy --check`.
	sshProxyProbe = func(ctx context.Context, g *dockerexec.Generic) (dockerexec.ProbeResult, error) { return g.Probe(ctx) }
	// sshProxyRelaySelect picks the relay launcher for a container.
	sshProxyRelaySelect = netrelay.Select
)

// cmdSSHProxyContainer serves a container target that is not an agentbox
// workspace: the SSH server of ssh-proxy with sessions run through the
// generic docker exec executor (docs/plans/261221-remote.md §3.1). Unlike
// a workspace it neither starts the container nor registers an exec lock
// in a run directory; the connection is recorded under the host state
// directory (§3.5) instead, and its ID owns the relay helpers the
// session starts. The handshake and stdout contract are the same.
func cmdSSHProxyContainer(t sshTarget, user string, stdout, stderr io.Writer) int {
	execID := session.NewExecID()
	fail := func(r *sshProxyRefusal) int {
		cat := "agentbox"
		_ = logging.Append(logging.Event{Event: "reject", CLI: "ssh", Mode: "container", Reason: "ssh-proxy", Container: t.Name, ExecID: execID, Error: r.Error(), ErrorCategory: &cat})
		fmt.Fprintf(stderr, "agentbox: ssh-proxy: %s\n", r.msg)
		_ = sshbridge.WriteHandshake(stdout, sshbridge.Fail(r.code, r.msg))
		return r.exit
	}
	if !t.Running {
		return fail(refuse(sshbridge.CodeNotRunning, 1, "container %s is not running; ask the user to start it", t.Name))
	}
	remove, err := sshbridge.RegisterRemoteInbound(sshbridge.RemoteInbound{
		ID:      execID,
		PID:     os.Getpid(),
		Kind:    "container",
		Target:  t.Name,
		Peer:    sshbridge.PeerFromSSHConnection(os.Getenv("SSH_CONNECTION")),
		Started: time.Now().UTC(),
	})
	if err != nil {
		return fail(refuse(sshbridge.CodeInternal, 1, "cannot record the inbound session: %v", err))
	}
	defer remove()

	// From here on stdout belongs to the byte stream.
	if err := sshbridge.WriteHandshake(stdout, sshbridge.OK(execID)); err != nil {
		fmt.Fprintf(stderr, "agentbox: ssh-proxy: %v\n", err)
		return 1
	}
	start := time.Now()
	code, err := sshProxyServeContainer(t, user, execID, sshProxyStdin, stdout, stderr)
	event := logging.Event{Event: "session", CLI: "ssh", Mode: "container", Reason: "ssh-proxy", Container: t.Name, ExecID: execID, DurationMs: time.Since(start).Milliseconds()}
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

// relayHelperImage is the image of relay helper containers: the
// configured base image (it carries agentbox-exec --netns-relay), or this
// version's default when the configuration cannot be read.
func relayHelperImage() string {
	if cfg, err := config.Load(); err == nil && cfg.Image.Ref() != "" {
		return cfg.Image.Ref()
	}
	return netrelay.HelperImage()
}

// containerForwarder returns the Forwarder for t and a close func: the
// host network for --network host, otherwise a lazily started netns relay
// owned by session id (with the published-port shortcut for dials).
func containerForwarder(t sshTarget, id string, log io.Writer) (sshd.Forwarder, func()) {
	if t.NetworkMode == "host" {
		return hostForwarder{}, func() {}
	}
	l, err := sshProxyRelaySelect(context.Background(), t.ID, false, relayHelperImage())
	if err != nil {
		fmt.Fprintf(log, "agentbox: ssh-proxy: port forwarding unavailable: %v\n", err)
		return nil, func() {}
	}
	l.Owner = sshbridge.RelayOwner(id)
	client := netrelay.NewClient(l)
	return &publishedForwarder{container: t.ID, relay: client}, func() { client.Close() }
}

// serveContainer runs the SSH server on stdio with the generic executor.
func serveContainer(t sshTarget, user, execID string, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	ex := &dockerexec.Generic{Docker: sshProxyDocker, Container: t.ID, Name: t.Name, User: user, Log: stderr}
	fwd, closeFwd := containerForwarder(t, execID, stderr)
	defer closeFwd()
	return serveSSH(ex, fwd, stdin, stdout, stderr)
}

// checkContainerTarget is `ssh-proxy --check` for a container target: it
// probes the running container (no session, nothing started) and
// reports capabilities and warnings.
func checkContainerTarget(t sshTarget, user string, stdout, stderr io.Writer) int {
	fail := func(r *sshProxyRefusal) int {
		_ = sshbridge.WriteHandshake(stdout, sshbridge.Fail(r.code, r.msg))
		return r.exit
	}
	if !t.Running {
		return fail(refuse(sshbridge.CodeNotRunning, 1, "container %s is not running; ask the user to start it", t.Name))
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	g := &dockerexec.Generic{Docker: sshProxyDocker, Container: t.ID, Name: t.Name, User: user}
	probe, err := sshProxyProbe(ctx, g)
	if err != nil {
		return fail(refuse(sshbridge.CodeInternal, 1, "%v", err))
	}
	forward := "host network"
	if t.NetworkMode != "host" {
		forward = "unavailable"
		if l, err := sshProxyRelaySelect(ctx, t.ID, false, relayHelperImage()); err == nil {
			forward = "relay (" + l.Method.String() + ")"
		}
	}
	if err := sshbridge.WriteHandshake(stdout, sshbridge.OK(SSHCheckID)); err != nil {
		fmt.Fprintf(stderr, "agentbox: ssh-proxy: %v\n", err)
		return 1
	}
	sftp := probe.SFTPServer
	if sftp == "" {
		sftp = "none"
	}
	fmt.Fprintf(stdout, "kind=container\ncontainer=%s\nstate=running\nshell=yes\nsftp=%s\nforward=%s\n", t.Name, sftp, forward)
	for _, w := range targetWarnings(t) {
		fmt.Fprintf(stdout, "warning=%s\n", w)
	}
	fmt.Fprintf(stdout, "version=%s\n", version)
	return 0
}
