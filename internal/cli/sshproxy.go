package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"

	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/KeithCoreDumped/agentbox/internal/config"
	"github.com/KeithCoreDumped/agentbox/internal/confighint"
	"github.com/KeithCoreDumped/agentbox/internal/container"
	"github.com/KeithCoreDumped/agentbox/internal/dockerexec"
	"github.com/KeithCoreDumped/agentbox/internal/grants"
	"github.com/KeithCoreDumped/agentbox/internal/logging"
	"github.com/KeithCoreDumped/agentbox/internal/netrelay"
	"github.com/KeithCoreDumped/agentbox/internal/paths"
	"github.com/KeithCoreDumped/agentbox/internal/rundir"
	"github.com/KeithCoreDumped/agentbox/internal/session"
	"github.com/KeithCoreDumped/agentbox/internal/sshbridge"
	"github.com/KeithCoreDumped/agentbox/internal/sshd"
	"github.com/KeithCoreDumped/agentbox/internal/tools"
	"github.com/KeithCoreDumped/agentbox/internal/workspace"
)

// Test hooks for the parts of ssh-proxy that need Docker.
var (
	sshProxyStdin     io.Reader = os.Stdin
	sshProxyDocker              = "docker"
	sshProxyLock                = container.LockSession
	sshProxyEnsure              = container.EnsureHeldRegister
	sshProxyRefresh             = container.RefreshRuntimeOffline
	sshProxyProtocol            = container.AppliedProtocol
	sshProxyExec                = serveWorkspace
	sshProxyFind                = container.Find
	sshProxyLoginPATH           = func() string { return sshbridge.LoginPATH(os.Getenv("SHELL")) }
)

// adoptLoginPATH puts the login shell's PATH ahead of the PATH sshd gave
// ssh-proxy, so host tool lookups (the uv grant check, tool layer
// pass-through, the link agent registration) see the same directories as
// a terminal session on this host.
func adoptLoginPATH() {
	if login := sshProxyLoginPATH(); login != "" {
		_ = os.Setenv("PATH", sshbridge.MergePATH(login, os.Getenv("PATH")))
	}
}

// sshProxyRefusal is a failure reported in the handshake.
type sshProxyRefusal struct {
	code sshbridge.Code
	msg  string
	exit int
}

func (r *sshProxyRefusal) Error() string { return string(r.code) + ": " + r.msg }

func refuse(code sshbridge.Code, exit int, format string, a ...any) *sshProxyRefusal {
	return &sshProxyRefusal{code: code, msg: fmt.Sprintf(format, a...), exit: exit}
}

const sshProxyUsage = "usage: agentbox ssh-proxy [--check] --target <workspace path, workspace ID, container name or ID> [--user USER]"

// proxyArgs is the parsed ssh-proxy command line.
type proxyArgs struct {
	check  bool
	host   bool // --host: the host shell of a [[remote]] entry (local only)
	target string
	user   string
	// workspace, profile and name select the [[remote]] entry for --host;
	// the process re-reads it, so no secret is on the command line.
	workspace, profile, name string
}

// parseProxyArgs accepts
//
//	ssh-proxy [--check] --target T [--user U]
//	ssh-proxy --host --workspace ROOT [--profile P] --name NAME
//
// with options in any order. Values are validated with the grant rules.
func parseProxyArgs(args []string) (proxyArgs, bool) {
	var a proxyArgs
	seen := map[string]bool{}
	for i := 0; i < len(args); i++ {
		flag := args[i]
		if seen[flag] {
			return a, false
		}
		seen[flag] = true
		switch flag {
		case "--check":
			a.check = true
			continue
		case "--host":
			a.host = true
			continue
		case "--target", "--user", "--workspace", "--profile", "--name":
		default:
			return a, false
		}
		if i+1 >= len(args) {
			return a, false
		}
		v := args[i+1]
		i++
		switch flag {
		case "--target":
			if grants.ValidTarget(v) != nil {
				return a, false
			}
			a.target = v
		case "--user":
			if grants.ValidUser(v) != nil {
				return a, false
			}
			a.user = v
		case "--workspace":
			if !filepath.IsAbs(v) {
				return a, false
			}
			a.workspace = v
		case "--profile":
			if v == "" || strings.HasPrefix(v, "-") {
				return a, false
			}
			a.profile = v
		case "--name":
			if v == "" || strings.HasPrefix(v, "-") {
				return a, false
			}
			a.name = v
		}
	}
	if a.host {
		return a, !a.check && a.target == "" && a.user == "" && a.workspace != "" && a.name != ""
	}
	return a, a.target != "" && a.workspace == "" && a.profile == "" && a.name == ""
}

// cmdSSHProxy implements the internal `agentbox ssh-proxy`: the fixed
// entry a bridge runs on the target's host, locally from the reaper or
// through the outer ssh (docs/plans/261221-remote.md §3). stdout carries
// exactly one handshake line (sshbridge.WriteHandshake) and then, on
// success, the SSH server this process runs (package sshd). Everything
// else (progress, notices, errors) goes to stderr.
//
// --target is resolved by resolveProxyTarget: a workspace is woken
// through the same entry as `agentbox exec` (session lock,
// EnsureHeldRegister with an exec lock named "ssh"), refusing instead of
// performing maintenance (sshProxyEnsureError); any other container is
// served with the generic executor (cmdSSHProxyContainer).
func cmdSSHProxy(args []string, stdout, stderr io.Writer) int {
	a, ok := parseProxyArgs(args)
	if !ok {
		fmt.Fprintf(stderr, "agentbox: ssh-proxy: %s\n", sshProxyUsage)
		_ = sshbridge.WriteHandshake(stdout, sshbridge.Fail(sshbridge.CodeInternal, sshProxyUsage))
		return 2
	}
	switch {
	case a.host:
		return cmdSSHProxyHost(a, stdout, stderr)
	case a.check:
		return cmdSSHProxyCheck(a, stdout, stderr)
	}
	adoptLoginPATH()
	t, ref := resolveProxyTarget(a.target)
	if ref == nil && t.ws && a.user != "" {
		ref = refuse(sshbridge.CodeConfig, 95, "user applies only to non-workspace containers; %s is a workspace, remove user from the [[remote]] entry", a.target)
	}
	if ref != nil {
		execID := session.NewExecID()
		cat := "agentbox"
		if ref.exit == 95 {
			cat = "config"
		}
		_ = logging.Append(logging.Event{Event: "reject", CLI: "ssh", Mode: "remote", Reason: "ssh-proxy", Container: a.target, ExecID: execID, Error: ref.Error(), ErrorCategory: &cat})
		fmt.Fprintf(stderr, "agentbox: ssh-proxy: %s\n", ref.msg)
		_ = sshbridge.WriteHandshake(stdout, sshbridge.Fail(ref.code, ref.msg))
		return ref.exit
	}
	if !t.ws {
		return cmdSSHProxyContainer(t.c, a.user, stdout, stderr)
	}
	return proxyWorkspace(t.root, t.entry, stdout, stderr)
}

// proxyWorkspace serves the managed workspace root.
func proxyWorkspace(root string, entry workspace.Entry, stdout, stderr io.Writer) int {
	execID := session.NewExecID()
	fail := func(root string, r *sshProxyRefusal) int {
		cat := "agentbox"
		if r.exit == 92 {
			cat = "provisioning"
		} else if r.exit == 95 {
			cat = "config"
		}
		_ = logging.Append(logging.Event{Event: "reject", CLI: "ssh", Mode: "managed", Reason: "ssh-proxy", Workspace: root, ExecID: execID, Error: r.Error(), ErrorCategory: &cat})
		fmt.Fprintf(stderr, "agentbox: ssh-proxy: %s\n", r.msg)
		_ = sshbridge.WriteHandshake(stdout, sshbridge.Fail(r.code, r.msg))
		return r.exit
	}
	cfg, err := config.Load()
	if err != nil {
		return fail(root, refuse(sshbridge.CodeConfig, 95, "config error: %v; run `%s`", err, confighint.Command(err)))
	}
	if _, err := grants.LoadLists(root, entry.Profile); err != nil {
		return fail(root, refuse(sshbridge.CodeConfig, 95, "grant error: %v; run `%s`", err, confighint.Command(err)))
	}
	id := workspace.ID(root, entry.Profile)
	unlock, err := sshProxyLock(id)
	if err != nil {
		if errors.Is(err, container.ErrMaintenance) {
			return fail(root, refuse(sshbridge.CodeMaintenance, 92, "%v", err))
		}
		return fail(root, refuse(sshbridge.CodeInternal, 92, "%v", err))
	}
	defer unlock()

	input := container.HostInput()
	var release func()
	c, _, err := sshProxyEnsure(root, entry.Profile, cfg.Image.Ref(), stderr, func(c *container.Info) error {
		if err := sshProxyCheckContainer(*c); err != nil {
			return err
		}
		var err error
		release, err = session.LockExecAs(c.RunRW(), execID, "ssh")
		return err
	}, input)
	if release != nil {
		defer release()
	}
	if err != nil {
		return fail(root, sshProxyEnsureError(err))
	}
	if _, report, err := sshProxyRefresh(*c, input); err != nil {
		if errors.Is(err, tools.ErrInterrupted) {
			return fail(root, refuse(sshbridge.CodeInternal, 130, "tool download interrupted"))
		}
		return fail(root, refuse(sshbridge.CodeInternal, 92, "cannot refresh host tools and package configuration: %v", err))
	} else {
		for _, w := range report.Warnings {
			fmt.Fprintln(stderr, "agentbox: "+w)
		}
	}
	removeSidecar, err := writeInboundSidecar(c.RunRW(), execID, root)
	if err != nil {
		return fail(root, refuse(sshbridge.CodeInternal, 92, "cannot record the inbound session: %v", err))
	}
	defer removeSidecar()

	// From here on stdout belongs to the byte stream.
	if err := sshbridge.WriteHandshake(stdout, sshbridge.OK(execID)); err != nil {
		fmt.Fprintf(stderr, "agentbox: ssh-proxy: %v\n", err)
		return 1
	}
	start := time.Now()
	code, err := sshProxyExec(*c, root, execID, sshProxyStdin, stdout, stderr)
	event := logging.Event{Event: "session", CLI: "ssh", Mode: "managed", Reason: "ssh-proxy", Workspace: root, WorkspaceID: c.WorkspaceID(), Container: c.Name, Profile: entry.Profile, ExecID: execID, DurationMs: time.Since(start).Milliseconds()}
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

// errHelperTooOld marks a container whose helper lacks the session entries
// ssh-proxy runs (sshbridge.MinHelperProtocol).
type errHelperTooOld struct{ have int }

func (e *errHelperTooOld) Error() string {
	return fmt.Sprintf("container helper protocol %d is too old for the ssh bridge (needs %d); run `agentbox upgrade`", e.have, sshbridge.MinHelperProtocol)
}

// errMigrate marks a container in an earlier layout that `agentbox
// upgrade` migrates; local sessions still run there, the bridge does not.
var errMigrate = errors.New("container uses an earlier run-directory layout; run `agentbox upgrade` to migrate it")

// sshProxyCheckContainer runs inside the provisioning lock, before the
// exec lock is taken: the bridge needs a current layout and a helper with
// the session entries (sshbridge.MinHelperProtocol).
func sshProxyCheckContainer(c container.Info) error {
	if c.LegacyLayout() || !c.SplitRun() {
		return errMigrate
	}
	p, err := sshProxyProtocol(c)
	if err != nil {
		return err
	}
	if p < sshbridge.MinHelperProtocol {
		return &errHelperTooOld{have: p}
	}
	return nil
}

// sshProxyEnsureError maps a failed wake-up to a handshake refusal.
//
// EnsureHeldRegister never replaces a container: it creates a missing
// one, starts a stopped one, and otherwise refuses on an unfinished
// maintenance journal (OperationError), unsupported old state
// (OldFormatError), a container removed outside Agentbox
// (ErrActiveMissing) or any blocking assessment finding (BlockedError).
// Those are `upgrade`. Non-blocking pending changes (a newer image
// revision, grant drift) only print the usual hint to stderr and the
// bridge proceeds, exactly as a local session would.
func sshProxyEnsureError(err error) *sshProxyRefusal {
	var helper *errHelperTooOld
	var grantErr *grants.FileError
	var proxyErr *container.ProxyConfigError
	var opErr *container.OperationError
	var oldErr *container.OldFormatError
	var blocked *container.BlockedError
	msg := strings.Join(strings.Fields(err.Error()), " ")
	switch {
	case errors.As(err, &helper):
		return refuse(sshbridge.CodeHelper, 92, "%s", msg)
	case errors.Is(err, errMigrate):
		return refuse(sshbridge.CodeUpgrade, 92, "%s", msg)
	case errors.Is(err, container.ErrMaintenance):
		return refuse(sshbridge.CodeMaintenance, 92, "%s", msg)
	case errors.As(err, &grantErr), errors.As(err, &proxyErr):
		return refuse(sshbridge.CodeConfig, 95, "%s; run `%s`", msg, confighint.Command(err))
	case errors.As(err, &opErr), errors.As(err, &oldErr), errors.As(err, &blocked), errors.Is(err, container.ErrActiveMissing):
		return refuse(sshbridge.CodeUpgrade, 92, "%s", msg)
	case errors.Is(err, tools.ErrInterrupted):
		return refuse(sshbridge.CodeInternal, 130, "tool download interrupted")
	}
	return refuse(sshbridge.CodeInternal, 92, "failed to start the workspace container: %s", msg)
}

// resolveSSHWorkspace maps a workspace path target (absolute or "~/")
// to a managed workspace root. Docker is not consulted.
func resolveSSHWorkspace(arg string) (string, workspace.Entry, *sshProxyRefusal) {
	entries, err := workspace.Entries()
	if err != nil {
		return "", workspace.Entry{}, refuse(sshbridge.CodeInternal, 1, "cannot read workspace state: %v", err)
	}
	if rest, ok := strings.CutPrefix(arg, "~/"); ok {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", workspace.Entry{}, refuse(sshbridge.CodeInternal, 1, "cannot resolve ~: %v", err)
		}
		arg = filepath.Join(home, rest)
	}
	if !filepath.IsAbs(arg) {
		return "", workspace.Entry{}, refuse(sshbridge.CodeNoWorkspace, 1, "%q is not an absolute path", arg)
	}
	canonical, err := workspace.Canonicalize(arg)
	if err != nil {
		return "", workspace.Entry{}, refuse(sshbridge.CodeNoWorkspace, 1, "no directory %s on this host", arg)
	}
	if e, ok := entries[canonical]; ok {
		return canonical, e, nil
	}
	roots := make([]string, 0, len(entries))
	for r := range entries {
		roots = append(roots, r)
	}
	if root := workspace.MatchManagedRoot(canonical, roots); root != "" {
		return "", workspace.Entry{}, refuse(sshbridge.CodeNoWorkspace, 1, "%s is inside managed workspace %s; name the workspace root", canonical, root)
	}
	return "", workspace.Entry{}, refuse(sshbridge.CodeUnmanaged, 1, "%s is not a managed workspace; run `agentbox manage %s`", canonical, canonical)
}

// writeInboundSidecar records the inbound session at exec/<id>.ssh.json
// through a handle confined to the container-writable run directory.
func writeInboundSidecar(runRW, execID, root string) (func(), error) {
	data, err := json.Marshal(sshbridge.Inbound{
		Peer:      sshbridge.PeerFromSSHConnection(os.Getenv("SSH_CONNECTION")),
		Workspace: root,
		Started:   time.Now().UTC(),
		PID:       os.Getpid(),
	})
	if err != nil {
		return nil, err
	}
	d, err := rundir.Open(runRW)
	if err != nil {
		return nil, err
	}
	rel := paths.GuestExecDirName + "/" + execID + sshbridge.InboundSuffix
	if err := d.WriteFile(rel, data, 0o644); err != nil {
		d.Close()
		return nil, err
	}
	return func() { _ = d.Remove(rel); _ = d.Close() }, nil
}

// serveWorkspace runs the SSH server in this process on stdin/stdout
// with the workspace executor: every session channel is a docker exec of
// agentbox-exec in the workspace container (docs/plans/261221-remote.md
// §3.1), and port forwarding runs agentbox-exec --netns-relay there.
// TERM/INT/HUP end the connection gracefully (the executor's hangup:
// SIGHUP, grace, detached-process report in exec/<id>.detached); a
// SIGKILL is covered by the reaper, whose --kill of the released exec
// lock runs the same hangup in the container.
func serveWorkspace(c container.Info, root, execID string, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	ex := &dockerexec.WS{
		Docker:    sshProxyDocker,
		Container: c.ID,
		Dir:       root,
		ExecID:    execID,
		Helper:    container.GuestExecBin,
		Log:       stderr,
	}
	var fwd sshd.Forwarder
	if l, err := netrelay.Select(context.Background(), c.ID, true, ""); err != nil {
		fmt.Fprintf(stderr, "agentbox: ssh-proxy: port forwarding unavailable: %v\n", err)
	} else {
		client := netrelay.NewClient(l)
		defer client.Close()
		fwd = client
	}
	return serveSSH(ex, fwd, stdin, stdout, stderr)
}

// serveSSH serves one SSH connection on stdio until it ends or a
// termination signal arrives; it returns 128+N after signal N. fwd may
// be nil (forwarding refused).
func serveSSH(ex sshd.Executor, fwd sshd.Forwarder, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
	defer signal.Stop(sigCh)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var killedBy atomic.Int32
	go func() {
		select {
		case s := <-sigCh:
			if sc, ok := s.(syscall.Signal); ok {
				killedBy.Store(int32(sc))
			}
			cancel()
		case <-ctx.Done():
		}
	}()
	err := sshd.Serve(ctx, &stdioConn{r: stdin, w: stdout}, sshd.Options{Executor: ex, Forwarder: fwd, Log: stderr})
	if s := killedBy.Load(); s > 0 {
		return 128 + int(s), nil
	}
	if err != nil {
		return 0, &session.ProvisionError{Cause: err.Error()}
	}
	return 0, nil
}

// stdioConn is ssh-proxy's stdin/stdout as one stream.
type stdioConn struct {
	r io.Reader
	w io.Writer
}

func (s *stdioConn) Read(p []byte) (int, error)  { return s.r.Read(p) }
func (s *stdioConn) Write(p []byte) (int, error) { return s.w.Write(p) }
func (s *stdioConn) Close() error {
	if c, ok := s.w.(io.Closer); ok {
		_ = c.Close()
	}
	return nil
}

// SSHCheckID is the exec-ID token of a successful `ssh-proxy --check`
// handshake; no session is started.
const SSHCheckID = "check"

// cmdSSHProxyCheck implements `agentbox ssh-proxy --check --target T
// [--user U]`, run by `agentbox remote check` on the target's host. It
// resolves the target and reports whether ssh-proxy would accept it,
// without creating, starting or registering anything: one handshake line
// (ok with the token "check", or the refusal ssh-proxy would send), then
// on success key=value lines: kind, workspace or container, state,
// helper, shell, sftp, forward, warning (repeated) and version.
func cmdSSHProxyCheck(a proxyArgs, stdout, stderr io.Writer) int {
	fail := func(r *sshProxyRefusal) int {
		_ = sshbridge.WriteHandshake(stdout, sshbridge.Fail(r.code, r.msg))
		return r.exit
	}
	adoptLoginPATH()
	t, ref := resolveProxyTarget(a.target)
	if ref != nil {
		return fail(ref)
	}
	if !t.ws {
		return checkContainerTarget(t.c, a.user, stdout, stderr)
	}
	if a.user != "" {
		return fail(refuse(sshbridge.CodeConfig, 95, "user applies only to non-workspace containers; %s is a workspace, remove user from the [[remote]] entry", a.target))
	}
	root, entry := t.root, t.entry
	if _, err := config.Load(); err != nil {
		return fail(refuse(sshbridge.CodeConfig, 95, "config error: %v; run `%s`", err, confighint.Command(err)))
	}
	if _, err := grants.LoadLists(root, entry.Profile); err != nil {
		return fail(refuse(sshbridge.CodeConfig, 95, "grant error: %v; run `%s`", err, confighint.Command(err)))
	}
	id := workspace.ID(root, entry.Profile)
	// A shared probe of the maintain lock, released at once: maintenance
	// holds it exclusively.
	unlock, err := sshProxyLock(id)
	if err != nil {
		if errors.Is(err, container.ErrMaintenance) {
			return fail(refuse(sshbridge.CodeMaintenance, 92, "%v", err))
		}
		return fail(refuse(sshbridge.CodeInternal, 92, "%v", err))
	}
	_ = unlock()
	c, err := sshProxyFind(id)
	if err != nil {
		return fail(sshProxyEnsureError(err))
	}
	// The full validation a connection's wake-up runs, including host
	// prerequisites (uv, conda, gpu), against the existing conda prefix.
	if _, err := grants.LoadWithConda(root, entry.Profile, container.RecordedCondaPrefix(c)); err != nil {
		return fail(refuse(sshbridge.CodeConfig, 95, "grant error: %v; run `%s`", err, confighint.Command(err)))
	}
	state, helper := "missing (created on first connect)", ""
	if c != nil {
		state = c.State
		if err := sshProxyCheckContainer(*c); err != nil {
			return fail(sshProxyEnsureError(err))
		}
		if p, err := sshProxyProtocol(*c); err == nil {
			helper = fmt.Sprint(p)
		}
	}
	if err := sshbridge.WriteHandshake(stdout, sshbridge.OK(SSHCheckID)); err != nil {
		fmt.Fprintf(stderr, "agentbox: ssh-proxy: %v\n", err)
		return 1
	}
	fmt.Fprintf(stdout, "kind=workspace\nworkspace=%s\nstate=%s\n", root, state)
	if helper != "" {
		fmt.Fprintf(stdout, "helper=%s\n", helper)
	}
	fmt.Fprintf(stdout, "shell=yes\nsftp=built-in\nforward=exec\nversion=%s\n", version)
	return 0
}
