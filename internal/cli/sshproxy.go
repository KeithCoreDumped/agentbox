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
	"sort"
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

// cmdSSHProxy implements the internal `agentbox ssh-proxy <ws>`: the fixed
// entry the outer ssh of an SSH bridge runs on the remote host
// (docs/plans/261216-ssh-bridge.md §6.1). stdout carries exactly one
// handshake line (sshbridge.WriteHandshake) and then, on success, the SSH
// server this process runs (package sshd) with sessions executed in the
// workspace container (serveWorkspace). Everything else (progress,
// notices, errors) goes to stderr.
//
// It wakes the workspace through the same entry as `agentbox exec`
// (session lock, EnsureHeldRegister with an exec lock named "ssh"), but
// refuses instead of performing maintenance: see sshProxyEnsureError.
func cmdSSHProxy(args []string, stdout, stderr io.Writer) int {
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
	if len(args) == 2 && args[0] == "--check" {
		return cmdSSHProxyCheck(args[1], stdout, stderr)
	}
	if len(args) > 0 && args[0] == "--container" {
		return cmdSSHProxyContainer(args[1:], stdout, stderr)
	}
	if len(args) != 1 || args[0] == "" || strings.HasPrefix(args[0], "-") {
		return fail("", refuse(sshbridge.CodeInternal, 2, "usage: agentbox ssh-proxy <workspace path or ID>"))
	}
	adoptLoginPATH()
	root, entry, ref := resolveSSHWorkspace(args[0])
	if ref != nil {
		return fail("", ref)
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
	if _, report, err := refreshExecRuntime(*c, input); err != nil {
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

// resolveSSHWorkspace maps the ssh-proxy argument to a managed workspace:
// an absolute (or ~/) path naming a registered root, or a unique prefix
// (at least 4 hex digits) of a registered workspace ID as shown by
// `agentbox list`. Docker is not consulted.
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
	if filepath.IsAbs(arg) {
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
	prefix := strings.ToLower(arg)
	if len(prefix) < 4 || len(prefix) > 64 || strings.Trim(prefix, "0123456789abcdef") != "" {
		return "", workspace.Entry{}, refuse(sshbridge.CodeNoWorkspace, 1, "%q is neither an absolute path nor a workspace ID (at least 4 hex digits, see `agentbox list`)", arg)
	}
	var matches []string
	for root, e := range entries {
		if strings.HasPrefix(workspace.ID(root, e.Profile), prefix) {
			matches = append(matches, root)
		}
	}
	sort.Strings(matches)
	switch len(matches) {
	case 0:
		return "", workspace.Entry{}, refuse(sshbridge.CodeNoWorkspace, 1, "no managed workspace with ID %s (see `agentbox list`)", prefix)
	case 1:
		return matches[0], entries[matches[0]], nil
	}
	return "", workspace.Entry{}, refuse(sshbridge.CodeNoWorkspace, 1, "workspace ID %s is ambiguous (%s); use a longer ID", prefix, strings.Join(matches, ", "))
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
// §3.1). TERM/INT/HUP end the connection gracefully (the executor's
// hangup: SIGHUP, grace, detached-process report in
// exec/<id>.detached); a SIGKILL is covered by the reaper, whose --kill
// of the released exec lock runs the same hangup in the container.
func serveWorkspace(c container.Info, root, execID string, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	ex := &dockerexec.WS{
		Docker:    sshProxyDocker,
		Container: c.ID,
		Dir:       root,
		ExecID:    execID,
		Helper:    container.GuestExecBin,
		Log:       stderr,
	}
	return serveSSH(ex, stdin, stdout, stderr)
}

// serveSSH serves one SSH connection on stdio until it ends or a
// termination signal arrives; it returns 128+N after signal N.
func serveSSH(ex sshd.Executor, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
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
	err := sshd.Serve(ctx, &stdioConn{r: stdin, w: stdout}, sshd.Options{Executor: ex, Log: stderr})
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

// cmdSSHProxyCheck implements `agentbox ssh-proxy --check <ws>`, run by
// `agentbox ssh check` on the remote host. It resolves the workspace and
// reports whether ssh-proxy would accept it, without creating, starting
// or registering anything: one handshake line (ok with the token
// "check", or the refusal ssh-proxy would send), then on success
// key=value lines (workspace, container, helper, version).
func cmdSSHProxyCheck(arg string, stdout, stderr io.Writer) int {
	fail := func(r *sshProxyRefusal) int {
		_ = sshbridge.WriteHandshake(stdout, sshbridge.Fail(r.code, r.msg))
		return r.exit
	}
	if arg == "" || strings.HasPrefix(arg, "-") {
		return fail(refuse(sshbridge.CodeInternal, 2, "usage: agentbox ssh-proxy --check <workspace path or ID>"))
	}
	adoptLoginPATH()
	root, entry, ref := resolveSSHWorkspace(arg)
	if ref != nil {
		return fail(ref)
	}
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
	fmt.Fprintf(stdout, "workspace=%s\ncontainer=%s\n", root, state)
	if helper != "" {
		fmt.Fprintf(stdout, "helper=%s\n", helper)
	}
	fmt.Fprintf(stdout, "version=%s\n", version)
	return 0
}
