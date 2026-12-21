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
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/KeithCoreDumped/agentbox/internal/auxfiles"
	"github.com/KeithCoreDumped/agentbox/internal/container"
	"github.com/KeithCoreDumped/agentbox/internal/grants"
	"github.com/KeithCoreDumped/agentbox/internal/sshbridge"
)

// Test hooks for `agentbox ssh`.
var (
	sshRunner          sshbridge.Runner = sshbridge.ExecRunner
	sshListContainers                   = container.List
	sshStatus                           = container.SSHStatus
	sshAppliedProtocol                  = container.AppliedProtocol
	sshDisconnectLocal                  = container.SSHDisconnectLocal
	sshInbound                          = container.InboundSSHSessions
	sshKillExec                         = container.KillExec
	sshTermPID                          = func(pid int) error { return syscall.Kill(pid, syscall.SIGTERM) }
	sshWaitDetached                     = container.WaitDetached
	sshCheckTimeout                     = 3 * time.Minute
	sshDisconnectWait                   = 6 * time.Second
)

const sshUsage = `usage:
  agentbox ssh check NAME [PATH]          probe the [[ssh]] entry NAME of the workspace end to end
  agentbox ssh sessions                   list outbound and inbound ssh bridge sessions on this host
  agentbox ssh disconnect NAME|ID|--all   end bridge sessions and list the processes they left running
  agentbox ssh disconnect --id ID         end the session with exactly this ID`

// cmdSSH implements `agentbox ssh` (docs/plans/261216-ssh-bridge.md §3).
func cmdSSH(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprintln(stderr, sshUsage)
		return 2
	}
	switch args[0] {
	case "check":
		return sshCheck(args[1:], stdout, stderr)
	case "sessions":
		if len(args) != 1 {
			fmt.Fprintln(stderr, sshUsage)
			return 2
		}
		return sshSessions(stdout, stderr)
	case "disconnect":
		return sshDisconnect(args[1:], stdout, stderr)
	case "help", "--help", "-h":
		fmt.Fprintln(stdout, sshUsage)
		return 0
	}
	fmt.Fprintln(stderr, sshUsage)
	return 2
}

// sshCheck implements `agentbox ssh check NAME [PATH]`: it rediscovers the
// remote agentbox (unless the grant names it), then asks the remote
// `ssh-proxy --check` whether it would accept the workspace. Nothing is
// started on either side.
func sshCheck(args []string, stdout, stderr io.Writer) int {
	if len(args) < 1 || len(args) > 2 || strings.HasPrefix(args[0], "-") {
		fmt.Fprintln(stderr, sshUsage)
		return 2
	}
	name := args[0]
	root, _, entry, err := resolveManaged(args[1:])
	if err != nil {
		fmt.Fprintf(stderr, "Agentbox: %v\n", err)
		return 1
	}
	entries, err := grants.LoadSSH(root, entry.Profile)
	if err != nil {
		fmt.Fprintf(stderr, "Agentbox: grant error: %v\nhint: run `agentbox grant check`\n", err)
		return 95
	}
	g, ok := grants.FindSSH(entries, name)
	if !ok {
		fmt.Fprintf(stderr, "Agentbox: no [[ssh]] entry named %q in the grant of %s\n", name, root)
		if len(entries) > 0 {
			names := make([]string, 0, len(entries))
			for _, e := range entries {
				names = append(names, e.Name)
			}
			fmt.Fprintf(stderr, "granted: %s\n", strings.Join(names, ", "))
		}
		fmt.Fprintln(stderr, "hint: add it with `agentbox grant edit`")
		return 1
	}
	fmt.Fprintf(stdout, "ssh %s: host %s, workspace %s\n", g.Name, g.Host, g.Workspace)
	localReady := sshCheckLocal(root, entry.Profile, stdout)

	ctx, cancel := context.WithTimeout(context.Background(), sshCheckTimeout)
	defer cancel()
	path := g.Agentbox
	if path != "" {
		fmt.Fprintf(stdout, "remote agentbox: %s (set in the grant)\n", path)
	} else {
		r, err := sshbridge.Discover(ctx, g.Host, sshRunner)
		if r.Path == "" {
			sshReportFailure(g, sshbridge.AsFailure(err), stdout, stderr)
			return 1
		}
		version := r.Version
		if version == "" {
			version = "version unknown"
		}
		fmt.Fprintf(stdout, "remote agentbox: %s (found via %s; %s)\n", r.Path, r.Via, version)
		path = r.Path
	}
	argv := sshbridge.OuterArgv(g.Host, sshbridge.RemoteArgsCommand(path, sshbridge.ProxyVerb, "--check", g.Workspace))
	res, err := sshRunner(ctx, argv, nil)
	if err != nil {
		fmt.Fprintf(stderr, "Agentbox: cannot run ssh: %v\n", err)
		return 1
	}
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
		sshReportFailure(g, f, stdout, stderr)
		return 1
	}
	info := map[string]string{}
	for _, line := range strings.Split(string(res.Stdout), "\n")[1:] {
		if k, v, ok := strings.Cut(strings.TrimSpace(line), "="); ok {
			info[k] = sshbridge.SanitizeLine(v, 300)
		}
	}
	detail := "container " + info["container"]
	if info["helper"] != "" {
		detail += ", helper protocol " + info["helper"]
	}
	fmt.Fprintf(stdout, "remote workspace: %s (%s)\n", info["workspace"], detail)
	if v := info["version"]; v != "" {
		fmt.Fprintf(stdout, "remote version: %s\n", v)
	}
	if !localReady {
		fmt.Fprintf(stderr, "error: the remote side is ready, but `ssh %s` fails in the container until the local problem above is fixed\n", g.Name)
		return 1
	}
	fmt.Fprintf(stdout, "ok: `ssh %s` in the container reaches this workspace\n", g.Name)
	return 0
}

// sshCheckLocal reports the local container's side of the bridge. It
// returns false when the container cannot open the bridge until the user
// acts (helper too old, reaper too old); a stopped container or a tunnel
// that the next session restores does not count.
func sshCheckLocal(root, profile string, stdout io.Writer) bool {
	c, err := findContainer(root, profile)
	if err != nil || c == nil || !c.Running() {
		fmt.Fprintln(stdout, "local container: not running (the bridge comes up with the next session or agentbox exec)")
		return true
	}
	// An old helper cannot serve the bridge whatever the reaper says,
	// and restarting the container does not change that.
	if proto, perr := sshAppliedProtocol(*c); perr == nil && (!c.SplitRun() || proto < auxfiles.BridgeProtocol) {
		fmt.Fprintf(stdout, "local container: helper protocol %d predates the ssh bridge; run `agentbox upgrade`\n", proto)
		return false
	}
	st, err := sshStatus(*c)
	switch {
	case errors.Is(err, container.ErrReaperTooOld):
		fmt.Fprintln(stdout, "local tunnel: unknown; the container's reaper predates the ssh bridge (it is replaced at a session start when no other session runs, or stop the container, then start a session)")
		return false
	case err != nil:
		fmt.Fprintln(stdout, "local tunnel: down (no reaper; start a session or agentbox exec to recover)")
	case !st.BridgeReady:
		fmt.Fprintf(stdout, "local tunnel: helper protocol %d predates the ssh bridge; run `agentbox upgrade`\n", st.HelperProtocol)
		return false
	default:
		fmt.Fprintf(stdout, "local tunnel: %s\n", st.Tunnel)
	}
	return true
}

// sshReportFailure prints a failed check with the raw ssh error and a
// repair hint.
func sshReportFailure(g grants.SSHGrant, f *sshbridge.Failure, stdout, stderr io.Writer) {
	stderrTail := f.Stderr
	f2 := *f
	f2.Stderr = ""
	fmt.Fprintf(stderr, "error: %v\n", &f2)
	if stderrTail != "" {
		fmt.Fprintln(stderr, "ssh stderr:")
		for _, line := range strings.Split(stderrTail, "\n") {
			fmt.Fprintln(stderr, "  "+sshbridge.SanitizeLine(line, 300))
		}
	}
	var hint string
	switch f.Kind {
	case sshbridge.KindConnect:
		hint = fmt.Sprintf("run `ssh %s true` on this machine; the bridge runs ssh with BatchMode=yes, so login must work without prompts (key or agent)", g.Host)
	case sshbridge.KindNotFound:
		hint = fmt.Sprintf("install agentbox on %s (the installer default is ~/.local/bin/agentbox), or set agentbox = \"/path/to/agentbox\" in the [[ssh]] entry %q", g.Host, g.Name)
	case sshbridge.KindIncompatible:
		hint = fmt.Sprintf("the agentbox on %s may predate the ssh bridge; update it there, or point agentbox in the [[ssh]] entry %q at a current one", g.Host, g.Name)
	case sshbridge.KindRemote:
		switch f.Code {
		case sshbridge.CodeNoWorkspace:
			hint = fmt.Sprintf("fix workspace in the [[ssh]] entry %q (`agentbox list` on %s shows paths and IDs)", g.Name, g.Host)
		case sshbridge.CodeUnmanaged:
			hint = fmt.Sprintf("run `agentbox manage %s` on %s", g.Workspace, g.Host)
		case sshbridge.CodeUpgrade, sshbridge.CodeHelper:
			hint = fmt.Sprintf("run the command named above on %s (usually `agentbox upgrade`)", g.Host)
		case sshbridge.CodeMaintenance:
			hint = fmt.Sprintf("wait for the maintenance on %s to finish; `agentbox ssh sessions` and `agentbox ssh disconnect` there end bridge sessions that keep it waiting", g.Host)
		case sshbridge.CodeConfig:
			hint = fmt.Sprintf("fix the configuration on %s (`agentbox config check`, `agentbox grant check`)", g.Host)
		default:
			hint = fmt.Sprintf("see `agentbox logs` on %s", g.Host)
		}
	}
	if hint != "" {
		fmt.Fprintln(stderr, "hint: "+hint)
	}
}

// sshSessionRow is one line of `agentbox ssh sessions`.
type sshSessionRow struct {
	dir, id, peer, workspace string
	started                  time.Time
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
// through its reaper, inbound sessions from exec sidecars.
func collectSSHSessions(stderr io.Writer) ([]sshOutbound, []sshInboundItem, error) {
	infos, err := sshListContainers()
	if err != nil {
		return nil, nil, err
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
	return out, in, nil
}

func sshSessions(stdout, stderr io.Writer) int {
	out, in, err := collectSSHSessions(stderr)
	if err != nil {
		fmt.Fprintf(stderr, "Agentbox: %v\n", err)
		return 1
	}
	var rows []sshSessionRow
	for _, o := range out {
		rows = append(rows, sshSessionRow{"out", o.s.ID, o.s.Name + " -> " + o.s.Host + ":" + o.s.RemoteWorkspace, o.c.Workspace(), o.s.Started})
	}
	for _, it := range in {
		s := it.s
		peer := s.Peer
		if peer == "" {
			peer = "-"
		}
		rows = append(rows, sshSessionRow{"in", shortID(s.ExecID), peer, s.Workspace, s.Started})
	}
	if len(rows) == 0 {
		fmt.Fprintln(stdout, "no ssh bridge sessions")
		return 0
	}
	sort.SliceStable(rows, func(i, j int) bool { return rows[i].started.Before(rows[j].started) })
	tw := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "DIRECTION\tID\tNAME/PEER\tWORKSPACE\tSTARTED")
	for _, r := range rows {
		started := "-"
		if !r.started.IsZero() {
			started = r.started.Local().Format("2006-01-02 15:04")
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", r.dir, r.id, r.peer, r.workspace, started)
	}
	tw.Flush()
	return 0
}

// sshDisconnectArgs is the parsed `ssh disconnect` selector.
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

// sshDisconnect implements `agentbox ssh disconnect`. Outbound sessions
// are ended on the remote first (a separate ssh running the remote
// `agentbox ssh disconnect --id`, which prints the processes left
// running), then the local stream is closed. Inbound sessions are ended
// by a SIGTERM to their ssh-proxy (the exec kill when its pid is unknown
// or gone); the workspace executor disconnects gracefully and reports the
// detached processes in exec/<id>.detached.
func sshDisconnect(args []string, stdout, stderr io.Writer) int {
	sel, err := parseSSHDisconnect(args)
	if err != nil {
		fmt.Fprintf(stderr, "Agentbox: %v\n%s\n", err, sshUsage)
		return 2
	}
	out, in, err := collectSSHSessions(stderr)
	if err != nil {
		fmt.Fprintf(stderr, "Agentbox: %v\n", err)
		return 1
	}
	var outs []sshOutbound
	covered := map[string]bool{}
	for _, o := range out {
		if sel.outbound(o.s) {
			outs = append(outs, o)
			covered[o.s.RemoteExecID] = true
		}
	}
	var ins []sshInboundItem
	for _, it := range in {
		// A bridge to this same host shows up on both sides; the
		// outbound disconnect already ends its inbound half.
		if sel.inbound(it.s) && !covered[it.s.ExecID] {
			ins = append(ins, it)
		}
	}
	if len(outs) == 0 && len(ins) == 0 {
		fmt.Fprintln(stderr, "Agentbox: no matching ssh bridge session (see `agentbox ssh sessions`)")
		return 1
	}
	code := 0
	for _, o := range outs {
		fmt.Fprintf(stdout, "out %s: %s -> %s:%s\n", o.s.ID, o.s.Name, o.s.Host, o.s.RemoteWorkspace)
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		argv := sshbridge.OuterArgv(o.s.Host, sshbridge.RemoteArgsCommand(o.s.RemoteAgentbox, "ssh", "disconnect", "--id", o.s.RemoteExecID))
		res, err := sshRunner(ctx, argv, nil)
		cancel()
		switch {
		case err != nil:
			fmt.Fprintf(stderr, "  remote disconnect failed: %v\n", err)
			code = 1
		case res.ExitCode != 0:
			fmt.Fprintf(stderr, "  remote disconnect failed (exit %d): %s\n", res.ExitCode, sshbridge.SanitizeLine(string(res.Stderr), 400))
			code = 1
		}
		for _, line := range strings.Split(strings.TrimRight(string(res.Stdout), "\n"), "\n") {
			if line = sshbridge.SanitizeLine(line, 400); line != "" {
				fmt.Fprintln(stdout, "  "+line)
			}
		}
		if _, err := sshDisconnectLocal(o.c, o.s.ID); err != nil {
			fmt.Fprintf(stderr, "  cannot close the local stream: %v\n", err)
			code = 1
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
	return code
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
