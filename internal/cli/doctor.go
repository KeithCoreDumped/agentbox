package cli

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"

	"golang.org/x/term"

	"github.com/KeithCoreDumped/agentbox/internal/auxfiles"
	"github.com/KeithCoreDumped/agentbox/internal/claudebridge"
	"github.com/KeithCoreDumped/agentbox/internal/codexbridge"
	"github.com/KeithCoreDumped/agentbox/internal/config"
	"github.com/KeithCoreDumped/agentbox/internal/container"
	"github.com/KeithCoreDumped/agentbox/internal/envstate"
	"github.com/KeithCoreDumped/agentbox/internal/grants"
	"github.com/KeithCoreDumped/agentbox/internal/grokbridge"
	"github.com/KeithCoreDumped/agentbox/internal/homes"
	"github.com/KeithCoreDumped/agentbox/internal/paths"
	"github.com/KeithCoreDumped/agentbox/internal/platform"
	"github.com/KeithCoreDumped/agentbox/internal/session"
	"github.com/KeithCoreDumped/agentbox/internal/shim"
	versionpkg "github.com/KeithCoreDumped/agentbox/internal/version"
	"github.com/KeithCoreDumped/agentbox/internal/workspace"
)

const (
	ansiReset  = "\x1b[0m"
	ansiGreen  = "\x1b[32m"
	ansiYellow = "\x1b[33m"
	ansiRed    = "\x1b[31m"
)

// managedCLIs are the CLIs agentbox can shim (design 00 §1).
var managedCLIs = []string{"claude", "codex", "grok"}

// doctor accumulates check results; any failure sets the exit code.
// Output is grouped under section headings; empty sections are omitted.
type doctor struct {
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

// cmdDoctor implements `agentbox doctor` (design 04 §3): docker and the
// managed image are reachable, the shim dir sits early on PATH, host CLIs
// resolve to real binaries, image CLIs are not newer than the host's
// (design 01 §8; reported under Claude/Codex/Grok), Claude and Grok
// credential env vars are present, the Codex and Grok config bridge inputs
// are usable, and loopback proxy vars (withheld from sessions) are
// flagged. Warnings do not fail the check; failures exit 1.
func cmdDoctor(args []string, stdout, stderr io.Writer) int {
	if len(args) > 0 {
		fmt.Fprintf(stderr, "Agentbox: doctor takes no arguments\n")
		return 2
	}
	cfg, cfgErr := config.Load()
	d := &doctor{out: stdout, color: shouldColor(stdout)}

	// A corrupt config.toml must not silently degrade to defaults —
	// doctor exists precisely to surface a broken environment.
	d.begin("Config")
	if cfgErr != nil {
		d.fail("cannot read %s: %v (checks below run on defaults)",
			filepath.Join(paths.ConfigDir(), "config.toml"), cfgErr)
		cfg = config.Default()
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
	switch present, err := container.ImagePresent(cfg.Image.Tag); {
	case err != nil:
		d.fail("%s: %v", cfg.Image.Tag, err)
	case !present:
		d.fail("%s not present; run `agentbox image pull`", cfg.Image.Tag)
	default:
		imagePresent = true
		d.ok("%s present", cfg.Image.Tag)
	}

	// 3. Shim dir on PATH, and ahead of every real CLI it shadows.
	// Host binary identity and image-vs-host versions belong with the
	// Claude/Codex/Grok sections; PATH only reports lookup order.
	d.begin("PATH")
	pathEnv := os.Getenv("PATH")
	shimIdx := dirIndex(pathEnv, paths.ShimDir())
	if shimIdx < 0 {
		d.fail("shim dir %s is not on PATH; add it early in your login-shell PATH", paths.ShimDir())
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

	// 4–8. Per CLI: host binary, image-vs-host version (design 01 §8),
	// then credentials and projected settings. Values are never printed.
	d.begin("Claude")
	d.hostCLI("claude", hostPath["claude"], imagePresent, cfg.Image.Tag)
	d.claudeCredentials()
	d.claudeSettings(cfg, imagePresent)

	d.begin("Codex")
	d.hostCLI("codex", hostPath["codex"], imagePresent, cfg.Image.Tag)
	d.codexBridge(cfg)

	d.begin("Grok")
	d.hostCLI("grok", hostPath["grok"], imagePresent, cfg.Image.Tag)
	d.grokBridge(cfg, imagePresent)

	// 9. Auxiliary config files (design 02 §8.4): configured host files
	// must be usable; absent ones only warn, like the Codex inputs. The
	// image wrapper must speak the same protocol or files stay uninstalled.
	d.begin("Files")
	d.auxFiles(cfg)
	if imagePresent {
		d.auxProtocol(cfg)
	}

	d.begin("Environment")
	d.environmentState(cfg)

	// 10. Workspace grants (design 02 §15.6).
	d.begin("Workspaces")
	_, hostHome, hostErr := platform.HostUser()
	if hostErr != nil {
		d.fail("host user: %v", hostErr)
	}
	d.workspaceGrants(cfg, imagePresent, hostHome)

	d.begin("Home")
	d.homeVolume(cfg, imagePresent)

	// 11. Loopback proxies are withheld from managed sessions (design 03
	// §2.2): the container would reach its own loopback, not the host
	// proxy. Names only; values are never printed.
	d.begin("Network")
	if dropped := session.DroppedLoopbackProxies(os.Environ(), cfg.Session.EnvPassthrough); len(dropped) > 0 {
		d.warn("%s point at loopback and are not forwarded; managed sessions connect directly (use a non-loopback proxy address to proxy them)",
			strings.Join(dropped, ", "))
	}

	d.summary()
	if d.failed {
		return 1
	}
	return 0
}

// hostCLI reports the host binary for a managed CLI and whether the
// image CLI is newer than the host (design 01 §8). Missing host CLIs
// only warn: managed sessions still run from the image.
func (d *doctor) hostCLI(name, hostPath string, imagePresent bool, imageTag string) {
	if hostPath == "" {
		d.warn("host %s not found on PATH; managed sessions still work, host calls fail", name)
		return
	}
	d.ok("host %s resolves to %s", name, hostPath)
	if !imagePresent {
		return
	}
	hostV, err := versionpkg.Read(hostPath)
	if err != nil {
		d.warn("cannot read host %s version: %v", name, err)
		return
	}
	out, err := container.ImageCLIVersion(imageTag, shim.GuestCLIDir+"/"+name)
	if err != nil {
		d.warn("cannot read image %s version: %v", name, err)
		return
	}
	imgV := versionpkg.Extract(out)
	if imgV == "" {
		d.warn("cannot parse image %s version from %q", name, out)
		return
	}
	if versionpkg.Compare(imgV, hostV) > 0 {
		d.fail("image %s %s is newer than host %s; update the host CLI (design: image must not lead)", name, imgV, hostV)
	} else {
		d.ok("image %s %s <= host %s", name, imgV, hostV)
	}
}

// claudeCredentials reports whether a Claude credential env var is set
// (design 04 §3). ANTHROPIC_AUTH_TOKEN is the usual setting (bearer token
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
// the current environment selects (design 02 §8.1). Only the source name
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
	host, err := codexbridge.ReadConfig(configPath)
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
		} else if _, warnings, err := codexbridge.ReadAPIKey(authPath); err != nil {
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

// claudeSettings checks the host Claude settings projection (design 02
// §8.3): the file must parse, and a projected statusLine command must be
// resolvable inside the image. A missing settings file is fine — the
// projection is simply empty.
func (d *doctor) claudeSettings(cfg config.Config, imagePresent bool) {
	path := claudebridge.SettingsPath(os.Getenv)
	if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) {
		d.ok("host Claude settings %s absent; nothing to project", path)
		return
	}
	proj, warnings, err := claudebridge.Project(path, cfg.Session.ClaudeSettings.Keys)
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
	if !imagePresent {
		return
	}
	sl, _ := proj["statusLine"].(map[string]any)
	cmd, _ := sl["command"].(string)
	fields := strings.Fields(cmd)
	if len(fields) == 0 {
		return
	}
	if ok, err := container.ImageHasCommand(cfg.Image.Tag, fields[0]); err != nil {
		d.warn("cannot check statusLine command in image: %v", err)
	} else if !ok {
		d.fail("statusLine command %q is not resolvable in image %s", fields[0], cfg.Image.Tag)
	} else {
		d.ok("statusLine command %q resolvable in image", fields[0])
	}
}

// grokBridge checks the Grok credential env var and host config
// projection (design 02 §8.5). Like Claude, the key rides the env
// passthrough, so a missing XAI_API_KEY only warns: this shell may not
// be the caller, and a Claude-only setup never needs it. Values are
// never printed.
func (d *doctor) grokBridge(cfg config.Config, imagePresent bool) {
	if strings.TrimSpace(os.Getenv(grokbridge.APIKeyEnv)) == "" {
		d.warn("no %s set; managed Grok sessions need it", grokbridge.APIKeyEnv)
	} else {
		d.ok("%s set", grokbridge.APIKeyEnv)
	}
	if names := grokbridge.DroppedOverlays(os.Getenv); len(names) > 0 {
		d.warn("%s", grokbridge.OverlayWarning(names))
	}

	path := grokbridge.ConfigPath(os.Getenv)
	if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) {
		d.ok("host Grok config %s absent; generated auth block only", path)
		return
	}
	host, err := grokbridge.ReadConfig(path)
	if err != nil {
		d.fail("grok config: %v", err)
		return
	}
	root, projected, warnings := grokbridge.Project(host, cfg.Session.GrokConfig.Keys)
	for _, w := range warnings {
		d.warn("%s", w)
	}
	if len(projected) == 0 {
		d.ok("host Grok config: no whitelisted keys present")
	} else {
		d.ok("host Grok config projects %s", strings.Join(projected, ", "))
	}
	if !imagePresent {
		return
	}
	ui, _ := root["ui"].(map[string]any)
	sl, _ := ui["status_line"].(map[string]any)
	typeStr, _ := sl["type"].(string)
	if sl == nil || grokbridge.StatusLineTypeUnrestricted(typeStr) {
		return
	}
	cmd, _ := sl["command"].(string)
	fields := strings.Fields(cmd)
	if len(fields) == 0 {
		return
	}
	if ok, err := container.ImageHasCommand(cfg.Image.Tag, fields[0]); err != nil {
		d.warn("cannot check ui.status_line command in image: %v", err)
	} else if !ok {
		d.fail("ui.status_line command %q is not resolvable in image %s", fields[0], cfg.Image.Tag)
	} else {
		d.ok("ui.status_line command %q resolvable in image", fields[0])
	}
}

// auxProtocol checks that the image's agentbox-exec speaks the host's
// auxiliary-file protocol. An old image silently skips installs, so a
// mismatch is a failure when files are configured.
func (d *doctor) auxProtocol(cfg config.Config) {
	v, err := container.ImageAuxProtocol(cfg.Image.Tag)
	switch {
	case err != nil:
		d.warn("cannot check image agentbox-exec aux protocol: %v", err)
	case v != auxfiles.ProtocolVersion && len(cfg.Session.Files) > 0:
		d.fail("image agentbox-exec aux protocol %d, host %d; auxiliary files will not be installed (rebuild the image)", v, auxfiles.ProtocolVersion)
	case v != auxfiles.ProtocolVersion:
		d.warn("image agentbox-exec aux protocol %d, host %d", v, auxfiles.ProtocolVersion)
	default:
		d.ok("image agentbox-exec aux protocol %d", v)
	}
}

// auxFiles checks the configured auxiliary files (design 02 §8.4): a
// missing host file only warns (sessions skip it), but a present file
// that is unusable or an invalid guest path fails.
func (d *doctor) auxFiles(cfg config.Config) {
	for _, f := range cfg.Session.Files {
		if !auxfiles.ValidGuestPath(f.Guest) {
			d.fail("session.files guest path %q is not a safe $HOME-relative path", f.Guest)
			continue
		}
		host, err := auxfiles.ExpandHome(f.Host)
		if err != nil {
			d.fail("session.files: %v", err)
			continue
		}
		fi, err := os.Stat(host)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			if f.Optional {
				d.warn("%s not found; skipped in managed sessions", host)
			} else {
				d.fail("required auxiliary file %s not found", host)
			}
		case err != nil:
			d.fail("cannot stat %s: %v", host, err)
		case !fi.Mode().IsRegular():
			d.fail("%s is not a regular file", host)
		case fi.Size() > auxfiles.MaxFileSize:
			d.fail("%s is larger than %d bytes", host, auxfiles.MaxFileSize)
		default:
			d.ok("%s -> ~/%s will be snapshotted into sessions", host, f.Guest)
		}
	}
}

func (d *doctor) environmentState(cfg config.Config) {
	infos, _ := container.List()
	seen := map[string]bool{}
	for _, c := range infos {
		id := c.WorkspaceID()
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		if c.OldFormat() {
			d.fail("workspace %s has old-format container %s; see docs/install-fresh.md", c.Workspace(), c.Name)
			continue
		}
		st, err := envstate.Load(id)
		if err != nil {
			d.fail("%v", err)
			continue
		}
		if st != nil && st.Operation != nil {
			d.fail("workspace %s has unfinished %s (%s); run the matching maintenance command", c.Workspace(), st.Operation.Kind, st.Operation.Status)
			continue
		}
		applied := container.AppliedVersion(id, c)
		latest := container.LatestVersion(cfg.Image.Tag)
		for _, n := range container.UpgradeNotes(applied, latest) {
			switch n {
			case "upgrade":
				d.warn("%s: compatible upgrade %s -> %s; run `agentbox upgrade`", c.Workspace(), applied, latest)
			case "rebuild-required":
				d.warn("%s: breaking upgrade %s -> %s; run `agentbox upgrade --rebuild`", c.Workspace(), applied, latest)
			case "unversioned":
				d.warn("%s: container environment is unversioned", c.Workspace())
			}
		}
	}
	if len(seen) == 0 {
		d.ok("no managed containers")
	}
}

// workspaceGrants checks grant files, container digest drift, replaced
// mount sources, image-path coverage, escaping symlinks, glibc, and
// orphan grant files (design 02 §15.6).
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

	for root, e := range entries {
		if hostHome != "" && workspace.Covers(root, hostHome) {
			d.fail("workspace %s covers host HOME %s", root, hostHome)
		}
		path := grants.FilePath(root, e.Profile)
		_, statErr := os.Stat(path)
		fileExists := statErr == nil
		g, gerr := grants.Load(root, e.Profile)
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
	d.workspaceHostnames(entries, infos)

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
		d.warn("orphan grant file %s (no matching managed workspace)", filepath.Join(paths.WorkspacesConfigDir(), f.Name()))
	}
}

// workspaceHostnames warns when an active container's display hostname
// is not the derived one (design 02 §6); recreate applies it.
func (d *doctor) workspaceHostnames(entries map[string]workspace.Entry, infos []container.Info) {
	for root, e := range entries {
		st, err := envstate.Load(workspace.ID(root, e.Profile))
		if err != nil || st == nil || st.ContainerID == "" {
			continue
		}
		for _, c := range infos {
			if c.SameID(st.ContainerID) && len(container.HostnameNotes(c)) > 0 {
				d.warn("container %s hostname %q is not %q; run `agentbox recreate` to apply it", c.Name, c.Hostname, workspace.Hostname(root, e.Profile))
			}
		}
	}
}

func (d *doctor) homeVolume(cfg config.Config, imagePresent bool) {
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

	infos, _ := container.List()
	referenced := map[string]bool{}
	for _, c := range infos {
		for _, n := range container.HomeNotes(c) {
			switch n {
			case homes.NoteLegacy:
				d.warn("container %s uses an old shared profile HOME; run `agentbox recreate` to use isolated HOME; old history will not carry over", c.Name)
			case homes.NoteError:
				d.fail("container %s HOME layout is invalid", c.Name)
			}
		}
		if c.HomeID() != "" {
			referenced[c.HomeID()] = true
		}
	}

	if !imagePresent {
		d.ok("named volume %s is not protected from docker volume prune --all", homes.VolumeName)
		return
	}
	ents, err := container.ListHomeEntries(cfg.Image.Tag)
	if err != nil {
		if !container.IsHomeVolumeAbsent(err) {
			d.warn("cannot list HOME directories: %v", err)
		}
		d.ok("named volume %s is not protected from docker volume prune --all", homes.VolumeName)
		return
	}
	registry, _ := workspace.Entries()
	roots := map[string]string{}
	for root, e := range registry {
		roots[root] = e.Profile
	}
	for _, e := range ents {
		if e.Error != "" {
			d.fail("homes/%s: %s", e.ID, e.Error)
			continue
		}
		if !e.Home {
			d.fail("homes/%s/home is missing or invalid", e.ID)
			continue
		}
		kind := homes.ClassifyEntry(e, roots, referenced[e.ID], func(p string) bool {
			_, err := os.Stat(p)
			return err == nil
		})
		switch kind {
		case homes.OrphanUnmanaged:
			d.warn("home-orphan homes/%s workspace %s is not managed", e.ID, e.Identity.Workspace)
		case homes.OrphanPathGone:
			d.warn("home-orphan homes/%s path %s no longer exists", e.ID, e.Identity.Workspace)
		case homes.OrphanNoContainer:
			d.warn("homes/%s has no container; data is kept until `agentbox home rm` or docker volume prune", e.ID)
		}
	}
	d.ok("named volume %s is not protected from docker volume prune --all", homes.VolumeName)
}

func (d *doctor) grantWorkspace(cfg config.Config, root, path string, g grants.Grant, gerr error, c container.Info, hasContainer, imagePresent bool, glibc *glibcCheck) {
	if gerr != nil {
		d.fail("grant %s: %v", path, gerr)
		return
	}
	d.ok("grant %s parses", path)
	if hasContainer && grants.Digest(g) != c.GrantsDigest() {
		d.warn("grant digest for %s does not match the container; run `agentbox recreate`", root)
	}
	if hasContainer {
		for _, p := range replacedMounts(paths.RunDir(c.Name)) {
			d.warn("grant mount %s source was replaced; run `agentbox recreate`", p)
		}
	}
	if imagePresent {
		for _, m := range g.Mounts {
			exists, err := container.ImagePathExists(cfg.Image.Tag, m.Path)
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
	imgGlibc, err := glibc.image(cfg.Image.Tag)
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

// replacedMounts lists grant mount sources whose (dev, inode) no longer
// match the create-time snapshot in runDir: the bind mount still points
// at the old directory (design 02 §15.4). A missing snapshot reports none.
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
func dirIndex(pathEnv, dir string) int {
	canon := paths.CanonicalDir(dir)
	for i, entry := range filepath.SplitList(pathEnv) {
		if entry != "" && paths.CanonicalDir(entry) == canon {
			return i
		}
	}
	return -1
}
