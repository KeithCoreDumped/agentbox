// Local side of the remote bridge (docs/plans/261221-remote.md §3): the
// reaper's forward service keeps a tunnel up while the workspace grant has
// [[remote]] entries, pushes the granted names to the guest, and opens a
// bridge stream by re-reading the grant and starting the entry's route:
// a local ssh-proxy, or the outer ssh through an agentbox-managed master.
package container

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/KeithCoreDumped/agentbox/internal/auxfiles"
	"github.com/KeithCoreDumped/agentbox/internal/buildid"
	"github.com/KeithCoreDumped/agentbox/internal/fslock"
	"github.com/KeithCoreDumped/agentbox/internal/grants"
	"github.com/KeithCoreDumped/agentbox/internal/paths"
	"github.com/KeithCoreDumped/agentbox/internal/rundir"
	"github.com/KeithCoreDumped/agentbox/internal/sshbridge"
	"github.com/KeithCoreDumped/agentbox/internal/tunnel"
)

// Test hooks for the bridge opener.
var (
	// bridgeCommand builds the bridge process for argv: the outer ssh
	// (argv[0] = "ssh") or a local agentbox ssh-proxy.
	bridgeCommand = func(argv []string) *exec.Cmd { return exec.Command(argv[0], argv[1:]...) }
	// sshDiscoverRunner runs remote agentbox discovery.
	sshDiscoverRunner sshbridge.Runner = sshbridge.ExecRunner
	// bridgeSelf is this agentbox executable, run as the local ssh-proxy.
	bridgeSelf = buildid.Self
	// bridgeEnsureMaster and bridgeRenewMaster manage ssh masters.
	bridgeEnsureMaster = sshbridge.EnsureMaster
	bridgeRenewMaster  = sshbridge.RenewMaster
	// bridgeHelperProtocol reads the container's applied helper protocol.
	bridgeHelperProtocol = AppliedProtocol
	// bridgeOpenTimeout bounds discovery plus the remote handshake; the
	// remote may create or start its workspace container meanwhile.
	bridgeOpenTimeout = 120 * time.Second
	// bridgeCloseGrace lets the outer ssh finish after its stdin closes
	// before it is killed.
	bridgeCloseGrace = 5 * time.Second
)

// sshBridgeLogName is the host-only per-container log of bridge process
// stderr (outer ssh, local ssh-proxy) and bridge open results.
const sshBridgeLogName = "ssh-bridge.log"

// BridgeSession is one live outbound bridge stream, as reported by the
// reaper's ssh-sessions control request.
type BridgeSession struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	// Route is grants.RouteLocal, RouteSSH or RouteHostShell.
	Route string `json:"route"`
	// Host is the grant host ("" for this host); Target the grant target
	// ("" for a host shell).
	Host   string `json:"host,omitempty"`
	Target string `json:"target,omitempty"`
	// RemoteExecID is the ssh-proxy session ID from its handshake.
	RemoteExecID string `json:"remote_exec_id"`
	// RemoteAgentbox is the agentbox run through the outer ssh (RouteSSH).
	RemoteAgentbox string    `json:"remote_agentbox,omitempty"`
	Started        time.Time `json:"started"`
	// PID is the bridge process: the outer ssh or the local ssh-proxy.
	PID int `json:"pid"`
}

type grantStamp struct {
	exists bool
	mod    time.Time
	size   int64
}

// sshBridge is the forward service's bridge state. It never holds its
// mutex across I/O.
type sshBridge struct {
	info      Info
	canonical string
	profile   string
	log       io.Writer

	mu       sync.Mutex
	loaded   bool
	stamp    grantStamp
	names    []string
	ready    bool // helper protocol serves the bridge
	proto    int
	pushedTo *tunnel.Host
	pushed   []string
	sessions map[string]*bridgeConn
	// nextSweep is when the reaper next looks for orphaned relay helpers.
	nextSweep time.Time
	sweeping  bool
}

// relaySweepInterval spaces the reaper's orphaned relay helper sweeps.
var relaySweepInterval = 5 * time.Minute

// maybeSweepHelpers removes orphaned relay helpers in the background, at
// most every relaySweepInterval, while the grant has [[remote]] entries.
func (b *sshBridge) maybeSweepHelpers() {
	if b == nil || !b.wanted() {
		return
	}
	b.mu.Lock()
	if b.sweeping || time.Now().Before(b.nextSweep) {
		b.mu.Unlock()
		return
	}
	b.sweeping, b.nextSweep = true, time.Now().Add(relaySweepInterval)
	b.mu.Unlock()
	go func() {
		defer func() { b.mu.Lock(); b.sweeping = false; b.mu.Unlock() }()
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		removed, err := SweepRelayHelpers(ctx, false)
		for _, h := range removed {
			b.logf("removed orphaned relay helper %s (target %s, owner %s)", h.Name, h.Target, h.Owner)
		}
		if err != nil {
			b.logf("relay helper sweep: %v", err)
		}
	}()
}

func newSSHBridge(c Info) *sshBridge {
	if c.Workspace() == "" {
		return nil
	}
	return &sshBridge{
		info:      c,
		canonical: c.Workspace(),
		profile:   c.Profile(),
		log:       &tunnelLog{path: filepath.Join(c.RunDir(), sshBridgeLogName)},
		sessions:  map[string]*bridgeConn{},
	}
}

func (b *sshBridge) logf(format string, a ...any) {
	fmt.Fprintf(b.log, "%s agentbox: %s\n", time.Now().UTC().Format(time.RFC3339), fmt.Sprintf(format, a...))
}

// refresh re-reads the grant names when the grant file changed (or when
// forced) and re-checks the helper protocol. A grant that fails to
// decode keeps the previous names: the opener re-reads and refuses on
// its own, and the guest list must not flap.
func (b *sshBridge) refresh(force bool) {
	p, err := bridgeHelperProtocol(b.info)
	ready := err == nil && p >= auxfiles.BridgeProtocol
	var st grantStamp
	if fi, err := os.Stat(grants.FilePath(b.canonical, b.profile)); err == nil {
		st = grantStamp{exists: true, mod: fi.ModTime(), size: fi.Size()}
	}
	b.mu.Lock()
	b.ready, b.proto = ready, p
	if !force && b.loaded && st == b.stamp {
		b.mu.Unlock()
		return
	}
	b.mu.Unlock()
	entries, err := grants.LoadRemote(b.canonical, b.profile)
	b.mu.Lock()
	defer b.mu.Unlock()
	b.loaded, b.stamp = true, st
	if err != nil {
		return
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name)
	}
	sort.Strings(names)
	b.names = names
}

// wanted reports whether the bridge needs a live tunnel.
func (b *sshBridge) wanted() bool {
	if b == nil {
		return false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.ready && len(b.names) > 0
}

func (b *sshBridge) liveSessions() int {
	if b == nil {
		return 0
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.sessions)
}

// push sends the current names to h unless h already has them. The
// caller holds the forward service's reg.
func (b *sshBridge) push(h *tunnel.Host) error {
	if b == nil || h == nil {
		return nil
	}
	b.mu.Lock()
	if !b.ready || !b.loaded || (b.pushedTo == h && slices.Equal(b.pushed, b.names)) {
		b.mu.Unlock()
		return nil
	}
	names := slices.Clone(b.names)
	b.mu.Unlock()
	if err := h.PushNames(names); err != nil {
		return err
	}
	b.mu.Lock()
	b.pushedTo, b.pushed = h, names
	b.mu.Unlock()
	return nil
}

func (b *sshBridge) snapshot() ([]string, []BridgeSession, bool, int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]BridgeSession, 0, len(b.sessions))
	for _, c := range b.sessions {
		out = append(out, c.info)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Started.Before(out[j].Started) })
	return slices.Clone(b.names), out, b.ready, b.proto
}

// disconnect closes the local streams of sessions matching id (all when
// id is ""). It returns how many it closed.
func (b *sshBridge) disconnect(id string) int {
	b.mu.Lock()
	var hit []*bridgeConn
	for sid, c := range b.sessions {
		if id == "" || sid == id {
			hit = append(hit, c)
		}
	}
	b.mu.Unlock()
	for _, c := range hit {
		c.Close()
	}
	return len(hit)
}

// open is the tunnel.BridgeOpener: it re-reads the grant and opens the
// entry's route (dial). Every error is a single line the guest prints for
// the agent.
func (b *sshBridge) open(ctx context.Context, name string) (tunnel.Endpoint, error) {
	entries, err := grants.LoadRemote(b.canonical, b.profile)
	if err != nil {
		b.logf("ssh %s: workspace grant unreadable: %v", name, err)
		return nil, errors.New("agentbox: ssh " + name + ": the workspace grant cannot be read; stop and ask the user to run: agentbox grant check")
	}
	g, ok := grants.FindRemote(entries, name)
	if !ok {
		f := &sshbridge.Failure{Kind: sshbridge.KindUnauthorized, ExitCode: -1}
		b.logf("ssh %s: %v", name, f)
		return nil, errors.New(f.AgentMessage(name, ""))
	}
	if p, err := bridgeHelperProtocol(b.info); err != nil || p < auxfiles.BridgeProtocol {
		f := &sshbridge.Failure{Kind: sshbridge.KindLocalHelper, ExitCode: -1}
		b.logf("ssh %s: %v", name, f)
		return nil, errors.New(f.AgentMessage(name, g.Host))
	}
	ctx, cancel := context.WithTimeout(ctx, bridgeOpenTimeout)
	defer cancel()
	conn, f := b.dial(ctx, g)
	if f != nil {
		b.logf("ssh %s: %v", name, f)
		return nil, errors.New(f.AgentMessage(name, g.Host))
	}
	b.mu.Lock()
	b.sessions[conn.info.ID] = conn
	b.mu.Unlock()
	conn.onClose = func() {
		b.mu.Lock()
		delete(b.sessions, conn.info.ID)
		b.mu.Unlock()
		b.logf("ssh %s: session %s closed", name, conn.info.ID)
	}
	b.logf("ssh %s: session %s opened (route %s, host %s, target %s, proxy session %s)", name, conn.info.ID, conn.info.Route, orThisHost(g.Host), g.Target, conn.info.RemoteExecID)
	return conn, nil
}

func orThisHost(h string) string {
	if h == "" {
		return "this host"
	}
	return h
}

// BridgeArgv is the bridge process argv of route local or host-shell for
// entry g of the workspace (canonical, profile): this agentbox's
// ssh-proxy. The host-shell form names the entry, never its secret; the
// child re-reads the grant.
func BridgeArgv(self, canonical, profile string, g grants.RemoteGrant) []string {
	if g.Route() == grants.RouteHostShell {
		argv := []string{self, sshbridge.ProxyVerb, "--host", "--workspace", canonical}
		if profile != "" {
			argv = append(argv, "--profile", profile)
		}
		return append(argv, "--name", g.Name)
	}
	return append([]string{self}, sshbridge.ProxyArgs(g.Target, g.User)...)
}

// dial opens the route of g (docs/plans/261221-remote.md §3):
//
//   - no host: this agentbox's ssh-proxy --target, without ssh;
//   - host and target: the outer ssh through the managed master, running
//     the remote agentbox's ssh-proxy --target;
//   - host without target: this agentbox's ssh-proxy --host, after the
//     master is up (so authentication and host key failures are reported
//     here), which serves the host shell through that master.
func (b *sshBridge) dial(ctx context.Context, g grants.RemoteGrant) (*bridgeConn, *sshbridge.Failure) {
	info := BridgeSession{Name: g.Name, Route: g.Route(), Host: g.Host, Target: g.Target}
	switch g.Route() {
	case grants.RouteLocal, grants.RouteHostShell:
		self, err := bridgeSelf()
		if err != nil {
			return nil, &sshbridge.Failure{Kind: sshbridge.KindNotFound, Detail: "cannot locate this agentbox: " + err.Error(), ExitCode: -1}
		}
		if g.Route() == grants.RouteHostShell {
			d, err := g.Dest()
			if err != nil {
				return nil, &sshbridge.Failure{Kind: sshbridge.KindConnect, Detail: err.Error(), ExitCode: -1}
			}
			if _, err := bridgeEnsureMaster(ctx, d, g.Auth()); err != nil {
				return nil, masterFailure(ctx, err)
			}
		}
		return spawnBridge(ctx, BridgeArgv(self, b.canonical, b.profile, g), info, b.log)
	}
	return b.dialSSH(ctx, g, info)
}

// masterFailure maps an EnsureMaster/RenewMaster error to a Failure.
func masterFailure(ctx context.Context, err error) *sshbridge.Failure {
	var f *sshbridge.Failure
	switch {
	case errors.As(err, &f):
		return f
	case ctx.Err() != nil:
		return &sshbridge.Failure{Kind: sshbridge.KindConnect, Detail: "timed out establishing the ssh connection", ExitCode: -1}
	}
	return &sshbridge.Failure{Kind: sshbridge.KindConnect, Detail: err.Error(), ExitCode: -1}
}

// lostMaster reports an ssh that failed with 255 before any handshake:
// the master the socket names may be gone (a remote that went away is
// only noticed on use), so it is renewed once.
func lostMaster(f *sshbridge.Failure) bool {
	return f.Kind == sshbridge.KindConnect && f.ExitCode == 255
}

// dialSSH runs the remote ssh-proxy through the master for g: discovery
// (unless the grant names agentbox) and the outer ssh both use the
// master; a 255 renews it once, and a failure with a cached agentbox path
// rediscovers once.
func (b *sshBridge) dialSSH(ctx context.Context, g grants.RemoteGrant, info BridgeSession) (*bridgeConn, *sshbridge.Failure) {
	d, err := g.Dest()
	if err != nil {
		return nil, &sshbridge.Failure{Kind: sshbridge.KindConnect, Detail: err.Error(), ExitCode: -1}
	}
	a := g.Auth()
	since := time.Now()
	sock, err := bridgeEnsureMaster(ctx, d, a)
	if err != nil {
		return nil, masterFailure(ctx, err)
	}
	renewed, rediscovered := false, false
	renew := func() *sshbridge.Failure {
		renewed = true
		b.logf("ssh %s: renewing the ssh master to %s", g.Name, g.Host)
		s, err := bridgeRenewMaster(ctx, d, a, since)
		if err != nil {
			return masterFailure(ctx, err)
		}
		sock, since = s, time.Now()
		return nil
	}
	for {
		fromCache := false
		if g.Agentbox == "" {
			_, fromCache = sshbridge.Cached(g.Host)
		}
		path, err := sshbridge.ResolvePath(ctx, g.Host, g.Agentbox, sshbridge.OuterArgvVia(d, sock, sshbridge.ProbeCommand), sshDiscoverRunner)
		if err != nil {
			f := sshbridge.AsFailure(err)
			if ctx.Err() != nil {
				f = &sshbridge.Failure{Kind: sshbridge.KindConnect, Detail: "timed out discovering agentbox", ExitCode: -1}
			}
			if lostMaster(f) && !renewed {
				if rf := renew(); rf != nil {
					return nil, rf
				}
				continue
			}
			return nil, f
		}
		info.RemoteAgentbox = path
		conn, f := spawnBridge(ctx, sshbridge.OuterArgvVia(d, sock, sshbridge.ProxyCommand(path, g.Target, g.User)), info, b.log)
		if f == nil {
			return conn, nil
		}
		switch {
		case lostMaster(f) && !renewed:
			if rf := renew(); rf != nil {
				return nil, rf
			}
			continue
		case fromCache && !rediscovered && (f.Kind == sshbridge.KindNotFound || f.Kind == sshbridge.KindIncompatible):
			// The cached path may be stale (moved or replaced agentbox).
			rediscovered = true
			b.logf("ssh %s: %v; rediscovering agentbox on %s", g.Name, f, g.Host)
			if err := sshbridge.Forget(g.Host); err != nil {
				b.logf("ssh %s: cannot clear the discovery cache: %v", g.Name, err)
			}
			continue
		}
		return nil, f
	}
}

// tailBuffer keeps the last bytes written, for failure reports.
type tailBuffer struct {
	mu  sync.Mutex
	buf []byte
}

const tailMax = 2048

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buf = append(t.buf, p...)
	if len(t.buf) > tailMax {
		t.buf = append([]byte(nil), t.buf[len(t.buf)-tailMax:]...)
	}
	return len(p), nil
}

func (t *tailBuffer) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return strings.TrimSpace(string(t.buf))
}

// spawnBridge starts the bridge process argv (outer ssh or local
// ssh-proxy) and waits for the ssh-proxy handshake. Stdio uses plain
// pipes so the process can be reaped without closing the read end under
// the stream. info is completed with the session's IDs.
func spawnBridge(ctx context.Context, argv []string, info BridgeSession, log io.Writer) (*bridgeConn, *sshbridge.Failure) {
	cmd := bridgeCommand(argv)
	inR, inW, err := os.Pipe()
	if err != nil {
		return nil, &sshbridge.Failure{Kind: sshbridge.KindConnect, Detail: err.Error(), ExitCode: -1}
	}
	outR, outW, err := os.Pipe()
	if err != nil {
		inR.Close()
		inW.Close()
		return nil, &sshbridge.Failure{Kind: sshbridge.KindConnect, Detail: err.Error(), ExitCode: -1}
	}
	tail := &tailBuffer{}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = inR, outW, io.MultiWriter(log, tail)
	err = cmd.Start()
	inR.Close()
	outW.Close()
	if err != nil {
		inW.Close()
		outR.Close()
		return nil, &sshbridge.Failure{Kind: sshbridge.KindConnect, Detail: "cannot run " + filepath.Base(argv[0]) + ": " + err.Error(), ExitCode: -1}
	}
	exited := make(chan struct{})
	go func() { cmd.Wait(); close(exited) }()
	abort := func() {
		inW.Close()
		select {
		case <-exited:
		default:
			cmd.Process.Kill()
			<-exited
		}
		outR.Close()
	}

	br := bufio.NewReader(outR)
	type result struct {
		h   sshbridge.Handshake
		err error
	}
	ch := make(chan result, 1)
	go func() {
		h, err := sshbridge.ReadHandshake(br)
		ch <- result{h, err}
	}()
	var r result
	select {
	case r = <-ch:
	case <-ctx.Done():
		cmd.Process.Kill()
		outR.Close() // unblocks the handshake read
		<-ch
		abort()
		return nil, &sshbridge.Failure{Kind: sshbridge.KindTimeout, Detail: "no handshake within " + bridgeOpenTimeout.String(), ExitCode: -1, Stderr: tail.String()}
	}
	if r.err != nil {
		var f *sshbridge.Failure
		if errors.Is(r.err, sshbridge.ErrNoHandshake) {
			inW.Close()
			select {
			case <-exited:
			case <-time.After(5 * time.Second):
			}
			abort()
			f = sshbridge.ExitFailure(cmd.ProcessState.ExitCode(), tail.String())
		} else {
			abort()
			f = sshbridge.AsFailure(r.err)
			f.Stderr = tail.String()
		}
		return nil, f
	}
	if !r.h.OK {
		abort()
		f := sshbridge.RemoteFailure(r.h)
		f.Stderr = tail.String()
		return nil, f
	}
	info.ID, info.RemoteExecID, info.Started, info.PID = newBridgeID(), r.h.ExecID, time.Now().UTC(), cmd.Process.Pid
	return &bridgeConn{cmd: cmd, in: inW, out: outR, br: br, exited: exited, info: info}, nil
}

func newBridgeID() string {
	var b [6]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("%012x", time.Now().UnixNano()&0xffffffffffff)
	}
	return hex.EncodeToString(b[:])
}

// bridgeConn is the host end of a bridge stream: the stdio of the outer
// ssh or the local ssh-proxy.
type bridgeConn struct {
	cmd     *exec.Cmd
	in      *os.File
	out     *os.File
	br      *bufio.Reader // holds any bytes read past the handshake
	exited  chan struct{}
	info    BridgeSession
	once    sync.Once
	onClose func()
}

func (c *bridgeConn) Read(p []byte) (int, error)  { return c.br.Read(p) }
func (c *bridgeConn) Write(p []byte) (int, error) { return c.in.Write(p) }

// CloseWrite ends the remote stdin (EOF on the remote byte stream).
func (c *bridgeConn) CloseWrite() error { return c.in.Close() }

// Close ends the stream: stdin is closed, so ssh and the remote end
// finish on their own; ssh is killed if it outlives bridgeCloseGrace.
func (c *bridgeConn) Close() error {
	c.once.Do(func() {
		c.in.Close()
		c.out.Close()
		go func() {
			select {
			case <-c.exited:
			case <-time.After(bridgeCloseGrace):
				c.cmd.Process.Kill()
			}
		}()
		if c.onClose != nil {
			c.onClose()
		}
	})
	return nil
}

// Control requests on reaper.sock. The original protocol is a bare JSON
// string (a proxy target, "" = status); object requests carry an op. A
// reaper that predates them fails to decode an object and closes the
// connection without a reply, which clients report as ErrReaperTooOld.
const (
	OpSSHSync       = "ssh-sync"
	OpSSHSessions   = "ssh-sessions"
	OpSSHDisconnect = "ssh-disconnect"
	// OpPing reports the reaper's build and live bridge streams.
	OpPing = "ping"
	// OpShutdown asks the reaper to exit unless bridge streams are live;
	// the caller must already know that no exec session runs.
	OpShutdown = "shutdown"
)

// ControlRequest is an object request on reaper.sock.
type ControlRequest struct {
	Op string `json:"op"`
	// ID selects the session for ssh-disconnect; "" closes all.
	ID string `json:"id,omitempty"`
}

// ControlReply answers a ControlRequest. OK is false for unknown ops.
type ControlReply struct {
	OK    bool   `json:"ok"`
	Error string `json:"error,omitempty"`
	// Tunnel is up, down or none (no proxy registration and no usable
	// [[remote]] entry).
	Tunnel string `json:"tunnel,omitempty"`
	// Names are the [[remote]] names last read from the grant.
	Names []string `json:"names,omitempty"`
	// BridgeReady reports a helper protocol that serves the bridge.
	BridgeReady    bool            `json:"bridge_ready"`
	HelperProtocol int             `json:"helper_protocol,omitempty"`
	Sessions       []BridgeSession `json:"sessions,omitempty"`
	Closed         int             `json:"closed,omitempty"`
	// Build identifies the reaper's executable (buildid.Running).
	Build string `json:"build,omitempty"`
	// Streams counts live bridge streams (ping, shutdown).
	Streams int `json:"streams,omitempty"`
	// Busy reports a refused shutdown.
	Busy bool `json:"busy,omitempty"`
}

// ErrReaperTooOld marks a running reaper that does not understand object
// control requests (it predates the ssh bridge).
var ErrReaperTooOld = errors.New("the container's reaper predates the ssh bridge")

// ErrReaperUnavailable marks a container without a reachable reaper.
var ErrReaperUnavailable = errors.New("the container's reaper is not running")

// control handles one object request; the caller owns the connection.
func (s *forwardService) control(req ControlRequest) ControlReply {
	switch req.Op {
	case OpSSHSync:
		s.reg.Lock()
		defer s.reg.Unlock()
		s.sshCycle(true)
		return s.sshReply()
	case OpSSHSessions:
		return s.sshReply()
	case OpSSHDisconnect:
		r := ControlReply{OK: true}
		if s.ssh != nil {
			r.Closed = s.ssh.disconnect(req.ID)
		}
		return r
	case OpPing:
		return ControlReply{OK: true, Build: s.build, Streams: s.bridgeStreams()}
	case OpShutdown:
		if n := s.bridgeStreams(); n > 0 {
			return ControlReply{OK: true, Busy: true, Streams: n}
		}
		if s.quit != nil {
			s.quitOnce.Do(func() { close(s.quit) })
		}
		return ControlReply{OK: true}
	}
	return ControlReply{Error: "unknown control request"}
}

// sshReply reports bridge state from memory only.
func (s *forwardService) sshReply() ControlReply {
	r := ControlReply{OK: true, Tunnel: s.status()}
	if s.ssh != nil {
		r.Names, r.Sessions, r.BridgeReady, r.HelperProtocol = s.ssh.snapshot()
	}
	return r
}

// sshCycle refreshes the grant names, connects the tunnel when the
// bridge needs one and pushes the names to it. The caller holds reg.
// force re-reads the grant even when its file looks unchanged and skips
// the reconnect backoff.
func (s *forwardService) sshCycle(force bool) {
	if s.ssh == nil {
		return
	}
	s.ssh.refresh(force)
	s.ssh.maybeSweepHelpers()
	if s.ssh.wanted() && (force || time.Now().After(s.nextRetry)) {
		s.connectWithBackoff()
	}
	s.mu.Lock()
	h := s.host
	s.mu.Unlock()
	if h != nil {
		select {
		case <-h.Done():
			return
		default:
		}
		if err := s.ssh.push(h); err != nil {
			s.ssh.logf("cannot push ssh names: %v", err)
		}
	}
}

// reaperControl sends one object request to the container's reaper.
func reaperControl(c Info, req ControlRequest, deadline time.Time) (ControlReply, error) {
	return reaperControlAt(c.RunDir(), req, deadline)
}

func reaperControlAt(runDir string, req ControlRequest, deadline time.Time) (ControlReply, error) {
	var conn net.Conn
	var err error
	for {
		conn, err = net.DialTimeout("unix", filepath.Join(runDir, "reaper.sock"), time.Until(deadline))
		if err == nil {
			break
		}
		if time.Now().Add(50 * time.Millisecond).After(deadline) {
			return ControlReply{}, ErrReaperUnavailable
		}
		time.Sleep(50 * time.Millisecond)
	}
	defer conn.Close()
	conn.SetDeadline(deadline)
	if err := json.NewEncoder(conn).Encode(req); err != nil {
		return ControlReply{}, ErrReaperUnavailable
	}
	var r ControlReply
	if err := json.NewDecoder(conn).Decode(&r); err != nil {
		var ne net.Error
		if errors.As(err, &ne) && ne.Timeout() {
			return ControlReply{}, fmt.Errorf("reaper did not answer in time")
		}
		return ControlReply{}, ErrReaperTooOld
	}
	if !r.OK {
		return r, ErrReaperTooOld
	}
	return r, nil
}

// reaperRunning probes reaper.lock without creating anything.
func reaperRunning(c Info) bool {
	held, err := fslock.Held(filepath.Join(c.RunDir(), reaperLockName))
	return err == nil && held
}

// syncSSHTimeout bounds a session-start ssh-sync.
var syncSSHTimeout = 4 * time.Second

// SyncSSH asks the container's reaper to re-read the workspace grant,
// bring the tunnel up when it has [[remote]] entries and push the names. It runs when the grant has entries (starting the reaper
// if needed) or when a reaper already runs (so removed names leave the
// guest list). Best-effort and bounded: problems are one warning on
// progress, never an error.
func SyncSSH(c Info, progress io.Writer) {
	if !c.SplitRun() || c.Workspace() == "" || !c.Running() {
		return
	}
	entries, _ := grants.LoadRemote(c.Workspace(), c.Profile())
	if len(entries) == 0 && !reaperRunning(c) {
		return
	}
	if len(entries) > 0 {
		if p, err := bridgeHelperProtocol(c); err == nil && p < auxfiles.BridgeProtocol {
			fmt.Fprintf(progress, "agentbox: warning: this container's helper (protocol %d) predates the ssh bridge; [[remote]] names are unavailable until `agentbox upgrade`\n", p)
			return
		}
		if err := ensureReaper(c); err != nil {
			fmt.Fprintf(progress, "agentbox: warning: cannot start the reaper for the ssh bridge: %v\n", err)
			return
		}
	}
	r, err := reaperControl(c, ControlRequest{Op: OpSSHSync}, time.Now().Add(syncSSHTimeout))
	if len(entries) == 0 {
		return // nothing the user asked for; stay quiet
	}
	switch {
	case errors.Is(err, ErrReaperTooOld):
		fmt.Fprintln(progress, "agentbox: warning: the container's reaper predates the ssh bridge; [[remote]] names take effect after it is replaced (at a session start when no other session runs, or after `agentbox stop`)")
	case err != nil:
		fmt.Fprintf(progress, "agentbox: warning: ssh bridge not synced: %v\n", err)
	case r.Tunnel != "up":
		fmt.Fprintln(progress, "agentbox: warning: the ssh bridge tunnel is not up yet; the reaper keeps retrying (see agentbox doctor)")
	}
}

// SSHStatus queries the reaper's bridge state without starting anything.
func SSHStatus(c Info) (ControlReply, error) {
	if !c.SplitRun() {
		return ControlReply{}, ErrReaperUnavailable
	}
	if !reaperRunning(c) {
		return ControlReply{}, ErrReaperUnavailable
	}
	return reaperControl(c, ControlRequest{Op: OpSSHSessions}, time.Now().Add(2*time.Second))
}

// SSHDisconnectLocal closes the local stream of outbound session id
// ("" = all) in c's reaper.
func SSHDisconnectLocal(c Info, id string) (int, error) {
	if !c.SplitRun() || !reaperRunning(c) {
		return 0, ErrReaperUnavailable
	}
	r, err := reaperControl(c, ControlRequest{Op: OpSSHDisconnect, ID: id}, time.Now().Add(5*time.Second))
	return r.Closed, err
}

// InboundSession is a live inbound bridge session recorded by ssh-proxy.
type InboundSession struct {
	ExecID    string
	Container string
	ID        string // container ID
	sshbridge.Inbound
}

// InboundSSHSessions lists c's inbound bridge sessions: exec/<id>.ssh.json
// sidecars whose exec lock is still held. Every access goes through a
// handle confined to the container-writable run directory.
func InboundSSHSessions(c Info) ([]InboundSession, error) {
	d, err := rundir.Open(c.RunRW())
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	defer d.Close()
	entries, err := d.ReadDir(paths.GuestExecDirName)
	if err != nil {
		return nil, nil
	}
	var out []InboundSession
	for _, e := range entries {
		id, ok := strings.CutSuffix(e.Name(), sshbridge.InboundSuffix)
		if !ok || id == "" || !e.Type().IsRegular() {
			continue
		}
		dir := paths.GuestExecDirName + "/"
		if held, err := d.Held(dir + id + ".lock"); err != nil || !held {
			continue
		}
		data, err := d.ReadFile(dir+e.Name(), 1<<16)
		if err != nil {
			continue
		}
		var in sshbridge.Inbound
		if json.Unmarshal(data, &in) != nil {
			continue
		}
		out = append(out, InboundSession{ExecID: id, Container: c.Name, ID: c.ID, Inbound: in})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Started.Before(out[j].Started) })
	return out, nil
}

// DetachedProcess is one process an inbound session left running.
type DetachedProcess struct {
	PID int    `json:"pid"`
	Cmd string `json:"cmd"`
}

// detachedPoll is how often WaitDetached looks for the file: the reaper
// removes every <exec-id>.* once the session's lock is released, so the
// file is short-lived.
var detachedPoll = 25 * time.Millisecond

// WaitDetached waits up to timeout for the workspace executor's report
// exec/<execID>.detached, returns its processes and removes it. found is
// false when no report appeared.
func WaitDetached(c Info, execID string, timeout time.Duration) (procs []DetachedProcess, found bool, err error) {
	d, err := rundir.Open(c.RunRW())
	if err != nil {
		return nil, false, err
	}
	defer d.Close()
	rel := paths.GuestExecDirName + "/" + execID + detachedSuffix
	deadline := time.Now().Add(timeout)
	for {
		data, rerr := d.ReadFile(rel, 1<<20)
		if rerr == nil {
			// A report still being written does not parse yet.
			perr := json.Unmarshal(data, &procs)
			if perr == nil || time.Now().After(deadline) {
				_ = d.Remove(rel)
				if perr != nil {
					return nil, true, fmt.Errorf("unreadable detached-process report: %w", perr)
				}
				return procs, true, nil
			}
		} else if time.Now().After(deadline) {
			return nil, false, nil
		}
		time.Sleep(detachedPoll)
	}
}
