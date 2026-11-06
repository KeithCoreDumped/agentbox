package cli

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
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
	uvCacheMounted = uvcache.Mounted
)

const uninstallUsage = "Agentbox: usage: agentbox uninstall [--dry-run] [--yes] [--workspaces] [--delete-home] [--images] [--delete-config]"

// shimRoot is ~/.local/lib/agentbox, removed with the program (stage 1).
func shimRoot() string { return filepath.Dir(paths.ShimDir()) }

// workspaceDirs are the host directories removed with the workspaces
// (stage 2): state holds the registry and journals, and the tool layers
// under ~/.local/share/agentbox are mounted into containers.
func workspaceDirs() []string {
	return []string{
		paths.StateDir(),
		filepath.Dir(paths.ToolsDir()), // ~/.local/share/agentbox
		paths.CacheDir(),
	}
}

// uninstallStage is one stage of plan 261102-cli-workspace-unit §3.7.
type uninstallStage struct {
	title   string
	enable  string // the question or flag that selects it
	actions []string
}

func (st uninstallStage) print(w io.Writer, withEnable bool) {
	if len(st.actions) == 0 {
		return
	}
	if withEnable {
		fmt.Fprintf(w, "%s (%s):\n", st.title, st.enable)
	} else {
		fmt.Fprintf(w, "%s:\n", st.title)
	}
	for _, a := range st.actions {
		fmt.Fprintln(w, "  "+a)
	}
}

// lines is the stage as action lines for prompt.Refuse.
func (st uninstallStage) lines() []string {
	if len(st.actions) == 0 {
		return nil
	}
	out := []string{st.title + " (" + st.enable + "):"}
	for _, a := range st.actions {
		out = append(out, "  "+a)
	}
	return out
}

// cmdUninstall implements `agentbox uninstall` (plan
// 261102-cli-workspace-unit §3.7): stage 1 removes the program, stage 2
// the workspaces, 2a their HOME, 3 the images and 4 the configuration.
func cmdUninstall(args []string, stdout, stderr io.Writer) int {
	var dryRun, yes, wsFlag, homeFlag, imagesFlag, configFlag bool
	for _, a := range args {
		switch a {
		case "--dry-run":
			dryRun = true
		case "--yes", "-y":
			yes = true
		case "--workspaces":
			wsFlag = true
		case "--delete-home":
			homeFlag = true
		case "--images":
			imagesFlag = true
		case "--delete-config":
			configFlag = true
		default:
			fmt.Fprintln(stderr, uninstallUsage)
			return 2
		}
	}
	interactive := !dryRun && prompt.Interactive()
	if !dryRun && !interactive && (homeFlag || imagesFlag) && !wsFlag {
		// Containers still use the HOME volume, env images and snapshots.
		fmt.Fprintln(stderr, "Agentbox: uninstall: --delete-home and --images need --workspaces; workspaces in use keep their HOME and images")
		fmt.Fprintln(stderr, uninstallUsage)
		return 2
	}
	cfg, cfgErr := config.Load()
	if cfgErr != nil {
		cfg = config.Default()
	}
	src := loadSources(cfg.Image.Ref(), true)
	dockerOK := src.dockerErr == nil
	if !dockerOK && !errors.Is(src.dockerErr, container.ErrDockerNotFound) {
		fmt.Fprintf(stderr, "Agentbox: docker is not usable (%v); start it so containers and images can be checked\n", src.dockerErr)
		return 1
	}

	// Every workspace known from any source; blockers are collected
	// before the first question (plan §3.7).
	ids := src.candidates()
	var order []string
	for id := range ids {
		order = append(order, id)
	}
	sort.Slice(order, func(i, j int) bool { return ids[order[i]]+order[i] < ids[order[j]]+order[j] })
	var plans []unmanagePlan
	var journals []string
	type sessionBlock struct {
		label    string
		sessions []container.Session
	}
	var sessions []sessionBlock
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
			if err := container.RemovalBlocker(p.res.State); err != nil {
				journals = append(journals, p.label()+" has "+pendingDetail(err))
			}
		}
		if s := container.ActiveSessions(p.res); len(s) > 0 {
			sessions = append(sessions, sessionBlock{p.label(), s})
		}
		plans = append(plans, p)
	}

	var proxyC, proxyN, proxied []string
	var images []container.AgentboxImage
	var legacy []string
	homesVolume := false
	if dockerOK {
		var err error
		if proxyC, proxyN, proxied, err = container.ProxyResources(); err != nil {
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
	uvMounted := uvCacheMounted()
	self, selfErr := selfExecutable()

	// Stage listings. Proxy networks go with the program unless proxied
	// workspace containers remain: they cannot start without the
	// original network IDs, so then the networks go with stage 2.
	var nWorkspaces, homeCount int
	var homeBytes int64
	for _, p := range plans {
		if p.hasWorkspace() {
			nWorkspaces++
		}
		if p.home != nil {
			homeCount++
			homeBytes += p.home.Bytes
		}
	}
	networksWithWorkspaces := len(proxyN) > 0 && len(proxied) > 0
	program := uninstallStage{title: "1. Agentbox program", enable: "`Uninstall Agentbox?` or --yes"}
	if len(proxyC) > 0 {
		program.actions = append(program.actions, fmt.Sprintf("remove proxy sidecar (%d containers) and stop its keeper", len(proxyC)))
	}
	if len(proxyN) > 0 && !networksWithWorkspaces {
		program.actions = append(program.actions, fmt.Sprintf("remove proxy networks (%d)", len(proxyN)))
	}
	if uvMounted {
		program.actions = append(program.actions, "unmount the uv shared cache view")
	}
	if fileExists(shimRoot()) {
		program.actions = append(program.actions, "remove "+tildePath(shimRoot()))
	}
	if selfErr == nil {
		program.actions = append(program.actions, "remove "+tildePath(self))
	}
	wsQuestion := fmt.Sprintf("Also remove %d workspaces?", nWorkspaces)
	if nWorkspaces == 0 {
		wsQuestion = "Also remove Agentbox state, tools and cache?"
	}
	wsStage := uninstallStage{title: "2. Workspaces", enable: "`" + wsQuestion + "` or --workspaces"}
	for _, p := range plans {
		if p.hasWorkspace() {
			wsStage.actions = append(wsStage.actions, "unmanage "+p.label())
		}
	}
	if networksWithWorkspaces {
		wsStage.actions = append(wsStage.actions, fmt.Sprintf("remove proxy networks (%d, used by proxied workspace containers)", len(proxyN)))
	}
	for _, d := range workspaceDirs() {
		if fileExists(d) {
			wsStage.actions = append(wsStage.actions, "remove "+tildePath(d))
		}
	}
	homeStage := uninstallStage{title: "2a. HOME", enable: "`Also delete every workspace HOME?`, old volumes asked separately, or --delete-home; needs stage 2"}
	if homesVolume {
		homeStage.actions = append(homeStage.actions, fmt.Sprintf("delete volume %s (HOME of %d workspaces, %s)", homes.VolumeName, homeCount, humanBytes(homeBytes)))
	}
	for _, v := range legacy {
		homeStage.actions = append(homeStage.actions, "delete old shared HOME volume "+v)
	}
	imageStage := uninstallStage{title: "3. Images", enable: "`Also remove these images?` or --images; needs stage 2"}
	for _, img := range images {
		imageStage.actions = append(imageStage.actions, "remove image "+img.Display())
	}
	configQuestion := "Also delete " + tildePath(paths.ConfigDir()) + "?"
	configStage := uninstallStage{title: "4. Configuration", enable: "`" + configQuestion + "` or --delete-config"}
	if fileExists(paths.ConfigDir()) {
		configStage.actions = append(configStage.actions, "remove "+tildePath(paths.ConfigDir()))
	}
	all := []uninstallStage{program, wsStage, homeStage, imageStage, configStage}
	dockerNote := func(w io.Writer) {
		if !dockerOK {
			fmt.Fprintln(w, "Docker is not installed; no containers, images or volumes are checked.")
		}
	}
	printJournals := func(w io.Writer) {
		for _, j := range journals {
			fmt.Fprintln(w, "  "+j)
		}
	}

	if dryRun {
		fmt.Fprintln(stdout, "Uninstall Agentbox, by stage (dry run):")
		for _, st := range all {
			st.print(stdout, true)
		}
		dockerNote(stdout)
		if len(sessions) > 0 {
			fmt.Fprintln(stdout, "Blocked: workspaces have active sessions; uninstall would change nothing.")
			for _, s := range sessions {
				fmt.Fprintln(stdout, s.label)
				printSessions(stdout, s.sessions)
			}
		}
		if len(journals) > 0 {
			fmt.Fprintln(stdout, "Blocked: stage 2 (and 2a, 3) cannot run while maintenance journals are unfinished:")
			printJournals(stdout)
		}
		if len(sessions) == 0 && len(journals) == 0 {
			fmt.Fprintln(stdout, "Nothing blocks uninstall.")
		}
		fmt.Fprintln(stdout, "Dry run: nothing changed.")
		return 0
	}

	// Blockers, all before the first question.
	if len(sessions) > 0 {
		for _, s := range sessions {
			fmt.Fprintf(stderr, "Agentbox: %s has active sessions\n", s.label)
			printSessions(stderr, s.sessions)
		}
		fmt.Fprintln(stderr, "Agentbox: uninstall changed nothing")
		return 1
	}
	if len(journals) > 0 && wsFlag {
		fmt.Fprintln(stderr, "Agentbox: workspaces cannot be removed while maintenance journals are unfinished:")
		printJournals(stderr)
		fmt.Fprintln(stderr, "Finish them first. Agentbox: uninstall changed nothing")
		return 1
	}

	var removeWS, deleteHome, deleteLegacy, removeImages, deleteConfig bool
	if !interactive {
		if !yes {
			// The stages these flags would select (plan §4).
			lines := program.lines()
			lines = append(lines, stageIf(wsFlag, wsStage)...)
			lines = append(lines, stageIf(homeFlag, homeStage)...)
			lines = append(lines, stageIf(imagesFlag, imageStage)...)
			lines = append(lines, stageIf(configFlag, configStage)...)
			return prompt.Refuse(stderr, "uninstall", lines)
		}
		removeWS, deleteHome, removeImages, deleteConfig = wsFlag, homeFlag, imagesFlag, configFlag
		deleteLegacy = deleteHome
		fmt.Fprintln(stdout, "Uninstall Agentbox:")
		program.print(stdout, false)
		if removeWS {
			wsStage.print(stdout, false)
		}
		if deleteHome {
			homeStage.print(stdout, false)
		}
		if removeImages {
			imageStage.print(stdout, false)
		}
		if deleteConfig {
			configStage.print(stdout, false)
		}
		dockerNote(stdout)
	} else {
		// Each later stage appears only once the stage it depends on is
		// selected; a flag answers its question in advance.
		program.print(stdout, false)
		dockerNote(stdout)
		if len(journals) > 0 {
			fmt.Fprintln(stderr, "Agentbox: workspaces cannot be removed while maintenance journals are unfinished:")
			printJournals(stderr)
			fmt.Fprintln(stderr, "Finish them first; this run can remove only the program and the configuration.")
		}
		if !yes && !prompt.Ask(stderr, "Uninstall Agentbox?") {
			fmt.Fprintln(stderr, "Agentbox: nothing removed")
			return 1
		}
		switch {
		case len(journals) > 0:
		case len(wsStage.actions) == 0:
			removeWS = true // nothing to remove; HOME and images may still go
		default:
			wsStage.print(stdout, false)
			removeWS = wsFlag || prompt.Ask(stderr, wsQuestion)
		}
		if removeWS && (homeCount > 0 || homesVolume) {
			homeStage.print(stdout, false)
			fmt.Fprintf(stdout, "HOME of %d workspaces (%s of Claude/Codex/Grok history and logins) is kept unless you also delete it.\n", homeCount, humanBytes(homeBytes))
			fmt.Fprintln(stdout, "To back it up first: agentbox export --all > agentbox-all.tar")
			deleteHome = homeFlag || prompt.Ask(stderr, "Also delete every workspace HOME?")
		}
		if removeWS && len(legacy) > 0 {
			if !homesVolume && homeCount == 0 {
				homeStage.print(stdout, false)
			}
			deleteLegacy = homeFlag || prompt.Ask(stderr, "Also delete old shared HOME volumes "+strings.Join(legacy, ", ")+"?")
		}
		if removeWS && len(images) > 0 {
			imageStage.print(stdout, false)
			removeImages = imagesFlag || prompt.Ask(stderr, "Also remove these images?")
		}
		if len(configStage.actions) > 0 {
			configStage.print(stdout, false)
			deleteConfig = configFlag || prompt.Ask(stderr, configQuestion)
		}
	}

	failed := 0
	fail := func(format string, a ...any) {
		failed++
		fmt.Fprintf(stderr, "Agentbox: "+format+"\n", a...)
	}
	// Stage 1: proxy sidecar, keeper and the uv FUSE view.
	if dockerOK {
		if err := container.RemoveProxySidecar(proxyC, stderr); err != nil {
			fail("%v", err)
		}
		if !networksWithWorkspaces {
			if err := container.RemoveProxyNetworks(proxyN, stderr); err != nil {
				fail("%v", err)
			}
		}
	}
	if uvMounted {
		if err := unmountUVCache(); err != nil {
			fail("uv cache: %v", err)
		}
	}
	// Stage 2: workspaces, then their directories. When every HOME goes,
	// the volume is removed as a whole below instead of entry by entry.
	if removeWS {
		wsFailed := 0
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
				wsFailed++
				fail("unmanage %s: %v", p.label(), err)
				continue
			}
			fmt.Fprintf(stdout, "Removed workspace %s\n", p.label())
		}
		if dockerOK && networksWithWorkspaces {
			if err := container.RemoveProxyNetworks(proxyN, stderr); err != nil {
				fail("%v", err)
			}
		}
		for _, d := range workspaceDirs() {
			switch {
			case !fileExists(d):
			case wsFailed > 0:
				// The workspaces left behind still need their state and tools.
				fail("kept %s: %d workspaces were not removed; rerun after fixing them", tildePath(d), wsFailed)
			default:
				if err := removeTree(d); err != nil {
					fail("remove %s: %v", d, err)
				} else {
					fmt.Fprintf(stdout, "Removed %s\n", tildePath(d))
				}
			}
		}
	}
	if dockerOK && removeWS {
		// Stage 2a.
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
		// Stage 3.
		if removeImages && len(images) > 0 {
			for _, err := range container.RemoveImages(images, stderr) {
				fail("remove image %v", err)
			}
			fmt.Fprintln(stdout, container.DanglingHint)
		}
	}
	// Stage 4.
	if deleteConfig && fileExists(paths.ConfigDir()) {
		if err := removeTree(paths.ConfigDir()); err != nil {
			fail("remove %s: %v", paths.ConfigDir(), err)
		} else {
			fmt.Fprintf(stdout, "Removed %s\n", tildePath(paths.ConfigDir()))
		}
	}
	// Stage 1: the shims, then the binary itself, last.
	if fileExists(shimRoot()) {
		if err := removeTree(shimRoot()); err != nil {
			fail("remove %s: %v", shimRoot(), err)
		} else {
			fmt.Fprintf(stdout, "Removed %s\n", tildePath(shimRoot()))
		}
	}
	if selfErr != nil {
		fail("cannot locate the agentbox binary: %v", selfErr)
	} else if err := os.Remove(self); err != nil && !errors.Is(err, fs.ErrNotExist) {
		fail("remove %s: %v", self, err)
	} else {
		fmt.Fprintf(stdout, "Removed %s\n", tildePath(self))
	}

	// What is kept, and how to remove it later.
	if !removeWS {
		var kept []string
		if nWorkspaces > 0 {
			kept = append(kept, fmt.Sprintf("%d workspaces", nWorkspaces))
		}
		if homeCount > 0 || homesVolume {
			kept = append(kept, "HOME volume "+homes.VolumeName)
		}
		if len(images) > 0 {
			kept = append(kept, fmt.Sprintf("%d images", len(images)))
		}
		if networksWithWorkspaces {
			kept = append(kept, "proxy networks")
		}
		for _, d := range workspaceDirs() {
			if fileExists(d) {
				kept = append(kept, tildePath(d))
			}
		}
		if len(kept) > 0 {
			fmt.Fprintf(stdout, "Kept %s; they work again after reinstalling Agentbox, and `agentbox uninstall --workspaces` then removes them.\n", strings.Join(kept, ", "))
		}
	} else {
		if !deleteHome && homesVolume {
			fmt.Fprintf(stdout, "Kept HOME volume %s; delete it later with `docker volume rm %s`.\n", homes.VolumeName, homes.VolumeName)
		}
		if !deleteLegacy && len(legacy) > 0 {
			fmt.Fprintf(stdout, "Kept old shared HOME volumes %s; delete them later with `docker volume rm %s`.\n", strings.Join(legacy, ", "), strings.Join(legacy, " "))
		}
		if !removeImages && len(images) > 0 {
			var refs []string
			for _, img := range images {
				if len(img.Refs) == 0 {
					refs = append(refs, container.ShortImageID(img.ID))
				}
				refs = append(refs, img.Refs...)
			}
			fmt.Fprintf(stdout, "Kept %d images; delete them later with `docker image rm --no-prune %s`.\n", len(images), strings.Join(refs, " "))
		}
	}
	if !deleteConfig && fileExists(paths.ConfigDir()) {
		fmt.Fprintf(stdout, "Kept %s; delete it later with `rm -rf %s`.\n", tildePath(paths.ConfigDir()), tildePath(paths.ConfigDir()))
	}
	printRCLines(stdout)
	if failed > 0 {
		fmt.Fprintf(stderr, "Agentbox: uninstall finished with %d errors\n", failed)
		return 1
	}
	return 0
}

// stageIf is the stage's action lines when its flag selects it.
func stageIf(selected bool, st uninstallStage) []string {
	if !selected {
		return nil
	}
	return st.lines()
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
