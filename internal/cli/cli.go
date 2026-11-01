// Package cli implements the `agentbox` management subcommands.
// See docs/design/04-host-state-and-logging.md §3.
package cli

import (
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"text/tabwriter"

	"github.com/KeithCoreDumped/agentbox/internal/config"
	"github.com/KeithCoreDumped/agentbox/internal/confighint"
	"github.com/KeithCoreDumped/agentbox/internal/container"
	"github.com/KeithCoreDumped/agentbox/internal/envstate"
	"github.com/KeithCoreDumped/agentbox/internal/grants"
	"github.com/KeithCoreDumped/agentbox/internal/homes"
	"github.com/KeithCoreDumped/agentbox/internal/logging"
	"github.com/KeithCoreDumped/agentbox/internal/paths"
	"github.com/KeithCoreDumped/agentbox/internal/platform"
	"github.com/KeithCoreDumped/agentbox/internal/session"
	"github.com/KeithCoreDumped/agentbox/internal/tools"
	"github.com/KeithCoreDumped/agentbox/internal/workspace"
)

// version is overridden via -ldflags "-X .../cli.version=...".
var version = "dev"

var refreshExecRuntime = container.RefreshRuntime

const usage = `agentbox — workspace-aware CLI-to-container runtime for coding agents

Usage:
  agentbox manage [PATH]      mark PATH (default: cwd) as a managed workspace
  agentbox unmanage [PATH]    remove managed state (containers kept)
  agentbox list               list managed workspaces and containers
  agentbox status [PATH] [--details]  show usability, changes and next steps
  agentbox start [PATH]       create or start the workspace container
  agentbox stop [PATH]        stop the workspace container
  agentbox rm [PATH]          remove the active container (no stale generations)
  agentbox upgrade [PATH|--all] [--rebuild] [--allow-shadow] [--overwrite-components]
                              apply non-destructive maintenance
  agentbox reset [PATH] [--allow-shadow]
                              create a fresh generation, retaining the previous one
  agentbox rollback --generation N [PATH]
                              switch back to a retained generation
  agentbox prune [PATH|--all] [--keep N | --generation N]
                              explicitly delete retained generations and snapshots
  agentbox exec [PATH] -- CMD run a command inside the workspace container
  agentbox image pull  pull the managed image and environment manifest
  agentbox setup              link shims to this binary and write the config template
  agentbox config path|show|edit|check|apply
                              global configuration
  agentbox grant path|show|edit|check|apply [PATH|--all]
                              workspace grant
  agentbox logs [--last|-f|--proxy|ID]
                              show execution logs, or proxy logs with --proxy
  agentbox proxy status|stop  shared network proxy
  agentbox doctor             check environment health
  agentbox home ...           workspace CLI HOME volume (list, export, backup)
  agentbox version            print version
  agentbox help               show this help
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
	case "rollback":
		return cmdRollback(args[1:], stdout, stderr)
	case "prune":
		return cmdPrune(args[1:], stdout, stderr)
	case "start":
		return cmdStart(args[1:], stdout, stderr)
	case "stop":
		return cmdStop(args[1:], stdout, stderr)
	case "rm":
		return cmdRm(args[1:], stdout, stderr)
	case "reset":
		return cmdReset(args[1:], stdout, stderr)
	case "exec":
		return cmdExec(args[1:], stdout, stderr)
	case "image":
		return cmdImage(args[1:], stdout, stderr)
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
	case "home":
		return cmdHome(args[1:], stdout, stderr)
	// Hidden internal entrypoints spawned detached by the container
	// provisioning path (design 03 §4); never user-facing.
	case "__reaper-spawn", "__reaper":
		if len(args) != 2 {
			return 2
		}
		if args[0] == "__reaper-spawn" {
			return container.ReaperSpawn(args[1])
		}
		return container.RunReaper(args[1])
	default:
		fmt.Fprintf(stderr, "Agentbox: unknown command %q\n\n%s", args[0], usage)
		return 2
	}
}

// configFailure reports a configuration error (exit 95) and names the check
// command for the file at fault: grant check or config check.
func configFailure(err error, root string, stderr io.Writer) int {
	id := session.NewExecID()
	cat := "config"
	_ = logging.Append(logging.Event{Event: "reject", CLI: "agentbox", Mode: "managed", Reason: "management-command", Workspace: root, ExecID: id, Error: err.Error(), ErrorCategory: &cat})
	fmt.Fprintf(stderr, "Agentbox: config error: %v\nhint: run `%s`\ndetails: agentbox logs %s\n", err, confighint.Command(err), id)
	return 95
}

// cmdManage implements `agentbox manage [PATH]` (design 02 §2, 04 §2):
// canonicalize, reject unshareable paths on macOS, record the workspace
// in the registry. Container creation is deferred to the first managed
// invocation or `agentbox start`.
func cmdManage(args []string, stdout, stderr io.Writer) int {
	if len(args) > 1 {
		fmt.Fprintf(stderr, "Agentbox: manage takes at most one PATH argument\n")
		return 2
	}
	target := "."
	if len(args) == 1 {
		target = args[0]
	}

	canonical, err := workspace.Canonicalize(target)
	if err != nil {
		fmt.Fprintf(stderr, "Agentbox: cannot resolve %q: %v\n", target, err)
		return 1
	}
	if fi, err := os.Stat(canonical); err != nil || !fi.IsDir() {
		fmt.Fprintf(stderr, "Agentbox: %s is not a directory\n", canonical)
		return 1
	}
	_, home, err := platform.HostUser()
	if err != nil {
		fmt.Fprintf(stderr, "Agentbox: %v\n", err)
		return 1
	}
	if workspace.Covers(canonical, home) {
		fmt.Fprintf(stderr, "Agentbox: workspace %s covers host HOME %s\n", canonical, home)
		return 1
	}
	if homes.CoversCLIState(canonical, home) {
		fmt.Fprintf(stderr, "Agentbox: workspace %s covers CLI state under %s\n", canonical, home)
		return 1
	}
	if dirs := platform.DockerShareableDirs(); len(dirs) > 0 && !underAny(canonical, dirs) {
		fmt.Fprintf(stderr, "Agentbox: %s is outside Docker-shareable directories (%s)\n",
			canonical, strings.Join(dirs, ", "))
		return 1
	}

	if st, err := envstate.Load(workspace.ID(canonical, workspace.DefaultProfile)); err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	} else if st != nil {
		if err := container.CheckWritable(workspace.ID(canonical, workspace.DefaultProfile)); err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
	}
	created, err := workspace.Manage(canonical, workspace.DefaultProfile)
	if err != nil {
		fmt.Fprintf(stderr, "Agentbox: cannot update workspace state: %v\n", err)
		return 1
	}
	if abs, err := workspace.AbsClean(target); err == nil && abs != canonical {
		fmt.Fprintf(stderr, "Agentbox: using canonical path %s\n", canonical)
	}
	if !created {
		fmt.Fprintf(stdout, "%s is already managed\n", canonical)
		return 0
	}
	fmt.Fprintf(stdout, "managed %s\n", canonical)
	grantPath, made, err := grants.Init(canonical, workspace.DefaultProfile)
	if err != nil {
		fmt.Fprintf(stderr, "Agentbox: cannot create grant template: %v\n", err)
		return 1
	}
	if made {
		fmt.Fprintf(stdout, "grant template: %s\n", grantPath)
	} else {
		summary := grants.Summary(grantPath, canonical)
		fmt.Fprintf(stderr, "agentbox: existing grant file: %s (modified %s)\n", grantPath, summary.Modified.Format("2006-01-02 15:04:05"))
		if summary.Err != nil {
			fmt.Fprintf(stderr, "agentbox: grant error: %v\n", summary.Err)
		} else {
			fmt.Fprintf(stdout, "grant: %d mounts, %d devices, GPU %s, digest %s\n", len(summary.Grant.Mounts), len(summary.Grant.Devices), container.ExpectedGPU(summary.Grant.GPU), summary.Digest)
			if c, err := container.Find(workspace.ID(canonical, workspace.DefaultProfile)); err == nil && c != nil && c.GrantsDigest() != summary.Digest {
				fmt.Fprintln(stdout, "stale-grant: run `agentbox upgrade` to apply the grant")
			}
		}
	}
	return 0
}

// cmdUnmanage implements `agentbox unmanage [PATH]` (design 04 §2): the
// registry entry is removed; the container is kept and shows as
// `unmanaged` in `agentbox list`.
func cmdUnmanage(args []string, stdout, stderr io.Writer) int {
	if len(args) > 1 {
		fmt.Fprintf(stderr, "Agentbox: unmanage takes at most one PATH argument\n")
		return 2
	}
	target := "."
	if len(args) == 1 {
		target = args[0]
	}

	key, err := workspace.Canonicalize(target)
	if err != nil {
		// The directory may have been moved or deleted after manage;
		// fall back to the lexical path so the stale entry can still be
		// removed.
		abs, aerr := workspace.AbsClean(target)
		if aerr != nil {
			fmt.Fprintf(stderr, "Agentbox: cannot resolve %q: %v\n", target, err)
			return 1
		}
		key = abs
	}

	st, err := envstate.Load(workspace.ID(key, workspace.DefaultProfile))
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	} else if st != nil {
		if err := container.CheckWritable(workspace.ID(key, workspace.DefaultProfile)); err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
	}
	removed, err := workspace.Unmanage(key)
	if err != nil {
		fmt.Fprintf(stderr, "Agentbox: cannot update workspace state: %v\n", err)
		return 1
	}
	if !removed {
		fmt.Fprintf(stderr, "Agentbox: %s is not managed\n", key)
		return 1
	}
	fmt.Fprintf(stdout, "unmanaged %s\n", key)
	if st != nil {
		// unmanage only edits the registry; containers and environment
		// state stay until `agentbox rm`, which needs a managed path.
		fmt.Fprintf(stderr, "agentbox: containers and environment state are kept; to remove them, run `agentbox manage %s` and then `agentbox rm %s`\n", key, key)
	}
	fmt.Fprintf(stderr, "agentbox: %s\n", homes.PruneWarning)
	return 0
}

// cmdList implements `agentbox list`: one row per managed workspace plus
// leftover agentbox containers whose workspace was unmanaged (design
// 04 §2) or whose path no longer exists (design 02 §11). A container
// whose image label no longer matches the configured image is marked
// `stale` — after `agentbox image pull` it must be removed so the next
// call recreates it (design 02 §5).
func cmdList(args []string, stdout, stderr io.Writer) int {
	if len(args) > 0 {
		fmt.Fprintf(stderr, "Agentbox: list takes no arguments\n")
		return 2
	}
	cfg, cfgErr := config.Load()
	if cfgErr != nil {
		fmt.Fprintf(stderr, "Agentbox: config error: %v\n", cfgErr)
		cfg = config.Default()
	}
	entries, err := workspace.Entries()
	if err != nil {
		fmt.Fprintf(stderr, "Agentbox: cannot read workspace state: %v\n", err)
		return 1
	}
	infos, err := container.List()
	if err != nil {
		// Docker may be absent; the registry is still worth printing.
		fmt.Fprintf(stderr, "Agentbox: cannot list containers: %v\n", err)
	}
	byID := map[string][]container.Info{}
	for _, info := range infos {
		byID[info.WorkspaceID()] = append(byID[info.WorkspaceID()], info)
	}
	// Resolve the tag's current local digest so same-tag repulls (e.g.
	// `:dev` updated by `agentbox image pull`) still mark older
	// containers stale; "" when docker/the image is unavailable, in
	// which case only the tag comparison applies.
	currentDigest := container.ImageDigest(cfg.Image.Ref())
	homeEntries, _ := container.ListHomeEntries(cfg.Image.Ref())
	homeByID := map[string]homes.Entry{}
	registryProfiles := map[string]string{}
	referencedHomes := map[string]bool{}
	for root, entry := range entries {
		registryProfiles[root] = entry.Profile
	}
	for _, c := range infos {
		if c.HomeID() != "" {
			referencedHomes[c.HomeID()] = true
		}
	}
	for _, entry := range homeEntries {
		homeByID[entry.ID] = entry
	}
	homeNote := func(id string) string {
		entry, ok := homeByID[id]
		if !ok {
			return ""
		}
		if entry.Error != "" || !entry.Home {
			return homes.NoteError
		}
		switch homes.ClassifyEntry(entry, registryProfiles, referencedHomes[id], pathExists) {
		case homes.OrphanUnmanaged, homes.OrphanPathGone:
			return homes.NoteOrphan
		case homes.OrphanNoContainer:
			return "home-retained"
		}
		return ""
	}

	roots := make([]string, 0, len(entries))
	for root := range entries {
		roots = append(roots, root)
	}
	sort.Strings(roots)

	tw := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "WORKSPACE\tPROFILE\tCONTAINER\tSTATE\tNOTE")
	for _, root := range roots {
		e := entries[root]
		id := workspace.ID(root, e.Profile)
		group := byID[id]
		delete(byID, id)
		st, _ := envstate.Load(id)
		sort.Slice(group, func(i, j int) bool { return group[i].Generation() < group[j].Generation() })
		if len(group) == 0 {
			notes := grantFileNotes(root, e.Profile)
			if note := homeNote(id); note != "" {
				notes = append(notes, note)
			}
			notes = append(notes, pathNote(root))
			fmt.Fprintf(tw, "%s\t%s\t-\t-\t%s\n", root, e.Profile, joinNotes(notes))
			continue
		}
		for _, c := range group {
			var notes []string
			if st != nil && st.ContainerID != "" && c.SameID(st.ContainerID) && c.Generation() == st.ActiveGeneration {
				notes = append(notes, "active")
			} else if !c.OldFormat() {
				notes = append(notes, "stale")
			}
			if c.OldFormat() {
				notes = append(notes, "old-format")
			}
			if cfgErr == nil {
				notes = append(notes, staleNote(c, cfg, currentDigest)...)
			}
			notes = append(notes, grantNotes(c)...)
			notes = append(notes, container.HomeNotes(c)...)
			notes = append(notes, container.HostnameNotes(c)...)
			if note := homeNote(id); note != "" {
				notes = append(notes, note)
			}
			notes = append(notes, pathNote(root))
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", root, e.Profile, c.Name, c.State, joinNotes(notes))
		}
	}

	leftover := make([]container.Info, 0, len(byID))
	for _, group := range byID {
		leftover = append(leftover, group...)
	}
	sort.Slice(leftover, func(i, j int) bool { return leftover[i].Name < leftover[j].Name })
	for _, c := range leftover {
		notes := []string{"unmanaged"}
		if c.OldFormat() {
			notes = append(notes, "old-format")
		} else {
			notes = append(notes, "stale")
		}
		if cfgErr == nil {
			notes = append(notes, staleNote(c, cfg, currentDigest)...)
		}
		notes = append(notes, grantNotes(c)...)
		notes = append(notes, container.HomeNotes(c)...)
		notes = append(notes, container.HostnameNotes(c)...)
		if note := homeNote(c.WorkspaceID()); note != "" {
			notes = append(notes, note)
		}
		notes = append(notes, pathNote(c.Workspace()))
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", c.Workspace(), c.Profile(), c.Name, c.State, joinNotes(notes))
	}
	for _, entry := range homeEntries {
		if entry.Error == "" {
			managedProfile, managed := registryProfiles[entry.Identity.Workspace]
			if (managed && workspace.ID(entry.Identity.Workspace, managedProfile) == entry.ID) || referencedHomes[entry.ID] {
				continue
			}
		}
		if note := homeNote(entry.ID); note != "" {
			location := entry.Identity.Workspace
			if location == "" {
				location = "homes/" + entry.ID
			}
			fmt.Fprintf(tw, "%s\t%s\t-\tretained\t%s\n", location, entry.Identity.Profile, note)
		}
	}
	tw.Flush()
	return 0
}

// staleNote reports "stale" when the container's recorded image no
// longer matches the configured image (design 02 §5). The tag label is
// compared with cfg.Image.Ref(); the digest label is compared with the
// configured digest, or — when unset — with the digest the tag resolves
// to locally right now, so repulling the same tag still stales older
// containers.
func staleNote(c container.Info, cfg config.Config, currentDigest string) []string {
	applied := container.AppliedVersion(c.WorkspaceID(), c)
	latest := container.LatestVersion(cfg.Image.Ref())
	notes := container.UpgradeNotes(applied, latest)
	want := cfg.Image.Digest
	if want == "" {
		want = currentDigest
	}
	if container.ImageStale(c, cfg.Image.Ref(), want) {
		notes = append(notes, "stale")
	}
	return append(notes, container.ProxyNotes(c)...)
}

// grantNotes compares the container's recorded grant digest with the
// current file (design 02 §15.4). A missing label is the empty digest.
// "stale-grant" stays distinct from the image "stale" so the user knows
// `agentbox upgrade` (not `image update`) is the fix.
func grantNotes(c container.Info) []string {
	return container.GrantNotes(c)
}

// grantFileNotes reports a grant-file error when no container exists yet.
func grantFileNotes(root, profile string) []string {
	if _, err := grants.Load(root, profile); err != nil {
		return []string{"grant-error"}
	}
	return nil
}

// joinNotes renders the NOTE column: non-empty notes comma-joined.
func joinNotes(notes []string) string {
	out := ""
	seen := map[string]bool{}
	for _, n := range notes {
		if n == "" || seen[n] {
			continue
		}
		seen[n] = true
		if out != "" {
			out += ","
		}
		out += n
	}
	return out
}

// pathNote returns "orphan" when the workspace path no longer exists on
// disk (design 02 §11), "" otherwise.
func pathNote(path string) string {
	if path == "" {
		return ""
	}
	if _, err := os.Stat(path); err != nil {
		return "orphan"
	}
	return ""
}

// cmdInspect implements `agentbox status --details [PATH]`: workspace identity
// and registry data plus the live container state discovered via labels
// (design 02 §§3–4, 04 §3).
func cmdInspect(args []string, stdout, stderr io.Writer) int {
	root, canonical, entry, err := resolveManaged(args)
	if err != nil {
		fmt.Fprintf(stderr, "Agentbox: %v\n", err)
		return 1
	}
	cfg, cfgErr := config.Load()
	if cfgErr != nil {
		fmt.Fprintf(stderr, "Agentbox: config error: %v\n", cfgErr)
		cfg = config.Default()
	}
	id := workspace.ID(root, entry.Profile)
	name := workspace.ContainerName(root, entry.Profile)

	tw := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintf(tw, "workspace:\t%s\n", root)
	if canonical != root {
		fmt.Fprintf(tw, "requested path:\t%s\n", canonical)
	}
	fmt.Fprintf(tw, "profile:\t%s\n", entry.Profile)
	fmt.Fprintf(tw, "managed at:\t%s\n", entry.ManagedAt)
	fmt.Fprintf(tw, "workspace id:\t%s\n", id)
	displayName := name
	if st, err := envstate.Load(id); err == nil && st != nil && st.ActiveGeneration > 0 {
		fmt.Fprintf(tw, "environment:\t%s\n", st.Version())
		fmt.Fprintf(tw, "active generation:\t%d\n", st.ActiveGeneration)
		if g, ok := st.Active(); ok && g.Name != "" {
			displayName = g.Name
		}
	}
	fmt.Fprintf(tw, "container name:\t%s\n", displayName)
	fmt.Fprintf(tw, "run dir:\t%s\n", paths.RunDir(displayName))
	fmt.Fprintf(tw, "configured image:\t%s\n", cfg.Image.Ref())
	if cfgErr != nil {
		fmt.Fprintf(tw, "config error:\t%v\n", cfgErr)
	}

	grantPath := grants.FilePath(root, entry.Profile)
	fmt.Fprintf(tw, "grant file:\t%s\n", grantPath)
	if _, err := os.Stat(grantPath); err == nil {
		fmt.Fprintf(tw, "grant present:\tyes\n")
	} else {
		fmt.Fprintf(tw, "grant present:\tno\n")
	}
	current, _ := container.Find(id)
	g, gerr := grants.LoadWithConda(root, entry.Profile, container.RecordedCondaPrefix(current))
	if gerr != nil {
		fmt.Fprintf(tw, "current digest:\terror: %v\n", gerr)
	} else {
		fmt.Fprintf(tw, "current digest:\t%s\n", grants.Digest(g))
		fmt.Fprintf(tw, "expected shared memory:\t%s\n", container.ExpectedSharedMemory(g))
		fmt.Fprintf(tw, "expected GPU:\t%s\n", container.ExpectedGPU(g.GPU))
	}
	if perm, src, err := grants.LoadPermission(root, entry.Profile); err != nil {
		fmt.Fprintf(tw, "approval default:\terror: %v\n", err)
	} else if src == grants.PermissionSourceDefault {
		fmt.Fprintf(tw, "approval default:\t%s (default; permission not set in grant file)\n", perm)
	} else {
		fmt.Fprintf(tw, "approval default:\t%s (permission = %q in grant file)\n", perm, perm)
	}

	c, err := container.Find(id)
	if c != nil && err == nil {
		fmt.Fprintf(tw, "shared memory:\t%s\n", c.SharedMemory())
		for _, warning := range c.SharedMemoryMountWarnings(g) {
			fmt.Fprintf(tw, "warning:\t%s\n", warning)
		}
		fmt.Fprintf(tw, "current GPU request:\t%s\n", c.GPUState())
		fmt.Fprintf(tw, "GPU driver:\t%s\n", container.GPUDriverState(*c))
		if gerr == nil {
			for _, line := range container.CUDAStateOf(*c, g).Lines() {
				fmt.Fprintf(tw, "%s:\t%s\n", line[0], line[1])
			}
		}
	} else {
		fmt.Fprintln(tw, "current GPU request:\tunknown")
	}
	switch {
	case err != nil:
		fmt.Fprintf(tw, "container:\tunknown (docker error: %v)\n", err)
		fmt.Fprintf(tw, "home layout:\t%s\n", homes.LayoutVersion)
		fmt.Fprintf(tw, "home volume:\t%s\n", homes.VolumeName)
		fmt.Fprintf(tw, "home subpath:\t%s\n", homes.HomeRel(id))
		fmt.Fprintf(tw, "home backup:\t%s\n", homes.PruneWarning)
	case c == nil:
		fmt.Fprintf(tw, "container:\tnot created\n")
		fmt.Fprintf(tw, "home layout:\t%s\n", homes.LayoutVersion)
		fmt.Fprintf(tw, "home volume:\t%s\n", homes.VolumeName)
		fmt.Fprintf(tw, "home subpath:\t%s\n", homes.HomeRel(id))
		fmt.Fprintf(tw, "home backup:\t%s\n", homes.PruneWarning)
	default:
		fmt.Fprintf(tw, "container id:\t%s\n", c.ID)
		fmt.Fprintf(tw, "container state:\t%s\n", c.State)
		fmt.Fprintf(tw, "hostname:\t%s\n", c.Hostname)
		fmt.Fprintf(tw, "container image:\t%s\n", c.Image)
		if digest := c.Labels[container.LabelImageDigest]; digest != "" {
			fmt.Fprintf(tw, "image digest:\t%s\n", digest)
		}
		fmt.Fprintf(tw, "effective digest:\t%s\n", c.GrantsDigest())
		stale := container.HomeNotes(*c)
		stale = append(stale, container.HostnameNotes(*c)...)
		if notes := joinNotes(append(stale, pathNote(root))); notes != "" {
			fmt.Fprintf(tw, "notes:\t%s\n", notes)
		}
		layout := c.HomeLayout()
		if layout == "" {
			layout = "legacy-shared-home (" + homes.LegacyVolumeName(entry.Profile) + ")"
		}
		fmt.Fprintf(tw, "home layout:\t%s\n", layout)
		if c.HomeVolume() != "" {
			fmt.Fprintf(tw, "home volume:\t%s\n", c.HomeVolume())
		} else {
			fmt.Fprintf(tw, "home volume:\t%s\n", homes.LegacyVolumeName(entry.Profile))
		}
		if c.HomeID() != "" {
			fmt.Fprintf(tw, "home id:\t%s\n", c.HomeID())
		}
		if c.HomeLayout() == homes.LayoutVersion {
			fmt.Fprintf(tw, "home subpath:\t%s\n", homes.HomeRel(id))
		}
		fmt.Fprintf(tw, "home backup:\t%s\n", homes.PruneWarning)
	}
	tw.Flush()
	return 0
}

// resolveManaged maps a PATH argument (default ".") to its canonical
// target path, managed workspace root, and registry entry via
// longest-prefix match — the same rule routing applies to the session
// cwd (design 01 §6). Keeping target separate from root matters for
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

// cmdStart implements `agentbox start [PATH]`: provision (create or
// start) the workspace container now, so the first session does not pay
// the create cost.
func cmdStart(args []string, stdout, stderr io.Writer) int {
	root, _, entry, err := resolveManaged(args)
	if err != nil {
		fmt.Fprintf(stderr, "Agentbox: %v\n", err)
		return 1
	}
	cfg, cfgErr := config.Load()
	if cfgErr != nil {
		return configFailure(cfgErr, root, stderr)
	}
	c, created, err := container.StartWorkspace(root, entry.Profile, cfg.Image.Ref(), stderr)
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
		fmt.Fprintf(stderr, "Agentbox: failed to start container: %v\n", err)
		return 1
	}
	if c == nil {
		fmt.Fprintf(stderr, "Agentbox: failed to start container\n")
		return 1
	}
	if created {
		fmt.Fprintf(stdout, "created and started %s\n", c.Name)
	} else {
		fmt.Fprintf(stdout, "%s running\n", c.Name)
	}
	return 0
}

// cmdStop implements `agentbox stop [PATH]` (design 02 §11).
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

// cmdRm implements `agentbox rm [PATH]`: force-remove the container and
// drop its host-side run directory (design 02 §11, 04 §1).
func cmdRm(args []string, stdout, stderr io.Writer) int {
	root, _, entry, err := resolveManaged(args)
	if err != nil {
		fmt.Fprintf(stderr, "Agentbox: %v\n", err)
		return 1
	}
	c, err := container.Find(workspace.ID(root, entry.Profile))
	if errors.Is(err, container.ErrActiveMissing) {
		// The container was removed outside Agentbox; RemoveActive
		// clears the leftover state.
		if err := container.RemoveActive(root, entry.Profile, stderr); err != nil {
			fmt.Fprintf(stderr, "Agentbox: failed to clear state for %s: %v\n", root, err)
			return 1
		}
		fmt.Fprintf(stdout, "cleared state for %s\n", root)
		return 0
	}
	if err != nil {
		fmt.Fprintf(stderr, "Agentbox: %v\n", err)
		return 1
	}
	if c == nil {
		fmt.Fprintf(stderr, "Agentbox: no container for %s\n", root)
		return 1
	}
	if err := container.RemoveActive(root, entry.Profile, stderr); err != nil {
		fmt.Fprintf(stderr, "Agentbox: failed to remove %s: %v\n", c.Name, err)
		return 1
	}
	fmt.Fprintf(stdout, "removed %s\n", c.Name)
	return 0
}

// cmdExec implements `agentbox exec [PATH] -- CMD [ARGS...]`: provision
// the workspace container, then run CMD inside it with the session env
// whitelist (design 03 §§1–2). Provisioning failures exit 92 so they are
// distinguishable from the command's own exit codes (design 03 §3).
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
	id := workspace.ID(root, entry.Profile)
	unlock, err := container.LockSession(id)
	if err != nil {
		fmt.Fprintf(stderr, "Agentbox: %v\n", err)
		return 92
	}
	defer unlock()
	execID := session.NewExecID()
	var release func()
	c, _, err := container.EnsureHeldRegister(root, entry.Profile, cfg.Image.Ref(), stderr, func(c *container.Info) error {
		var err error
		release, err = session.LockExec(c.Name, execID)
		return err
	})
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
		fmt.Fprintf(stderr,
			"Agentbox: failed to start managed workspace container\nworkspace: %s\ncontainer: %s\ncause: %v\nhint: run `agentbox doctor`\n",
			root, workspace.ContainerName(root, entry.Profile), err)
		return 92
	}
	// Running containers still need current host tools and Python broker settings.
	// Match managed CLI invocations before launching the requested command.
	entries, report, err := refreshExecRuntime(*c)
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
	for _, name := range tools.Names {
		if entry := entries[name]; entry.Warning != "" {
			fmt.Fprintf(stderr, "agentbox: %s (using %s %s)\n", entry.Warning, name, entry.Version)
		}
	}
	gw, e := session.PrepareGateway(*c, execID, "exec", os.Environ(), cfg.Session.EnvPassthrough, nil)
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
	code, err := session.ExecHeld(*c, execID, execCwd, args[sep+1:], gw.Filter(os.Environ()), cfg.Session.EnvPassthrough, gw.Env)
	if err != nil {
		fmt.Fprintf(stderr, "Agentbox: %v\n", err)
		return 92
	}
	return code
}

// cmdImage implements `agentbox image pull` (design 02 §5). pull
// pre-warms the managed image so the first session cannot hit AionCore's
// startup timeout. update repulls the tag; digest comparisons mark
// existing containers stale without recreating them automatically.
func cmdImage(args []string, stdout, stderr io.Writer) int {
	if len(args) != 1 {
		fmt.Fprintf(stderr, "Agentbox: usage: agentbox image pull\n")
		return 2
	}
	cfg, err := config.Load()
	if err != nil {
		return configFailure(err, "", stderr)
	}
	switch args[0] {
	case "pull":
		if err := container.PullImage(cfg.Image.Ref(), stdout); err != nil {
			fmt.Fprintf(stderr, "Agentbox: image pull failed: %v\n", err)
			return 1
		}
		if err := container.PullRelease(cfg.Image.Ref(), stdout); err != nil {
			fmt.Fprintf(stderr, "Agentbox: environment manifest: %v\n", err)
			return 1
		}
		if cfg.Proxy != nil {
			if err := container.PullImage(cfg.Proxy.Ref(), stdout); err != nil {
				fmt.Fprintln(stderr, "Agentbox: proxy image pull failed")
				return 1
			}
		}
		return 0
	default:
		fmt.Fprintf(stderr, "Agentbox: unknown image command %q\n", args[0])
		return 90
	}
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
