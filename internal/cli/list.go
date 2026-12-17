package cli

import (
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"text/tabwriter"

	"github.com/KeithCoreDumped/agentbox/internal/config"
	"github.com/KeithCoreDumped/agentbox/internal/container"
	"github.com/KeithCoreDumped/agentbox/internal/envstate"
	"github.com/KeithCoreDumped/agentbox/internal/grants"
	"github.com/KeithCoreDumped/agentbox/internal/homes"
	"github.com/KeithCoreDumped/agentbox/internal/workspace"
)

// Workspace states shown by list and status.
const (
	stateNotCreated = "not created"
	stateStopped    = "stopped"
	stateRunning    = "running"
	stateHomeOnly   = "home only"
)

// listHomeEntries reads the HOME volume; tests replace it.
var listHomeEntries = container.ListHomeEntries

// activeOf picks the active container of a workspace from its labelled
// containers using the environment state. missing reports state that
// points at a container Docker no longer has.
func activeOf(st *envstate.File, group []container.Info) (active *container.Info, missing bool) {
	if st == nil || st.ContainerID == "" || st.ActiveGeneration == 0 {
		return nil, false
	}
	for i := range group {
		if group[i].SameID(st.ContainerID) {
			return &group[i], false
		}
	}
	return nil, true
}

func containerState(c *container.Info) string {
	switch {
	case c == nil:
		return stateNotCreated
	case c.State == "paused":
		return "paused"
	case c.Running():
		return stateRunning
	default:
		return stateStopped
	}
}

// cmdList implements `agentbox list`: one row per workspace, `WORKSPACE ID STATE ENV HOME NOTE`.
// Registered workspaces come first; containers and HOME directories
// left without a registration follow.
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
	dockerOK := err == nil
	if err != nil {
		// Docker may be absent; the registry is still worth printing.
		fmt.Fprintf(stderr, "Agentbox: cannot list containers: %v\n", err)
	}
	byID := map[string][]container.Info{}
	for _, info := range infos {
		byID[info.WorkspaceID()] = append(byID[info.WorkspaceID()], info)
	}
	currentDigest := ""
	if dockerOK {
		currentDigest = container.ImageDigest(cfg.Image.Ref())
	}
	homeByID := map[string]homes.Entry{}
	homesKnown := false
	if dockerOK {
		ents, err := listHomeEntries(cfg.Image.Ref())
		var absent *container.ImageAbsentError
		if errors.As(err, &absent) && len(infos) == 0 {
			// No workspace has a container yet: `agentbox pull`, the first
			// session or `agentbox exec` pulls the image, so upgrade is not
			// the step.
			fmt.Fprintf(stderr, "Agentbox: HOME sizes unknown: image %s is not present locally; run `agentbox pull`, or it is pulled when a container is created on the first claude/codex/grok or `agentbox exec` run\n", absent.Image)
		} else if err != nil {
			fmt.Fprintf(stderr, "Agentbox: cannot read HOME volume: %v\n", err)
		} else {
			homesKnown = true
			for _, e := range ents {
				homeByID[e.ID] = e
			}
		}
	}
	homeCol := func(id string) (string, []string) {
		if !homesKnown {
			return "?", nil
		}
		e, ok := homeByID[id]
		if !ok {
			return "-", nil
		}
		delete(homeByID, id)
		if e.Error != "" || !e.Home {
			return humanBytes(e.Bytes), []string{"HOME invalid"}
		}
		return humanBytes(e.Bytes), nil
	}

	roots := make([]string, 0, len(entries))
	for root := range entries {
		roots = append(roots, root)
	}
	sort.Strings(roots)

	tw := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "WORKSPACE\tID\tSTATE\tENV\tHOME\tNOTE")
	row := func(path, id, state, env, home string, notes []string) {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n", path, shortID(id), state, env, home, joinNotes(notes))
	}
	for _, root := range roots {
		e := entries[root]
		id := workspace.ID(root, e.Profile)
		group := byID[id]
		delete(byID, id)
		st, stErr := envstate.Load(id)
		var notes []string
		if stErr != nil {
			notes = append(notes, "state unreadable")
		}
		active, missing := activeOf(st, group)
		if !dockerOK {
			missing = false
		}
		state, env := containerState(active), "-"
		if active != nil {
			env = container.AppliedVersion(id, *active).String()
			notes = append(notes, containerNotes(*active, cfg, cfgErr, currentDigest)...)
		} else {
			notes = append(notes, grantFileNotes(root, e.Profile)...)
		}
		if missing {
			notes = append(notes, "container missing (agentbox reset)")
		}
		if st != nil && st.Operation != nil {
			// An unfinished operation is the one next step, as in status
			// and sessions: upgrade refuses it, and its command (reset
			// for a create) settles the half-made container itself.
			note := "unfinished " + container.OperationName(st.Operation)
			if cmd := container.OperationCommand(st.Operation); cmd != "" {
				note += " (agentbox " + cmd + ")"
			}
			notes = append(notes, note)
		} else if old := len(group) - btoi(active != nil); old > 0 {
			// Old containers and the generation-named layout come from an
			// earlier Agentbox version; `agentbox upgrade` migrates both.
			notes = append(notes, fmt.Sprintf("%d old containers (agentbox upgrade)", old))
		} else if active != nil && active.LegacyLayout() {
			notes = append(notes, "earlier layout (agentbox upgrade)")
		}
		home, hn := homeCol(id)
		notes = append(notes, hn...)
		notes = append(notes, pathNote(root))
		row(root, id, state, env, home, notes)
	}

	// Containers whose workspace is not registered (left by an older
	// version's unmanage, or a moved path).
	var orphanIDs []string
	for id := range byID {
		orphanIDs = append(orphanIDs, id)
	}
	sort.Strings(orphanIDs)
	for _, id := range orphanIDs {
		group := byID[id]
		sort.Slice(group, func(i, j int) bool { return group[i].Name < group[j].Name })
		st, _ := envstate.Load(id)
		active, _ := activeOf(st, group)
		c := active
		if c == nil {
			c = &group[0]
		}
		home, hn := homeCol(id)
		notes := []string{"not managed (agentbox unmanage --id " + shortID(id) + ")"}
		if len(group) > 1 {
			notes = append(notes, fmt.Sprintf("%d containers", len(group)))
		}
		notes = append(notes, hn...)
		notes = append(notes, pathNote(c.Workspace()))
		row(c.Workspace(), id, containerState(c), container.AppliedVersion(id, *c).String(), home, notes)
	}

	// HOME directories kept by unmanage.
	var homeIDs []string
	for id := range homeByID {
		homeIDs = append(homeIDs, id)
	}
	sort.Strings(homeIDs)
	for _, id := range homeIDs {
		e := homeByID[id]
		location := e.Identity.Workspace
		if location == "" {
			location = "-"
		}
		var notes []string
		if e.Error != "" || !e.Home {
			notes = append(notes, "HOME invalid")
		}
		notes = append(notes, pathNote(e.Identity.Workspace))
		row(location, id, stateHomeOnly, "-", humanBytes(e.Bytes), notes)
	}
	tw.Flush()
	return 0
}

func btoi(b bool) int {
	if b {
		return 1
	}
	return 0
}

// containerNotes are the pending items for an existing container, each
// pointing at one command.
func containerNotes(c container.Info, cfg config.Config, cfgErr error, currentDigest string) []string {
	var notes []string
	if cfgErr == nil {
		applied := container.AppliedVersion(c.WorkspaceID(), c)
		latest := container.LatestVersion(cfg.Image.Ref())
		for _, n := range container.UpgradeNotes(applied, latest) {
			if n == "upgrade" || n == "new-epoch" {
				notes = append(notes, "upgrade available")
			}
		}
		// A versioned environment whose configured image is an
		// unversioned one with a different ID; the unversioned-applied
		// case is ImageStale below.
		if applied.Versioned() && !latest.Versioned() {
			st, _ := envstate.Load(c.WorkspaceID())
			if container.UnversionedTargetChanged(applied, latest, st, currentDigest) {
				notes = append(notes, "upgrade available")
			}
		}
		want := cfg.Image.Digest
		if want == "" {
			want = currentDigest
		}
		if container.ImageStale(c, cfg.Image.Ref(), want) {
			notes = append(notes, "image changed (agentbox upgrade)")
		}
		notes = append(notes, container.ProxyNotes(c)...)
	}
	for _, n := range container.GrantNotes(c) {
		switch n {
		case "stale-grant":
			notes = append(notes, "grant not applied (agentbox grant apply)")
		default:
			notes = append(notes, n)
		}
	}
	for _, n := range container.MACNotes(c) {
		notes = append(notes, n+" (agentbox grant apply)")
	}
	notes = append(notes, container.HomeNotes(c)...)
	return notes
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
			out += ", "
		}
		out += n
	}
	return out
}

// pathNote reports a workspace path that no longer exists on disk.
func pathNote(path string) string {
	if path == "" {
		return ""
	}
	if _, err := os.Stat(path); err != nil {
		return "path missing"
	}
	return ""
}

func pathExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}
