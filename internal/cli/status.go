package cli

import (
	"fmt"
	"io"
	"os"
	"sort"
	"strconv"
	"strings"
	"text/tabwriter"

	"github.com/KeithCoreDumped/agentbox/internal/config"
	"github.com/KeithCoreDumped/agentbox/internal/container"
	"github.com/KeithCoreDumped/agentbox/internal/envstate"
	"github.com/KeithCoreDumped/agentbox/internal/grants"
	"github.com/KeithCoreDumped/agentbox/internal/homes"
	"github.com/KeithCoreDumped/agentbox/internal/workspace"
)

func cmdStatus(args []string, stdout, stderr io.Writer) int {
	details := false
	var pathArgs []string
	for _, a := range args {
		if a == "--details" {
			details = true
		} else if strings.HasPrefix(a, "--") {
			fmt.Fprintf(stderr, "Agentbox: unknown option %s\n", a)
			return 2
		} else {
			pathArgs = append(pathArgs, a)
		}
	}
	root, _, entry, err := resolveManaged(pathArgs)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	cfg, err := config.Load()
	if err != nil {
		return configFailure(err, root, stderr)
	}
	a := container.Evaluate(root, entry.Profile, cfg.Image.Ref())
	// Evaluate reads only local metadata; comparing the recorded host Python
	// directory runs host uv, so status adds it here.
	if a.Container != nil {
		for _, f := range container.UVPythonFindings(*a.Container) {
			a.Findings = append(a.Findings, f)
			a.Blocked = a.Blocked || f.Blocked
		}
	}
	if a.Container != nil && a.Container.Running() {
		warnings, err := container.ImageFileWarnings(*a.Container)
		if err != nil {
			a.Findings = append(a.Findings, container.Finding{Message: "image file check: " + err.Error()})
		}
		for _, warning := range warnings {
			a.Findings = append(a.Findings, container.Finding{Message: warning})
		}
	}
	id := workspace.ID(root, entry.Profile)
	fmt.Fprintf(stdout, "Workspace: %s (id %s)\n", root, shortID(id))
	if a.Unknown != "" {
		fmt.Fprintf(stdout, "Environment: unknown (%s)\n", a.Unknown)
	} else {
		fmt.Fprintf(stdout, "Environment: %s -> %s\n", a.Applied, a.Target)
	}
	if a.Container != nil {
		fmt.Fprintf(stdout, "Container: %s (%s)\n", a.Container.Name, containerState(a.Container))
	} else if a.Unknown == "" {
		fmt.Fprintf(stdout, "Container: %s\n", stateNotCreated)
	}
	if a.Blocked {
		fmt.Fprintln(stdout, "Status: blocked")
	} else {
		fmt.Fprintln(stdout, "Status: usable")
	}
	for _, f := range a.Findings {
		fmt.Fprintln(stdout, "  "+strings.ReplaceAll(f.Message, "\n", "\n  "))
	}
	if details {
		if a.Container != nil {
			p, _ := container.AppliedProtocol(*a.Container)
			fmt.Fprintf(stdout, "Helper protocol: %d\n", p)
		}
		labels, _ := container.ImageLabels(cfg.Image.Ref())
		fmt.Fprintf(stdout, "CLI commit: %s\nImage commit: %s\n", shortCommit(version), shortCommit(labels[container.LabelCommit]))
		if a.State != nil {
			fmt.Fprintf(stdout, "State schema: %d\n", a.State.SchemaVersion)
			if g, ok := a.State.Active(); ok {
				saved := "none (created from the base image)"
				if g.SnapshotImageID != "" && a.Container != nil {
					saved = container.SnapshotTag(a.Container.WorkspaceID())
				} else if g.SnapshotImageID != "" {
					saved = container.SnapshotTag(id)
				}
				if g.SnapshotImageID != "" {
					base := a.State.BaseImageDigest
					if base == "" {
						base = a.State.BaseImage
					}
					if n, size, err := container.SnapshotLayers(g.SnapshotImageID, base); err == nil {
						layers := "layers"
						if n == 1 {
							layers = "layer"
						}
						saved += fmt.Sprintf(" (base + %d %s, %s)", n, layers, container.TransferSize(size))
					}
				}
				fmt.Fprintf(stdout, "Saved changes: %s\n", saved)
			}
			// Old containers exist only in state written by an earlier
			// Agentbox version; `agentbox upgrade` removes them.
			var nums []int
			for k := range a.State.Generations {
				n, _ := strconv.Atoi(k)
				nums = append(nums, n)
			}
			sort.Ints(nums)
			for _, n := range nums {
				if n == a.State.ActiveGeneration {
					continue
				}
				g, _ := a.State.Generation(n)
				fmt.Fprintf(stdout, "Old container: %s, e%d-r%d\n", g.Name, g.CompatEpoch, g.Revision)
			}
		}
		if a.Container != nil {
			for _, m := range a.Container.LiveMounts() {
				fmt.Fprintf(stdout, "Mount: %s -> %s (%s, %s)\n", m.Source, m.Destination, m.Type, m.Mode)
			}
		}
		cmdInspect(pathArgs, stdout, stderr)
	}
	if a.Blocked {
		return 1
	}
	return 0
}

// containerImage reports the tag of the image used to create a container.
// It displays an Agentbox snapshot by its snapshot tag and shortens
// any other bare image ID.
func containerImage(c container.Info) string {
	if c.SnapshotImage() != "" && c.Image == c.SnapshotImage() {
		return container.SnapshotTag(c.WorkspaceID())
	}
	if strings.HasPrefix(c.Image, "sha256:") {
		return shortID(c.Image)
	}
	return c.Image
}

// cmdInspect is the detail table of `agentbox status --details`:
// workspace identity, registry data and the live container state
// discovered via labels (docs/design/workspace.md §§3–4 and
// docs/design/host-state-and-logging.md §3.2). The table uses 12-character
// IDs, omits the profile, and reports whether the grant was applied.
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
	fmt.Fprintf(tw, "id:\t%s\n", shortID(id))
	fmt.Fprintf(tw, "managed at:\t%s\n", entry.ManagedAt)
	displayName := name
	runDir := ""
	if st, err := envstate.Load(id); err == nil && st != nil && st.ActiveGeneration > 0 {
		fmt.Fprintf(tw, "environment:\t%s\n", st.Version())
		if g, ok := st.Active(); ok && g.Name != "" {
			displayName = g.Name
			runDir = g.RunDir
		}
	}
	c, err := container.Find(id)
	if err == nil && c != nil {
		displayName, runDir = c.Name, c.RunDir()
	}
	fmt.Fprintf(tw, "container name:\t%s\n", displayName)
	if runDir != "" {
		fmt.Fprintf(tw, "run dir:\t%s\n", runDir)
		state, ports := container.ProxyTunnelStatus(runDir)
		fmt.Fprintf(tw, "proxy tunnel:\t%s %v\n", state, ports)
	}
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
	g, gerr := grants.LoadWithConda(root, entry.Profile, container.RecordedCondaPrefix(c))
	if gerr != nil {
		fmt.Fprintf(tw, "grant error:\t%v\n", gerr)
	} else {
		fmt.Fprintf(tw, "expected shared memory:\t%s\n", container.ExpectedSharedMemory(g))
		fmt.Fprintf(tw, "expected GPU:\t%s\n", container.ExpectedGPU(g))
	}
	if perm, src, err := grants.LoadPermission(root, entry.Profile); err != nil {
		fmt.Fprintf(tw, "approval default:\terror: %v\n", err)
	} else if src == grants.PermissionSourceDefault {
		fmt.Fprintf(tw, "approval default:\t%s (default; permission not set in grant file)\n", perm)
	} else {
		fmt.Fprintf(tw, "approval default:\t%s (permission = %q in grant file)\n", perm, perm)
	}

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
		fmt.Fprintf(tw, "container:\tunknown (%s)\n", strings.ReplaceAll(err.Error(), "\n", " "))
		fmt.Fprintf(tw, "home volume:\t%s\n", homes.VolumeName)
		fmt.Fprintf(tw, "home subpath:\t%s\n", homes.HomeRel(id))
	case c == nil:
		fmt.Fprintf(tw, "container:\t%s\n", stateNotCreated)
		fmt.Fprintf(tw, "home volume:\t%s\n", homes.VolumeName)
		fmt.Fprintf(tw, "home subpath:\t%s\n", homes.HomeRel(id))
	default:
		fmt.Fprintf(tw, "container state:\t%s\n", containerState(c))
		fmt.Fprintf(tw, "hostname:\t%s\n", c.Hostname)
		fmt.Fprintf(tw, "container image:\t%s\n", containerImage(*c))
		if gerr == nil {
			fmt.Fprintf(tw, "grant applied:\t%s\n", yesNo(grants.Digest(g) == c.GrantsDigest()))
		}
		notes := container.HomeNotes(*c)
		notes = append(notes, container.HostnameNotes(*c)...)
		notes = append(notes, container.MACNotes(*c)...)
		if n := joinNotes(append(notes, pathNote(root))); n != "" {
			fmt.Fprintf(tw, "notes:\t%s\n", n)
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
		if c.HomeLayout() == homes.LayoutVersion {
			fmt.Fprintf(tw, "home subpath:\t%s\n", homes.HomeRel(id))
		}
	}
	tw.Flush()
	return 0
}
