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

	"github.com/KeithCoreDumped/agentbox/internal/auxfiles"
	"github.com/KeithCoreDumped/agentbox/internal/claudebridge"
	"github.com/KeithCoreDumped/agentbox/internal/codexbridge"
	"github.com/KeithCoreDumped/agentbox/internal/config"
	"github.com/KeithCoreDumped/agentbox/internal/container"
	"github.com/KeithCoreDumped/agentbox/internal/grants"
	"github.com/KeithCoreDumped/agentbox/internal/paths"
	"github.com/KeithCoreDumped/agentbox/internal/session"
	"github.com/KeithCoreDumped/agentbox/internal/shim"
	versionpkg "github.com/KeithCoreDumped/agentbox/internal/version"
	"github.com/KeithCoreDumped/agentbox/internal/workspace"
)

// managedCLIs are the CLIs agentbox can shim (design 00 §1).
var managedCLIs = []string{"claude", "codex"}

// doctor accumulates check results; any failure sets the exit code.
type doctor struct {
	out    io.Writer
	failed bool
}

func (d *doctor) ok(format string, a ...any)   { fmt.Fprintf(d.out, "[ok]   "+format+"\n", a...) }
func (d *doctor) warn(format string, a ...any) { fmt.Fprintf(d.out, "[warn] "+format+"\n", a...) }
func (d *doctor) fail(format string, a ...any) {
	d.failed = true
	fmt.Fprintf(d.out, "[fail] "+format+"\n", a...)
}

// cmdDoctor implements `agentbox doctor` (design 04 §3): docker and the
// managed image are reachable, the shim dir sits early on PATH, host CLIs
// resolve to real binaries, image CLIs are not newer than the host's
// (design 01 §8), a Claude API key env var is present, the Codex config
// bridge inputs are usable, and loopback proxy vars (withheld from
// sessions) are flagged. Warnings do not fail the check; failures exit 1.
func cmdDoctor(args []string, stdout, stderr io.Writer) int {
	if len(args) > 0 {
		fmt.Fprintf(stderr, "Agentbox: doctor takes no arguments\n")
		return 2
	}
	cfg, cfgErr := config.Load()
	d := &doctor{out: stdout}

	// A corrupt config.toml must not silently degrade to defaults —
	// doctor exists precisely to surface a broken environment.
	if cfgErr != nil {
		d.fail("cannot read %s: %v (checks below run on defaults)",
			filepath.Join(paths.ConfigDir(), "config.toml"), cfgErr)
		cfg = config.Default()
	}

	// 1. Docker CLI + daemon.
	if v, err := container.DockerVersion(); err != nil {
		d.fail("docker: %v", err)
	} else {
		d.ok("docker: server version %s", v)
	}

	// 2. Managed image present locally.
	imagePresent := false
	switch present, err := container.ImagePresent(cfg.Image.Tag); {
	case err != nil:
		d.fail("image %s: %v", cfg.Image.Tag, err)
	case !present:
		d.fail("image %s not present; run `agentbox image pull`", cfg.Image.Tag)
	default:
		imagePresent = true
		d.ok("image %s present", cfg.Image.Tag)
	}

	// 3. Shim dir on PATH, and ahead of every real CLI it shadows.
	pathEnv := os.Getenv("PATH")
	shimIdx := dirIndex(pathEnv, paths.ShimDir())
	if shimIdx < 0 {
		d.fail("shim dir %s is not on PATH; add it early in your login-shell PATH", paths.ShimDir())
	} else {
		d.ok("shim dir %s on PATH at position %d", paths.ShimDir(), shimIdx)
	}

	// 4–5. Per CLI: host binary resolvable (and not the agentbox binary
	// itself), ordered behind the shim dir, and not older than the image's.
	for _, name := range managedCLIs {
		hostPath := shim.ResolveHostCLI(name, pathEnv)
		if hostPath == "" {
			d.warn("host %s not found on PATH; managed sessions still work, host calls fail", name)
			continue
		}
		if hostIdx := dirIndex(pathEnv, filepath.Dir(hostPath)); shimIdx >= 0 && hostIdx >= 0 && hostIdx < shimIdx {
			d.fail("shim dir is behind %s on PATH; %s calls bypass agentbox", filepath.Dir(hostPath), name)
		} else {
			d.ok("host %s resolves to %s", name, hostPath)
		}

		if !imagePresent {
			continue
		}
		hostV, err := versionpkg.Read(hostPath)
		if err != nil {
			d.warn("cannot read host %s version: %v", name, err)
			continue
		}
		out, err := container.ImageCLIVersion(cfg.Image.Tag, shim.GuestCLIDir+"/"+name)
		if err != nil {
			d.warn("cannot read image %s version: %v", name, err)
			continue
		}
		imgV := versionpkg.Extract(out)
		if imgV == "" {
			d.warn("cannot parse image %s version from %q", name, out)
			continue
		}
		if versionpkg.Compare(imgV, hostV) > 0 {
			d.fail("image %s %s is newer than host %s; update the host CLI (design: image must not lead)", name, imgV, hostV)
		} else {
			d.ok("image %s %s <= host %s", name, imgV, hostV)
		}
	}

	// 6. Claude API key env vars (values are never printed).
	var keyNames, missing []string
	for _, k := range cfg.Session.EnvPassthrough.Keys {
		if !strings.HasSuffix(k, "_API_KEY") {
			continue
		}
		keyNames = append(keyNames, k)
		if os.Getenv(k) == "" {
			missing = append(missing, k)
		}
	}
	switch {
	case len(keyNames) == 0:
		d.warn("no *_API_KEY entries in session env passthrough config")
	case len(missing) == len(keyNames):
		d.warn("no API key env vars set (%s); managed Claude sessions need one", strings.Join(keyNames, ", "))
	default:
		for _, k := range keyNames {
			if os.Getenv(k) != "" {
				d.ok("%s set", k)
			}
		}
	}

	// 7. Codex config bridge (design 02 §8): endpoint env, auth.json, and
	// the config.toml projection. Neither the key nor auth.json content
	// is ever printed.
	d.codexBridge(cfg)

	// 8. Claude settings projection (design 02 §8.3): the host file must
	// parse, denied or dropped keys are named, and a projected
	// statusLine command must resolve inside the image.
	d.claudeSettings(cfg, imagePresent)

	// 9. Auxiliary config files (design 02 §8.4): configured host files
	// must be usable; absent ones only warn, like the Codex inputs. The
	// image wrapper must speak the same protocol or files stay uninstalled.
	d.auxFiles(cfg)
	if imagePresent {
		d.auxProtocol(cfg)
	}

	// 10. Workspace grants (design 02 §15.6).
	d.workspaceGrants(cfg, imagePresent)

	// 11. Loopback proxies are withheld from managed sessions (design 03
	// §2.2): the container would reach its own loopback, not the host
	// proxy. Names only; values are never printed.
	if dropped := session.DroppedLoopbackProxies(os.Environ(), cfg.Session.EnvPassthrough); len(dropped) > 0 {
		d.warn("%s point at loopback and are not forwarded; managed sessions connect directly (use a non-loopback proxy address to proxy them)",
			strings.Join(dropped, ", "))
	}

	if d.failed {
		return 1
	}
	return 0
}

// codexBridge checks the Codex bridge inputs for the credential source
// the current environment selects (design 02 §8.1). Only the source name
// is printed, never the endpoint or key. Under the host source a missing
// auth.json only warns — a Claude-only setup never needs it — but
// present-yet-unusable inputs fail, since every managed Codex session
// would be refused.
func (d *doctor) codexBridge(cfg config.Config) {
	src, err := codexbridge.ResolveSource(os.Getenv)
	if err != nil {
		d.fail("codex credentials: %v", err)
		return
	}
	switch src {
	case codexbridge.SourceEnv:
		d.ok("codex credential source: env (%s, %s)", codexbridge.BaseURLEnv, codexbridge.APIKeyEnv)
	default:
		d.ok("codex credential source: host (host Codex provider endpoint and auth.json)")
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
	d.ok("codex endpoint resolves to a valid http(s) URL")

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
		d.ok("codex config.toml projects onto the managed provider")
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

// workspaceGrants checks grant files, container digest drift, replaced
// mount sources, image-path coverage, escaping symlinks, glibc, and
// orphan grant files (design 02 §15.6).
func (d *doctor) workspaceGrants(cfg config.Config, imagePresent bool) {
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
		path := grants.FilePath(root, e.Profile)
		_, statErr := os.Stat(path)
		fileExists := statErr == nil
		g, gerr := grants.Load(root, e.Profile)
		c, hasContainer := byID[workspace.ID(root, e.Profile)]
		digestMismatch := hasContainer && (gerr != nil || grants.Digest(g) != c.GrantsDigest())
		if !fileExists && !digestMismatch {
			continue
		}
		d.grantWorkspace(cfg, root, path, g, gerr, c, hasContainer, imagePresent, glibc)
	}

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
