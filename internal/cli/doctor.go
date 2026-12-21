package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"golang.org/x/sys/unix"
	"golang.org/x/term"

	"github.com/KeithCoreDumped/agentbox/internal/agybridge"
	"github.com/KeithCoreDumped/agentbox/internal/auxfiles"
	"github.com/KeithCoreDumped/agentbox/internal/claudebridge"
	"github.com/KeithCoreDumped/agentbox/internal/codexbridge"
	"github.com/KeithCoreDumped/agentbox/internal/config"
	"github.com/KeithCoreDumped/agentbox/internal/container"
	"github.com/KeithCoreDumped/agentbox/internal/fslock"
	"github.com/KeithCoreDumped/agentbox/internal/grants"
	"github.com/KeithCoreDumped/agentbox/internal/grokbridge"
	"github.com/KeithCoreDumped/agentbox/internal/homes"
	"github.com/KeithCoreDumped/agentbox/internal/hostinput"
	"github.com/KeithCoreDumped/agentbox/internal/linkagent"
	"github.com/KeithCoreDumped/agentbox/internal/paths"
	"github.com/KeithCoreDumped/agentbox/internal/pkgcfg"
	"github.com/KeithCoreDumped/agentbox/internal/platform"
	"github.com/KeithCoreDumped/agentbox/internal/proxy"
	"github.com/KeithCoreDumped/agentbox/internal/session"
	"github.com/KeithCoreDumped/agentbox/internal/shim"
	"github.com/KeithCoreDumped/agentbox/internal/tools"
	"github.com/KeithCoreDumped/agentbox/internal/uvcache"
	semver "github.com/KeithCoreDumped/agentbox/internal/version"
	"github.com/KeithCoreDumped/agentbox/internal/workspace"
)

const (
	ansiReset  = "\x1b[0m"
	ansiGreen  = "\x1b[32m"
	ansiYellow = "\x1b[33m"
	ansiRed    = "\x1b[31m"
)

// managedCLIs are the CLIs agentbox can shim (docs/design/overview.md §1).
var managedCLIs = []string{"claude", "codex", "grok", "agy"}

// doctorProbeAgyOAuth probes host agy OAuth credential presence without
// reading secret values; tests replace it.
var doctorProbeAgyOAuth = agybridge.ProbeOAuth

// doctor accumulates check results; any failure sets the exit code.
// Output is grouped under section headings; empty sections are omitted.
type doctor struct {
	input       *hostinput.Reader
	out         io.Writer
	color       bool
	failed      bool
	section     string
	nextSection string
	okN         int
	warnN       int
	failN       int
}

func (d *doctor) begin(name string) { d.nextSection = name }

func (d *doctor) flushSection() {
	if d.nextSection == "" {
		return
	}
	if d.section != "" {
		fmt.Fprintln(d.out)
	}
	fmt.Fprintf(d.out, "%s\n", d.nextSection)
	d.section = d.nextSection
	d.nextSection = ""
}

func (d *doctor) ok(format string, a ...any) {
	d.okN++
	d.report("ok", "   ", format, a...)
}

func (d *doctor) warn(format string, a ...any) {
	d.warnN++
	d.report("warn", " ", format, a...)
}

// info reports an optional or transient state; it is not counted.
func (d *doctor) info(format string, a ...any) {
	d.report("info", " ", format, a...)
}

func (d *doctor) fail(format string, a ...any) {
	d.failed = true
	d.failN++
	d.report("fail", " ", format, a...)
}

func (d *doctor) report(kind, pad, format string, a ...any) {
	d.flushSection()
	fmt.Fprintf(d.out, "  %s%s%s\n", statusTag(d.color, kind), pad, fmt.Sprintf(format, a...))
}

func (d *doctor) summary() {
	if d.okN+d.warnN+d.failN == 0 {
		return
	}
	fmt.Fprintln(d.out)
	parts := []string{paint(d.color, ansiGreen, fmt.Sprintf("%d ok", d.okN))}
	if d.warnN > 0 {
		w := "warnings"
		if d.warnN == 1 {
			w = "warning"
		}
		parts = append(parts, paint(d.color, ansiYellow, fmt.Sprintf("%d %s", d.warnN, w)))
	}
	if d.failN > 0 {
		f := "failures"
		if d.failN == 1 {
			f = "failure"
		}
		parts = append(parts, paint(d.color, ansiRed, fmt.Sprintf("%d %s", d.failN, f)))
	}
	fmt.Fprintln(d.out, strings.Join(parts, ", "))
}

// shouldColor is true when w is a terminal and the user has not asked
// for plain output (NO_COLOR, or TERM=dumb).
func shouldColor(w io.Writer) bool {
	if os.Getenv("NO_COLOR") != "" || os.Getenv("TERM") == "dumb" {
		return false
	}
	f, ok := w.(*os.File)
	return ok && term.IsTerminal(int(f.Fd()))
}

func paint(color bool, code, s string) string {
	if !color {
		return s
	}
	return code + s + ansiReset
}

func statusTag(color bool, kind string) string {
	tag := "[" + kind + "]"
	switch kind {
	case "ok":
		return paint(color, ansiGreen, tag)
	case "warn":
		return paint(color, ansiYellow, tag)
	case "fail":
		return paint(color, ansiRed, tag)
	default:
		return tag
	}
}

// cmdDoctor implements `agentbox doctor` (docs/design/host-state-and-logging.md §3.2): docker and the
// managed image are reachable, the shim dir sits early on PATH, host CLIs
// resolve to usable host binaries, Claude and Grok
// credential env vars are present, the Codex and Grok config bridge inputs
// are usable, and loopback proxy vars (withheld from sessions) are
// flagged. Warnings do not fail the check; failures exit 1.
func cmdDoctor(args []string, stdout, stderr io.Writer) int {
	fix := len(args) == 1 && args[0] == "--fix"
	if len(args) > 0 && !fix {
		fmt.Fprintf(stderr, "Agentbox: doctor accepts only --fix\n")
		return 2
	}
	cfg, cfgErr := config.Load()
	configuredFiles := cfg.Session.Files
	d := &doctor{input: container.HostInput(), out: stdout, color: shouldColor(stdout)}

	// A corrupt config.toml must not silently degrade to defaults —
	// doctor exists precisely to surface a broken environment.
	// Doctor summarises every configuration file: config.toml here (as
	// `config check` without the Docker-side proxy test, which the Proxy
	// section covers) and each workspace grant below (as `grant check`).
	d.begin("Config")
	if cfgErr != nil {
		d.fail("cannot read %s: %v (checks below run on defaults)",
			filepath.Join(paths.ConfigDir(), "config.toml"), cfgErr)
		cfg = config.Default()
	} else if cfg.Proxy != nil {
		if _, err := proxy.Render(*cfg.Proxy); err != nil {
			d.fail("%s: [proxy]: %v", configPath(), err)
		} else {
			d.ok("%s valid", configPath())
		}
	} else {
		d.ok("%s valid", configPath())
	}

	for _, list := range cfg.ListResults() {
		d.info("%s", list.Name)
		if len(list.Entries) == 0 {
			d.info("  (empty)")
		}
		for _, entry := range list.Entries {
			d.listEntry(entry)
		}
		for _, note := range list.Info {
			d.info("  %s", note)
		}
	}

	// 1. Docker CLI + daemon.
	d.begin("Docker")
	if v, err := container.DockerVersion(); err != nil {
		d.fail("%v", err)
	} else {
		d.ok("server version %s", v)
	}

	// 2. Managed image present locally.
	d.begin("Image")
	imagePresent := false
	switch present, err := container.ImagePresent(cfg.Image.Ref()); {
	case cfgErr != nil:
		d.info("target image checks skipped until config.toml is valid")
	case err != nil:
		d.fail("%s: %v", cfg.Image.Ref(), err)
	case !present:
		// Existing containers stay usable; workspaces that need the image
		// are reported as blocked by the shared assessment below.
		d.info("%s not present; run `agentbox pull`, or it is pulled when a container is first created", cfg.Image.Ref())
	default:
		imagePresent = true
		d.ok("%s present", cfg.Image.Ref())
	}

	// 3. Shim dir on PATH, and ahead of every real CLI it shadows.
	// Host binary identity and image-vs-host versions belong with the
	// Claude/Codex/Grok sections; PATH only reports lookup order.
	d.begin("PATH")
	pathEnv := os.Getenv("PATH")
	shimIdx := dirIndex(pathEnv, paths.ShimDir())
	if shimIdx < 0 {
		if entry, fix := literalTildeShim(pathEnv); entry != "" {
			d.fail("PATH contains the literal entry %s, usually because quotes stopped ~ expansion; most programs do not expand ~ in PATH, so the shim is not used. Use `export PATH=\"%s:$PATH\"` or unquoted `PATH=%s:$PATH`", printable(entry), fix[0], fix[1])
		} else {
			d.fail("shim dir %s is not on PATH; add it early in your login-shell PATH", paths.ShimDir())
		}
	} else {
		d.ok("shim dir %s on PATH at position %d", paths.ShimDir(), shimIdx)
	}
	hostPath := map[string]string{}
	for _, name := range managedCLIs {
		p := shim.ResolveHostCLI(name, pathEnv)
		hostPath[name] = p
		if p == "" {
			continue
		}
		if hostIdx := dirIndex(pathEnv, filepath.Dir(p)); shimIdx >= 0 && hostIdx >= 0 && hostIdx < shimIdx {
			d.fail("shim dir is behind %s on PATH; %s calls bypass agentbox", filepath.Dir(p), name)
		}
	}

	// 4–8. Per CLI: host binary, image-vs-host version (docs/design/shim-and-routing.md §8),
	// then credentials and projected settings. Values are never printed.
	d.begin("Claude")
	d.hostCLI("claude", hostPath["claude"], imagePresent, cfg.Image.Ref())
	d.claudeCredentials()
	d.claudeSettings(cfg)

	d.begin("Codex")
	d.hostCLI("codex", hostPath["codex"], imagePresent, cfg.Image.Ref())
	d.codexBridge(cfg)

	d.begin("Grok")
	d.hostCLI("grok", hostPath["grok"], imagePresent, cfg.Image.Ref())
	d.grokBridge(cfg)

	d.begin("Agy")
	d.hostCLI("agy", hostPath["agy"], imagePresent, cfg.Image.Ref())
	d.agyBridge(cfg)

	d.toolLayer(cfg)

	// 9. Auxiliary config files (docs/design/agent-config.md §3): configured host files
	// must be usable; absent ones only warn, like the Codex inputs. The
	// image wrapper must speak the same protocol or files stay uninstalled.
	d.begin("Files")
	d.auxFiles(configuredFiles)
	if imagePresent {
		d.auxProtocol(cfg)
	}

	d.begin("GPU")
	for _, note := range container.GPUExposureWarnings(cfg.Image.Ref()) {
		d.warn("%s", note)
	}

	d.begin("Environment")
	if cfgErr == nil {
		d.environmentState(cfg)
	} else {
		d.info("target environment checks skipped until config.toml is valid")
	}

	// 10. Workspace grants (docs/design/grants.md §7).
	d.begin("Workspaces")
	if _, err := platform.ContainerUser(); err != nil {
		d.warn("container user: unknown: %v", err)
	}
	_, hostHome, hostErr := platform.HostUser()
	if hostErr != nil {
		d.fail("host user: %v", hostErr)
	}
	d.workspaceGrants(cfg, false, hostHome)

	d.begin("Home")
	d.homeVolume()

	// 11. Without a tunnel, a loopback proxy would reach the container
	// rather than the host proxy. Diagnostics report names without values
	// (docs/design/session-execution.md §2.2).
	if cfg.Proxy != nil {
		d.begin("Proxy")
		d.flushSection()
		if err := container.ProxyDoctor(d.out); err != nil {
			d.fail("%v", err)
		} else {
			d.ok("proxy configuration and topology inspected")
		}
		if cfg.Proxy.CustomImage() {
			d.warn("proxy.image overrides the built-in %s; use it only to mirror that version", proxy.DefaultImage)
		}
	}
	d.begin("Network")
	d.probeLoopbackProxies("", os.Environ(), cfg.EnvRules())
	if infos, e := container.List(); e == nil {
		for _, c := range infos {
			if c.State != "running" {
				continue
			}
			state, ports := container.ProxyTunnelStatus(c.RunDir())
			if state == "down" {
				d.info("%s: proxy tunnel down for ports %v; start a session or agentbox exec to recover", c.Name, ports)
			}
			proto, _ := container.AppliedProtocol(c)
			if c.Labels[container.LabelNetwork] == "proxy" {
				d.info("%s: proxy workspace does not forward proxy variables", c.Name)
			} else if proto < auxfiles.TunnelProtocol {
				d.info("%s: old helper drops loopback proxies; run agentbox upgrade", c.Name)
			}
			d.sshBridge(c, proto)
		}
	}
	d.relayHelpers()

	d.summary()
	if d.failed {
		return 1
	}
	return 0
}

// hostCLI reports the native source used by the tool layer. Image versions
// no longer constrain host updates.
func (d *doctor) hostCLI(name, hostPath string, _ bool, _ string) {
	if hostPath == "" {
		d.info("host %s not found; it is unavailable in managed sessions", name)
		return
	}
	if runtime.GOOS != "linux" {
		d.ok("host %s resolves to %s; matching Linux artifact is downloaded", name, hostPath)
		return
	}
	s, err := tools.Resolve(name, hostPath, runtime.GOARCH)
	if err != nil {
		d.warn("host %s cannot be inspected: %v", name, err)
		return
	}
	if s.Reason != "" {
		d.warn("host %s unavailable: %s", name, s.Reason)
		return
	}
	d.ok("host %s %s from %s", name, s.Version, s.Root)
}

// claudeCredentials reports whether a Claude credential env var is set
// (docs/design/host-state-and-logging.md §3.2). ANTHROPIC_AUTH_TOKEN is the usual setting (bearer token
// for a custom base URL); ANTHROPIC_API_KEY is also accepted. Values are
// never printed.
func (d *doctor) claudeCredentials() {
	const token, key = "ANTHROPIC_AUTH_TOKEN", "ANTHROPIC_API_KEY"
	hasToken := strings.TrimSpace(os.Getenv(token)) != ""
	hasKey := strings.TrimSpace(os.Getenv(key)) != ""
	switch {
	case !hasToken && !hasKey:
		d.warn("no %s or %s set; managed Claude sessions need one", token, key)
	default:
		if hasToken {
			d.ok("%s set", token)
		}
		if hasKey {
			d.ok("%s set", key)
		}
	}
}

// codexBridge checks the Codex bridge inputs for the credential source
// the current environment selects (docs/design/agent-config.md §7.1). Only the source name
// is printed, never the endpoint or key. The host source is a warning:
// managed sessions then share the host Codex login. Under the host source
// a missing auth.json only warns — a Claude-only setup never needs it —
// but present-yet-unusable inputs fail, since every managed Codex session
// would be refused.
func (d *doctor) codexBridge(cfg config.Config) {
	src, err := codexbridge.ResolveSource(os.Getenv)
	if err != nil {
		d.fail("codex credentials: %v", err)
		return
	}
	switch src {
	case codexbridge.SourceEnv:
		d.ok("credential source: env (%s, %s)", codexbridge.BaseURLEnv, codexbridge.APIKeyEnv)
	default:
		d.warn("credential source: host (host Codex provider endpoint and auth.json); set %s and %s for dedicated managed-session credentials",
			codexbridge.BaseURLEnv, codexbridge.APIKeyEnv)
	}

	home := codexbridge.Home(os.Getenv)
	configPath := filepath.Join(home, "config.toml")
	host, err := codexbridge.ReadConfig(configPath, d.input)
	if err != nil {
		d.fail("codex config: %v", err)
		return
	}
	p, err := codexbridge.SelectProvider(host, configPath, src)
	if err != nil {
		d.fail("codex config: %v", err)
		return
	}
	endpoint, err := codexbridge.Endpoint(os.Getenv, src, host, p, configPath)
	if err != nil {
		d.fail("codex endpoint: %v", err)
		return
	}
	d.ok("endpoint resolves to a valid http(s) URL")

	if src == codexbridge.SourceHost {
		authPath := filepath.Join(home, "auth.json")
		if _, statErr := os.Lstat(authPath); os.IsNotExist(statErr) {
			d.warn("%s not found; managed Codex sessions need `codex login --with-api-key` on the host, or both %s and %s set",
				authPath, codexbridge.BaseURLEnv, codexbridge.APIKeyEnv)
		} else if _, warnings, err := codexbridge.ReadAPIKey(authPath, d.input); err != nil {
			d.fail("codex auth: %v", err)
		} else {
			for _, w := range warnings {
				d.warn("%s", w)
			}
			d.ok("%s holds a supported API-key login", authPath)
		}
	}

	if _, warnings, err := codexbridge.Project(host, configPath, p, endpoint, cfg.Session.CodexConfig.Keys); err != nil {
		d.fail("codex config: %v", err)
	} else {
		for _, w := range warnings {
			d.warn("%s", w)
		}
		d.ok("config.toml projects onto the managed provider")
	}
}

// claudeSettings checks the host Claude settings projection
// (docs/design/agent-config.md §6). The file must parse, and a projected
// statusLine command must resolve inside the image. A missing settings file is fine — the
// projection is simply empty.
func (d *doctor) claudeSettings(cfg config.Config) {
	path := claudebridge.SettingsPath(os.Getenv)
	if err := d.input.Check(path, hostinput.MaxConfigSize); errors.Is(err, fs.ErrNotExist) {
		d.ok("host Claude settings %s absent; nothing to project", path)
		return
	}
	proj, warnings, err := claudebridge.Project(path, cfg.Session.ClaudeSettings.Keys, d.input)
	if err != nil {
		d.fail("claude settings: %v", err)
		return
	}
	for _, w := range warnings {
		d.warn("%s", w)
	}
	if len(proj) == 0 {
		d.ok("host Claude settings: no whitelisted keys present")
	} else {
		d.ok("host Claude settings projects %s", strings.Join(claudebridge.KeyNames(proj), ", "))
	}
}

// grokBridge checks the Grok credential env var and host config
// projection (docs/design/agent-config.md §8). Like Claude, the key rides the env
// passthrough, so a missing XAI_API_KEY only warns: this shell may not
// be the caller, and a Claude-only setup never needs it. Values are
// never printed.
func (d *doctor) grokBridge(cfg config.Config) {
	if strings.TrimSpace(os.Getenv(grokbridge.APIKeyEnv)) == "" {
		d.warn("no %s set; managed Grok sessions need it", grokbridge.APIKeyEnv)
	} else {
		d.ok("%s set", grokbridge.APIKeyEnv)
	}
	if names := grokbridge.DroppedOverlays(os.Getenv); len(names) > 0 {
		d.warn("%s", grokbridge.OverlayWarning(names))
	}

	path := grokbridge.ConfigPath(os.Getenv)
	if err := d.input.Check(path, hostinput.MaxConfigSize); errors.Is(err, fs.ErrNotExist) {
		d.ok("host Grok config %s absent; generated auth block only", path)
		return
	}
	host, err := grokbridge.ReadConfig(path, d.input)
	if err != nil {
		d.fail("grok config: %v", err)
		return
	}
	_, projected, warnings := grokbridge.Project(host, cfg.Session.GrokConfig.Keys)
	for _, w := range warnings {
		d.warn("%s", w)
	}
	if len(projected) == 0 {
		d.ok("host Grok config: no whitelisted keys present")
	} else {
		d.ok("host Grok config projects %s", strings.Join(projected, ", "))
	}
}

// agyBridge checks the Antigravity CLI (agy) auth mode, host OAuth presence
// (without reading secret values), host settings.json projection, and approval
// default support. Values are never printed.
func (d *doctor) agyBridge(cfg config.Config) {
	home, _ := os.UserHomeDir()
	switch agybridge.AuthMode(func(key string) string {
		if cfg.EnvRules().Allows(key) {
			return os.Getenv(key)
		}
		return ""
	}) {
	case agybridge.AuthAPIKey:
		d.ok("credential source: %s (%s set; %s = %q injected via --settings)",
			agybridge.AuthAPIKey, agybridge.APIKeyEnv, agybridge.ModelProviderKey, agybridge.ModelProviderGemini)
		if cfg.Proxy != nil && cfg.Proxy.Gateway.Enable {
			d.warn("%s is withheld by the credential gateway: agy in workspaces with network = \"proxy\" fails with exit 95; unset %s to use the host OAuth sign-in there",
				agybridge.APIKeyEnv, agybridge.APIKeyEnv)
		}
	default:
		mode, res := doctorProbeAgyOAuth(home, d.input)
		if mode != "" {
			d.info("agy login mode: %s", mode)
		}
		if mode == agybridge.LoginUnified {
			if e, ok := tools.CurrentEntry(paths.ToolsDir(), "agy"); ok && semver.Compare(e.Version, agybridge.MinUnifiedVersion) < 0 {
				d.warn("host agy uses unified login, but the published container agy %s predates %s and ignores unified credentials; update agy on the host",
					e.Version, agybridge.MinUnifiedVersion)
			}
		}
		if res.KeyringError != "" {
			d.warn("agy keyring: %s", res.KeyringError)
		}
		if res.Found {
			for _, w := range res.Warnings {
				d.warn("%s", w)
			}
			loc := res.Location
			if loc == "" {
				loc = res.Source
			}
			d.ok("credential source: %s (entry present)", loc)
		} else if res.FileError != "" {
			d.fail("agy auth: %s", res.FileError)
		} else {
			d.warn("credential source: %s (no credential entry found); sign in on the host with `agy` or set GEMINI_API_KEY", agybridge.AuthOAuth)
		}
	}

	scriptReady := false
	for _, f := range auxfiles.BuiltinFiles() {
		if f.CLI == "agy" {
			ready := d.checkAuxFile(config.AuxFile{Host: f.Host(), Guest: f.Guest, Optional: true}, f.Integration)
			if f.Guest == auxfiles.PowerlineScript {
				scriptReady = ready
			}
		}
	}
	if os.Getenv("AGY_POWERLINE_HOME") != "" {
		d.warn("AGY_POWERLINE_HOME custom installations are unsupported; a statusLine pointing there will be dropped")
	}

	settingsPath := agybridge.HostSettingsPath(home)
	statErr := d.input.Check(settingsPath, hostinput.MaxConfigSize)
	absent := errors.Is(statErr, fs.ErrNotExist)
	if absent {
		d.ok("host Agy settings %s absent (empty projection)", settingsPath)
	}
	proj, warnings, err := agybridge.Project(settingsPath, cfg.Session.AgySettings.Keys, d.input)
	if err != nil {
		d.fail("agy settings: %v", err)
	} else {
		for _, w := range warnings {
			d.warn("%s", w)
		}
		switch {
		case !slices.Contains(cfg.Session.AgySettings.Keys, "statusLine"):
			d.info("statusLine is not allowlisted")
		case absent:
			// The absent-settings line already covers statusLine.
		default:
			desc, warning := agybridge.PlanStatusLine(proj, home).Apply(proj, scriptReady)
			if warning != "" {
				d.warn("%s", warning)
			} else {
				d.info("%s", desc)
			}
		}
		switch {
		case absent:
		case len(proj) == 0:
			d.ok("host Agy settings: no whitelisted keys present")
		default:
			names := make([]string, 0, len(proj))
			for k := range proj {
				names = append(names, k)
			}
			sort.Strings(names)
			d.ok("host Agy settings projects %s", strings.Join(names, ", "))
		}
	}

	// Not probed: the key's effect was verified against agy 1.5.19 only.
	d.info("approval default: permission = \"full\" writes %s = %q via --settings (verified with agy 1.5.19; \"ask\" omits it)",
		agybridge.ApprovalKey, agybridge.ApprovalAlwaysProceed)
}

// auxProtocol compares the complete helper contract using image labels.
func (d *doctor) auxProtocol(cfg config.Config) {
	switch err := container.RequireLocalImage(cfg.Image.Ref()); {
	case errors.Is(err, container.ErrNewerCLIRequired):
		d.fail("%v", err)
	case err != nil:
		d.warn("%v", err)
	default:
		d.ok("image helper compatible")
	}
	labels, _ := container.ImageLabels(cfg.Image.Ref())
	d.ok("CLI commit %s; image commit %s", shortCommit(version), shortCommit(labels[container.LabelCommit]))
}

func (d *doctor) auxFiles(files []config.AuxFile) {
	for _, f := range auxfiles.BuiltinFiles() {
		d.checkAuxFile(config.AuxFile{Host: f.Host(), Guest: f.Guest, Optional: true}, f.Integration)
	}
	for i, f := range files {
		builtin, duplicate, err := f.BuiltinDuplicate()
		switch {
		case err != nil:
			d.fail("session.files[%d]: %v", i, err)
		case duplicate:
			d.info("session.files[%d] guest %q %s", i, f.Guest, config.DuplicateNote(builtin))
			if builtin.CLI != "" {
				d.checkAuxFile(f, "")
			}
		default:
			d.checkAuxFile(f, "")
		}
	}
}

func (d *doctor) checkAuxFile(f config.AuxFile, integration string) bool {
	label := f.Host
	if integration != "" {
		label = integration + " (built-in) " + label
	}
	if !auxfiles.ValidGuestPath(f.Guest) {
		d.fail("session.files guest path %q is not a safe $HOME-relative path", f.Guest)
		return false
	}
	host, err := auxfiles.ExpandHome(f.Host)
	if err != nil {
		d.fail("%s: %v", label, err)
		return false
	}
	err = d.input.Check(host, auxfiles.MaxFileSize)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		switch {
		case integration != "":
			d.info("%s not found; skipped in managed sessions", label)
		case f.Optional:
			d.warn("%s not found; skipped in managed sessions", label)
		default:
			d.fail("required auxiliary file %s not found", label)
		}
	case err != nil:
		if f.Optional || integration != "" {
			d.warn("%s: %v", label, err)
		} else {
			d.fail("%s: %v", label, err)
		}
	default:
		d.ok("%s -> ~/%s will be snapshotted into sessions", label, f.Guest)
		return true
	}
	return false
}

func (d *doctor) environmentState(cfg config.Config) {
	entries, err := workspace.Entries()
	if err != nil {
		d.fail("%v", err)
		return
	}
	roots := make([]string, 0, len(entries))
	for root := range entries {
		roots = append(roots, root)
	}
	sort.Strings(roots)
	for _, root := range roots {
		a := container.Evaluate(root, entries[root].Profile, cfg.Image.Ref())
		if g, err := grants.LoadWithConda(root, entries[root].Profile, container.RecordedCondaPrefix(a.Container)); err == nil {
			d.ok("%s: expected GPU: %s", root, container.ExpectedGPU(g))
			for _, warning := range container.GPUHostWarnings(g) {
				d.warn("%s: %s", root, warning)
			}
			d.ok("%s: expected shared memory: %s", root, container.ExpectedSharedMemory(g))
			if a.Container != nil {
				d.ok("%s: shared memory: %s", root, a.Container.SharedMemory())
				for _, warning := range a.Container.SharedMemoryWarnings(g) {
					d.warn("%s: %s", root, warning)
				}
			}
		}
		if a.Container != nil {
			if a.Container.GPUState() == container.GPUUnknown {
				d.warn("%s: current GPU request: unknown", root)
			} else {
				d.ok("%s: current GPU request: %s", root, a.Container.GPUState())
			}
			if g, err := grants.LoadWithConda(root, entries[root].Profile, container.RecordedCondaPrefix(a.Container)); err == nil {
				// Drift and a missing source are reported with the findings below.
				if s := container.CUDAStateOf(*a.Container, g); s.Applicable {
					lines := s.Lines()
					report := d.ok
					if s.Mounted == "" {
						// No Toolkit (for example none on the host): an explanation, not a check.
						report = d.info
					}
					report("%s: %s: %s; %s: %s", root, lines[0][0], lines[0][1], lines[1][0], lines[1][1])
				}
			}
			for _, kv := range a.Container.Env {
				if strings.HasPrefix(kv, "NVIDIA_VISIBLE_DEVICES=") {
					d.warn("%s: container image sets NVIDIA_VISIBLE_DEVICES: even gpu = false may expose GPUs through the NVIDIA runtime", root)
					break
				}
			}
		} else {
			d.warn("%s: current GPU request: unknown", root)
		}
		if !a.Blocked {
			d.ok("%s: usable", root)
		}
		for _, f := range a.Findings {
			if f.Blocked {
				d.fail("%s: %s", root, f.Message)
			} else {
				d.warn("%s: %s", root, f.Message)
			}
		}
	}
}

func (d *doctor) listEntry(entry config.ListEntry) {
	if entry.DeniedBy != "" {
		d.info("  %s — %s, denied (%s)", entry.Value, entry.Source, entry.DeniedBy)
	} else {
		d.info("  %s — %s", entry.Value, entry.Source)
	}
}

func (d *doctor) probeLoopbackProxies(scope string, environ []string, rules config.EnvRules) {
	for _, p := range session.ProbeLoopbackProxies(environ, rules) {
		if p.Reachable {
			d.ok("%s%s: host loopback proxy reachable", scope, p.Name)
		} else {
			d.warn("%s%s: host loopback proxy unreachable", scope, p.Name)
		}
	}
}

func (d *doctor) workspaceLists(cfg config.Config, root, profile string) {
	local, err := grants.LoadLists(root, profile)
	if err != nil {
		d.fail("workspace %s session lists: %v", root, err)
		return
	}

	global := make(map[string]config.ListResult)
	for _, list := range cfg.ListResults() {
		global[list.Name] = list
	}
	effective := cfg.WithWorkspace(local)
	for _, list := range effective.ListResults() {
		base := global[list.Name]
		var changes []config.ListEntry
		for _, entry := range list.Entries {
			if !slices.Contains(base.Entries, entry) {
				changes = append(changes, entry)
			}
		}
		var notes []string
		for _, note := range list.Info {
			if !slices.Contains(base.Info, note) {
				notes = append(notes, note)
			}
		}
		if len(changes) == 0 && len(notes) == 0 {
			continue
		}
		d.info("workspace %s %s", root, list.Name)
		for _, change := range changes {
			d.listEntry(change)
		}
		for _, note := range notes {
			d.info("  %s", note)
		}
	}

	// The global Network section checks the proxies shared by this workspace.
	// Check any additional variables using the workspace's effective rules.
	globalEnv := cfg.EnvRules()
	var additional []string
	for _, kv := range os.Environ() {
		name, _, _ := strings.Cut(kv, "=")
		if !globalEnv.Allows(name) {
			additional = append(additional, kv)
		}
	}
	d.probeLoopbackProxies("workspace "+root+" ", additional, effective.EnvRules())
}

func (d *doctor) workspaceGrants(cfg config.Config, imagePresent bool, hostHome string) {
	entries, err := workspace.Entries()
	if err != nil {
		d.warn("cannot read workspace state: %v", err)
		entries = map[string]workspace.Entry{}
	}
	infos, _ := container.List()
	byID := map[string]container.Info{}
	for _, info := range infos {
		byID[info.WorkspaceID()] = info
	}

	glibc := &glibcCheck{}
	if runtime.GOOS == "linux" {
		glibc.host, _ = hostGlibcVersion()
	}

	roots := make([]string, 0, len(entries))
	for root := range entries {
		roots = append(roots, root)
	}
	sort.Strings(roots)
	for _, root := range roots {
		e := entries[root]
		d.workspaceLists(cfg, root, e.Profile)
		if hostHome != "" && workspace.Covers(root, hostHome) {
			d.fail("workspace %s covers host HOME %s", root, hostHome)
		}
		if sensitive := grants.SensitiveHomeDir(root, hostHome); sensitive != "" {
			d.warn("workspace %s is in sensitive host directory %s and is writable by its container", root, sensitive)
		}
		path := grants.FilePath(root, e.Profile)
		_, statErr := os.Stat(path)
		fileExists := statErr == nil
		recordedPrefix := ""
		if c, ok := byID[workspace.ID(root, e.Profile)]; ok {
			if info, err := pkgcfg.ParseCondaLabel(c.Labels[pkgcfg.CondaLabel]); err == nil && info != nil {
				recordedPrefix = info.Prefix
			}
		}
		g, gerr := grants.LoadWithConda(root, e.Profile, recordedPrefix)
		if gerr == nil {
			d.grantDirExposure(root, g, entries)
		}
		// A Decode failure is reported as a grant failure below.
		if perm, src, perr := grants.LoadPermission(root, e.Profile); perr == nil {
			d.ok("workspace %s approval default %s (%s); a starting default that --permission-mode and similar CLI flags override", root, perm, src)
		}
		c, hasContainer := byID[workspace.ID(root, e.Profile)]
		digestMismatch := hasContainer && (gerr != nil || grants.Digest(g) != c.GrantsDigest())
		if !fileExists && !digestMismatch {
			continue
		}
		d.grantWorkspace(cfg, root, path, g, gerr, c, hasContainer, imagePresent, glibc)
	}
	d.duplicateMACs()

	listing, err := os.ReadDir(paths.WorkspacesConfigDir())
	if errors.Is(err, fs.ErrNotExist) {
		return
	}
	if err != nil {
		d.warn("cannot read %s: %v", paths.WorkspacesConfigDir(), err)
		return
	}
	expected := map[string]bool{}
	for root, e := range entries {
		expected[filepath.Base(grants.FilePath(root, e.Profile))] = true
	}
	for _, f := range listing {
		if f.IsDir() || !strings.HasSuffix(f.Name(), ".toml") {
			continue
		}
		if expected[f.Name()] {
			continue
		}
		d.info("orphan grant file %s (no matching managed workspace)", filepath.Join(paths.WorkspacesConfigDir(), f.Name()))
	}
}

// duplicateMACs reports a mac_address declared by more than one managed
// workspace grant: the second container would be refused at create and
// grant apply.
func (d *doctor) duplicateMACs() {
	declared, err := grants.DeclaredMACs()
	if err != nil {
		d.warn("cannot check mac_address duplicates: %v", err)
		return
	}
	dups := grants.DuplicateMACs(declared)
	macs := make([]string, 0, len(dups))
	for mac := range dups {
		macs = append(macs, mac)
	}
	sort.Strings(macs)
	for _, mac := range macs {
		var files []string
		for _, f := range dups[mac] {
			files = append(files, f.Path)
		}
		d.fail("mac_address %s is declared by several workspace grants: %s; give each workspace a distinct MAC address", mac, strings.Join(files, ", "))
	}
}

func (d *doctor) homeVolume() {
	if v, err := container.DockerVersion(); err == nil && !homes.DockerSupportsSubpath(v) {
		d.fail("docker engine %s does not support volume-subpath (need 26.1+)", v)
	}
	labels, err := container.HomeVolumeInfo()
	switch {
	case container.IsHomeVolumeAbsent(err):
		d.ok("home volume %s not created yet", homes.VolumeName)
	case err != nil:
		d.fail("home volume: %v", err)
		return
	default:
		if err := homes.CheckVolumeLabels(labels); err != nil {
			d.fail("%v", err)
			return
		}
		d.ok("home volume %s layout %s", homes.VolumeName, homes.LayoutVersion)
	}

	d.ok("%s", homes.PruneWarning)
}

func (d *doctor) grantWorkspace(cfg config.Config, root, path string, g grants.Grant, gerr error, c container.Info, hasContainer, imagePresent bool, glibc *glibcCheck) {
	if gerr != nil {
		d.fail("grant %s: %v", path, gerr)
		return
	}
	if err := container.CheckGrantRequirements(g); err != nil {
		var proxyErr *container.ProxyConfigError
		if errors.As(err, &proxyErr) {
			d.fail("grant %s: %v", path, err)
			return
		}
		d.warn("grant %s: cannot check platform support: %v", path, err)
	}
	d.ok("grant %s parses", path)
	if imagePresent {
		for _, m := range g.Mounts {
			exists, err := container.ImagePathExists(cfg.Image.Ref(), m.Path)
			if err != nil {
				d.warn("cannot check whether grant mount %s exists in the image: %v", m.Path, err)
				continue
			}
			if exists {
				d.warn("grant mount %s covers a path that already exists in the image", m.Path)
			}
		}
	}
	for _, m := range g.Mounts {
		fi, err := os.Lstat(m.Path)
		if err != nil || !fi.IsDir() {
			continue
		}
		if escaped := grants.EscapingSymlinks(m.Path); len(escaped) > 0 {
			d.warn("grant mount %s contains symlink(s) pointing outside the mount: %s",
				m.Path, strings.Join(escaped, ", "))
		}
	}
	// Report the difference between the grant and host group membership
	// (docs/design/grants.md §3).
	for _, dev := range g.Devices {
		if !hostCanAccessDevice(dev.Path) {
			d.info("grant device %s is not read-write for the host user; rootful containers still get access through its group (gid %d), rootless may not", dev.Path, dev.GID)
		}
	}
	if len(g.Mounts) == 0 {
		return
	}
	if runtime.GOOS == "darwin" {
		d.warn("%s: macOS native binaries in grant mounts are Mach-O and will not run in the Linux container", root)
	}
	if runtime.GOOS != "linux" || !imagePresent {
		return
	}
	hostGlibc := glibc.host
	if hostGlibc == "" {
		d.warn("cannot read host glibc version via getconf")
		return
	}
	imgGlibc, err := glibc.image(cfg.Image.Ref())
	if err != nil {
		d.warn("cannot read image glibc version: %v", err)
		return
	}
	if _, _, ok := parseGlibc(hostGlibc); !ok {
		d.warn("cannot parse host glibc version %q", hostGlibc)
		return
	}
	if _, _, ok := parseGlibc(imgGlibc); !ok {
		d.warn("cannot parse image glibc version %q", imgGlibc)
		return
	}
	if glibcNewer(hostGlibc, imgGlibc) {
		d.warn("host %s is newer than image %s; binaries from grant mounts may fail with GLIBC_x.y not found", hostGlibc, imgGlibc)
	} else {
		d.ok("host glibc %s is compatible with image %s", hostGlibc, imgGlibc)
	}
}

// hostCanAccessDevice reports whether the host user may read and write a
// granted device node. Tests replace it.
var hostCanAccessDevice = func(path string) bool {
	return unix.Access(path, unix.R_OK|unix.W_OK) == nil
}

// replacedMounts lists grant mount sources whose (dev, inode) no longer
// match the create-time snapshot in runDir: the bind mount still points
// at the old directory (docs/design/grants.md §5). A missing snapshot reports none.
func replacedMounts(runDir string) []string {
	snap, err := grants.ReadSnapshot(runDir)
	if err != nil {
		return nil
	}
	var out []string
	for _, m := range snap.Mounts {
		dev, ino, err := grants.FileIdent(m.Path)
		if err != nil || dev != m.Dev || ino != m.Inode {
			out = append(out, m.Path)
		}
	}
	return out
}

// glibcCheck holds the host glibc version and memoizes the image's, so
// one doctor run starts at most one container for it however many
// workspaces have grant mounts.
type glibcCheck struct {
	host     string
	img      string
	imgErr   error
	imgFetch bool
}

func (g *glibcCheck) image(tag string) (string, error) {
	if !g.imgFetch {
		g.img, g.imgErr = container.ImageGlibc(tag)
		g.imgFetch = true
	}
	return g.img, g.imgErr
}

func hostGlibcVersion() (string, error) {
	out, err := exec.Command("getconf", "GNU_LIBC_VERSION").Output()
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

func glibcNewer(host, image string) bool {
	hm, hn, hok := parseGlibc(host)
	im, in, iok := parseGlibc(image)
	if !hok || !iok {
		return false
	}
	return hm > im || (hm == im && hn > in)
}

func parseGlibc(s string) (major, minor int, ok bool) {
	s = strings.TrimPrefix(strings.TrimSpace(s), "glibc ")
	parts := strings.SplitN(s, ".", 2)
	if len(parts) < 2 {
		return 0, 0, false
	}
	major, err1 := strconv.Atoi(parts[0])
	minorStr := parts[1]
	if i := strings.IndexFunc(minorStr, func(r rune) bool { return r < '0' || r > '9' }); i >= 0 {
		minorStr = minorStr[:i]
	}
	minor, err2 := strconv.Atoi(minorStr)
	return major, minor, err1 == nil && err2 == nil
}

// dirIndex returns the position of dir in a PATH-style list, comparing
// canonical spellings so symlinked aliases match; -1 when absent.
// literalTildeShim finds a PATH entry `~` or `~/...` that names the shim dir
// once ~ is HOME. Shells expand ~ only unquoted and PATH lookup does not, so
// the entry is never used. It returns the entry and the fixes for a quoted
// ($HOME) and an unquoted (~) assignment. Other ~ entries are not ours.
func literalTildeShim(pathEnv string) (string, [2]string) {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return "", [2]string{}
	}
	shim := paths.ShimDir()
	canon := paths.CanonicalDir(shim)
	for _, entry := range filepath.SplitList(pathEnv) {
		if entry != "~" && !strings.HasPrefix(entry, "~/") {
			continue
		}
		if paths.CanonicalDir(filepath.Join(home, entry[1:])) != canon {
			continue
		}
		fix := [2]string{shim, shim}
		if rel, err := filepath.Rel(home, shim); err == nil && rel != ".." && !strings.HasPrefix(rel, "../") {
			fix = [2]string{"$HOME/" + rel, "~/" + rel}
		}
		return entry, fix
	}
	return "", [2]string{}
}

func dirIndex(pathEnv, dir string) int {
	canon := paths.CanonicalDir(dir)
	for i, entry := range filepath.SplitList(pathEnv) {
		if entry != "" && paths.CanonicalDir(entry) == canon {
			return i
		}
	}
	return -1
}

func hasDefaultWorkspace() bool {
	cs, e := container.List()
	if e != nil || len(cs) == 0 {
		return true
	}
	for _, c := range cs {
		if c.Labels[container.LabelNetwork] != "proxy" {
			return true
		}
	}
	return false
}

func (d *doctor) toolLayer(cfg config.Config) {
	d.begin("Tools and package configuration")
	d.ok("tool layer %s; XDG paths must be stable across launch methods", paths.ToolsDir())
	infos, err := container.List()
	if err != nil {
		d.warn("cannot inspect managed tool mounts: %v", err)
	}
	entries, _ := workspace.Entries()
	registered := func(c container.Info) bool {
		entry, ok := entries[c.Workspace()]
		return ok && workspace.ID(c.Workspace(), entry.Profile) == c.WorkspaceID()
	}
	var uvGranted []string
	for _, c := range infos {
		if c.Labels[uvcache.Label] != "true" || !registered(c) {
			continue
		}
		// Without host uv, a grant that still sets uv = true is reported as an
		// error by the workspace grant check; report each problem only once.
		if doctorHostTool("uv") == "" {
			if _, err := grants.LoadWithConda(c.Workspace(), c.Profile(), container.RecordedCondaPrefix(&c)); errors.Is(err, grants.ErrHostUVMissing) {
				continue
			}
		}
		uvGranted = append(uvGranted, c.Name)
	}
	d.hostTools(uvGranted)
	var conda *pkgcfg.CondaInfo
	// Status walks the shared upper; containers share one view, so inspect it once.
	var uvState *uvcache.State
	for _, c := range infos {
		if c.Labels[uvcache.Label] == "true" {
			if uvState == nil {
				s := doctorUVStatus(d.input)
				uvState = &s
			}
			s := *uvState
			if !c.UVCacheMountValid {
				if registered(c) {
					d.fail("%s uv: invalid cache mount; run `agentbox grant apply`", c.Name)
				} else {
					d.warn("%s uv: invalid cache mount; workspace is not registered here, inspect its owning configuration before maintenance", c.Name)
				}
			}
			d.uvPython(c)
			if s.Active {
				d.ok("%s uv: lower %s, upper %d bytes", c.Name, s.Lower, s.UpperBytes)
				if c.Running() {
					notes, err := container.InspectUVLinks(c, s)
					for _, note := range notes {
						d.warn("%s uv: %s", c.Name, printable(note))
					}
					d.uvLinks(c.Name, err)
				} else {
					d.info("%s uv: container stopped; listener availability untested until started", c.Name)
				}
				if s.Reason != "" {
					d.warn("%s uv: %s", c.Name, s.Reason)
				}
			} else if s.Remount && !c.Running() {
				// Only the view is missing or stale and nothing uses it; the
				// container's next start or session remounts it.
				d.info("%s uv: %s; container stopped, its next start remounts the view", c.Name, s.Reason)
			} else if s.Remount {
				d.warn("%s uv: %s; uv in already-open sessions fails on its cache until a new session or agentbox exec remounts the view", c.Name, s.Reason)
			} else {
				// Without FUSE dependencies or a usable host cache, uv in the
				// container fails on its cache until fixed (sessions may also be
				// refused when a stale view cannot be unmounted).
				d.fail("%s uv: %s; restore FUSE dependencies and host cache, then run a managed session", c.Name, s.Reason)
			}
		} else {
			d.ok("%s uv: shared cache not enabled (grant uv = true)", c.Name)
		}
		for _, warning := range container.ToolMountWarnings(c) {
			d.warn("%s: %s", c.Name, warning)
		}
		// RunDir tools.json is container-writable: every printed field is sanitized.
		for name, e := range container.ToolRecords(c) {
			shown := printable(name)
			if e.Problem == tools.ProblemHostMissing {
				d.info("%s %s: host tool not installed at the last refresh; unavailable in this container", c.Name, shown)
			} else if e.Reason != "" {
				d.warn("%s %s: %s%s", c.Name, shown, printable(e.Reason), networkHint(e))
			} else {
				d.ok("%s %s %s (%s)", c.Name, shown, printable(e.Version), printable(e.Method))
				if e.Warning != "" {
					d.warn("%s %s: %s%s", c.Name, shown, printable(e.Warning), networkHint(e))
				}
				if e.Method == "copy" {
					d.info("%s %s copied locally because hardlinking was unavailable (filesystem or ownership)", c.Name, shown)
				}
				if name != "ccstatusline" {
					d.toolGLIBC(c.Name, shown, e)
				}
			}
		}
		if raw := c.Labels[pkgcfg.CondaLabel]; raw != "" {
			recorded, e := pkgcfg.ParseCondaLabel(raw)
			if e != nil {
				d.fail("%s conda metadata invalid", c.Name)
			} else {
				if conda == nil {
					conda = recorded
				}
				if notes, e := pkgcfg.CompareConda(recorded); e != nil {
					d.fail("%s: %v", c.Name, e)
				} else {
					for _, n := range notes {
						d.warn("%s: %s", c.Name, n)
					}
					d.ok("%s conda prefix %s, %d package caches", c.Name, recorded.Prefix, len(recorded.PkgsDirs))
				}
			}
		}
		if c.Running() {
			warnings, e := container.ToolShadowWarnings(c)
			if e != nil {
				d.warn("%s shadow check: %v", c.Name, e)
			}
			// A shadow runs instead of the managed tool but never blocks a session.
			for _, w := range warnings {
				d.warn("%s: %s", c.Name, w)
			}
			// Report only: image files are never installed into existing containers.
			missing, e := container.ImageFileWarnings(c)
			if e != nil {
				d.warn("%s image file check: %v", c.Name, e)
			}
			for _, w := range missing {
				d.warn("%s: %s", c.Name, w)
			}
		}
	}
	// Source diagnostics are read-only; never regenerate container files from doctor.
	// Sessions keep the previously generated file for a source listed in Errors.
	opts := pkgcfg.Options{Conda: conda, Input: d.input}
	if uvState != nil {
		opts.UVCacheDir = uvcache.GuestMerged
		opts.UVLinkMode = "hardlink"
	}
	report := pkgcfg.Inspect(opts)
	if report.UVLinkModeOverridden {
		d.info("uv: host link-mode is overridden with hardlink in shared-cache containers")
	}
	for _, e := range report.Errors {
		d.warn("package configuration: %s; sessions keep the previously generated file until it is fixed", e)
	}
	for _, p := range report.UVSources {
		d.ok("uv configuration source %s", p)
	}
	for _, p := range report.PipSources {
		d.ok("pip configuration source %s", p)
	}
	for _, w := range report.Warnings {
		d.warn("%s", w)
	}
	for _, k := range report.Omitted {
		d.ok("package configuration omitted %s", k)
	}
}

// doctorHostTool finds host tools like the tool layer; tests replace it.
var doctorHostTool = tools.HostCLI

// uvLinks reports the link agent inspection. A missing, outdated or
// unregistered agent is repaired by the next managed session. Any other
// failure persists, and the container's uv launcher refuses to run uv without
// a reachable link agent and listener (it does not fall back to copying).
func (d *doctor) uvLinks(name string, err error) {
	switch {
	case errors.Is(err, linkagent.ErrNotRunning), errors.Is(err, linkagent.ErrOutdated), errors.Is(err, linkagent.ErrNotRegistered):
		d.info("%s uv links: %s; the next managed session starts or replaces the link agent and registers this container", name, err)
	case err != nil:
		d.fail("%s uv links: %s; run agentbox upgrade if helper is outdated, then retry a managed session; restore seccomp listener support if unavailable", name, printable(err.Error()))
	default:
		d.ok("%s uv: link agent and container listener available", name)
	}
}

// doctorUVStatus inspects the shared uv cache without mounting; tests replace it.
var doctorUVStatus = uvcache.Status

// toolGLIBC compares the recorded executables' GLIBC requirement with the
// image. The tool layer keeps only the current and previous versions, so a
// record older than that names a removed directory; the next managed session
// refreshes the record.
func (d *doctor) toolGLIBC(container, shown string, e tools.Entry) {
	if strings.Contains(e.Name, "/") || strings.Contains(e.Directory, "/") || e.Name == ".." || e.Directory == ".." {
		return
	}
	for _, rel := range e.Executables {
		if strings.Contains(rel, "..") || filepath.IsAbs(rel) {
			continue
		}
		p := filepath.Join(paths.ToolsDir(), e.Name, e.Directory, rel)
		required, err := tools.GLIBCRequirement(p)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			d.info("%s %s: recorded version %s was replaced in the tool layer; refreshed at the next managed session", container, shown, printable(e.Version))
			return
		case err != nil:
			d.warn("%s %s: cannot read GLIBC requirement: %s", container, shown, printable(err.Error()))
		case required != "" && semver.Compare(required, tools.ImageGLIBC) > 0:
			d.fail("%s %s: requires GLIBC_%s but the image provides glibc %s", container, shown, printable(required), tools.ImageGLIBC)
		}
	}
}

// hostTools reports each tool's host source and published version without
// preparing or downloading anything. A tool the host lacks is optional and
// absent in containers (info), except uv for containers with uv = true.
func (d *doctor) hostTools(uvGranted []string) {
	for _, name := range tools.Names {
		published := "none published"
		if e, ok := tools.CurrentEntry(paths.ToolsDir(), name); ok {
			published = "published " + e.Version
		}
		if held, _ := fslock.Held(filepath.Join(paths.ToolsDir(), name, ".lock")); held {
			d.info("%s is being prepared or downloaded by another agentbox process (or it waits for the tool lock)", name)
		}
		host := doctorHostTool(name)
		if host == "" {
			if name == "uv" && len(uvGranted) > 0 {
				d.fail("host uv not found but %s use grant uv = true; install uv on the host, or remove uv = true and run `agentbox grant apply`", strings.Join(uvGranted, ", "))
				continue
			}
			d.info("host %s not installed (optional): unavailable in managed sessions and not downloaded; agents may install it in the container (%s)", name, published)
			continue
		}
		if runtime.GOOS != "linux" && name != "ccstatusline" {
			source := "the matching Linux artifact is downloaded when a managed session needs it"
			if name == "uv" || name == "gh" {
				source = "the release manifest Linux version is downloaded when a managed session needs it"
			}
			d.ok("host %s at %s; %s (%s)", name, host, source, published)
			continue
		}
		s, err := tools.Resolve(name, host, runtime.GOARCH)
		if err != nil {
			d.warn("host %s at %s cannot be inspected: %v (%s)", name, host, err, published)
			continue
		}
		if s.Reason != "" {
			d.warn("host %s at %s unavailable: %s (%s)", name, host, s.Reason, published)
			continue
		}
		d.ok("host %s %s from %s (%s)", name, s.Version, s.Root, published)
	}
}

// networkHint adds proxy and mirror guidance to a download failure.
func networkHint(e tools.Entry) string {
	if e.Network {
		return "; " + tools.MirrorHint
	}
	return ""
}

// uvPython reports the recorded host Python mount.
func (d *doctor) uvPython(c container.Info) {
	findings := container.UVPythonFindings(c)
	for _, f := range findings {
		if f.Blocked {
			d.fail("%s %s", c.Name, f.Message)
		} else {
			d.warn("%s %s", c.Name, f.Message)
		}
	}
	dir := container.UVPythonDir(c)
	if dir == "" {
		return
	}
	if len(findings) == 0 {
		if container.UVPythonNonDefault(c) {
			d.ok("%s uv: host uv-managed Python %s mounted read-only; not uv's default, so container UV_PYTHON_INSTALL_DIR points to it", c.Name, dir)
		} else {
			d.ok("%s uv: host uv-managed Python %s mounted read-only", c.Name, dir)
		}
	}
	if active, err := container.Find(c.WorkspaceID()); err == nil && active != nil && active.ID == c.ID {
		d.workspaceVenvs(c)
	}
}

// workspaceVenvs reads `.venv*` under the workspace root and reports whether
// each interpreter starts on both sides. It changes nothing.
func (d *doctor) workspaceVenvs(c container.Info) {
	venvs := container.WorkspaceVenvs(c)
	for _, v := range venvs {
		name, interp := printable(v.Name), printable(v.Interpreter)
		if v.Portable() {
			d.ok("%s venv %s: interpreter %s usable on host and in container", c.Name, name, interp)
			continue
		}
		minor := printable(v.Minor())
		if minor == "" {
			minor = "<version>"
		}
		rebuild := fmt.Sprintf("recreate it with uv-managed Python (`uv python install %s`, `uv venv --python %s %s`, then `uv sync`; without a lock file save `uv pip freeze` first), or repoint it to a same-minor managed interpreter as described in README", minor, minor, name)
		if v.Container == container.VenvUnknown {
			d.warn("%s venv %s: interpreter %s (%s) is %s on the host and untested in the container (container stopped or check failed); if it fails there, %s", c.Name, name, interp, v.Location, v.Host, rebuild)
		} else {
			d.warn("%s venv %s: interpreter %s (%s) is %s on the host and %s in the container; %s", c.Name, name, interp, v.Location, v.Host, v.Container, rebuild)
		}
	}
	if len(venvs) > 0 {
		d.info("%s venvs: extensions compiled from source in the container (gcc 14, glibc 2.41) may fail to import on the host; rebuild that environment or reinstall the package on the host", c.Name)
	}
}

// printable replaces control characters (C0 including ESC, DEL, C1) so
// container-written text cannot emit terminal escape sequences on the host.
func printable(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return '?'
		}
		return r
	}, s)
}

// doctorSSHStatus queries a container's reaper; tests replace it.
var doctorSSHStatus = container.SSHStatus

// doctorSweepRelays lists orphaned relay helpers; tests replace it.
var doctorSweepRelays = container.SweepRelayHelpers

// relayHelpers reports netns relay helpers (docs/plans/261221-remote.md
// §3.3) whose ssh-proxy session has ended. doctor is read-only: the
// reapers remove them.
func (d *doctor) relayHelpers() {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	orphans, err := doctorSweepRelays(ctx, true)
	switch {
	case err != nil:
		d.warn("cannot check relay helper containers: %v", err)
	case len(orphans) > 0:
		names := make([]string, len(orphans))
		for i, h := range orphans {
			names[i] = h.Name
		}
		d.warn("%d orphaned relay helper container(s): %s; remove with: docker rm -f %s", len(orphans), strings.Join(names, ", "), strings.Join(names, " "))
	}
}

// grantDirExposure warns when a workspace root or grant mount covers the
// grant directory: the container can then read every workspace's grant,
// including [[remote]] passwords.
func (d *doctor) grantDirExposure(root string, g grants.Grant, entries map[string]workspace.Entry) {
	dir := paths.WorkspacesConfigDir()
	exposed := ""
	if workspace.Covers(root, dir) {
		exposed = root
	}
	for _, m := range g.Mounts {
		if exposed == "" && workspace.Covers(m.Path, dir) {
			exposed = m.Path
		}
	}
	if exposed == "" {
		return
	}
	for r, e := range entries {
		gs, err := grants.LoadRemote(r, e.Profile)
		if err != nil {
			continue
		}
		for _, rg := range gs {
			if rg.Password != "" {
				d.warn("workspace %s exposes %s, which contains ssh password(s) ([[remote]] in %s); its container can read them", root, exposed, grants.FilePath(r, e.Profile))
				return
			}
		}
	}
	d.info("workspace %s exposes the grant directory %s to its container", root, dir)
}

// sshBridge reports a running container whose grant has [[remote]]
// entries: bridge traffic bypasses the proxy network, an old helper cannot
// carry it, and it needs a live tunnel.
func (d *doctor) sshBridge(c container.Info, proto int) {
	if c.Workspace() == "" {
		return
	}
	entries, err := grants.LoadRemote(c.Workspace(), c.Profile())
	if err != nil || len(entries) == 0 {
		return // grant errors are reported under Workspaces
	}
	if c.Labels[container.LabelNetwork] == "proxy" {
		d.info("%s: [[remote]] traffic leaves through the host (ssh or docker exec) and bypasses network = \"proxy\"", c.Name)
	}
	if !c.SplitRun() || proto < auxfiles.BridgeProtocol {
		d.warn("%s: helper protocol %d predates the ssh bridge; run agentbox upgrade", c.Name, proto)
		return
	}
	st, err := doctorSSHStatus(c)
	switch {
	case errors.Is(err, container.ErrReaperTooOld):
		d.warn("%s: the reaper predates the ssh bridge; it is replaced at a session start when no other session runs, or stop the container and start a session", c.Name)
	case err != nil || st.Tunnel != "up":
		d.info("%s: ssh bridge tunnel down; start a session or agentbox exec to recover", c.Name)
	default:
		d.ok("%s: ssh bridge up (%d session(s))", c.Name, len(st.Sessions))
	}
}
