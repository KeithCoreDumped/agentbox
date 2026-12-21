package cli

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"sync"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/KeithCoreDumped/agentbox/internal/auxfiles"
	"github.com/KeithCoreDumped/agentbox/internal/buildid"
	"github.com/KeithCoreDumped/agentbox/internal/container"
	"github.com/KeithCoreDumped/agentbox/internal/grants"
	"github.com/KeithCoreDumped/agentbox/internal/sshbridge"
	"github.com/KeithCoreDumped/agentbox/internal/workspace"
)

// Test hooks for `agentbox remote`.
var (
	// sshRunner runs ssh and local agentbox probes (`ssh-proxy --check`).
	sshRunner          sshbridge.Runner = sshbridge.ExecRunner
	sshListContainers                   = container.List
	sshStatus                           = container.SSHStatus
	sshAppliedProtocol                  = container.AppliedProtocol
	sshDisconnectLocal                  = container.SSHDisconnectLocal
	sshInbound                          = container.InboundSSHSessions
	sshRemoteInbound                    = sshbridge.RemoteInboundSessions
	sshKillExec                         = container.KillExec
	sshTermPID                          = func(pid int) error { return syscall.Kill(pid, syscall.SIGTERM) }
	sshWaitDetached                     = container.WaitDetached
	sshDisconnectWait                   = 6 * time.Second
	// remoteSelf is this agentbox, which runs local `ssh-proxy --check`.
	remoteSelf = buildid.Self
	// remoteEnsureMaster, remoteRenewMaster and remoteMasterStatus manage
	// and query ssh masters.
	remoteEnsureMaster = sshbridge.EnsureMaster
	remoteRenewMaster  = sshbridge.RenewMaster
	remoteMasterStatus = sshbridge.MasterStatus
	remoteCheckID      = func(ctx context.Context, path string) error { return sshbridge.CheckIdentity(ctx, path) }
	remoteSSHVersion   = sshbridge.OpenSSHVersion
	// remoteCheckTimeout bounds one entry's check; remoteCheckParallel
	// is how many entries run at once.
	remoteCheckTimeout  = 2 * time.Minute
	remoteCheckParallel = 4
)

const remoteUsage = `usage:
  agentbox remote check [-v] [--path P] NAME...|--all   check [[remote]] entries of a workspace
  agentbox remote check [-v] --all-workspaces           check the entries of every managed workspace
  agentbox remote sessions                              list remote sessions and ssh masters on this host
  agentbox remote disconnect NAME|ID|--all              end sessions and list the processes they left running
  agentbox remote disconnect --id ID                    end the session with exactly this ID`

// cmdRemote implements `agentbox remote` (docs/plans/261221-remote.md §4).
func cmdRemote(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprintln(stderr, remoteUsage)
		return 2
	}
	switch args[0] {
	case "check":
		return remoteCheck(args[1:], stdout, stderr)
	case "sessions":
		if len(args) != 1 {
			fmt.Fprintln(stderr, remoteUsage)
			return 2
		}
		return remoteSessions(stdout, stderr)
	case "disconnect":
		return remoteDisconnect(args[1:], stdout, stderr)
	case "help", "--help", "-h":
		fmt.Fprintln(stdout, remoteUsage)
		return 0
	}
	fmt.Fprintln(stderr, remoteUsage)
	return 2
}

// checkArgs is the parsed `remote check` command line.
type checkArgs struct {
	names         []string
	all, allWS, v bool
	path          string
}

func parseRemoteCheck(args []string) (checkArgs, error) {
	var a checkArgs
	for i := 0; i < len(args); i++ {
		switch arg := args[i]; arg {
		case "--all":
			a.all = true
		case "--all-workspaces":
			a.allWS = true
		case "-v", "--verbose":
			a.v = true
		case "--path":
			if i+1 >= len(args) || a.path != "" {
				return a, errors.New("--path takes one workspace path")
			}
			a.path = args[i+1]
			i++
		default:
			if strings.HasPrefix(arg, "-") {
				return a, fmt.Errorf("unknown option %s", arg)
			}
			a.names = append(a.names, arg)
		}
	}
	switch {
	case a.allWS && a.path != "":
		return a, errors.New("--path and --all-workspaces exclude each other")
	case a.allWS && (a.all || len(a.names) > 0):
		return a, errors.New("--all-workspaces checks every entry; do not add names or --all")
	case a.all && len(a.names) > 0:
		return a, errors.New("give entry names or --all, not both")
	case !a.all && !a.allWS && len(a.names) == 0:
		return a, errors.New("name the entries to check, or use --all")
	}
	return a, nil
}

// checkWS is one workspace whose entries are checked.
type checkWS struct {
	root, profile string
	entries       []grants.RemoteGrant
	err           error // grant unreadable
	// local is the local container's side, shared by the entries.
	local      string
	localReady bool
}

// checkRow is the result for one entry.
type checkRow struct {
	ws, name, route string
	failed          bool
	result          string // ok, warn, FAIL
	caps            string
	notes           []string // the failure, then warnings
	details         []string // -v
}

func remoteCheck(args []string, stdout, stderr io.Writer) int {
	a, err := parseRemoteCheck(args)
	if err != nil {
		fmt.Fprintf(stderr, "Agentbox: remote check: %v\n%s\n", err, remoteUsage)
		return 2
	}
	var wss []*checkWS
	if a.allWS {
		entries, err := workspace.Entries()
		if err != nil {
			fmt.Fprintf(stderr, "Agentbox: %v\n", err)
			return 1
		}
		for root, e := range entries {
			wss = append(wss, &checkWS{root: root, profile: e.Profile})
		}
		sort.Slice(wss, func(i, j int) bool { return wss[i].root < wss[j].root })
	} else {
		var pathArgs []string
		if a.path != "" {
			pathArgs = []string{a.path}
		}
		root, _, entry, err := resolveManaged(pathArgs)
		if err != nil {
			fmt.Fprintf(stderr, "Agentbox: %v\n", err)
			return 1
		}
		wss = []*checkWS{{root: root, profile: entry.Profile}}
	}
	type job struct {
		ws *checkWS
		g  grants.RemoteGrant
	}
	var jobs []job
	var rows []*checkRow
	for _, w := range wss {
		w.entries, w.err = grants.LoadRemote(w.root, w.profile)
		if w.err != nil {
			rows = append(rows, &checkRow{ws: w.root, name: "-", route: "-", failed: true, result: "FAIL", notes: []string{"grant error: " + w.err.Error() + " (run agentbox grant check)"}})
			continue
		}
		selected := w.entries
		if len(a.names) > 0 {
			selected = nil
			for _, n := range a.names {
				g, ok := grants.FindRemote(w.entries, n)
				if !ok {
					rows = append(rows, &checkRow{ws: w.root, name: n, route: "-", failed: true, result: "FAIL", notes: []string{"no [[remote]] entry " + n + " in the grant (agentbox grant edit)"}})
					continue
				}
				selected = append(selected, g)
			}
		}
		if len(selected) > 0 {
			w.local, w.localReady = remoteCheckLocal(w.root, w.profile)
		}
		for _, g := range selected {
			jobs = append(jobs, job{w, g})
		}
	}
	if len(jobs) == 0 && len(rows) == 0 {
		fmt.Fprintln(stdout, "no [[remote]] entries")
		return 0
	}
	c := newChecker()
	results := make([]*checkRow, len(jobs))
	sem := make(chan struct{}, remoteCheckParallel)
	var wg sync.WaitGroup
	for i, j := range jobs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			ctx, cancel := context.WithTimeout(context.Background(), remoteCheckTimeout)
			defer cancel()
			results[i] = c.check(ctx, j.ws, j.g)
		}()
	}
	wg.Wait()
	rows = append(rows, results...)
	sort.SliceStable(rows, func(i, j int) bool {
		if rows[i].ws != rows[j].ws {
			return rows[i].ws < rows[j].ws
		}
		return rows[i].name < rows[j].name
	})
	printCheckRows(rows, a.v, stdout)
	for _, r := range rows {
		if r.failed {
			return 1
		}
	}
	return 0
}

func printCheckRows(rows []*checkRow, verbose bool, stdout io.Writer) {
	tw := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "WORKSPACE\tNAME\tROUTE\tRESULT\tCAPABILITIES\tNOTES")
	for _, r := range rows {
		notes := strings.Join(r.notes, "; ")
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n", r.ws, r.name, r.route, r.result, orDash(r.caps), orDash(notes))
	}
	tw.Flush()
	if !verbose {
		return
	}
	for _, r := range rows {
		if len(r.details) == 0 {
			continue
		}
		fmt.Fprintf(stdout, "\n%s %s:\n", r.ws, r.name)
		for _, d := range r.details {
			fmt.Fprintln(stdout, "  "+d)
		}
	}
}

// remoteCheckLocal reports the local container's side of the bridge.
// ready is false when the container cannot open the bridge until the
// user acts (helper or reaper too old); a stopped container or a tunnel
// that the next session restores does not count.
func remoteCheckLocal(root, profile string) (string, bool) {
	c, err := findContainer(root, profile)
	if err != nil || c == nil || !c.Running() {
		return "local container: not running (the bridge comes up with the next session or agentbox exec)", true
	}
	// An old helper cannot serve the bridge whatever the reaper says,
	// and restarting the container does not change that.
	if proto, perr := sshAppliedProtocol(*c); perr == nil && (!c.SplitRun() || proto < auxfiles.BridgeProtocol) {
		return fmt.Sprintf("local container: helper protocol %d predates the ssh bridge; run agentbox upgrade", proto), false
	}
	st, err := sshStatus(*c)
	switch {
	case errors.Is(err, container.ErrReaperTooOld):
		return "local container: the reaper predates the ssh bridge (it is replaced at a session start when no other session runs, or stop the container, then start a session)", false
	case err != nil:
		return "local tunnel: down (no reaper; start a session or agentbox exec to recover)", true
	case !st.BridgeReady:
		return fmt.Sprintf("local container: helper protocol %d predates the ssh bridge; run agentbox upgrade", st.HelperProtocol), false
	}
	return "local tunnel: " + st.Tunnel, true
}

// checker shares ssh masters between entries: one authentication per
// (host, authentication).
type checker struct {
	mu      sync.Mutex
	masters map[string]*masterOnce
	version struct {
		once         sync.Once
		major, minor int
		err          error
	}
}

type masterOnce struct {
	once  sync.Once
	sock  string
	since time.Time
	f     *sshbridge.Failure
	notes []string
	mu    sync.Mutex // serializes renewals
}

func newChecker() *checker { return &checker{masters: map[string]*masterOnce{}} }

// master establishes (once per authentication key) the master for g,
// with the local prechecks: identity usable, OpenSSH new enough for a
// password.
func (c *checker) master(ctx context.Context, d sshbridge.Dest, g grants.RemoteGrant) *masterOnce {
	a := g.Auth()
	key := a.Key(d)
	c.mu.Lock()
	m, ok := c.masters[key]
	if !ok {
		m = &masterOnce{}
		c.masters[key] = m
	}
	c.mu.Unlock()
	m.once.Do(func() {
		if a.Identity != "" {
			if err := remoteCheckID(ctx, a.Identity); err != nil {
				m.f = &sshbridge.Failure{Kind: sshbridge.KindConnect, Detail: err.Error(), ExitCode: -1}
				return
			}
		}
		if a.Password != "" {
			c.version.once.Do(func() { c.version.major, c.version.minor, c.version.err = remoteSSHVersion(ctx) })
			switch {
			case c.version.err != nil:
				m.notes = append(m.notes, "cannot tell the OpenSSH version: "+c.version.err.Error())
			case !sshbridge.PasswordCapable(c.version.major, c.version.minor):
				m.f = &sshbridge.Failure{Kind: sshbridge.KindConnect, Detail: fmt.Sprintf("password login needs OpenSSH 8.4 or later on this host (found %d.%d)", c.version.major, c.version.minor), ExitCode: -1}
				return
			}
		}
		if err := sshbridge.EnsureKnownHosts(); err != nil {
			m.notes = append(m.notes, "agentbox known_hosts is not writable, host keys are not recorded: "+err.Error())
		}
		m.since = time.Now()
		sock, err := remoteEnsureMaster(ctx, d, a)
		if err != nil {
			m.f = masterCheckFailure(ctx, err)
			return
		}
		m.sock = sock
	})
	return m
}

// renew replaces m's master once after a use failed with 255.
func (m *masterOnce) renew(ctx context.Context, d sshbridge.Dest, a sshbridge.Auth, used string) (string, *sshbridge.Failure) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.sock != used {
		return m.sock, nil // another entry renewed it already
	}
	sock, err := remoteRenewMaster(ctx, d, a, m.since)
	if err != nil {
		return "", masterCheckFailure(ctx, err)
	}
	m.sock, m.since = sock, time.Now()
	return sock, nil
}

func masterCheckFailure(ctx context.Context, err error) *sshbridge.Failure {
	var f *sshbridge.Failure
	switch {
	case errors.As(err, &f):
		return f
	case ctx.Err() != nil:
		return &sshbridge.Failure{Kind: sshbridge.KindConnect, Detail: "timed out", ExitCode: -1}
	}
	return &sshbridge.Failure{Kind: sshbridge.KindConnect, Detail: err.Error(), ExitCode: -1}
}

// routeLabel is the ROUTE column: local:target, host:target or
// host (shell).
func routeLabel(g grants.RemoteGrant) string {
	switch g.Route() {
	case grants.RouteLocal:
		return "local:" + g.Target
	case grants.RouteHostShell:
		return g.Host + " (host shell)"
	}
	return g.Host + ":" + g.Target
}

// check runs every check of one entry and never wakes a workspace.
func (c *checker) check(ctx context.Context, w *checkWS, g grants.RemoteGrant) *checkRow {
	r := &checkRow{ws: w.root, name: g.Name, route: routeLabel(g), result: "ok"}
	r.details = append(r.details, w.local)
	fail := func(msg string) *checkRow {
		r.failed, r.result = true, "FAIL"
		r.notes = append([]string{msg}, r.notes...)
		return r
	}
	if !w.localReady {
		defer func() { _ = fail(w.local) }()
	}
	if g.User != "" {
		r.details = append(r.details, "user: "+g.User)
	}
	switch g.Route() {
	case grants.RouteLocal:
		self, err := remoteSelf()
		if err != nil {
			return fail("cannot locate this agentbox: " + err.Error())
		}
		res, err := sshRunner(ctx, append([]string{self}, proxyCheckArgs(g)...), nil)
		if err != nil {
			return fail("cannot run ssh-proxy --check: " + err.Error())
		}
		return c.readProxyCheck(r, g, res, fail)
	}
	d, err := g.Dest()
	if err != nil {
		return fail(err.Error())
	}
	r.details = append(r.details, "authentication: "+g.Auth().Method())
	m := c.master(ctx, d, g)
	r.notes = append(r.notes, m.notes...)
	if m.f != nil {
		return fail(failureNote(m.f, g))
	}
	sock := m.sock
	r.details = append(r.details, "ssh master: up")
	if g.Route() == grants.RouteHostShell {
		res, err := sshRunner(ctx, append(sshbridge.ExecArgv(d, sock, "-T"), "true"), nil)
		if err == nil && res.ExitCode == 255 {
			if s, f := m.renew(ctx, d, g.Auth(), sock); f == nil {
				res, err = sshRunner(ctx, append(sshbridge.ExecArgv(d, s, "-T"), "true"), nil)
			}
		}
		if err != nil || res.ExitCode != 0 {
			return fail(failureNote(sshbridge.SSHFailure(res.ExitCode, string(res.Stderr)), g))
		}
		r.caps = "shell, sftp, forward: ssh"
		r.notes = append(r.notes, "host shell: full access as the login user on "+g.Host)
		r.result = "warn"
		return r
	}
	// Remote target: agentbox path and version, then the remote check.
	path := g.Agentbox
	for attempt := 0; ; attempt++ {
		if g.Agentbox != "" {
			r.details = append(r.details, "remote agentbox: "+path+" (set in the grant)")
			break
		}
		rem, err := sshbridge.Discover(ctx, g.Host, sshbridge.OuterArgvVia(d, sock, sshbridge.ProbeCommand), sshRunner)
		if rem.Path != "" {
			path = rem.Path
			v := rem.Version
			if v == "" {
				v = "version unknown"
			}
			r.details = append(r.details, fmt.Sprintf("remote agentbox: %s (found via %s; %s)", rem.Path, rem.Via, v))
			break
		}
		f := sshbridge.AsFailure(err)
		if attempt == 0 && f.Kind == sshbridge.KindConnect && f.ExitCode == 255 {
			s, rf := m.renew(ctx, d, g.Auth(), sock)
			if rf != nil {
				return fail(failureNote(rf, g))
			}
			sock = s
			continue
		}
		return fail(failureNote(f, g))
	}
	argv := sshbridge.OuterArgvVia(d, sock, sshbridge.RemoteArgsCommand(path, proxyCheckArgs(g)...))
	res, err := sshRunner(ctx, argv, nil)
	if err != nil {
		return fail("cannot run ssh: " + err.Error())
	}
	return c.readProxyCheck(r, g, res, fail)
}

// proxyCheckArgs are the `ssh-proxy --check` arguments for g.
func proxyCheckArgs(g grants.RemoteGrant) []string {
	args := sshbridge.ProxyArgs(g.Target, g.User)
	return append([]string{args[0], "--check"}, args[1:]...)
}

// readProxyCheck interprets the output of `ssh-proxy --check`.
func (c *checker) readProxyCheck(r *checkRow, g grants.RemoteGrant, res sshbridge.Result, fail func(string) *checkRow) *checkRow {
	h, herr := sshbridge.ReadHandshake(bufio.NewReader(bytes.NewReader(res.Stdout)))
	var f *sshbridge.Failure
	switch {
	case errors.Is(herr, sshbridge.ErrNoHandshake):
		f = sshbridge.ExitFailure(res.ExitCode, strings.TrimSpace(string(res.Stderr)))
	case herr != nil:
		f = sshbridge.AsFailure(herr)
		f.Stderr = strings.TrimSpace(string(res.Stderr))
	case !h.OK:
		f = sshbridge.RemoteFailure(h)
	}
	if f != nil {
		return fail(failureNote(f, g))
	}
	info := map[string]string{}
	var warnings []string
	for _, line := range strings.Split(string(res.Stdout), "\n")[1:] {
		k, v, ok := strings.Cut(strings.TrimSpace(line), "=")
		if !ok {
			continue
		}
		v = sshbridge.SanitizeLine(v, 300)
		if k == "warning" {
			warnings = append(warnings, v)
			continue
		}
		info[k] = v
	}
	switch info["kind"] {
	case "workspace":
		d := "workspace " + info["workspace"] + " (container " + info["state"]
		if info["helper"] != "" {
			d += ", helper protocol " + info["helper"]
		}
		r.details = append(r.details, d+")")
	case "container":
		r.details = append(r.details, "container "+info["container"]+" ("+info["state"]+")")
	}
	if v := info["version"]; v != "" {
		r.details = append(r.details, "target host agentbox: "+v)
		if g.Route() == grants.RouteSSH && v != version {
			warnings = append(warnings, "agentbox on "+g.Host+" is "+v+", this host runs "+version+"; install the same version on both")
		}
	}
	var caps []string
	if info["shell"] == "yes" {
		caps = append(caps, "shell")
	}
	if s := info["sftp"]; s != "" {
		caps = append(caps, "sftp: "+s)
	}
	if s := info["forward"]; s != "" {
		caps = append(caps, "forward: "+s)
	}
	r.caps = strings.Join(caps, ", ")
	if len(warnings) > 0 {
		r.notes = append(r.notes, warnings...)
	}
	if len(r.notes) > 0 && !r.failed {
		r.result = "warn"
	}
	return r
}

// failureNote is the NOTES text of a failed check: the error and a
// repair hint.
func failureNote(f *sshbridge.Failure, g grants.RemoteGrant) string {
	f2 := *f
	f2.Stderr = ""
	msg := f2.Error()
	if s := sshbridge.SanitizeLine(f.Stderr, 200); s != "" {
		msg += " [ssh: " + s + "]"
	}
	if h := remoteHint(g, f); h != "" {
		msg += "; " + h
	}
	return msg
}

func remoteHint(g grants.RemoteGrant, f *sshbridge.Failure) string {
	on := "on " + g.Host
	if g.Host == "" {
		on = "on this host"
	}
	switch f.Kind {
	case sshbridge.KindConnect:
		if g.Auth().Method() == "default" {
			return fmt.Sprintf("run `ssh %s true` here; without password or identity in the entry, login must work without prompts (key or agent)", g.Host)
		}
		return "check host, password or identity in the [[remote]] entry"
	case sshbridge.KindHostKey:
		return "verify the new host key before removing the old entry"
	case sshbridge.KindNotFound:
		return fmt.Sprintf("install agentbox %s (default ~/.local/bin/agentbox), or set agentbox in the [[remote]] entry %q", on, g.Name)
	case sshbridge.KindIncompatible:
		return fmt.Sprintf("install this agentbox version (%s) %s", version, on)
	case sshbridge.KindRemote:
		switch f.Code {
		case sshbridge.CodeNoWorkspace:
			return fmt.Sprintf("fix target in the [[remote]] entry %q (agentbox list and docker ps %s)", g.Name, on)
		case sshbridge.CodeNotRunning:
			return "start the container " + on
		case sshbridge.CodeUnmanaged:
			return fmt.Sprintf("run `agentbox manage %s` %s", g.Target, on)
		case sshbridge.CodeUpgrade, sshbridge.CodeHelper:
			return "run the command named above " + on + " (usually agentbox upgrade)"
		case sshbridge.CodeMaintenance:
			return "wait for the maintenance " + on + " to finish; agentbox remote sessions and disconnect there end sessions that keep it waiting"
		case sshbridge.CodeConfig:
			return "fix the configuration " + on + " (agentbox config check, agentbox grant check)"
		}
		return "see agentbox logs " + on
	}
	return ""
}

// sshSessionRow is one line of `agentbox remote sessions`.
type sshSessionRow struct {
	dir, id, peer, target, workspace string
	started                          time.Time
}

// sshOutbound pairs an outbound session with its local container.
type sshOutbound struct {
	c container.Info
	s container.BridgeSession
}

// sshInboundItem pairs an inbound session with its local container.
type sshInboundItem struct {
	c container.Info
	s container.InboundSession
}

// collectSSHSessions queries every running container: outbound sessions
// through its reaper, inbound workspace sessions from exec sidecars; and
// the inbound container and host-shell sessions recorded in the state
// directory.
func collectSSHSessions(stderr io.Writer) ([]sshOutbound, []sshInboundItem, []sshbridge.RemoteInbound, error) {
	infos, err := sshListContainers()
	if err != nil {
		return nil, nil, nil, err
	}
	var out []sshOutbound
	var in []sshInboundItem
	for _, c := range infos {
		if !c.Running() {
			continue
		}
		st, err := sshStatus(c)
		if errors.Is(err, container.ErrReaperTooOld) {
			fmt.Fprintf(stderr, "agentbox: warning: %s: the reaper predates the ssh bridge; its outbound sessions are not listed\n", c.Name)
		}
		for _, s := range st.Sessions {
			out = append(out, sshOutbound{c, s})
		}
		ins, err := sshInbound(c)
		if err != nil {
			fmt.Fprintf(stderr, "agentbox: warning: %s: cannot read inbound sessions: %v\n", c.Name, err)
		}
		for _, s := range ins {
			in = append(in, sshInboundItem{c, s})
		}
	}
	other, err := sshRemoteInbound()
	if err != nil {
		fmt.Fprintf(stderr, "agentbox: warning: cannot read %s: %v\n", sshbridge.RemoteInboundDir(), err)
	}
	return out, in, other, nil
}

func outboundTarget(s container.BridgeSession) string {
	switch s.Route {
	case grants.RouteLocal:
		return "local:" + s.Target
	case grants.RouteHostShell:
		return s.Host + " (host shell)"
	}
	return s.Host + ":" + s.Target
}

func remoteSessions(stdout, stderr io.Writer) int {
	out, in, other, err := collectSSHSessions(stderr)
	if err != nil {
		fmt.Fprintf(stderr, "Agentbox: %v\n", err)
		return 1
	}
	var rows []sshSessionRow
	for _, o := range out {
		rows = append(rows, sshSessionRow{"out", o.s.ID, o.s.Name, outboundTarget(o.s), o.c.Workspace(), o.s.Started})
	}
	for _, it := range in {
		s := it.s
		rows = append(rows, sshSessionRow{"in", shortID(s.ExecID), orDash(s.Peer), "workspace", s.Workspace, s.Started})
	}
	for _, s := range other {
		target := s.Kind + " " + s.Target
		rows = append(rows, sshSessionRow{"in", shortID(s.ID), orDash(s.Peer), target, "-", s.Started})
	}
	if len(rows) == 0 {
		fmt.Fprintln(stdout, "no remote sessions")
	} else {
		sort.SliceStable(rows, func(i, j int) bool { return rows[i].started.Before(rows[j].started) })
		tw := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
		fmt.Fprintln(tw, "DIRECTION\tID\tNAME/PEER\tTARGET\tWORKSPACE\tSTARTED")
		for _, r := range rows {
			started := "-"
			if !r.started.IsZero() {
				started = r.started.Local().Format("2006-01-02 15:04")
			}
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n", r.dir, r.id, r.peer, r.target, r.workspace, started)
		}
		tw.Flush()
	}
	printMasters(stdout)
	return 0
}

// printMasters lists the ssh masters of every managed workspace's
// [[remote]] entries with a host, one line per (host, authentication).
func printMasters(stdout io.Writer) {
	entries, err := workspace.Entries()
	if err != nil {
		return
	}
	type master struct{ host, auth, state string }
	seen := map[string]bool{}
	var ms []master
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	for root, e := range entries {
		gs, err := grants.LoadRemote(root, e.Profile)
		if err != nil {
			continue
		}
		for _, g := range gs {
			if g.Host == "" {
				continue
			}
			d, err := g.Dest()
			if err != nil {
				continue
			}
			key := g.Auth().Key(d)
			if seen[key] {
				continue
			}
			seen[key] = true
			_, alive, err := remoteMasterStatus(ctx, d, g.Auth())
			state := "down"
			switch {
			case err != nil:
				state = "unknown: " + err.Error()
			case alive:
				state = "up"
			}
			ms = append(ms, master{d.String(), g.Auth().Method(), state})
		}
	}
	if len(ms) == 0 {
		return
	}
	sort.Slice(ms, func(i, j int) bool { return ms[i].host+ms[i].auth < ms[j].host+ms[j].auth })
	fmt.Fprintln(stdout)
	tw := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "SSH MASTER\tAUTH\tSTATE")
	for _, m := range ms {
		fmt.Fprintf(tw, "%s\t%s\t%s\n", m.host, m.auth, m.state)
	}
	tw.Flush()
}

// sshDisconnectArgs is the parsed `remote disconnect` selector.
type sshDisconnectArgs struct {
	all   bool
	exact bool // --id: match IDs only, in full or by unique prefix
	key   string
}

func parseSSHDisconnect(args []string) (sshDisconnectArgs, error) {
	switch {
	case len(args) == 1 && args[0] == "--all":
		return sshDisconnectArgs{all: true}, nil
	case len(args) == 2 && args[0] == "--id" && args[1] != "" && !strings.HasPrefix(args[1], "-"):
		return sshDisconnectArgs{exact: true, key: args[1]}, nil
	case len(args) == 1 && args[0] != "" && !strings.HasPrefix(args[0], "-"):
		return sshDisconnectArgs{key: args[0]}, nil
	}
	return sshDisconnectArgs{}, errors.New("disconnect takes one of NAME, ID, --id ID or --all")
}

// idMatch accepts the full ID or a prefix of at least 4 characters.
func idMatch(id, key string) bool {
	return id == key || (len(key) >= 4 && strings.HasPrefix(id, key))
}

func (a sshDisconnectArgs) outbound(s container.BridgeSession) bool {
	return a.all || idMatch(s.ID, a.key) || (!a.exact && s.Name == a.key)
}

func (a sshDisconnectArgs) inbound(s container.InboundSession) bool {
	return a.all || idMatch(s.ExecID, a.key)
}

func (a sshDisconnectArgs) other(s sshbridge.RemoteInbound) bool {
	return a.all || idMatch(s.ID, a.key)
}

// remoteDisconnect implements `agentbox remote disconnect`. Outbound
// sessions through ssh are ended on the remote first (the remote
// `agentbox remote disconnect --id` through the master, which prints the
// processes left running), then the local stream is closed. A local
// route's ssh-proxy is ended like an inbound session on this host.
// Inbound workspace sessions are ended by a SIGTERM to their ssh-proxy
// (the exec kill when its pid is unknown or gone); the workspace executor
// disconnects gracefully and reports the detached processes in
// exec/<id>.detached. Inbound container and host-shell sessions get a
// SIGTERM to their ssh-proxy.
func remoteDisconnect(args []string, stdout, stderr io.Writer) int {
	sel, err := parseSSHDisconnect(args)
	if err != nil {
		fmt.Fprintf(stderr, "Agentbox: %v\n%s\n", err, remoteUsage)
		return 2
	}
	out, in, other, err := collectSSHSessions(stderr)
	if err != nil {
		fmt.Fprintf(stderr, "Agentbox: %v\n", err)
		return 1
	}
	var outs []sshOutbound
	covered := map[string]bool{}
	local := map[string]bool{} // proxy session IDs of selected local routes
	for _, o := range out {
		if sel.outbound(o.s) {
			outs = append(outs, o)
			if o.s.Route == grants.RouteSSH {
				covered[o.s.RemoteExecID] = true
			} else {
				local[o.s.RemoteExecID] = true
			}
		}
	}
	var ins []sshInboundItem
	for _, it := range in {
		// A bridge to this same host through ssh shows up on both
		// sides; the outbound disconnect already ends its inbound half.
		if (sel.inbound(it.s) || local[it.s.ExecID]) && !covered[it.s.ExecID] {
			ins = append(ins, it)
		}
	}
	var others []sshbridge.RemoteInbound
	for _, s := range other {
		if (sel.other(s) || local[s.ID]) && !covered[s.ID] {
			others = append(others, s)
		}
	}
	if len(outs) == 0 && len(ins) == 0 && len(others) == 0 {
		fmt.Fprintln(stderr, "Agentbox: no matching remote session (see `agentbox remote sessions`)")
		return 1
	}
	code := 0
	for _, o := range outs {
		fmt.Fprintf(stdout, "out %s: %s -> %s\n", o.s.ID, o.s.Name, outboundTarget(o.s))
		if o.s.Route == grants.RouteSSH {
			if err := disconnectRemoteHalf(o, stdout, stderr); err != nil {
				fmt.Fprintf(stderr, "  remote disconnect failed: %v\n", err)
				code = 1
			}
		}
		if o.s.Route == grants.RouteSSH || !local[o.s.RemoteExecID] || !hasLocalHalf(o.s.RemoteExecID, ins, others) {
			if _, err := sshDisconnectLocal(o.c, o.s.ID); err != nil {
				fmt.Fprintf(stderr, "  cannot close the local stream: %v\n", err)
				code = 1
			}
		}
	}
	for _, it := range ins {
		s := it.s
		fmt.Fprintf(stdout, "in %s: %s (peer %s)\n", shortID(s.ExecID), s.Workspace, orDash(s.Peer))
		type result struct {
			procs []container.DetachedProcess
			found bool
			err   error
		}
		// Watch for the report while the kill runs: the reaper removes
		// <exec-id>.* soon after the session ends.
		ch := make(chan result, 1)
		go func() {
			p, f, e := sshWaitDetached(it.c, s.ExecID, sshDisconnectWait)
			ch <- result{p, f, e}
		}()
		if err := sshEndInbound(s); err != nil {
			fmt.Fprintf(stderr, "  cannot end the session: %v\n", err)
			code = 1
		}
		r := <-ch
		switch {
		case r.err != nil:
			fmt.Fprintf(stderr, "  %v\n", r.err)
		case !r.found:
			fmt.Fprintln(stdout, "  no detached-process report (the session may have ended already)")
		default:
			printDetached(r.procs, stdout)
		}
	}
	for _, s := range others {
		fmt.Fprintf(stdout, "in %s: %s %s (peer %s)\n", shortID(s.ID), s.Kind, s.Target, orDash(s.Peer))
		if s.PID <= 1 {
			fmt.Fprintln(stderr, "  no ssh-proxy pid recorded")
			code = 1
			continue
		}
		if err := sshTermPID(s.PID); err != nil {
			fmt.Fprintf(stderr, "  cannot end the session: %v\n", err)
			code = 1
		}
	}
	return code
}

// hasLocalHalf reports whether the local ssh-proxy of a local route is
// among the selected inbound sessions, whose end closes the stream.
func hasLocalHalf(id string, ins []sshInboundItem, others []sshbridge.RemoteInbound) bool {
	for _, it := range ins {
		if it.s.ExecID == id {
			return true
		}
	}
	for _, s := range others {
		if s.ID == id {
			return true
		}
	}
	return false
}

// disconnectRemoteHalf runs `agentbox remote disconnect --id` on the
// remote host through the master of the outbound session's grant entry
// and prints what it reports.
func disconnectRemoteHalf(o sshOutbound, stdout, stderr io.Writer) error {
	gs, err := grants.LoadRemote(o.c.Workspace(), o.c.Profile())
	if err != nil {
		return fmt.Errorf("grant unreadable: %w", err)
	}
	g, ok := grants.FindRemote(gs, o.s.Name)
	if !ok || g.Host != o.s.Host {
		return fmt.Errorf("the [[remote]] entry %s changed; only the local stream is closed", o.s.Name)
	}
	d, err := g.Dest()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	sock, err := remoteEnsureMaster(ctx, d, g.Auth())
	if err != nil {
		return err
	}
	argv := sshbridge.OuterArgvVia(d, sock, sshbridge.RemoteArgsCommand(o.s.RemoteAgentbox, "remote", "disconnect", "--id", o.s.RemoteExecID))
	res, err := sshRunner(ctx, argv, nil)
	if err != nil {
		return err
	}
	for _, line := range strings.Split(strings.TrimRight(string(res.Stdout), "\n"), "\n") {
		if line = sshbridge.SanitizeLine(line, 400); line != "" {
			fmt.Fprintln(stdout, "  "+line)
		}
	}
	if res.ExitCode != 0 {
		return fmt.Errorf("exit %d: %s", res.ExitCode, sshbridge.SanitizeLine(string(res.Stderr), 400))
	}
	return nil
}

// sshEndInbound asks the ssh-proxy serving s to disconnect. The sidecar is
// listed only while its exec lock is held, i.e. while that ssh-proxy
// runs, so its pid is current; the in-container --kill is the fallback.
func sshEndInbound(s container.InboundSession) error {
	if s.PID > 1 && sshTermPID(s.PID) == nil {
		return nil
	}
	return sshKillExec(s.ID, s.ExecID)
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

func printDetached(procs []container.DetachedProcess, stdout io.Writer) {
	if len(procs) == 0 {
		fmt.Fprintln(stdout, "  no detached processes")
		return
	}
	fmt.Fprintln(stdout, "  detached processes left running:")
	for _, p := range procs {
		fmt.Fprintf(stdout, "    %d %s\n", p.PID, sshbridge.SanitizeLine(p.Cmd, 300))
	}
}
