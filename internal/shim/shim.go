package shim

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/KeithCoreDumped/agentbox/internal/auxfiles"
	"github.com/KeithCoreDumped/agentbox/internal/claudebridge"
	"github.com/KeithCoreDumped/agentbox/internal/codexbridge"
	"github.com/KeithCoreDumped/agentbox/internal/config"
	"github.com/KeithCoreDumped/agentbox/internal/container"
	"github.com/KeithCoreDumped/agentbox/internal/logging"
	"github.com/KeithCoreDumped/agentbox/internal/paths"
	"github.com/KeithCoreDumped/agentbox/internal/platform"
	"github.com/KeithCoreDumped/agentbox/internal/routing"
	"github.com/KeithCoreDumped/agentbox/internal/session"
	"github.com/KeithCoreDumped/agentbox/internal/version"
	"github.com/KeithCoreDumped/agentbox/internal/workspace"
)

// Exit codes. 90–99 are reserved for agentbox itself so they can be told
// apart from CLI exit codes; 126/127 follow shell convention.
const (
	exitNotImplemented = 90
	exitRecursion      = 91
	exitProvisioning   = 92
	exitStateError     = 93
	exitNotManaged     = 94
	exitCannotExec     = 126
	exitNotFound       = 127

	// maxShimDepth bounds nested shim invocations (design 01 §4).
	maxShimDepth = 3

	// GuestCLIDir is where the managed image's npm-global CLIs live
	// (node base image). docker exec invokes the real CLI by absolute
	// path so a shim can never be hit in-container (design 01 §4, 03 §1).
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

	cfg, _ := config.Load() // defaults are fine if unreadable
	roots, err := workspace.ManagedRoots()
	if err != nil {
		// Fail closed: with the registry unreadable we cannot tell a
		// managed workspace from an unmanaged one, so a passthrough
		// could silently run outside the sandbox.
		record(name, argv, cwd, "reject", "", string(routing.ReasonStateError), "", "agentbox")
		fmt.Fprintf(os.Stderr, "Agentbox: cannot read workspace state: %v\n", err)
		return exitStateError
	}
	decision := routing.Decide(name, argv[1:], os.Getenv, cwd, cfg.Routing.HostCommands[name], roots)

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
	return passthrough(name, argv, decision, cwd)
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

	// Codex needs its config bridge resolved before anything starts, so a
	// missing endpoint or unsupported auth.json fails with an actionable
	// message instead of a half-configured session (design 02 §8).
	var bridgeArgs, extraEnv, configWarnings []string
	var credSource codexbridge.Source
	if name == "codex" {
		b, err := codexBridge(argv[1:], cfg)
		if err != nil {
			record(name, argv, cwd, "reject", d.Mode.String(), string(d.Reason), root, "agentbox")
			fmt.Fprintf(os.Stderr, "Agentbox: cannot configure managed Codex session\ncause: %v\nhint: run `agentbox doctor`\n", err)
			return exitProvisioning
		}
		for _, w := range b.Warnings {
			fmt.Fprintf(os.Stderr, "agentbox: warning: %s\n", w)
		}
		configWarnings = append(configWarnings, b.ConfigWarnings...)
		bridgeArgs = b.Args
		credSource = b.Source
		// Overrides the caller's AGENTBOX_CODEX_API_KEY by name; that one
		// was only an input to source resolution (design 02 §8.2).
		extraEnv = []string{codexbridge.APIKeyEnv + "=" + b.APIKey}
	}

	// Claude settings: if the caller already passed --settings, yield
	// without reading the host file (the projection would not be used).
	// A broken host settings.json is a warning plus an empty projection
	// so the session still starts; doctor keeps reporting fail
	// (design 02 §8.3).
	var claudeProj map[string]any
	var skippedKeys []string
	if name == "claude" {
		if claudebridge.CallerSettings(argv[1:]) {
			skippedKeys = claudebridge.ProjectableKeys(cfg.Session.ClaudeSettings.Keys)
		} else {
			proj, warnings, err := claudebridge.Project(
				claudebridge.SettingsPath(os.Getenv), cfg.Session.ClaudeSettings.Keys)
			if err != nil {
				fmt.Fprintf(os.Stderr, "agentbox: warning: %v; Claude settings projection not applied\n", err)
				configWarnings = append(configWarnings, err.Error())
			} else {
				claudeProj = proj
				configWarnings = append(configWarnings, warnings...)
			}
		}
	}

	start := time.Now()
	c, created, err := container.Ensure(root, profile, cfg.Image.Tag, os.Stderr)
	if err != nil {
		logSession(sessionLog{
			name: name, argv: argv, cwd: cwd, decision: d,
			root: root, profile: profile, start: start, err: err,
			warnings: configWarnings, skipped: skippedKeys, credSource: credSource,
		})
		fmt.Fprintf(os.Stderr,
			"Agentbox: failed to start managed workspace container\nworkspace: %s\ncontainer: %s\ncause: %v\nhint: run `agentbox doctor`\n",
			root, workspace.ContainerName(root, profile), err)
		return exitProvisioning
	}
	warnIfImageCLIOutdatesHost(name, cfg.Image.Tag)

	// -w must use the canonical cwd: only canonical paths exist inside
	// the container (the workspace is mounted at its canonical path), so
	// a symlinked spelling like /var/... instead of /private/var/...
	// would fail chdir (design 02 §1).
	execCwd := cwd
	if canonical, err := workspace.Canonicalize(cwd); err == nil {
		execCwd = canonical
	}
	execID := session.NewExecID()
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
	removeMarkers := map[string]string{}
	defer auxfiles.CleanupSnapshot(runDir, execID)
	for _, f := range cfg.Session.Files {
		action, marker, warn := auxfiles.Snapshot(f.Host, f.Guest, runDir, execID)
		if warn != "" {
			fmt.Fprintf(os.Stderr, "agentbox: warning: %s\n", warn)
		}
		switch action {
		case auxfiles.ActionInstall:
			install = append(install, f.Guest)
		case auxfiles.ActionRemove:
			remove = append(remove, f.Guest)
			removeMarkers[f.Guest] = marker
		}
	}
	// confirmRemove: the container's wrapper speaks our protocol, so a
	// session that reaches it applies the manifest's removals and their
	// staged markers can be dropped afterwards.
	confirmRemove := false
	if len(install) > 0 || len(remove) > 0 {
		proto, perr := containerAuxProtocol(runDir, c.Name)
		switch {
		case perr != nil:
			fmt.Fprintf(os.Stderr,
				"agentbox: warning: cannot check the container's agentbox-exec aux protocol (%v); auxiliary files may not be installed\n", perr)
		case proto != auxfiles.ProtocolVersion:
			fmt.Fprintf(os.Stderr,
				"agentbox: warning: container agentbox-exec aux protocol %d (host %d); auxiliary files will not be installed — run `agentbox image update`, then `agentbox rm` this workspace's container\n",
				proto, auxfiles.ProtocolVersion)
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
	if len(skippedKeys) > 0 {
		fmt.Fprintf(os.Stderr,
			"agentbox: warning: caller passed --settings; host Claude settings projection (%s) not applied\n",
			strings.Join(skippedKeys, ", "))
	} else if len(claudeProj) > 0 {
		hostPath, err := claudebridge.WriteFile(runDir, execID, claudeProj)
		if err != nil {
			logSession(sessionLog{
				name: name, argv: argv, cwd: cwd, decision: d,
				root: root, profile: profile, container: c, created: created,
				execID: execID, start: start, err: err,
				warnings: configWarnings, skipped: skippedKeys, credSource: credSource,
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
	cliArgv = append(cliArgv, argv[1:]...)
	code, err := session.Exec(*c, execID, execCwd, cliArgv, os.Environ(), cfg.Session.EnvPassthrough, extraEnv)
	// err == nil means the wrapper ran, and it installs before spawning
	// the CLI — whatever the CLI's exit code, the removals were applied.
	if err == nil && confirmRemove {
		for _, g := range remove {
			if err := auxfiles.ConfirmRemove(runDir, g, removeMarkers[g]); err != nil {
				fmt.Fprintf(os.Stderr, "agentbox: warning: cannot clear auxiliary file removal marker for %s: %v\n", g, err)
			}
		}
	}
	dropped := session.DroppedLoopbackProxies(os.Environ(), cfg.Session.EnvPassthrough)
	logSession(sessionLog{
		name: name, argv: argv, cwd: cwd, decision: d,
		root: root, profile: profile, container: c, created: created,
		execID: execID, start: start, code: code, err: err,
		dropped: dropped, skipped: skippedKeys, warnings: configWarnings,
		credSource: credSource,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr,
			"Agentbox: managed session failed\nworkspace: %s\ncontainer: %s\ncause: %v\nhint: run `agentbox doctor`\n",
			root, c.Name, err)
		return exitProvisioning
	}
	return code
}

// codexBridge loads the Codex config bridge from the host environment
// and refuses caller overrides that would undo the key's shell-env
// exclusion (design 02 §8.2).
func codexBridge(args []string, cfg config.Config) (*codexbridge.Bridge, error) {
	if err := codexbridge.CheckUserArgs(args); err != nil {
		return nil, err
	}
	return codexbridge.Load(os.Getenv, cfg.Session.CodexConfig.Keys)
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
	credSource                       codexbridge.Source
}

func logSession(s sessionLog) {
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
		CodexCredentialSource: string(s.credSource),
		ConfigSkipped:         s.skipped,
		ConfigWarnings:        s.warnings,
	}
	if s.container != nil {
		e.Container = s.container.Name
	}
	if s.err != nil {
		cat := "provisioning"
		e.ErrorCategory = &cat
	} else {
		e.ExitCode = &s.code
		if s.code != 0 {
			cat := "cli"
			e.ErrorCategory = &cat
		}
	}
	_ = logging.Append(e)
}

// containerAuxProtocol returns the auxiliary-file protocol of the
// container's own agentbox-exec, cached under the container run dir
// (dropped on create/start, the only times the wrapper can change) so
// only the first session after a start pays for the probe. Probe
// failures are not cached.
func containerAuxProtocol(runDir, containerName string) (int, error) {
	if v, ok := auxfiles.CachedProtocol(runDir); ok {
		return v, nil
	}
	v, err := container.ExecAuxProtocol(containerName)
	if err != nil {
		return 0, err
	}
	auxfiles.StoreProtocol(runDir, v)
	return v, nil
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
	present, err := container.ImagePresent(cfg.Image.Tag)
	switch {
	case errors.Is(err, container.ErrDockerNotFound):
		return 0, false
	case err != nil:
		probeLog(name, argv, cwd, 0, time.Now(), "docker")
		fmt.Fprintf(os.Stderr, "Agentbox: cannot check managed image %s: %v\n", cfg.Image.Tag, err)
		return exitProvisioning, true
	case !present:
		return 0, false
	}

	start := time.Now()
	runArgv := append([]string{GuestCLIDir + "/" + name}, argv[1:]...)
	code, runErr := container.RunImage(cfg.Image.Tag, runArgv, os.Stdout, os.Stderr)
	if runErr != nil {
		probeLog(name, argv, cwd, 0, start, "docker")
		fmt.Fprintf(os.Stderr, "Agentbox: version probe failed: %v\n", runErr)
		return exitProvisioning, true
	}
	fmt.Fprintf(os.Stderr, "agentbox: version reported from managed image %s\n", cfg.Image.Tag)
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
func passthrough(name string, argv []string, d routing.Decision, cwd string) int {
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

	record(name, argv, cwd, "passthrough", routing.ModeHost.String(), string(d.Reason), d.Workspace, "")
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
	e := logging.Event{
		Event:     event,
		CLI:       name,
		Mode:      mode,
		Reason:    reason,
		Cwd:       cwd,
		Workspace: ws,
		ArgShape:  logging.ArgShape(argv[1:]),
		Argc:      len(argv) - 1,
	}
	if errCategory != "" {
		e.ErrorCategory = &errCategory
	}
	_ = logging.Append(e)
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
