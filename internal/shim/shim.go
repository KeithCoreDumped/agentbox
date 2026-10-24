package shim

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/KeithCoreDumped/agentbox/internal/auxfiles"
	"github.com/KeithCoreDumped/agentbox/internal/claudebridge"
	"github.com/KeithCoreDumped/agentbox/internal/codexbridge"
	"github.com/KeithCoreDumped/agentbox/internal/config"
	"github.com/KeithCoreDumped/agentbox/internal/container"
	"github.com/KeithCoreDumped/agentbox/internal/envstate"
	"github.com/KeithCoreDumped/agentbox/internal/grants"
	"github.com/KeithCoreDumped/agentbox/internal/grokbridge"
	"github.com/KeithCoreDumped/agentbox/internal/logging"
	"github.com/KeithCoreDumped/agentbox/internal/paths"
	"github.com/KeithCoreDumped/agentbox/internal/platform"
	"github.com/KeithCoreDumped/agentbox/internal/routing"
	"github.com/KeithCoreDumped/agentbox/internal/session"
	"github.com/KeithCoreDumped/agentbox/internal/version"
	"github.com/KeithCoreDumped/agentbox/internal/workspace"
	"golang.org/x/term"
)

// Exit codes. 90–99 are reserved for agentbox itself so they can be told
// apart from CLI exit codes; 126/127 follow shell convention.
const (
	exitNotImplemented = 90
	exitRecursion      = 91
	exitProvisioning   = 92
	exitStateError     = 93
	exitNotManaged     = 94
	exitConfig         = 95
	exitCannotExec     = 126
	exitNotFound       = 127

	// maxShimDepth bounds nested shim invocations (design 01 §4).
	maxShimDepth = 3

	// GuestCLIDir is where the managed image's CLIs live. docker exec
	// invokes the real CLI by absolute path so a shim can never be hit
	// in-container (design 01 §4, 03 §1).
	GuestCLIDir = "/usr/local/bin"
)

// Run executes a shim invocation: argv[0] is the managed CLI's name and
// args is the full original argv. It returns the process exit code.
//
// Host passthrough replaces this process with the real CLI
// (syscall.Exec), so it never returns on success.
func Run(role Role, argv []string) int {
	name := string(role)
	cwd, _ := os.Getwd()

	if depth := shimDepth(); depth > maxShimDepth {
		record(name, argv, cwd, "reject", "", string(routing.ReasonDepthLimit), "", "agentbox")
		fmt.Fprintf(os.Stderr, "Agentbox: shim recursion limit exceeded (AGENTBOX_SHIM_DEPTH=%d)\n", depth)
		return exitRecursion
	}

	roots, err := workspace.ManagedRoots()
	if err != nil {
		// Fail closed: with the registry unreadable we cannot tell a
		// managed workspace from an unmanaged one, so a passthrough
		// could silently run outside the sandbox.
		record(name, argv, cwd, "reject", "", string(routing.ReasonStateError), "", "agentbox")
		fmt.Fprintf(os.Stderr, "Agentbox: cannot read workspace state: %v\n", err)
		return exitStateError
	}
	defaultCfg := config.Default()
	decision := routing.Decide(name, argv[1:], os.Getenv, cwd, defaultCfg.Routing.HostCommands[name], roots)
	if decision.Reason == routing.ReasonManagedEnvGuard || (decision.Reason == routing.ReasonModeOverride && decision.Mode == routing.ModeHost) {
		return passthrough(name, argv, decision, cwd, "")
	}
	matchedRoot := workspace.MatchManagedRoot(cwd, roots)
	if canonical, err := workspace.Canonicalize(cwd); err == nil {
		matchedRoot = workspace.MatchManagedRoot(canonical, roots)
	}
	if decision.Mode == routing.ModeHost && decision.Reason != routing.ReasonVersionProbe && matchedRoot == "" {
		return passthrough(name, argv, decision, cwd, "")
	}
	if decision.Mode == routing.ModeManaged && matchedRoot == "" {
		return managed(name, argv, decision, cwd, roots, defaultCfg)
	}
	cfg, cfgErr := config.Load()
	if cfgErr != nil {
		if decision.Reason == routing.ReasonVersionProbe {
			return passthrough(name, argv, decision, cwd, cfgErr.Error())
		}
		id := recordError(name, argv, cwd, "reject", "managed", string(decision.Reason), decision.Workspace, "config", cfgErr.Error())
		fmt.Fprintf(os.Stderr, "Agentbox: config error: %v\nhint: run `agentbox config check`\ndetails: agentbox logs %s\n", cfgErr, id)
		return exitConfig
	}
	decision = routing.Decide(name, argv[1:], os.Getenv, cwd, cfg.Routing.HostCommands[name], roots)

	if decision.Mode == routing.ModeManaged {
		return managed(name, argv, decision, cwd, roots, cfg)
	}
	if decision.Reason == routing.ReasonVersionProbe {
		// Version probes are answered by the managed image when it is
		// present locally; only an absent image falls back to the host
		// (design 01 §8).
		if code, handled := probeImageVersion(name, argv, cwd, cfg); handled {
			return code
		}
	}
	return passthrough(name, argv, decision, cwd, "")
}

// managed runs the CLI inside the workspace's container (design 02 §9,
// 03 §1): provision under the per-workspace flock, then docker exec the
// real CLI by its absolute in-container path. Failures never fall back
// to the host CLI — that would run outside the sandbox the user asked
// for.
func managed(name string, argv []string, d routing.Decision, cwd string, roots []string, cfg config.Config) int {
	root := d.Workspace
	if root == "" {
		// AGENTBOX_MODE=managed override without a prior workspace
		// match: resolve the root the same way rule 5 does.
		if canonical, err := workspace.Canonicalize(cwd); err == nil {
			root = workspace.MatchManagedRoot(canonical, roots)
		}
	}
	if root == "" {
		record(name, argv, cwd, "reject", d.Mode.String(), string(d.Reason), "", "agentbox")
		fmt.Fprintf(os.Stderr, "Agentbox: managed mode requested but no managed workspace matches %s\n", cwd)
		return exitNotManaged
	}

	profile := workspace.DefaultProfile
	if entries, err := workspace.Entries(); err == nil {
		if e, ok := entries[root]; ok && e.Profile != "" {
			profile = e.Profile
		}
	}

	id := workspace.ID(root, profile)
	unlockSession, err := container.LockSession(id)
	if err != nil {
		logID := recordError(name, argv, cwd, "reject", "managed", string(d.Reason), root, "provisioning", err.Error())
		fmt.Fprintf(os.Stderr, "Agentbox: %v\nhint: wait for maintenance to finish or run `agentbox status`\ndetails: agentbox logs %s\n", err, logID)
		return exitProvisioning
	}
	defer unlockSession()

	// The approval default is read on every exec, before the bridges
	// that write it (design 02 §8.6). Only the Decode step counts here:
	// unusable mount sources surface later as a grant-error notice.
	permission, permissionSource, err := grants.LoadPermission(root, profile)
	if err != nil {
		id := recordError(name, argv, cwd, "reject", "managed", string(d.Reason), root, "config", err.Error())
		fmt.Fprintf(os.Stderr, "Agentbox: config error: %v\nhint: run `agentbox status --details`\ndetails: agentbox logs %s\n", err, id)
		return exitConfig
	}
	fullAccess := permission == grants.PermissionFull

	// Codex/Grok need their config bridges resolved before anything
	// starts, so a missing key or unsupported host config fails with an
	// actionable message instead of a half-configured session (design 02
	// §§8, 8.5). Grok credentials are not bridged: they ride the env
	// passthrough like Claude's.
	var bridgeArgs, extraEnv, configWarnings []string
	var codexEndpoint string
	var credSource codexbridge.Source
	var grokCfg []byte
	if name == "codex" {
		b, err := codexBridge(argv[1:], cfg, fullAccess)
		if err != nil {
			id := recordError(name, argv, cwd, "reject", d.Mode.String(), string(d.Reason), root, "config", err.Error())
			fmt.Fprintf(os.Stderr, "Agentbox: cannot configure managed Codex session\ncause: %v\nhint: run `agentbox doctor`\ndetails: agentbox logs %s\n", err, id)
			return exitConfig
		}
		for _, w := range b.Warnings {
			configWarnings = append(configWarnings, w)
		}
		configWarnings = append(configWarnings, b.ConfigWarnings...)
		bridgeArgs = b.Args
		codexEndpoint = b.Endpoint
		credSource = b.Source
		// Overrides the caller's AGENTBOX_CODEX_API_KEY by name; that one
		// was only an input to source resolution (design 02 §8.2).
		extraEnv = []string{codexbridge.APIKeyEnv + "=" + b.APIKey}
	}
	if name == "grok" {
		b, err := grokbridge.Load(os.Getenv, cfg.Session.GrokConfig.Keys, fullAccess)
		if err != nil {
			id := recordError(name, argv, cwd, "reject", d.Mode.String(), string(d.Reason), root, "config", err.Error())
			fmt.Fprintf(os.Stderr, "Agentbox: cannot configure managed Grok session\ncause: %v\nhint: run `agentbox doctor`\ndetails: agentbox logs %s\n", err, id)
			return exitConfig
		}
		configWarnings = append(configWarnings, b.ConfigWarnings...)
		configWarnings = append(configWarnings, grokbridge.ArgWarnings(argv[1:])...)
		grokCfg = b.Config
	}

	// Claude settings: if the caller already passed --settings, yield
	// without reading the host file (the projection would not be used),
	// approval default included. A broken host settings.json is a fatal
	// configuration error.
	var claudeProj map[string]any
	var skippedKeys []string
	settingsSkipped := false
	if name == "claude" {
		if claudebridge.CallerSettings(argv[1:]) {
			skippedKeys = claudebridge.ProjectableKeys(cfg.Session.ClaudeSettings.Keys)
			settingsSkipped = len(skippedKeys) > 0 || fullAccess
		} else {
			proj, warnings, err := claudebridge.Project(
				claudebridge.SettingsPath(os.Getenv), cfg.Session.ClaudeSettings.Keys)
			if err != nil {
				id := recordError(name, argv, cwd, "reject", "managed", string(d.Reason), root, "config", err.Error())
				fmt.Fprintf(os.Stderr, "Agentbox: config error: %v\nhint: fix Claude settings and run `agentbox doctor`\ndetails: agentbox logs %s\n", err, id)
				return exitConfig
			} else {
				claudebridge.ApplyPermission(proj, fullAccess)
				claudeProj = proj
				configWarnings = append(configWarnings, warnings...)
			}
		}
	}

	start := time.Now()
	execID := session.NewExecID()
	var releaseExec func()
	c, created, err := container.EnsureHeldRegister(root, profile, cfg.Image.Ref(), os.Stderr, func(c *container.Info) error {
		var err error
		releaseExec, err = session.LockExec(c.Name, execID)
		return err
	})
	if releaseExec != nil {
		defer releaseExec()
	}
	if err != nil {
		var grantErr *grants.FileError
		var proxyErr *container.ProxyConfigError
		if errors.As(err, &grantErr) || errors.As(err, &proxyErr) {
			id := recordError(name, argv, cwd, "reject", "managed", string(d.Reason), root, "config", err.Error())
			fmt.Fprintf(os.Stderr, "Agentbox: config error: %v\nhint: run `agentbox status --details`\ndetails: agentbox logs %s\n", err, id)
			return exitConfig
		}
		logSession(sessionLog{
			name: name, argv: argv, cwd: cwd, decision: d,
			root: root, profile: profile, start: start, err: err,
			warnings: configWarnings, skipped: skippedKeys, credSource: credSource,
			permission: permission, permissionSource: permissionSource,
		})
		fmt.Fprintf(os.Stderr,
			"Agentbox: failed to start managed workspace container\nworkspace: %s\ncontainer: %s\ncause: %v\nhint: run `agentbox doctor`\n",
			root, workspace.ContainerName(root, profile), err)
		return exitProvisioning
	}
	warnIfImageCLIOutdatesHost(name, cfg.Image.Ref())

	// -w must use the canonical cwd: only canonical paths exist inside
	// the container (the workspace is mounted at its canonical path), so
	// a symlinked spelling like /var/... instead of /private/var/...
	// would fail chdir (design 02 §1).
	execCwd := cwd
	if canonical, err := workspace.Canonicalize(cwd); err == nil {
		execCwd = canonical
	}
	var codexCred *session.CodexCredential
	if name == "codex" {
		for _, kv := range extraEnv {
			if k, v, _ := strings.Cut(kv, "="); k == codexbridge.APIKeyEnv {
				codexCred = &session.CodexCredential{Endpoint: codexEndpoint, Env: k, Key: v}
			}
		}
	}
	gw, err := session.PrepareGateway(*c, execID, name, os.Environ(), cfg.Session.EnvPassthrough, codexCred)
	if err != nil {
		fmt.Fprintln(os.Stderr, "Agentbox: cannot prepare gateway credentials")
		return exitProvisioning
	}
	defer gw.Revoke()
	configWarnings = append(configWarnings, gw.Warnings...)
	gatewayEnv := gw.Names
	if gw.Enabled {
		// Replace by name so the real Codex key never sits beside its token.
		replaced := map[string]bool{}
		for _, kv := range gw.Env {
			k, _, _ := strings.Cut(kv, "=")
			replaced[k] = true
		}
		kept := extraEnv[:0]
		for _, kv := range extraEnv {
			if k, _, _ := strings.Cut(kv, "="); !replaced[k] {
				kept = append(kept, kv)
			}
		}
		extraEnv = append(kept, gw.Env...)
		if name == "codex" {
			for i, arg := range bridgeArgs {
				key, _, ok := strings.Cut(arg, "=")
				if ok && strings.HasSuffix(key, ".base_url") {
					bridgeArgs[i] = key + "=" + strconv.Quote(session.GatewayURL)
				}
			}
			gatewayEnv = append(gatewayEnv, "codex.base_url")
			sort.Strings(gatewayEnv)
		}
	}

	// Per-exec files under the run dir; removed when the session ends,
	// or by the reaper if this shim dies first (design 03 §4).
	var cleanup []string
	defer func() {
		for _, p := range cleanup {
			_ = os.Remove(p)
		}
	}()

	// Auxiliary config files: snapshot on the host, manifest for the
	// in-container installer (design 02 §8.4). Applies to both CLIs.
	runDir := paths.RunDir(c.Name)
	var install, remove []string
	var optionalMissing []string
	requiredAux := false
	removeMarkers := map[string]string{}
	defer auxfiles.CleanupSnapshot(runDir, execID)
	for _, f := range cfg.Session.Files {
		action, marker, warn := auxfiles.Snapshot(f.Host, f.Guest, runDir, execID)
		if action != auxfiles.ActionInstall && !f.Optional {
			reason := warn
			if reason == "" {
				reason = "required host file is missing"
			}
			cause := fmt.Sprintf("auxiliary file %s: %s", f.Host, reason)
			id := recordError(name, argv, cwd, "reject", "managed", string(d.Reason), root, "config", cause)
			fmt.Fprintf(os.Stderr, "Agentbox: config error: %s\nhint: run `agentbox config check`\ndetails: agentbox logs %s\n", cause, id)
			return exitConfig
		}
		if action != auxfiles.ActionInstall && f.Optional && warn == "" {
			optionalMissing = append(optionalMissing, f.Guest)
		}
		if warn != "" {
			configWarnings = append(configWarnings, warn)
		}
		switch action {
		case auxfiles.ActionInstall:
			install = append(install, f.Guest)
			if !f.Optional {
				requiredAux = true
			}
		case auxfiles.ActionRemove:
			remove = append(remove, f.Guest)
			removeMarkers[f.Guest] = marker
		}
	}
	if len(grokCfg) > 0 {
		hostPath, err := grokbridge.WriteFile(runDir, execID, grokCfg)
		if err != nil {
			logSession(sessionLog{
				name: name, argv: argv, cwd: cwd, decision: d,
				root: root, profile: profile, container: c, created: created,
				execID: execID, start: start, err: err,
				warnings: configWarnings, skipped: skippedKeys, credSource: credSource,
				permission: permission, permissionSource: permissionSource,
			})
			fmt.Fprintf(os.Stderr, "Agentbox: cannot write Grok config projection: %v\n", err)
			return exitProvisioning
		}
		cleanup = append(cleanup, hostPath)
		action, _, warn := auxfiles.Snapshot(hostPath, grokbridge.GuestFile(), runDir, execID)
		if action != auxfiles.ActionInstall {
			cause := warn
			if cause == "" {
				cause = "cannot stage Grok config projection"
			}
			id := recordError(name, argv, cwd, "reject", "managed", string(d.Reason), root, "provisioning", cause)
			fmt.Fprintf(os.Stderr, "Agentbox: cannot install Grok config projection: %s\nhint: run `agentbox upgrade`\ndetails: agentbox logs %s\n", cause, id)
			return exitProvisioning
		}
		install = append(install, grokbridge.GuestFile())
		requiredAux = true
	}
	// confirmRemove: the container's wrapper speaks our protocol, so a
	// session that reaches it applies the manifest's removals and their
	// staged markers can be dropped afterwards.
	confirmRemove := false
	if len(install) > 0 || len(remove) > 0 {
		proto, perr := container.AppliedProtocol(*c)
		switch {
		case perr != nil:
			if requiredAux {
				recordError(name, argv, cwd, "reject", "managed", string(d.Reason), root, "provisioning", "cannot check required auxiliary file protocol")
				fmt.Fprintf(os.Stderr, "Agentbox: cannot check required auxiliary file protocol: %v\n", perr)
				return exitProvisioning
			}
			configWarnings = append(configWarnings, "aux protocol unavailable")
		case proto != auxfiles.ProtocolVersion:
			if requiredAux {
				recordError(name, argv, cwd, "reject", "managed", string(d.Reason), root, "provisioning", "required auxiliary file protocol mismatch")
				fmt.Fprintf(os.Stderr, "Agentbox: required auxiliary files need a newer container helper; run `agentbox upgrade`\n")
				return exitProvisioning
			}
			configWarnings = append(configWarnings, "aux protocol mismatch")
		default:
			confirmRemove = true
		}
		mp, err := auxfiles.WriteManifest(runDir, execID, install, remove)
		if err != nil {
			logSession(sessionLog{
				name: name, argv: argv, cwd: cwd, decision: d,
				root: root, profile: profile, container: c, created: created,
				execID: execID, start: start, err: err,
				warnings: configWarnings, skipped: skippedKeys, credSource: credSource,
				permission: permission, permissionSource: permissionSource,
			})
			fmt.Fprintf(os.Stderr, "Agentbox: cannot stage auxiliary config files: %v\n", err)
			return exitProvisioning
		}
		if mp != "" {
			cleanup = append(cleanup, mp)
		}
	}

	// The Claude settings projection becomes an ephemeral --settings
	// file ahead of the caller's argv — unless the caller passed their
	// own --settings, in which case Agentbox yields wholesale and warns
	// with the skipped key names (never values) (design 02 §8.3).
	var injectArgs []string
	if len(claudeProj) > 0 {
		hostPath, err := claudebridge.WriteFile(runDir, execID, claudeProj)
		if err != nil {
			logSession(sessionLog{
				name: name, argv: argv, cwd: cwd, decision: d,
				root: root, profile: profile, container: c, created: created,
				execID: execID, start: start, err: err,
				warnings: configWarnings, skipped: skippedKeys, credSource: credSource,
				permission: permission, permissionSource: permissionSource,
			})
			fmt.Fprintf(os.Stderr, "Agentbox: cannot write Claude settings projection: %v\n", err)
			return exitProvisioning
		}
		cleanup = append(cleanup, hostPath)
		injectArgs = []string{"--settings", claudebridge.GuestFile(execID)}
	}

	// Bridge overrides precede the caller's args so an explicit -c or
	// --model from the caller still wins (design 02 §8.1).
	cliArgv := append([]string{GuestCLIDir + "/" + name}, bridgeArgs...)
	cliArgv = append(cliArgv, injectArgs...)
	userArgs := argv[1:]
	if name == "codex" {
		userArgs = codexConfigScopes(bridgeArgs, userArgs)
	}
	cliArgv = append(cliArgv, userArgs...)
	code, err := session.ExecHeld(*c, execID, execCwd, cliArgv, gw.Filter(os.Environ()), cfg.Session.EnvPassthrough, extraEnv)
	// err == nil means the wrapper ran, and it installs before spawning
	// the CLI — whatever the CLI's exit code, the removals were applied.
	if err == nil && confirmRemove {
		for _, g := range remove {
			if err := auxfiles.ConfirmRemove(runDir, g, removeMarkers[g]); err != nil {
				fmt.Fprintf(os.Stderr, "agentbox: warning: cannot clear auxiliary file removal marker for %s: %v\n", g, err)
			}
		}
	}
	dropped := session.DroppedProxyEnv(*c, os.Environ(), cfg.Session.EnvPassthrough)
	notices := collectNotices(*c, cfg, dropped, settingsSkipped, configWarnings)
	if len(gw.Withheld) > 0 {
		notices = append(notices, logging.Notice{Code: "gateway-withheld", Message: strings.Join(gw.Withheld, ", ") + " not forwarded: credential gateway is on and does not replace them"})
	}
	logSession(sessionLog{
		name: name, argv: argv, cwd: cwd, decision: d,
		root: root, profile: profile, container: c, created: created,
		execID: execID, start: start, code: code, err: err,
		gatewayEnv: gatewayEnv, dropped: dropped, skipped: skippedKeys, warnings: configWarnings,
		credSource: credSource,
		permission: permission, permissionSource: permissionSource, notices: notices, optionalMissing: optionalMissing,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr,
			"Agentbox: managed session failed\nworkspace: %s\ncontainer: %s\ncause: %v\nhint: run `agentbox doctor`\n",
			root, c.Name, err)
		return exitProvisioning
	}
	if term.IsTerminal(int(os.Stdin.Fd())) && term.IsTerminal(int(os.Stdout.Fd())) && len(notices) > 0 {
		fmt.Fprintf(os.Stderr, "agentbox: %d notices for this session (%s):\n", len(notices), execID)
		for _, n := range notices {
			fmt.Fprintf(os.Stderr, "  %-20s %s\n", n.Code, n.Message)
		}
	}
	return code
}

func collectNotices(c container.Info, cfg config.Config, dropped []string, settingsSkipped bool, warnings []string) []logging.Notice {
	var out []logging.Notice
	add := func(code, message string) { out = append(out, logging.Notice{Code: code, Message: message}) }
	st, _ := envstate.Load(c.WorkspaceID())
	a := container.EvaluateExisting(c.Workspace(), c.Profile(), cfg.Image.Ref(), &c, st)
	if a.Upgrade {
		add("upgrade", a.UpgradeHint())
	}
	for _, name := range dropped {
		if c.Labels[container.LabelNetwork] == "proxy" {
			add("dropped-proxy", "proxied workspace; proxy variables are not forwarded: "+name)
		} else {
			add("dropped-proxy", name+" points to loopback and was not forwarded")
		}
	}
	if settingsSkipped {
		add("settings-skipped", "caller passed --settings; Agentbox Claude settings (host projection, approval default) were not applied")
	}
	for _, note := range container.ProxyNotes(c) {
		if note != "network: proxy" {
			add(note, container.ProxyNoteMessage(note))
		}
	}
	for _, w := range warnings {
		// Key-type warnings first: they may name a status line key
		// (tui.status_line, ui.status_line) without being a dropped
		// status line command.
		switch {
		case strings.Contains(w, "gateway bypassed"):
			add("gateway-bypassed", w)
		case strings.Contains(w, "session.grok_config") && strings.Contains(w, "unsupported value type"):
			add("grok-key-unsupported", w)
		case strings.Contains(w, "session.codex_config") && strings.Contains(w, "unsupported value type"):
			add("codex-key-unsupported", w)
		case strings.Contains(w, "statusLine") || strings.Contains(w, "status_line"):
			add("statusline-dropped", w)
		case strings.Contains(w, "Grok config overlay"):
			add("grok-overlay-dropped", w)
		case strings.HasPrefix(w, "grok "):
			add("grok-arg-unsupported", w)
		case strings.Contains(w, "unsupported"):
			add("codex-key-unsupported", w)
		case strings.Contains(w, "aux protocol"):
			add("aux-protocol", "container wrapper cannot install optional auxiliary files; run `agentbox upgrade`")
		}
	}
	return out
}

// Codex's exec/review config group replaces the global -c group when the
// caller supplies a subcommand -c. Repeat bridge defaults in that group so
// the provider, gateway URL and key exclusion survive ordinary user options.
// The caller's overrides still follow these defaults.
func codexConfigScopes(defaults, args []string) []string {
	command := -1
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			return args
		}
		if strings.HasPrefix(arg, "-") {
			switch arg {
			case "-c", "--config", "-m", "--model", "-p", "--profile", "-i", "--image", "-s", "--sandbox", "-a", "--ask-for-approval", "-C", "--cd", "--add-dir", "--enable", "--disable":
				i++
			}
			continue
		}
		switch arg {
		case "exec", "e", "review":
			command = i
		}
		break
	}
	if command < 0 {
		return args
	}
	for _, arg := range args[command+1:] {
		if arg == "--" {
			break
		}
		if arg == "--config" || strings.HasPrefix(arg, "--config=") || strings.HasPrefix(arg, "-c") && !strings.HasPrefix(arg, "--") {
			out := append([]string{}, args[:command+1]...)
			out = append(out, defaults...)
			return append(out, args[command+1:]...)
		}
	}
	return args
}

// codexBridge loads the Codex config bridge from the host environment
// and refuses caller overrides that would undo the key's shell-env
// exclusion (design 02 §8.2).
func codexBridge(args []string, cfg config.Config, fullAccess bool) (*codexbridge.Bridge, error) {
	if err := codexbridge.CheckUserArgs(args); err != nil {
		return nil, err
	}
	return codexbridge.Load(os.Getenv, cfg.Session.CodexConfig.Keys, fullAccess)
}

// sessionLog is the managed-session record assembled across the
// provisioning path (design 04 §4).
type sessionLog struct {
	name, cwd, root, profile, execID string
	argv                             []string
	decision                         routing.Decision
	container                        *container.Info
	created                          bool
	start                            time.Time
	code                             int
	err                              error
	dropped, skipped, warnings       []string
	gatewayEnv                       []string
	optionalMissing                  []string
	notices                          []logging.Notice
	credSource                       codexbridge.Source
	permission, permissionSource     string
}

func logSession(s sessionLog) {
	if s.execID == "" {
		s.execID = session.NewExecID()
	}
	e := logging.Event{
		Event:                 "session",
		CLI:                   s.name,
		Mode:                  routing.ModeManaged.String(),
		Reason:                string(s.decision.Reason),
		Cwd:                   s.cwd,
		Workspace:             s.root,
		WorkspaceID:           workspace.ID(s.root, s.profile),
		Profile:               s.profile,
		ContainerCreated:      s.created,
		ExecID:                s.execID,
		ArgShape:              logging.ArgShape(s.argv[1:]),
		Argc:                  len(s.argv) - 1,
		DurationMs:            time.Since(s.start).Milliseconds(),
		DroppedEnv:            s.dropped,
		GatewayEnv:            s.gatewayEnv,
		CodexCredentialSource: string(s.credSource),
		ConfigSkipped:         s.skipped,
		Permission:            s.permission,
		PermissionSource:      s.permissionSource,
		Notices:               s.notices,
		OptionalMissing:       s.optionalMissing,
	}
	if s.container != nil {
		e.Container = s.container.Name
	}
	if s.err != nil {
		cat := "provisioning"
		e.ErrorCategory = &cat
		e.Error = s.err.Error()
	} else {
		e.ExitCode = &s.code
		if s.code != 0 {
			cat := "cli"
			e.ErrorCategory = &cat
		}
	}
	_ = logging.Append(e)
}

func shimDepth() int {
	n, _ := strconv.Atoi(os.Getenv("AGENTBOX_SHIM_DEPTH"))
	return n
}

// probeImageVersion implements design 01 §8: a bare `--version`/`-v`
// probe is answered by `docker run --rm <image> <cli> --version` when the
// managed image exists locally, so AionCore's detection reports the
// version a managed session would actually run. stdout and the exit code
// pass through untouched; the one-line explanation goes to stderr only
// (AionCore parses stdout's first token).
//
// handled=false means the image is verified absent and the caller falls
// back to host passthrough (rule 3). Docker being unreachable is NOT
// "absent": silently answering with the host version would let AionCore
// attach flags the managed CLI does not support, so a check failure is
// an agentbox error instead. The one exception is a missing docker CLI —
// without docker agentbox is inert and every call resolves to the host
// anyway, so the host answer is honest.
func probeImageVersion(name string, argv []string, cwd string, cfg config.Config) (code int, handled bool) {
	present, err := container.ImagePresent(cfg.Image.Ref())
	switch {
	case errors.Is(err, container.ErrDockerNotFound):
		return 0, false
	case err != nil:
		probeLog(name, argv, cwd, 0, time.Now(), "docker")
		fmt.Fprintf(os.Stderr, "Agentbox: cannot check managed image %s: %v\n", cfg.Image.Ref(), err)
		return exitProvisioning, true
	case !present:
		return 0, false
	}

	start := time.Now()
	runArgv := append([]string{GuestCLIDir + "/" + name}, argv[1:]...)
	code, runErr := container.RunImage(cfg.Image.Ref(), runArgv, os.Stdout, os.Stderr)
	if runErr != nil {
		probeLog(name, argv, cwd, 0, start, "docker")
		fmt.Fprintf(os.Stderr, "Agentbox: version probe failed: %v\n", runErr)
		return exitProvisioning, true
	}
	fmt.Fprintf(os.Stderr, "agentbox: version reported from managed image %s\n", cfg.Image.Ref())
	errCat := ""
	if code != 0 {
		errCat = "cli"
	}
	probeLog(name, argv, cwd, code, start, errCat)
	return code, true
}

// probeLog writes the version-probe record (design 04 §4): mode is
// "managed" because the answer came from the managed image; exitCode is
// set only when the probe actually ran; errCat is "" or an
// errorCategory ("docker" for a check/run failure, "cli" for a non-zero
// in-image exit).
func probeLog(name string, argv []string, cwd string, code int, start time.Time, errCat string) {
	e := logging.Event{
		Event:      "probe",
		ExecID:     session.NewExecID(),
		CLI:        name,
		Mode:       routing.ModeManaged.String(),
		Reason:     string(routing.ReasonVersionProbe),
		Cwd:        cwd,
		ArgShape:   logging.ArgShape(argv[1:]),
		Argc:       len(argv) - 1,
		DurationMs: time.Since(start).Milliseconds(),
	}
	if errCat != "" {
		e.ErrorCategory = &errCat
	} else {
		e.ExitCode = &code
	}
	_ = logging.Append(e)
}

// markUpdateCheck records that a host-side `<cli> update` just passed
// through the shim; the next managed invocation re-checks the
// image-vs-host version constraint (design 01 §§5,8). Best-effort — the
// marker only gates a warning.
func markUpdateCheck(name string) {
	p := paths.UpdateCheckFile(name)
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return
	}
	_ = os.WriteFile(p, []byte(time.Now().Format(time.RFC3339)), 0o600)
}

// warnIfImageCLIOutdatesHost enforces design 01 §8's constraint after a
// host `update` event: if the managed image's CLI is newer than the host
// CLI, AionCore's probe would report a version the host cannot serve, so
// the next managed call warns on stderr. The marker is consumed whether
// or not the check completes — a skipped check must not re-warn forever.
func warnIfImageCLIOutdatesHost(name, imageTag string) {
	marker := paths.UpdateCheckFile(name)
	if _, err := os.Stat(marker); err != nil {
		return
	}
	defer os.Remove(marker)

	hostBin := ResolveHostCLI(name, os.Getenv("PATH"))
	if hostBin == "" {
		return
	}
	hostV, err := version.Read(hostBin)
	if err != nil {
		return
	}
	out, err := container.ImageCLIVersion(imageTag, GuestCLIDir+"/"+name)
	if err != nil {
		return
	}
	imgV := version.Extract(out)
	if imgV != "" && version.Compare(imgV, hostV) > 0 {
		fmt.Fprintf(os.Stderr,
			"agentbox: managed image %s ships %s %s, newer than host %s %s; update the host CLI or rebuild the image\n",
			imageTag, name, imgV, name, hostV)
	}
}

// passthrough resolves the real host CLI and execs it, per design 01 §3.
func passthrough(name string, argv []string, d routing.Decision, cwd, configError string) int {
	self, _ := os.Executable()
	dirs := sanitizePath(os.Getenv("PATH"), paths.ShimDir())
	real := resolveCLI(name, dirs, self)
	if real == "" {
		record(name, argv, cwd, "passthrough", routing.ModeHost.String(), string(d.Reason), d.Workspace, "cli")
		// Behave like the shell's command-not-found: bare message, no
		// Agentbox prefix, exit 127 (design 01 §3).
		fmt.Fprintf(os.Stderr, "%s: command not found\n", name)
		return exitNotFound
	}

	// A host-side `<cli> update` changes the host version; flag it so the
	// next managed call re-checks the image-vs-host constraint
	// (design 01 §§5,8). Marked before exec — the process is replaced and
	// cannot record anything afterwards.
	if d.Reason == routing.ReasonHostCommand && firstNonFlagArg(argv[1:]) == "update" {
		markUpdateCheck(name)
	}

	cat := ""
	if configError != "" {
		cat = "config"
	}
	recordError(name, argv, cwd, "passthrough", routing.ModeHost.String(), string(d.Reason), d.Workspace, cat, configError)
	env := childEnv(os.Environ(), strings.Join(dirs, string(os.PathListSeparator)), shimDepth())
	if err := platform.ExecReplace(real, argv, env); err != nil {
		fmt.Fprintf(os.Stderr, "Agentbox: cannot execute %s: %v\n", real, err)
		return exitCannotExec
	}
	return exitNotFound // unreachable on success
}

// record writes one invocation record to the execution log. For host
// passthrough this is the single "start" record allowed, since after
// exec there is no process left to log the exit (design 01 §3). Logging
// failures are ignored by design — they must never break a CLI call.
func record(name string, argv []string, cwd, event, mode, reason, ws, errCategory string) {
	recordError(name, argv, cwd, event, mode, reason, ws, errCategory, "")
}

func recordError(name string, argv []string, cwd, event, mode, reason, ws, errCategory, cause string) string {
	e := logging.Event{
		Event:     event,
		CLI:       name,
		Mode:      mode,
		Reason:    reason,
		Cwd:       cwd,
		Workspace: ws,
		ArgShape:  logging.ArgShape(argv[1:]),
		Argc:      len(argv) - 1,
		ExecID:    session.NewExecID(),
		Error:     cause,
	}
	if errCategory != "" {
		e.ErrorCategory = &errCategory
	}
	_ = logging.Append(e)
	return e.ExecID
}

// firstNonFlagArg returns the first argv element that is not a flag
// ("" when argv is all flags), matching the whitelist rule of
// design 01 §6.
func firstNonFlagArg(args []string) string {
	for _, a := range args {
		if !strings.HasPrefix(a, "-") {
			return a
		}
	}
	return ""
}

// sanitizePath drops the private shim directory from a PATH list,
// comparing canonical paths so symlinked spellings cannot smuggle it
// back in (design 01 §3).
func sanitizePath(pathEnv, shimDir string) []string {
	canonShim := paths.CanonicalDir(shimDir)
	var out []string
	for _, dir := range filepath.SplitList(pathEnv) {
		if dir != "" && paths.CanonicalDir(dir) == canonShim {
			continue
		}
		out = append(out, dir)
	}
	return out
}

// ResolveHostCLI resolves the real host binary for name on pathEnv with
// the private shim dir removed, skipping the agentbox binary itself.
// Exported for `agentbox doctor` (design 04 §3).
func ResolveHostCLI(name, pathEnv string) string {
	self, _ := os.Executable()
	return resolveCLI(name, sanitizePath(pathEnv, paths.ShimDir()), self)
}

// resolveCLI returns the first executable candidate named `name` in dirs
// that is not the same file as the agentbox binary itself (os.SameFile
// also catches hardlinks and symlink chains — design 01 §4). PATH is
// re-parsed on every invocation; no path is cached.
func resolveCLI(name string, dirs []string, self string) string {
	selfFI, err := os.Stat(self)
	if err != nil {
		selfFI = nil
	}
	for _, dir := range dirs {
		cand := filepath.Join(dir, name)
		fi, err := os.Stat(cand)
		if err != nil || !fi.Mode().IsRegular() || fi.Mode().Perm()&0o111 == 0 {
			continue
		}
		if selfFI != nil && os.SameFile(fi, selfFI) {
			continue
		}
		return cand
	}
	return ""
}

// childEnv builds the environment for the exec'd real CLI: PATH replaced
// with the sanitized list, AGENTBOX_MODE removed so an override cannot
// leak into the session, and AGENTBOX_SHIM_DEPTH replaced with the
// incremented counter (never duplicated) so a nested shim still dies at
// the limit (design 01 §4).
func childEnv(env []string, path string, depth int) []string {
	out := make([]string, 0, len(env)+2)
	seenPath := false
	for _, kv := range env {
		key := kv
		if i := strings.IndexByte(kv, '='); i >= 0 {
			key = kv[:i]
		}
		switch key {
		case "PATH":
			out = append(out, "PATH="+path)
			seenPath = true
		case "AGENTBOX_MODE", "AGENTBOX_SHIM_DEPTH":
			// stripped; SHIM_DEPTH is re-appended below with d+1
		default:
			out = append(out, kv)
		}
	}
	if !seenPath {
		out = append(out, "PATH="+path)
	}
	out = append(out, "AGENTBOX_SHIM_DEPTH="+strconv.Itoa(depth+1))
	return out
}
