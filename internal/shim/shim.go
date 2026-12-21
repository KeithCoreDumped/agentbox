package shim

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/KeithCoreDumped/agentbox/internal/agybridge"
	"github.com/KeithCoreDumped/agentbox/internal/auxfiles"
	"github.com/KeithCoreDumped/agentbox/internal/claudebridge"
	"github.com/KeithCoreDumped/agentbox/internal/codexbridge"
	"github.com/KeithCoreDumped/agentbox/internal/config"
	"github.com/KeithCoreDumped/agentbox/internal/confighint"
	"github.com/KeithCoreDumped/agentbox/internal/container"
	"github.com/KeithCoreDumped/agentbox/internal/envstate"
	"github.com/KeithCoreDumped/agentbox/internal/grants"
	"github.com/KeithCoreDumped/agentbox/internal/grokbridge"
	"github.com/KeithCoreDumped/agentbox/internal/hostinput"
	"github.com/KeithCoreDumped/agentbox/internal/logging"
	"github.com/KeithCoreDumped/agentbox/internal/oauthbridge"
	"github.com/KeithCoreDumped/agentbox/internal/paths"

	"github.com/KeithCoreDumped/agentbox/internal/platform"

	"github.com/KeithCoreDumped/agentbox/internal/routing"
	"github.com/KeithCoreDumped/agentbox/internal/rundir"
	"github.com/KeithCoreDumped/agentbox/internal/session"
	"github.com/KeithCoreDumped/agentbox/internal/tools"
	"github.com/KeithCoreDumped/agentbox/internal/uvcache"

	"github.com/KeithCoreDumped/agentbox/internal/workspace"
	"golang.org/x/term"
)

// Exit codes. 90–99 are reserved for agentbox errors so they can be told
// apart from CLI exit codes; 126/127 follow shell convention, and a user
// interrupt (Ctrl-C during a tool download) is not an error and returns
// 128+SIGINT = 130 like an interrupted shell command (docs/design/session-execution.md §3).
const (
	exitNotImplemented = 90
	exitRecursion      = 91
	exitProvisioning   = 92
	exitStateError     = 93
	exitNotManaged     = 94
	exitConfig         = 95
	exitCannotExec     = 126
	exitNotFound       = 127
	exitInterrupted    = 130

	// maxShimDepth bounds nested shim invocations (docs/design/shim-and-routing.md §4).
	maxShimDepth = 3
)

var refreshManagedRuntime = container.RefreshRuntime

// syncSSH pushes the workspace's [[remote]] names to the container through
// its reaper (docs/plans/261216-ssh-bridge.md §5.1); best-effort.
var syncSSH = container.SyncSSH

// hostTool finds the host installation the tool layer would reuse.
var hostTool = tools.HostCLI

// prepareGateway registers gateway credentials for one exec.
// Overridden in tests that need a gateway without a proxy sidecar.
var prepareGateway = session.PrepareGateway

// agyLoadOAuth loads and validates the host agy OAuth credential.
// Overridden in tests for hermetic OAuth verification.
var agyLoadOAuth = agybridge.LoadOAuth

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

	entries, err := workspace.Entries()
	if err != nil {
		// Fail closed: with the registry unreadable we cannot tell a
		// managed workspace from an unmanaged one, so a passthrough
		// could silently run outside the sandbox.
		record(name, argv, cwd, "reject", "", string(routing.ReasonStateError), "", "agentbox")
		fmt.Fprintf(os.Stderr, "Agentbox: cannot read workspace state: %v\n", err)
		return exitStateError
	}
	roots := make([]string, 0, len(entries))
	for root := range entries {
		roots = append(roots, root)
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
	cfg, cfgErr := config.Load()
	if cfgErr != nil {
		if decision.Reason == routing.ReasonVersionProbe || (decision.Mode == routing.ModeHost && matchedRoot == "") {
			return passthrough(name, argv, decision, cwd, cfgErr.Error())
		}
		id := recordError(name, argv, cwd, "reject", "managed", string(decision.Reason), decision.Workspace, "config", cfgErr.Error())
		fmt.Fprintf(os.Stderr, "Agentbox: config error: %v\nhint: run `agentbox config check`\ndetails: agentbox logs %s\n", cfgErr, shortExecID(id))
		return exitConfig
	}
	profile := workspace.DefaultProfile
	if matchedRoot != "" {
		if entry := entries[matchedRoot]; entry.Profile != "" {
			profile = entry.Profile
		}
		lists, err := grants.LoadLists(matchedRoot, profile)
		if err != nil {
			id := recordError(name, argv, cwd, "reject", "managed", string(decision.Reason), matchedRoot, "config", err.Error())
			fmt.Fprintf(os.Stderr, "Agentbox: config error: %v\nhint: run `%s`\ndetails: agentbox logs %s\n", err, confighint.Command(err), shortExecID(id))
			return exitConfig
		}
		cfg = cfg.WithWorkspace(lists)
	}
	decision = routing.Decide(name, argv[1:], os.Getenv, cwd, cfg.Routing.HostCommands[name], roots)

	if decision.Mode == routing.ModeManaged {
		return managed(name, argv, decision, cwd, matchedRoot, profile, cfg)
	}

	return passthrough(name, argv, decision, cwd, "")
}

// managed runs the CLI inside the workspace's container (docs/design/container.md §5,
// docs/design/session-execution.md §1): provision under the per-workspace flock, then docker exec the
// real CLI by its absolute in-container path. Failures never fall back
// to the host CLI — that would run outside the sandbox the user asked
// for.
func managed(name string, argv []string, d routing.Decision, cwd, root, profile string, cfg config.Config) int {
	if root == "" {
		record(name, argv, cwd, "reject", d.Mode.String(), string(d.Reason), "", "agentbox")
		fmt.Fprintf(os.Stderr, "Agentbox: managed mode requested but no managed workspace matches %s\n", cwd)
		return exitNotManaged
	}

	// The container only has CLIs the host has (unified tool layer): fail
	// before provisioning anything when the requested one is missing.
	if hostTool(name) == "" {
		id := recordError(name, argv, cwd, "reject", "managed", string(d.Reason), root, "provisioning", "host "+name+" not found")
		fmt.Fprintf(os.Stderr, "Agentbox: host %s not found; managed sessions run the host installation\nhint: install %s on the host (on PATH after the Agentbox shim directory), then retry; run `agentbox doctor`\ndetails: agentbox logs %s\n", name, name, shortExecID(id))
		return exitNotFound
	}

	id := workspace.ID(root, profile)
	unlockSession, err := container.LockSession(id)
	if err != nil {
		logID := recordError(name, argv, cwd, "reject", "managed", string(d.Reason), root, "provisioning", err.Error())
		fmt.Fprintf(os.Stderr, "Agentbox: %v\nhint: wait for maintenance to finish or run `agentbox status`\ndetails: agentbox logs %s\n", err, shortExecID(logID))
		return exitProvisioning
	}
	defer unlockSession()
	input := container.HostInput()

	// The approval default is read on every exec, before the bridges
	// that write it (docs/design/agent-config.md §5). Only the Decode step counts here:
	// unusable mount sources surface later as a grant-error notice.
	permission, permissionSource, err := grants.LoadPermission(root, profile)
	if err != nil {
		id := recordError(name, argv, cwd, "reject", "managed", string(d.Reason), root, "config", err.Error())
		fmt.Fprintf(os.Stderr, "Agentbox: config error: %v\nhint: run `%s`\ndetails: agentbox logs %s\n", err, confighint.Command(err), shortExecID(id))
		return exitConfig
	}
	fullAccess := permission == grants.PermissionFull

	// Codex/Grok need their config bridges resolved before anything
	// starts, so a missing key or unsupported host config fails with an
	// actionable message before the session starts
	// (docs/design/agent-config.md §§7–8). Grok credentials use environment
	// forwarding like Claude's.
	var bridgeArgs, extraEnv, configWarnings []string
	var codexEndpoint string
	var credSource codexbridge.Source
	var grokCfg []byte
	if name == "codex" {
		b, err := codexBridge(argv[1:], cfg, fullAccess, input)
		if err != nil {
			id := recordError(name, argv, cwd, "reject", d.Mode.String(), string(d.Reason), root, "config", err.Error())
			fmt.Fprintf(os.Stderr, "Agentbox: cannot configure managed Codex session\ncause: %v\nhint: run `agentbox doctor`\ndetails: agentbox logs %s\n", err, shortExecID(id))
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
		// was only an input to source resolution (docs/design/agent-config.md §7.2).
		extraEnv = []string{codexbridge.APIKeyEnv + "=" + b.APIKey}
	}
	if name == "grok" {
		b, err := grokbridge.Load(os.Getenv, cfg.Session.GrokConfig.Keys, fullAccess, input)
		if err != nil {
			id := recordError(name, argv, cwd, "reject", d.Mode.String(), string(d.Reason), root, "config", err.Error())
			fmt.Fprintf(os.Stderr, "Agentbox: cannot configure managed Grok session\ncause: %v\nhint: run `agentbox doctor`\ndetails: agentbox logs %s\n", err, shortExecID(id))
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
		// Also under caller --settings: the waiver only acts in bypass mode.
		extraEnv = append(extraEnv, claudebridge.PermissionEnv(fullAccess, os.LookupEnv, cfg.EnvRules().Allows)...)
		if claudebridge.CallerSettings(argv[1:]) {
			skippedKeys = claudebridge.ProjectableKeys(cfg.Session.ClaudeSettings.Keys)
			settingsSkipped = len(skippedKeys) > 0 || fullAccess
		} else {
			proj, warnings, err := claudebridge.Project(
				claudebridge.SettingsPath(os.Getenv), cfg.Session.ClaudeSettings.Keys, input)
			if err != nil {
				id := recordError(name, argv, cwd, "reject", "managed", string(d.Reason), root, "config", err.Error())
				fmt.Fprintf(os.Stderr, "Agentbox: config error: %v\nhint: fix Claude settings and run `agentbox doctor`\ndetails: agentbox logs %s\n", err, shortExecID(id))
				return exitConfig
			} else {
				claudebridge.ApplyPermission(proj, fullAccess)
				claudeProj = proj
				configWarnings = append(configWarnings, warnings...)
			}
		}
	}

	// Antigravity CLI (agy): auth mode, OAuth credential loading, settings
	// projection, approval defaults, and unsupported argv warnings.
	var agyProj map[string]any
	var agyStatusLine agybridge.StatusLine
	var agyAuthMode, agyCredSource string
	var agyOAuthRaw []byte
	var agyLoginMode string
	var agySettingsSkipped []string
	if name == string(RoleAgy) {
		hostHome, _ := os.UserHomeDir()
		configWarnings = append(configWarnings, agybridge.ArgWarnings(argv[1:])...)
		agyAuthMode = agybridge.AuthMode(func(key string) string {
			if cfg.EnvRules().Allows(key) {
				return os.Getenv(key)
			}
			return ""
		})
		if agyAuthMode == agybridge.AuthAPIKey {
			agyCredSource = agybridge.AuthAPIKey
		} else {
			res, err := agyLoadOAuth(hostHome, input)
			if err != nil {
				id := recordError(name, argv, cwd, "reject", "managed", string(d.Reason), root, "config", err.Error())
				fmt.Fprintf(os.Stderr, "Agentbox: cannot load agy OAuth credential: %v\nhint: sign in on the host with `agy`, or set GEMINI_API_KEY\ndetails: agentbox logs %s\n", err, shortExecID(id))
				return exitConfig
			}
			agyCredSource = res.Source
			configWarnings = append(configWarnings, res.Warnings...)
			agyOAuthRaw = res.Raw
			agyLoginMode = res.Mode
		}
		if agybridge.CallerSettings(argv[1:]) {
			agySettingsSkipped = agybridge.SkippedKeys(cfg.Session.AgySettings.Keys, fullAccess, agyAuthMode == agybridge.AuthAPIKey)
			skippedKeys = agySettingsSkipped
		} else {
			proj, warnings, err := agybridge.Project(agybridge.HostSettingsPath(hostHome), cfg.Session.AgySettings.Keys, input)
			if err != nil {
				id := recordError(name, argv, cwd, "reject", "managed", string(d.Reason), root, "config", err.Error())
				fmt.Fprintf(os.Stderr, "Agentbox: config error: %v\nhint: fix agy settings and run `agentbox doctor`\ndetails: agentbox logs %s\n", err, shortExecID(id))
				return exitConfig
			}
			agybridge.ApplyDefaults(proj, fullAccess, agyAuthMode == agybridge.AuthAPIKey)
			agyProj = proj
			agyStatusLine = agybridge.PlanStatusLine(proj, hostHome)
			configWarnings = append(configWarnings, warnings...)
		}
		extraEnv = append(extraEnv, agybridge.FixedEnv()...)
	}

	start := time.Now()
	execID := session.NewExecID()
	var releaseExec func()
	c, created, err := container.EnsureHeldRegister(root, profile, cfg.Image.Ref(), os.Stderr, func(c *container.Info) error {
		var err error
		releaseExec, err = session.LockExecAs(c.RunRW(), execID, name)
		return err
	}, input)
	if releaseExec != nil {
		defer releaseExec()
	}
	if errors.Is(err, tools.ErrInterrupted) {
		fmt.Fprintf(os.Stderr, "Agentbox: tool download interrupted; nothing was published\nhint: %s\n", tools.MirrorHint)
		return exitInterrupted
	}
	if err != nil {
		var grantErr *grants.FileError
		var proxyErr *container.ProxyConfigError
		if errors.As(err, &grantErr) || errors.As(err, &proxyErr) {
			id := recordError(name, argv, cwd, "reject", "managed", string(d.Reason), root, "config", err.Error())
			fmt.Fprintf(os.Stderr, "Agentbox: config error: %v\nhint: run `%s`\ndetails: agentbox logs %s\n", err, confighint.Command(err), shortExecID(id))
			return exitConfig
		}
		logSession(sessionLog{
			name: name, argv: argv, cwd: cwd, decision: d,
			root: root, profile: profile, start: start, err: err,
			warnings: configWarnings, skipped: skippedKeys, credSource: credSource, agyCredSource: agyCredSource,
			permission: permission, permissionSource: permissionSource,
		})
		if errors.Is(err, container.ErrActiveMissing) {
			fmt.Fprintf(os.Stderr, "agentbox: %v\n", err)
			return exitProvisioning
		}
		fmt.Fprintf(os.Stderr,
			"Agentbox: failed to start managed workspace container\nworkspace: %s\ncontainer: %s\ncause: %v\n%s",
			root, workspace.ContainerName(root, profile), err, container.StartFailureHint(err))
		return exitProvisioning
	}

	toolTable, report, err := refreshManagedRuntime(*c, input)
	if errors.Is(err, tools.ErrInterrupted) {
		fmt.Fprintf(os.Stderr, "Agentbox: tool download interrupted; nothing was published\nhint: %s\n", tools.MirrorHint)
		return exitInterrupted
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "Agentbox: cannot refresh host tools and package configuration: %v\n", err)
		return exitProvisioning
	}
	configWarnings = append(configWarnings, report.Warnings...)
	syncSSH(*c, os.Stderr)
	tool, ok := toolTable[name]
	if !ok || tool.Reason != "" || tool.Directory == "" {
		fmt.Fprintf(os.Stderr, "Agentbox: host %s is unavailable: %s\nhint: %s\n", name, tool.Reason, unavailableHint(name, tool))
		return exitNotFound
	}
	if w := uvHostMissing(*c, toolTable); w != "" {
		// Other CLIs still start; uv and the shared cache do not work.
		fmt.Fprintf(os.Stderr, "Agentbox: error: %s\n", strings.TrimPrefix(w, uvHostMissingPrefix))
		configWarnings = append(configWarnings, w)
	}
	if tool.Warning != "" {
		configWarnings = append(configWarnings, tool.Warning)
	}

	// -w must use the canonical cwd: only canonical paths exist inside
	// the container (the workspace is mounted at its canonical path), so
	// a symlinked spelling like /var/... instead of /private/var/...
	// would fail chdir (docs/design/workspace.md §1).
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
	gw, err := prepareGateway(*c, execID, name, os.Environ(), cfg.EnvRules(), codexCred)
	if err != nil {
		fmt.Fprintln(os.Stderr, "Agentbox: cannot prepare gateway credentials")
		return exitProvisioning
	}
	defer gw.Revoke()
	if name == string(RoleAgy) && agyAuthMode == agybridge.AuthAPIKey && slices.Contains(gw.Withheld, agybridge.APIKeyEnv) {
		// The gateway does not replace GEMINI_API_KEY, so API key mode would
		// start without a key. Modes never fall back to OAuth silently.
		cause := agybridge.APIKeyEnv + " is withheld by the credential gateway; agy API key mode cannot start"
		id := recordError(name, argv, cwd, "reject", "managed", string(d.Reason), root, "config", cause)
		fmt.Fprintf(os.Stderr, "Agentbox: %s\nhint: unset %s to use the host agy OAuth sign-in, or turn off [proxy.gateway]\ndetails: agentbox logs %s\n", cause, agybridge.APIKeyEnv, shortExecID(id))
		return exitConfig
	}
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

	// exec/ and files/ staging goes only through a handle confined to the
	// container-writable run directory: the container may have replaced
	// any entry there with a link (docs/design/container.md §3). Planted entries are
	// repaired in place; what cannot be repaired fails provisioning.
	runDir, err := rundir.Open(c.RunRW())
	if err == nil {
		defer runDir.Close()
		for _, rel := range []string{paths.GuestExecDirName, paths.GuestFilesDirName + "/" + auxfiles.SnapshotSubdirName} {
			if err = runDir.EnsureDir(rel); err != nil {
				break
			}
		}
	}
	if err != nil {
		logSession(sessionLog{
			name: name, argv: argv, cwd: cwd, decision: d,
			root: root, profile: profile, container: c, created: created,
			execID: execID, start: start, err: err,
			warnings: configWarnings, skipped: skippedKeys, credSource: credSource, agyCredSource: agyCredSource,
			permission: permission, permissionSource: permissionSource,
		})
		fmt.Fprintf(os.Stderr, "Agentbox: cannot prepare the session run directory: %v\n", err)
		return exitProvisioning
	}

	// Per-exec files under the run dir; removed when the session ends,
	// or by the reaper if this shim dies first (docs/design/session-execution.md §4).
	var cleanup []string
	defer func() {
		for _, rel := range cleanup {
			_ = runDir.Remove(rel)
		}
	}()

	// Auxiliary config files: snapshot on the host, manifest for the
	// in-container installer (docs/design/agent-config.md §3).
	var install, remove []string
	var optionalMissing []string
	requiredAux := false
	removeMarkers := map[string]string{}
	defer auxfiles.CleanupSnapshot(runDir, execID)
	var files []config.AuxFile
	for _, f := range auxfiles.BuiltinFiles() {
		if f.CLI == "" || f.CLI == name {
			files = append(files, config.AuxFile{Host: f.Host(), Guest: f.Guest, Optional: true})
		}
	}
	builtinCount := len(files)
	for _, f := range cfg.Session.Files {
		// Repeats of built-ins that this session skips are still delivered.
		if builtin, duplicate, _ := f.BuiltinDuplicate(); !duplicate || (builtin.CLI != "" && builtin.CLI != name) {
			files = append(files, f)
		}
	}
	scriptReady := false
	for i, f := range files {
		action, marker, warn := auxfiles.Snapshot(f.Host, f.Guest, runDir, execID, input)
		if action != auxfiles.ActionInstall && !f.Optional {
			reason := warn
			if reason == "" {
				reason = "required host file is missing"
			}
			cause := fmt.Sprintf("auxiliary file %s: %s", f.Host, reason)
			id := recordError(name, argv, cwd, "reject", "managed", string(d.Reason), root, "config", cause)
			fmt.Fprintf(os.Stderr, "Agentbox: config error: %s\nhint: run `agentbox config check`\ndetails: agentbox logs %s\n", cause, shortExecID(id))
			return exitConfig
		}
		if i >= builtinCount && action != auxfiles.ActionInstall && f.Optional && warn == "" {
			optionalMissing = append(optionalMissing, f.Guest)
		}
		if warn != "" {
			configWarnings = append(configWarnings, auxSkippedWarning(warn))
		}
		switch action {
		case auxfiles.ActionInstall:
			if f.Guest == auxfiles.PowerlineScript {
				scriptReady = true
			}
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
		rel, err := grokbridge.WriteFile(runDir, execID, grokCfg)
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
		cleanup = append(cleanup, rel)
		// Stage the bytes directly: re-reading the exec/ copy would read
		// a file the container can replace.
		action, warn := auxfiles.SnapshotData(grokCfg, grokbridge.GuestFile(), runDir, execID)
		if action != auxfiles.ActionInstall {
			cause := warn
			if cause == "" {
				cause = "cannot stage Grok config projection"
			}
			id := recordError(name, argv, cwd, "reject", "managed", string(d.Reason), root, "provisioning", cause)
			fmt.Fprintf(os.Stderr, "Agentbox: cannot install Grok config projection: %s\nhint: run `agentbox upgrade`\ndetails: agentbox logs %s\n", cause, shortExecID(id))
			return exitProvisioning
		}
		install = append(install, grokbridge.GuestFile())
		requiredAux = true
	}
	var auxRequired []auxfiles.RequiredFile
	var auxCleanupCLI string
	var auxCleanupPaths []string
	if name == string(RoleAgy) {
		// Both auth modes declare every agy credential path as ephemeral:
		// OAuth installs the host login mode's files as required files and
		// removes them after the last agy session exits; the paths it does
		// not install (the other login mode's, or all of them in API key
		// mode) are dropped before start unless another agy session in the
		// container still uses them. The container mirrors the host's login
		// mode through the files alone; agy picks the mode from the marker.
		auxCleanupCLI = string(RoleAgy)
		auxCleanupPaths = agybridge.GuestCredentialPaths()
		requiredAux = true
		if agyAuthMode == agybridge.AuthOAuth && len(agyOAuthRaw) > 0 {
			type staged struct {
				suffix, guest string
				data          []byte
			}
			files := []staged{{agybridge.OAuthExecFileSuffix, agybridge.GuestOAuthTokenPath, agyOAuthRaw}}
			if agyLoginMode == agybridge.LoginUnified {
				files = []staged{
					{agybridge.OAuthExecFileSuffix, agybridge.GuestUnifiedOAuthTokenPath, agyOAuthRaw},
					{agybridge.UnifiedSessionExecFileSuffix, agybridge.GuestUnifiedSessionPath, []byte{}},
				}
			}
			for _, f := range files {
				rel, fileName, err := oauthbridge.WriteExecFile(runDir, execID, f.suffix, f.data)
				if err != nil {
					logSession(sessionLog{
						name: name, argv: argv, cwd: cwd, decision: d,
						root: root, profile: profile, container: c, created: created,
						execID: execID, start: start, err: err,
						warnings: configWarnings, skipped: skippedKeys, credSource: credSource, agyCredSource: agyCredSource,
						permission: permission, permissionSource: permissionSource,
					})
					fmt.Fprintf(os.Stderr, "Agentbox: cannot stage agy OAuth credential: %v\n", err)
					return exitProvisioning
				}
				cleanup = append(cleanup, rel)
				auxRequired = append(auxRequired, auxfiles.RequiredFile{
					Source: fileName,
					Guest:  f.guest,
				})
			}
		}
	}
	// auxProtocolMatches: the container's wrapper speaks our protocol, so a
	// session that reaches it applies the manifest's removals and their
	// staged markers can be dropped afterwards.
	auxProtocolMatches := false
	if len(install) > 0 || len(remove) > 0 || len(auxRequired) > 0 || len(auxCleanupPaths) > 0 {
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
			auxProtocolMatches = true
		}
		mp, err := auxfiles.WriteManifestSpec(runDir, execID, auxfiles.Manifest{
			Install:      install,
			Remove:       remove,
			Required:     auxRequired,
			CleanupCLI:   auxCleanupCLI,
			CleanupPaths: auxCleanupPaths,
		})
		if err != nil {
			logSession(sessionLog{
				name: name, argv: argv, cwd: cwd, decision: d,
				root: root, profile: profile, container: c, created: created,
				execID: execID, start: start, err: err,
				warnings: configWarnings, skipped: skippedKeys, credSource: credSource, agyCredSource: agyCredSource,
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
	// with the skipped key names (never values) (docs/design/agent-config.md §6).
	var injectArgs []string
	if len(claudeProj) > 0 {
		rel, err := claudebridge.WriteFile(runDir, execID, claudeProj)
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
		cleanup = append(cleanup, rel)
		injectArgs = []string{"--settings", claudebridge.GuestFile(execID)}
	}
	if name == string(RoleAgy) {
		if _, warn := agyStatusLine.Apply(agyProj, scriptReady && auxProtocolMatches); warn != "" {
			configWarnings = append(configWarnings, warn)
		}
	}
	if len(agyProj) > 0 {
		rel, guestPath, err := agybridge.WriteSettingsFile(runDir, execID, agyProj)
		if err != nil {
			logSession(sessionLog{
				name: name, argv: argv, cwd: cwd, decision: d,
				root: root, profile: profile, container: c, created: created,
				execID: execID, start: start, err: err,
				warnings: configWarnings, skipped: skippedKeys, credSource: credSource, agyCredSource: agyCredSource,
				permission: permission, permissionSource: permissionSource,
			})
			fmt.Fprintf(os.Stderr, "Agentbox: cannot write agy settings projection: %v\n", err)
			return exitProvisioning
		}
		cleanup = append(cleanup, rel)
		injectArgs = append([]string{"--settings", guestPath}, injectArgs...)
	}

	// Bridge overrides precede the caller's args so an explicit -c or
	// --model from the caller still wins (docs/design/agent-config.md §7.1).
	cliArgv := append([]string{tool.Guest(name)}, bridgeArgs...)
	cliArgv = append(cliArgv, injectArgs...)
	userArgs := argv[1:]
	if name == "codex" {
		userArgs = codexConfigScopes(bridgeArgs, userArgs)
	}
	cliArgv = append(cliArgv, userArgs...)
	var execReport session.ExecReport
	code, err := session.ExecHeldReport(*c, execID, execCwd, cliArgv, gw.Filter(os.Environ()), cfg.EnvRules(), extraEnv, &execReport)
	// err == nil means the wrapper ran, and it installs before spawning
	// the CLI — whatever the CLI's exit code, the removals were applied.
	if err == nil && auxProtocolMatches {
		for _, g := range remove {
			if err := auxfiles.ConfirmRemove(runDir, g, removeMarkers[g]); err != nil {
				fmt.Fprintf(os.Stderr, "agentbox: warning: cannot clear auxiliary file removal marker for %s: %v\n", g, err)
			}
		}
	}
	dropped := session.DroppedProxyEnv(*c, os.Environ(), cfg.EnvRules())
	notices := collectNotices(*c, cfg, dropped, settingsSkipped, agySettingsSkipped, configWarnings)
	for _, n := range execReport.Notices {
		if n.Code != "dropped-proxy" {
			notices = append(notices, n)
		}
	}
	if len(gw.Withheld) > 0 {
		notices = append(notices, logging.Notice{Code: "gateway-withheld", Message: strings.Join(gw.Withheld, ", ") + " not forwarded: credential gateway is on and does not replace them"})
	}
	logSession(sessionLog{
		name: name, argv: argv, cwd: cwd, decision: d,
		root: root, profile: profile, container: c, created: created,
		execID: execID, start: start, code: code, err: err,
		proxyForward: execReport.ProxyForward, gatewayEnv: gatewayEnv, dropped: dropped, skipped: skippedKeys, warnings: configWarnings,
		credSource: credSource, agyCredSource: agyCredSource,
		permission: permission, permissionSource: permissionSource, notices: notices, optionalMissing: optionalMissing,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr,
			"Agentbox: managed session failed\nworkspace: %s\ncontainer: %s\ncause: %v\nhint: run `agentbox doctor`\n",
			root, c.Name, err)
		return session.ForwardExit(err)
	}
	if term.IsTerminal(int(os.Stdin.Fd())) && term.IsTerminal(int(os.Stdout.Fd())) && len(notices) > 0 {
		fmt.Fprintf(os.Stderr, "agentbox: %d notices for this session (%s):\n", len(notices), shortExecID(execID))
		for _, n := range notices {
			fmt.Fprintf(os.Stderr, "  %-20s %s\n", n.Code, n.Message)
		}
	}
	return code
}

// unavailableHint is the recovery step for a requested CLI the tool layer
// could not provide.
func unavailableHint(name string, e tools.Entry) string {
	if e.Network {
		return tools.MirrorHint
	}
	return "install or repair the host " + name + " installation, then retry; run `agentbox doctor`"
}

const uvHostMissingPrefix = "uv-host-missing: "

// auxSkippedPrefix marks an optional auxiliary file that exists but was
// skipped (docs/design/agent-config.md §3). The auxfiles text names only the declared host
// path and the reason, never a resolved link target or file content.
const auxSkippedPrefix = "aux-file-skipped: "

func auxSkippedWarning(warn string) string { return auxSkippedPrefix + warn }

// uvHostMissing reports a container created with uv = true whose host no
// longer has uv. Grant validation rejects new generations in this state.
func uvHostMissing(c container.Info, entries map[string]tools.Entry) string {
	if c.Labels[uvcache.Label] != "true" || entries["uv"].Problem != tools.ProblemHostMissing {
		return ""
	}
	return uvHostMissingPrefix + "workspace grant uv = true but the host has no uv; uv and the shared cache are unavailable in this container. Install uv on the host, or remove uv = true and run `agentbox grant apply`"
}

func collectNotices(c container.Info, cfg config.Config, dropped []string, settingsSkipped bool, agySettingsSkipped []string, warnings []string) []logging.Notice {
	var out []logging.Notice
	add := func(code, message string) { out = append(out, logging.Notice{Code: code, Message: message}) }
	st, _ := envstate.Load(c.WorkspaceID())
	a := container.EvaluateExisting(c.Workspace(), c.Profile(), cfg.Image.Ref(), &c, st)
	if a.Pending() {
		add("upgrade", a.UpgradeHint())
	}
	for _, name := range dropped {
		if c.Labels[container.LabelNetwork] == "proxy" {
			add("dropped-proxy", "proxied workspace; proxy variables are not forwarded: "+name)
		} else {
			add("dropped-proxy", name+" points to loopback and was not forwarded; run agentbox upgrade to enable forwarding")
		}
	}
	if settingsSkipped {
		add("settings-skipped", "caller passed --settings; Agentbox Claude settings (host projection, approval default) were not applied")
	}
	if len(agySettingsSkipped) > 0 {
		add("agy-settings-skipped", "caller passed --settings; Agentbox agy settings ("+strings.Join(agySettingsSkipped, ", ")+") were not applied")
	}
	for _, note := range container.ProxyNotes(c) {
		if note != "network: proxy" {
			add(note, container.ProxyNoteMessage(note))
		}
	}
	for _, w := range warnings {
		// Auxiliary file skips come first: they embed a host path.
		// Key-type warnings next: they may name a status line key
		// (tui.status_line, ui.status_line) without being a dropped
		// status line command. Fallback warnings come before all of
		// them: they embed an arbitrary host error text.
		switch {
		case strings.HasPrefix(w, auxSkippedPrefix):
			add("aux-file-skipped", strings.TrimPrefix(w, auxSkippedPrefix))
		case strings.HasPrefix(w, "uv-link-unavailable: "):
			add("uv-link-unavailable", w)
		case strings.HasPrefix(w, "uv-cache-unavailable: "):
			add("uv-cache-unavailable", w)
		case strings.HasPrefix(w, uvHostMissingPrefix):
			add("uv-host-missing", w)
		case strings.Contains(w, "previously generated"):
			add("package-config-fallback", w)
		case strings.Contains(w, "using currently published version"):
			add("tool-fallback", w)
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
		case strings.HasPrefix(w, "agy "):
			add("agy-arg-unsupported", w)
		case strings.Contains(w, "unsupported"):
			add("codex-key-unsupported", w)
		case strings.Contains(w, "aux protocol"):
			add("aux-protocol", "container wrapper cannot install optional auxiliary files; run `agentbox upgrade`")
		default:
			// Never drop a warning: unclassified ones still reach the user.
			add("config-warning", w)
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
// exclusion (docs/design/agent-config.md §7.2).
func codexBridge(args []string, cfg config.Config, fullAccess bool, input ...*hostinput.Reader) (*codexbridge.Bridge, error) {
	if err := codexbridge.CheckUserArgs(args); err != nil {
		return nil, err
	}
	return codexbridge.Load(os.Getenv, cfg.Session.CodexConfig.Keys, fullAccess, input...)
}

// sessionLog is the managed-session record assembled across the
// provisioning path (docs/design/host-state-and-logging.md §4).
type sessionLog struct {
	name, cwd, root, profile, execID string
	argv                             []string
	decision                         routing.Decision
	container                        *container.Info
	created                          bool
	start                            time.Time
	code                             int
	err                              error
	proxyForward                     []logging.ProxyForward
	dropped, skipped, warnings       []string
	gatewayEnv                       []string
	optionalMissing                  []string
	notices                          []logging.Notice
	credSource                       codexbridge.Source
	agyCredSource                    string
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
		ProxyForward:          s.proxyForward,
		GatewayEnv:            s.gatewayEnv,
		CodexCredentialSource: string(s.credSource),
		AgyCredentialSource:   s.agyCredSource,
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
		cat := session.ExecErrorCategory(s.err)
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

// passthrough resolves the real host CLI and execs it, per docs/design/shim-and-routing.md §3.
func passthrough(name string, argv []string, d routing.Decision, cwd, configError string) int {
	self, _ := os.Executable()
	dirs := sanitizePath(os.Getenv("PATH"), paths.ShimDir())
	real := resolveCLI(name, dirs, self)
	if real == "" {
		record(name, argv, cwd, "passthrough", routing.ModeHost.String(), string(d.Reason), d.Workspace, "cli")
		// Behave like the shell's command-not-found: bare message, no
		// Agentbox prefix, exit 127 (docs/design/shim-and-routing.md §3).
		fmt.Fprintf(os.Stderr, "%s: command not found\n", name)
		return exitNotFound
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
// exec there is no process left to log the exit (docs/design/shim-and-routing.md §3). Logging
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
// docs/design/shim-and-routing.md §6.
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
// back in (docs/design/shim-and-routing.md §3).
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
// Exported for `agentbox doctor` (docs/design/host-state-and-logging.md §3.2).
func ResolveHostCLI(name, pathEnv string) string {
	self, _ := os.Executable()
	return resolveCLI(name, sanitizePath(pathEnv, paths.ShimDir()), self)
}

// resolveCLI returns the first executable candidate named `name` in dirs
// that is not the same file as the agentbox binary itself (os.SameFile
// also catches hardlinks and symlink chains — docs/design/shim-and-routing.md §4). PATH is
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
// the limit (docs/design/shim-and-routing.md §4).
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

// shortExecID is the 12-char display form of an exec ID; `agentbox logs`
// accepts it as a prefix.
func shortExecID(id string) string {
	if len(id) > 12 {
		return id[:12]
	}
	return id
}
