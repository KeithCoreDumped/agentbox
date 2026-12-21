// Package cli implements the `agentbox` management subcommands.
// See docs/design/host-state-and-logging.md §3.
package cli

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/KeithCoreDumped/agentbox/internal/config"
	"github.com/KeithCoreDumped/agentbox/internal/confighint"
	"github.com/KeithCoreDumped/agentbox/internal/container"
	"github.com/KeithCoreDumped/agentbox/internal/grants"
	"github.com/KeithCoreDumped/agentbox/internal/logging"
	"github.com/KeithCoreDumped/agentbox/internal/netrelay"
	"github.com/KeithCoreDumped/agentbox/internal/session"
	"github.com/KeithCoreDumped/agentbox/internal/sshbridge"
	"github.com/KeithCoreDumped/agentbox/internal/tools"
	"github.com/KeithCoreDumped/agentbox/internal/workspace"
)

// version is overridden via -ldflags "-X .../cli.version=...".
var version = "dev"

var refreshExecRuntime = container.RefreshRuntime

// syncSSH pushes the workspace's [[remote]] names to the container
// through its reaper; best-effort.
var syncSSH = container.SyncSSH

const usage = `agentbox — workspace-aware CLI-to-container runtime for coding agents

Workspaces:
  agentbox manage [PATH]                 register PATH (default: cwd); the container is created on first use
  agentbox unmanage [PATH|--id ID] [--yes] [--delete-home]
                                         remove the workspace's container, images, grant and state
  agentbox list                          list workspaces
  agentbox status [PATH] [--details]     show usability, changes and next steps
  agentbox exec [PATH] -- CMD            run a command inside the workspace container
  agentbox stop [PATH]                   stop the workspace container
  agentbox export [PATH|--id ID|--all]   write a workspace archive (or every HOME) to stdout;
                                         the container must be stopped
  agentbox import [--replace] [--yes]    restore an archive from stdin to its original path

Maintenance:
  agentbox grant apply [PATH|--all] [--yes]
                                         apply grant and host changes, keeping the writable layer
  agentbox upgrade [PATH|--all] [--yes]  move to a new image, environment revision or helper; when system
                                         changes fail to replay across epochs, a terminal asks whether to
                                         use the new container anyway; with --yes (never accepts) or no
                                         terminal the old container is restored unchanged
  agentbox reset [PATH] [--yes]          replace the container with a fresh one (discards the writable layer)

Configuration:
  agentbox config path|show|edit|check|apply              global configuration
  agentbox grant path|show|edit|check|apply [PATH|--all]  workspace grant
  agentbox proxy status|stop             shared network proxy
  agentbox logs [--last|-f|--proxy|ID]   execution logs

SSH bridge:
  agentbox remote check NAME...|--all    check the workspace's [[remote]] entries end to end
  agentbox remote sessions               list outbound and inbound remote sessions and ssh masters
  agentbox remote disconnect NAME|ID|--all  end remote sessions and list processes they left running

Host:
  agentbox setup                         link shims to this binary and write the config template
  agentbox pull                          pull the configured base image, its environment manifest and,
                                         when [proxy] is set, the proxy image
  agentbox uninstall [--dry-run] [--yes] [--workspaces] [--delete-home] [--images] [--delete-config]
                                         remove Agentbox in stages: the program (--yes; workspaces keep
                                         working after reinstalling), then workspaces with their state,
                                         tools and cache (--workspaces), every HOME (--delete-home) and
                                         images (--images), both needing --workspaces, and the
                                         configuration (--delete-config); --dry-run lists every stage
  agentbox doctor                        check environment health
  agentbox version                       print version
  agentbox help                          show this help
`

// Run executes the agentbox management CLI and returns the exit code.
func Run(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(stderr, usage)
		return 2
	}

	switch args[0] {
	case "help", "--help", "-h":
		fmt.Fprint(stdout, usage)
		return 0
	case "version", "--version":
		fmt.Fprintf(stdout, "agentbox %s\n", version)
		return 0
	case "manage":
		return cmdManage(args[1:], stdout, stderr)
	case "unmanage":
		return cmdUnmanage(args[1:], stdout, stderr)
	case "list":
		return cmdList(args[1:], stdout, stderr)
	case "status":
		return cmdStatus(args[1:], stdout, stderr)
	case "upgrade":
		return cmdUpgrade(args[1:], stdout, stderr)
	case "pull":
		return cmdPull(args[1:], stdout, stderr)
	case "stop":
		return cmdStop(args[1:], stdout, stderr)
	case "reset":
		return cmdReset(args[1:], stdout, stderr)
	case "exec":
		return cmdExec(args[1:], stdout, stderr)
	case "export":
		return cmdExport(args[1:], stdout, stderr)
	case "import":
		return cmdImport(args[1:], stdout, stderr)
	case "uninstall":
		return cmdUninstall(args[1:], stdout, stderr)
	case "proxy":
		return cmdProxy(args[1:], stdout, stderr)
	case "__proxy-keeper-spawn":
		return container.ProxyKeeperSpawn()
	case "__proxy-keeper":
		return container.RunProxyKeeper()
	case "doctor":
		return cmdDoctor(args[1:], stdout, stderr)
	case "setup":
		return cmdSetup(args[1:], stdout, stderr)
	case "config":
		return cmdConfig(args[1:], stdout, stderr)
	case "grant":
		return cmdGrant(args[1:], stdout, stderr)
	case "logs":
		return cmdLogs(args[1:], stdout, stderr)
	case "remote":
		return cmdRemote(args[1:], stdout, stderr)
	case "ssh":
		fmt.Fprintln(stderr, "Agentbox: `agentbox ssh` was renamed to `agentbox remote` (check, sessions, disconnect)")
		return 2
	// Internal: the fixed entry of a remote bridge, run by the reaper or
	// the outer ssh of another host (docs/plans/261221-remote.md §3); not
	// in help.
	case "ssh-proxy":
		return cmdSSHProxy(args[1:], stdout, stderr)
	// Hidden: SSH_ASKPASS of an agentbox-managed ssh master
	// (docs/plans/261221-remote.md §3.4); run by ssh, never by users.
	case sshbridge.AskpassVerb:
		return sshbridge.RunAskpass(args[1:], stdout, stderr)
	// Hidden internal entrypoints spawned detached by the container
	// provisioning path (docs/design/session-execution.md §4); never user-facing.
	case "__reaper-spawn", "__reaper":
		if len(args) != 2 {
			return 2
		}
		if args[0] == "__reaper-spawn" {
			return container.ReaperSpawn(args[1])
		}
		return container.RunReaper(args[1])
	// Relay into a target network namespace, entered with nsenter by
	// ssh-proxy on rootless Linux (internal/netrelay).
	case netrelay.HostCommand:
		return netrelay.Main()
	// Run by install.sh after replacing the binary: replace an outdated link
	// agent (re-registering running uv containers) and outdated reapers.
	// Best-effort, always exit 0. __link-agent-refresh is the earlier name.
	case "__refresh-daemons", "__link-agent-refresh":
		container.RefreshUVLinks(stderr)
		container.RefreshReapers(stderr)
		return 0
	default:
		fmt.Fprintf(stderr, "Agentbox: unknown command %q\n\n%s", args[0], usage)
		return 2
	}
}

// configFailure reports a configuration error (exit 95) and names the check
// command for the configuration at fault.
func configFailure(err error, root string, stderr io.Writer) int {
	id := session.NewExecID()
	cat := "config"
	_ = logging.Append(logging.Event{Event: "reject", CLI: "agentbox", Mode: "managed", Reason: "management-command", Workspace: root, ExecID: id, Error: err.Error(), ErrorCategory: &cat})
	fmt.Fprintf(stderr, "Agentbox: config error: %v\nhint: run `%s`\ndetails: agentbox logs %s\n", err, confighint.Command(err), shortID(id))
	return 95
}

// resolveManaged maps a PATH argument (default ".") to its canonical
// target path, managed workspace root, and registry entry via
// longest-prefix match — the same rule routing applies to the session
// cwd (docs/design/shim-and-routing.md §6). Keeping target separate from root matters for
// `agentbox exec`: docker exec must use the actual requested directory.
func resolveManaged(args []string) (string, string, workspace.Entry, error) {
	if len(args) > 1 {
		return "", "", workspace.Entry{}, errors.New("takes at most one PATH argument")
	}
	target := "."
	if len(args) == 1 {
		target = args[0]
	}
	canonical, err := workspace.Canonicalize(target)
	if err != nil {
		return "", "", workspace.Entry{}, fmt.Errorf("cannot resolve %q: %w", target, err)
	}
	entries, err := workspace.Entries()
	if err != nil {
		return "", "", workspace.Entry{}, err
	}
	roots := make([]string, 0, len(entries))
	for r := range entries {
		roots = append(roots, r)
	}
	root := workspace.MatchManagedRoot(canonical, roots)
	if root == "" {
		return "", "", workspace.Entry{}, fmt.Errorf("%s is not inside a managed workspace", canonical)
	}
	return root, canonical, entries[root], nil
}

// cmdStop implements `agentbox stop [PATH]` (docs/design/container.md §6).
func cmdStop(args []string, stdout, stderr io.Writer) int {
	root, _, entry, err := resolveManaged(args)
	if err != nil {
		fmt.Fprintf(stderr, "Agentbox: %v\n", err)
		return 1
	}
	if err := container.CheckWritable(workspace.ID(root, entry.Profile)); err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	c, err := container.Find(workspace.ID(root, entry.Profile))
	if err != nil {
		fmt.Fprintf(stderr, "Agentbox: %v\n", err)
		return 1
	}
	if c == nil {
		fmt.Fprintf(stderr, "Agentbox: no container for %s\n", root)
		return 1
	}
	if err := container.Stop(c.ID); err != nil {
		fmt.Fprintf(stderr, "Agentbox: failed to stop %s: %v\n", c.Name, err)
		return 1
	}
	fmt.Fprintf(stdout, "stopped %s\n", c.Name)
	return 0
}

// cmdExec implements `agentbox exec [PATH] -- CMD [ARGS...]`: provision
// the workspace container, then run CMD inside it with the session env
// whitelist (docs/design/session-execution.md §1; docs/design/session-execution.md §2). Provisioning failures exit 92 so they are
// distinguishable from the command's own exit codes (docs/design/session-execution.md §3).
func cmdExec(args []string, stdout, stderr io.Writer) int {
	sep := -1
	for i, a := range args {
		if a == "--" {
			sep = i
			break
		}
	}
	if sep < 0 || sep == len(args)-1 {
		fmt.Fprintf(stderr, "Agentbox: usage: agentbox exec [PATH] -- CMD [ARGS...]\n")
		return 2
	}
	root, execCwd, entry, err := resolveManaged(args[:sep])
	if err != nil {
		fmt.Fprintf(stderr, "Agentbox: %v\n", err)
		return 1
	}
	cfg, cfgErr := config.Load()
	if cfgErr != nil {
		return configFailure(cfgErr, root, stderr)
	}
	lists, err := grants.LoadLists(root, entry.Profile)
	if err != nil {
		return configFailure(err, root, stderr)
	}
	cfg = cfg.WithWorkspace(lists)
	id := workspace.ID(root, entry.Profile)
	unlock, err := container.LockSession(id)
	if err != nil {
		fmt.Fprintf(stderr, "Agentbox: %v\n", err)
		return session.ForwardExit(err)
	}
	defer unlock()
	input := container.HostInput()
	execID := session.NewExecID()
	var release func()
	c, _, err := container.EnsureHeldRegister(root, entry.Profile, cfg.Image.Ref(), stderr, func(c *container.Info) error {
		var err error
		release, err = session.LockExecAs(c.RunRW(), execID, "exec")
		return err
	}, input)
	if release != nil {
		defer release()
	}
	if errors.Is(err, tools.ErrInterrupted) {
		fmt.Fprintf(stderr, "Agentbox: tool download interrupted; nothing was published\nhint: %s\n", tools.MirrorHint)
		return 130
	}
	if err != nil {
		var grantErr *grants.FileError
		var proxyErr *container.ProxyConfigError
		if errors.As(err, &grantErr) || errors.As(err, &proxyErr) {
			return configFailure(err, root, stderr)
		}
		if errors.Is(err, container.ErrActiveMissing) {
			fmt.Fprintf(stderr, "agentbox: %v\n", err)
			return 92
		}
		fmt.Fprintf(stderr,
			"Agentbox: failed to start managed workspace container\nworkspace: %s\ncontainer: %s\ncause: %v\n%s",
			root, workspace.ContainerName(root, entry.Profile), err, container.StartFailureHint(err))
		return 92
	}
	// Running containers still need current host tools and Python broker settings.
	// Match managed CLI invocations before launching the requested command.
	entries, report, err := refreshExecRuntime(*c, input)
	if errors.Is(err, tools.ErrInterrupted) {
		fmt.Fprintf(stderr, "Agentbox: tool download interrupted; nothing was published\nhint: %s\n", tools.MirrorHint)
		return 130
	}
	if err != nil {
		fmt.Fprintf(stderr, "Agentbox: cannot refresh host tools and package configuration: %v\n", err)
		return 92
	}
	for _, warning := range report.Warnings {
		fmt.Fprintln(stderr, "agentbox: "+warning)
	}
	syncSSH(*c, stderr)
	for _, name := range tools.Names {
		if entry := entries[name]; entry.Warning != "" {
			fmt.Fprintf(stderr, "agentbox: %s (using %s %s)\n", entry.Warning, name, entry.Version)
		}
	}
	gw, e := session.PrepareGateway(*c, execID, "exec", os.Environ(), cfg.EnvRules(), nil)
	if e != nil {
		fmt.Fprintln(stderr, e)
		return 92
	}
	defer gw.Revoke()
	for _, w := range gw.Warnings {
		fmt.Fprintln(stderr, "agentbox: "+w)
	}
	if len(gw.Withheld) > 0 {
		fmt.Fprintf(stderr, "agentbox: %s not forwarded: credential gateway is on and does not replace them\n", strings.Join(gw.Withheld, ", "))
	}
	start := time.Now()
	var execReport session.ExecReport
	code, err := session.ExecHeldReport(*c, execID, execCwd, args[sep+1:], gw.Filter(os.Environ()), cfg.EnvRules(), gw.Env, &execReport)
	event := logging.Event{Event: "session", CLI: "exec", Mode: "managed", Reason: "management-command", Workspace: root, WorkspaceID: c.WorkspaceID(), Container: c.Name, Profile: entry.Profile, ExecID: execID, DurationMs: time.Since(start).Milliseconds(), ProxyForward: execReport.ProxyForward, Notices: execReport.Notices, DroppedEnv: session.DroppedProxyEnv(*c, os.Environ(), cfg.EnvRules())}
	if err != nil {
		cat := session.ExecErrorCategory(err)
		event.ErrorCategory = &cat
		event.Error = err.Error()
	} else {
		event.ExitCode = &code
	}
	_ = logging.Append(event)
	for _, n := range execReport.Notices {
		fmt.Fprintf(stderr, "agentbox: %s: %s\n", n.Code, n.Message)
	}
	if err != nil {
		fmt.Fprintf(stderr, "Agentbox: %v\n", err)
		return session.ForwardExit(err)
	}
	return code
}

// underAny reports whether path equals or sits under one of dirs,
// matching on path-element boundaries.
func underAny(path string, dirs []string) bool {
	for _, d := range dirs {
		if path == d || strings.HasPrefix(path, d+string(os.PathSeparator)) {
			return true
		}
	}
	return false
}
