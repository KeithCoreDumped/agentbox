package cli

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"

	"github.com/KeithCoreDumped/agentbox/internal/config"
	"github.com/KeithCoreDumped/agentbox/internal/container"
	"github.com/KeithCoreDumped/agentbox/internal/homes"
	"github.com/KeithCoreDumped/agentbox/internal/paths"
	"github.com/KeithCoreDumped/agentbox/internal/prompt"
	"github.com/KeithCoreDumped/agentbox/internal/uvcache"
	"github.com/KeithCoreDumped/agentbox/internal/workspace"
)

// Test hooks: uninstall must never delete the test binary or touch the
// real uv cache mount.
var (
	selfExecutable = func() (string, error) {
		p, err := os.Executable()
		if err != nil {
			return "", err
		}
		return filepath.EvalSymlinks(p)
	}
	unmountUVCache = uvcache.Unmount
)

// uninstallDirs are the host directories uninstall removes (config is
// confirmed separately).
func uninstallDirs() []string {
	return []string{
		paths.StateDir(),
		filepath.Dir(paths.ToolsDir()), // ~/.local/share/agentbox
		paths.CacheDir(),
		filepath.Dir(paths.ShimDir()), // ~/.local/lib/agentbox
	}
}

// cmdUninstall implements `agentbox uninstall` (plan
// 261102-cli-workspace-unit §3.7).
func cmdUninstall(args []string, stdout, stderr io.Writer) int {
	var yes, deleteHome, deleteConfig bool
	for _, a := range args {
		switch a {
		case "--yes", "-y":
			yes = true
		case "--delete-home":
			deleteHome = true
		case "--delete-config":
			deleteConfig = true
		default:
			fmt.Fprintln(stderr, "Agentbox: usage: agentbox uninstall [--yes] [--delete-home] [--delete-config]")
			return 2
		}
	}
	cfg, cfgErr := config.Load()
	if cfgErr != nil {
		cfg = config.Default()
	}
	src := loadSources(cfg.Image.Ref(), true)
	dockerOK := src.dockerErr == nil
	if !dockerOK && !errors.Is(src.dockerErr, container.ErrDockerNotFound) {
		fmt.Fprintf(stderr, "Agentbox: docker is not usable (%v); start it so containers and images can be removed\n", src.dockerErr)
		return 1
	}

	// Every workspace known from any source, removed one by one.
	ids := src.candidates()
	var order []string
	for id := range ids {
		order = append(order, id)
	}
	sort.Slice(order, func(i, j int) bool { return ids[order[i]]+order[i] < ids[order[j]]+order[j] })
	var plans []unmanagePlan
	var blocked bool
	for _, id := range order {
		t := wsTarget{ID: id, Root: ids[id], Profile: workspace.DefaultProfile}
		for root, e := range src.registry {
			if workspace.ID(root, e.Profile) == id {
				t.Root, t.Profile, t.Managed = root, e.Profile, true
			}
		}
		p, err := buildUnmanagePlan(src, t)
		if err != nil {
			fmt.Fprintf(stderr, "Agentbox: cannot inspect %s: %v\n", p.label(), err)
			return 1
		}
		if p.res.State != nil {
			if err := container.PendingOperation(p.res.State); err != nil {
				fmt.Fprintf(stderr, "Agentbox: %s has %v\n", p.label(), strings.TrimPrefix(err.Error(), container.ErrPendingOperation.Error()+": "))
				blocked = true
			}
		}
		if s := container.ActiveSessions(p.res); len(s) > 0 {
			fmt.Fprintf(stderr, "Agentbox: %s has active sessions\n", p.label())
			printSessions(stderr, s)
			blocked = true
		}
		plans = append(plans, p)
	}
	if blocked {
		fmt.Fprintln(stderr, "Agentbox: uninstall changed nothing")
		return 1
	}

	var proxyC, proxyN []string
	var images, legacy []string
	homesVolume := false
	if dockerOK {
		var err error
		if proxyC, proxyN, err = container.ProxyResources(); err != nil {
			fmt.Fprintf(stderr, "Agentbox: %v\n", err)
			return 1
		}
		if images, err = container.AgentboxImages(); err != nil {
			fmt.Fprintf(stderr, "Agentbox: %v\n", err)
			return 1
		}
		if homesVolume, legacy, err = container.HomeVolumes(); err != nil {
			fmt.Fprintf(stderr, "Agentbox: %v\n", err)
			return 1
		}
	}
	self, selfErr := selfExecutable()

	// One summary, then one confirmation (plan §4).
	var actions []string
	var homeCount int
	var homeBytes int64
	for _, p := range plans {
		if p.hasWorkspace() {
			actions = append(actions, "unmanage "+p.label())
		}
		if p.home != nil {
			homeCount++
			homeBytes += p.home.Bytes
		}
	}
	if len(proxyC)+len(proxyN) > 0 {
		actions = append(actions, fmt.Sprintf("remove proxy sidecar (%d containers, %d networks)", len(proxyC), len(proxyN)))
	}
	if uvMounted() {
		actions = append(actions, "unmount the uv shared cache view")
	}
	for _, ref := range images {
		actions = append(actions, "remove image "+displayImage(ref))
	}
	for _, d := range uninstallDirs() {
		if fileExists(d) {
			actions = append(actions, "remove "+tildePath(d))
		}
	}
	if selfErr == nil {
		actions = append(actions, "remove "+tildePath(self))
	}
	fmt.Fprintln(stdout, "Uninstall Agentbox:")
	for _, a := range actions {
		fmt.Fprintln(stdout, "  "+a)
	}
	if !dockerOK {
		fmt.Fprintln(stdout, "Docker is not installed; no containers, images or volumes are checked.")
	}
	if homeCount > 0 || homesVolume {
		fmt.Fprintf(stdout, "HOME of %d workspaces (%s) in %s is kept unless you also delete it.\n", homeCount, humanBytes(homeBytes), homes.VolumeName)
		fmt.Fprintln(stdout, "To back it up first: agentbox export --all > agentbox-all.tar")
	}
	if len(legacy) > 0 {
		fmt.Fprintf(stdout, "Old shared HOME volumes: %s (kept unless deleted below)\n", strings.Join(legacy, ", "))
	}
	if fileExists(paths.ConfigDir()) {
		fmt.Fprintf(stdout, "Configuration %s is kept unless you also delete it.\n", tildePath(paths.ConfigDir()))
	}
	switch prompt.Confirm(stderr, yes, "uninstall", "Uninstall Agentbox?", actions) {
	case prompt.NoTTY:
		return prompt.ExitNoTTY
	case prompt.No:
		fmt.Fprintln(stderr, "Agentbox: nothing removed")
		return 1
	}
	interactive := !yes && prompt.Interactive()
	if (homeCount > 0 || homesVolume) && !deleteHome && interactive {
		deleteHome = prompt.Ask(stderr, "Also delete every workspace HOME?")
	}
	deleteLegacy := deleteHome
	if len(legacy) > 0 && !deleteLegacy && interactive {
		deleteLegacy = prompt.Ask(stderr, "Also delete old shared HOME volumes "+strings.Join(legacy, ", ")+"?")
	}
	if fileExists(paths.ConfigDir()) && !deleteConfig && interactive {
		deleteConfig = prompt.Ask(stderr, "Also delete "+tildePath(paths.ConfigDir())+"?")
	}

	failed := 0
	fail := func(format string, a ...any) {
		failed++
		fmt.Fprintf(stderr, "Agentbox: "+format+"\n", a...)
	}
	// 1. Workspaces. When every HOME goes, the volume is removed as a
	// whole below instead of entry by entry.
	for _, p := range plans {
		if !p.hasWorkspace() {
			continue
		}
		grantPath := p.grantPath
		root, managed := p.t.Root, p.t.Managed
		err := removeWorkspace(p.t.ID, stderr, func() error {
			if grantPath != "" {
				if err := os.Remove(grantPath); err != nil && !errors.Is(err, fs.ErrNotExist) {
					return err
				}
			}
			if managed {
				_, err := workspace.Unmanage(root)
				return err
			}
			return nil
		})
		if err != nil {
			fail("unmanage %s: %v", p.label(), err)
			continue
		}
		fmt.Fprintf(stdout, "Removed workspace %s\n", p.label())
	}
	if dockerOK {
		// 2. Proxy sidecar.
		if err := container.RemoveProxyResources(stderr); err != nil {
			fail("%v", err)
		}
	}
	// 3. uv shared cache FUSE view (Linux).
	if err := unmountUVCache(); err != nil {
		fail("uv cache: %v", err)
	}
	if dockerOK {
		// 4. Volumes.
		if deleteHome && homesVolume {
			if err := container.RemoveVolume(homes.VolumeName); err != nil {
				fail("remove volume %s: %v", homes.VolumeName, err)
			} else {
				fmt.Fprintf(stdout, "Removed volume %s\n", homes.VolumeName)
			}
		}
		if deleteLegacy {
			for _, v := range legacy {
				if err := container.RemoveVolume(v); err != nil {
					fail("remove volume %s: %v", v, err)
				} else {
					fmt.Fprintf(stdout, "Removed volume %s\n", v)
				}
			}
		}
		// 5. Images.
		for _, err := range container.RemoveImages(images, stderr) {
			fail("remove image %v", err)
		}
	}
	// 6. Host directories.
	dirs := uninstallDirs()
	if deleteConfig {
		dirs = append(dirs, paths.ConfigDir())
	}
	for _, d := range dirs {
		if !fileExists(d) {
			continue
		}
		if err := removeTree(d); err != nil {
			fail("remove %s: %v", d, err)
		} else {
			fmt.Fprintf(stdout, "Removed %s\n", tildePath(d))
		}
	}
	// 7. The binary itself, last.
	if selfErr != nil {
		fail("cannot locate the agentbox binary: %v", selfErr)
	} else if err := os.Remove(self); err != nil && !errors.Is(err, fs.ErrNotExist) {
		fail("remove %s: %v", self, err)
	} else {
		fmt.Fprintf(stdout, "Removed %s\n", tildePath(self))
	}

	if !deleteHome && (homeCount > 0 || homesVolume) {
		fmt.Fprintf(stdout, "Kept HOME volume %s; delete it later with `docker volume rm %s`.\n", homes.VolumeName, homes.VolumeName)
	}
	if !deleteConfig && fileExists(paths.ConfigDir()) {
		fmt.Fprintf(stdout, "Kept %s.\n", tildePath(paths.ConfigDir()))
	}
	printRCLines(stdout)
	if failed > 0 {
		fmt.Fprintf(stderr, "Agentbox: uninstall finished with %d errors\n", failed)
		return 1
	}
	return 0
}

func displayImage(ref string) string {
	if strings.HasPrefix(ref, "sha256:") || !strings.Contains(ref, ":") {
		return shortID(ref)
	}
	return ref
}

// uvMounted reports whether the uv cache view directory exists; the
// unmount itself checks the mount precisely.
func uvMounted() bool {
	return fileExists(filepath.Join(paths.UVCacheMountDir(), "merged")) && runtime.GOOS == "linux"
}

// removeTree deletes a directory tree, first making read-only
// directories (published tool layers) writable.
func removeTree(dir string) error {
	if err := os.RemoveAll(dir); err == nil {
		return nil
	}
	_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err == nil && d.IsDir() {
			_ = os.Chmod(p, 0o700)
		}
		return nil
	})
	return os.RemoveAll(dir)
}

// printRCLines lists shell rc lines that put Agentbox on PATH; shell rc
// files are never edited automatically.
func printRCLines(w io.Writer) {
	home, err := os.UserHomeDir()
	if err != nil {
		return
	}
	shim := paths.ShimDir()
	var hits []string
	for _, rc := range []string{".zshrc", ".zprofile", ".bashrc", ".bash_profile", ".profile", ".config/fish/config.fish"} {
		f, err := os.Open(filepath.Join(home, rc))
		if err != nil {
			continue
		}
		sc := bufio.NewScanner(f)
		for n := 1; sc.Scan(); n++ {
			line := sc.Text()
			if strings.Contains(line, shim) || strings.Contains(line, "lib/agentbox/bin") {
				hits = append(hits, fmt.Sprintf("  ~/%s:%d: %s", rc, n, strings.TrimSpace(line)))
			}
		}
		f.Close()
	}
	if len(hits) == 0 {
		fmt.Fprintf(w, "Remove %s from PATH in your shell rc if you added it.\n", shim)
		return
	}
	fmt.Fprintln(w, "Remove these PATH lines from your shell rc (not edited automatically):")
	for _, h := range hits {
		fmt.Fprintln(w, h)
	}
}
