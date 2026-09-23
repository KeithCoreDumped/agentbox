package cli

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/KeithCoreDumped/agentbox/internal/codexbridge"
	"github.com/KeithCoreDumped/agentbox/internal/config"
	"github.com/KeithCoreDumped/agentbox/internal/container"
	"github.com/KeithCoreDumped/agentbox/internal/paths"
	"github.com/KeithCoreDumped/agentbox/internal/session"
	"github.com/KeithCoreDumped/agentbox/internal/shim"
	versionpkg "github.com/KeithCoreDumped/agentbox/internal/version"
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
	d.codexBridge()

	// 8. Loopback proxies are withheld from managed sessions (design 03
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

// codexBridge checks the Codex bridge inputs. Absent inputs only warn —
// a Claude-only setup never needs them — but present-yet-unusable ones
// fail, since every managed Codex session would be refused.
func (d *doctor) codexBridge() {
	baseURL, err := codexbridge.BaseURL(os.Getenv)
	switch {
	case os.Getenv(codexbridge.BaseURLEnv) == "":
		d.warn("%s not set; managed Codex sessions need it", codexbridge.BaseURLEnv)
	case err != nil:
		d.fail("%v", err)
	default:
		d.ok("%s set", codexbridge.BaseURLEnv)
	}

	home := codexbridge.Home(os.Getenv)
	authPath := filepath.Join(home, "auth.json")
	if _, statErr := os.Lstat(authPath); os.IsNotExist(statErr) {
		d.warn("%s not found; managed Codex sessions need `codex login --with-api-key` on the host", authPath)
	} else if _, warnings, err := codexbridge.ReadAPIKey(authPath); err != nil {
		d.fail("codex auth: %v", err)
	} else {
		for _, w := range warnings {
			d.warn("%s", w)
		}
		d.ok("%s holds a supported API-key login", authPath)
	}

	if baseURL == "" {
		baseURL = "https://placeholder.invalid" // still validate config.toml
	}
	if _, err := codexbridge.Project(filepath.Join(home, "config.toml"), baseURL); err != nil {
		d.fail("codex config: %v", err)
	} else {
		d.ok("codex config.toml projects onto the managed provider")
	}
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
