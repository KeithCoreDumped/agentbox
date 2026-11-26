package cli

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/KeithCoreDumped/agentbox/internal/config"
	"github.com/KeithCoreDumped/agentbox/internal/container"
	"github.com/KeithCoreDumped/agentbox/internal/grants"
	"github.com/KeithCoreDumped/agentbox/internal/homes"
	"github.com/KeithCoreDumped/agentbox/internal/paths"
	"github.com/KeithCoreDumped/agentbox/internal/prompt"
	"github.com/KeithCoreDumped/agentbox/internal/workspace"
)

// Test hooks for the destructive steps.
var (
	removeWorkspace = container.RemoveWorkspace
	removeHome      = container.RemoveHome
)

// wsTarget is a workspace named by PATH or --id, whether or not it is
// still registered.
type wsTarget struct {
	ID      string
	Root    string // registered root, or the path recorded in labels/identity
	Profile string
	Managed bool
}

// wsSources are the places a workspace ID can be found (plan
// 261102-cli-workspace-unit §3.6): the registry, labelled containers,
// HOME entries, plus environment state and grant files.
type wsSources struct {
	registry   map[string]workspace.Entry
	containers []container.Info
	homes      []homes.Entry
	homesErr   error
	dockerErr  error
}

func loadSources(image string, wantHomes bool) wsSources {
	var s wsSources
	s.registry, _ = workspace.Entries()
	s.containers, s.dockerErr = container.List()
	if wantHomes && s.dockerErr == nil {
		s.homes, s.homesErr = listHomeEntries(image)
	}
	return s
}

func (s wsSources) home(id string) *homes.Entry {
	for i := range s.homes {
		if s.homes[i].ID == id {
			return &s.homes[i]
		}
	}
	return nil
}

// candidates maps every known full ID to the best path for it.
func (s wsSources) candidates() map[string]string {
	out := map[string]string{}
	for root, e := range s.registry {
		out[workspace.ID(root, e.Profile)] = root
	}
	for _, c := range s.containers {
		if id := c.WorkspaceID(); homes.ValidID(id) && out[id] == "" {
			out[id] = c.Workspace()
		}
	}
	for _, e := range s.homes {
		if homes.ValidID(e.ID) && out[e.ID] == "" {
			out[e.ID] = e.Identity.Workspace
		}
	}
	files, _ := filepath.Glob(filepath.Join(paths.StateDir(), "environments", "*.json"))
	for _, f := range files {
		id := strings.TrimSuffix(filepath.Base(f), ".json")
		if homes.ValidID(id) {
			if _, ok := out[id]; !ok {
				out[id] = ""
			}
		}
	}
	return out
}

// resolveID resolves a unique ID prefix; ambiguity lists the candidates.
func (s wsSources) resolveID(prefix string) (wsTarget, error) {
	prefix = strings.ToLower(prefix)
	if prefix == "" || strings.Trim(prefix, "0123456789abcdef") != "" || len(prefix) > 64 {
		return wsTarget{}, fmt.Errorf("invalid workspace ID %q", prefix)
	}
	var matches []string
	cands := s.candidates()
	for id := range cands {
		if strings.HasPrefix(id, prefix) {
			matches = append(matches, id)
		}
	}
	sort.Strings(matches)
	switch len(matches) {
	case 0:
		return wsTarget{}, fmt.Errorf("no workspace with ID %s", prefix)
	case 1:
	default:
		var b strings.Builder
		fmt.Fprintf(&b, "workspace ID %s is ambiguous; candidates:", prefix)
		for _, id := range matches {
			fmt.Fprintf(&b, "\n  %s  %s", shortID(id), cands[id])
		}
		return wsTarget{}, errors.New(b.String())
	}
	id := matches[0]
	t := wsTarget{ID: id, Root: cands[id], Profile: workspace.DefaultProfile}
	for root, e := range s.registry {
		if workspace.ID(root, e.Profile) == id {
			t.Root, t.Profile, t.Managed = root, e.Profile, true
		}
	}
	return t, nil
}

// resolvePath maps PATH to its workspace. A moved or deleted directory
// is matched by its literal absolute path.
func (s wsSources) resolvePath(target string) (wsTarget, error) {
	key, err := workspace.Canonicalize(target)
	if err != nil {
		abs, aerr := workspace.AbsClean(target)
		if aerr != nil {
			return wsTarget{}, fmt.Errorf("cannot resolve %q: %v", target, err)
		}
		key = abs
	}
	t := wsTarget{Root: key, Profile: workspace.DefaultProfile}
	if e, ok := s.registry[key]; ok {
		t.Profile, t.Managed = e.Profile, true
	}
	t.ID = workspace.ID(key, t.Profile)
	return t, nil
}

// parseTargetArgs splits `[PATH|--id ID]` from the given boolean flags.
func parseTargetArgs(args []string, flags map[string]*bool) (path, id string, err error) {
	var pos []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--id":
			if i+1 >= len(args) {
				return "", "", errors.New("--id needs a workspace ID")
			}
			id = args[i+1]
			i++
		case strings.HasPrefix(a, "--id="):
			id = strings.TrimPrefix(a, "--id=")
		case flags[a] != nil:
			*flags[a] = true
		case strings.HasPrefix(a, "-") && a != "-":
			return "", "", fmt.Errorf("unknown option %s", a)
		default:
			pos = append(pos, a)
		}
	}
	if len(pos) > 1 || (len(pos) == 1 && id != "") {
		return "", "", errors.New("takes one PATH or --id ID")
	}
	if len(pos) == 1 {
		path = pos[0]
	}
	if path == "" && id == "" {
		path = "."
	}
	return path, id, nil
}

// unmanagePlan is what unmanage would remove for one workspace.
type unmanagePlan struct {
	t         wsTarget
	res       container.WorkspaceResources
	grantPath string
	home      *homes.Entry
	homeErr   error
}

func (p unmanagePlan) hasWorkspace() bool {
	r := p.res
	return p.t.Managed || len(r.Containers) > 0 || len(r.Snapshots) > 0 || r.State != nil || r.StateErr != nil || len(r.RunDirs) > 0 || p.grantPath != ""
}

func (p unmanagePlan) label() string {
	if p.t.Root != "" {
		return fmt.Sprintf("%s (id %s)", p.t.Root, shortID(p.t.ID))
	}
	return "id " + shortID(p.t.ID)
}

// actions is the per-resource listing of plan §3.4.
func (p unmanagePlan) actions() []string {
	var out []string
	for _, c := range p.res.Containers {
		line := fmt.Sprintf("container  %s  %s", c.Name, containerState(&c))
		if t := shortTime(c.Created); t != "" {
			line += "  created " + t
		}
		out = append(out, line)
	}
	for _, s := range p.res.Snapshots {
		line := "image      " + s.Display()
		if p.res.State != nil && p.res.State.BaseImage != "" {
			line += "  base " + p.res.State.BaseImage
		}
		if t := shortTime(s.Created); t != "" {
			line += "  created " + t
		}
		out = append(out, line)
	}
	if p.grantPath != "" {
		out = append(out, "grant      "+tildePath(p.grantPath))
	}
	switch {
	case p.res.StateErr != nil:
		out = append(out, "state      unreadable environment state")
	case p.res.State != nil && p.res.State.Operation != nil:
		// Only a create journal gets this far (RemovalBlocker).
		op := p.res.State.Operation
		line := "state      unfinished " + container.OperationName(op) + " (" + op.Status
		if op.Phase != "" {
			line += ", " + op.Phase
		}
		out = append(out, line+")")
	case p.res.State != nil:
		out = append(out, "state      environment "+p.res.State.Version().String()+", no pending maintenance")
	}
	if len(p.res.RunDirs) > 0 {
		out = append(out, fmt.Sprintf("run dirs   %d under %s", len(p.res.RunDirs), tildePath(filepath.Join(paths.StateDir(), "run"))))
	}
	if p.t.Managed {
		out = append(out, "registry   "+p.t.Root)
	}
	return out
}

func buildUnmanagePlan(s wsSources, t wsTarget) (unmanagePlan, error) {
	p := unmanagePlan{t: t, home: s.home(t.ID), homeErr: s.homesErr}
	res, err := container.InspectWorkspace(t.ID)
	if err != nil {
		if !errors.Is(err, container.ErrDockerNotFound) || res.State != nil {
			return p, err
		}
	}
	p.res = res
	if t.Root != "" {
		if gp := grants.FilePath(t.Root, t.Profile); fileExists(gp) {
			p.grantPath = gp
		}
	}
	return p, nil
}

func fileExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

// printSessions lists the sessions that block maintenance (plan §4).
func printSessions(w io.Writer, sessions []container.Session) {
	fmt.Fprintln(w, "Active sessions:")
	for _, s := range sessions {
		fmt.Fprintln(w, "  "+sessionLine(s))
	}
	fmt.Fprintln(w, "End these sessions and retry.")
}

// sessionLine describes one active session: CLI, exec ID and start time.
func sessionLine(s container.Session) string {
	cli := s.CLI
	if cli == "" {
		cli = "session"
	}
	started := ""
	if !s.Started.IsZero() {
		started = "  started " + s.Started.Local().Format("2006-01-02 15:04")
	}
	return fmt.Sprintf("%-8s %s%s", cli, shortID(s.ExecID), started)
}

// cmdUnmanage implements `agentbox unmanage [PATH|--id ID] [--yes]
// [--delete-home]` (plan 261102-cli-workspace-unit §3.4).
func cmdUnmanage(args []string, stdout, stderr io.Writer) int {
	var yes, deleteHome bool
	path, idArg, err := parseTargetArgs(args, map[string]*bool{"--yes": &yes, "-y": &yes, "--delete-home": &deleteHome})
	if err != nil {
		fmt.Fprintf(stderr, "Agentbox: unmanage: %v\n", err)
		return 2
	}
	cfg, cfgErr := config.Load()
	if cfgErr != nil {
		cfg = config.Default()
	}
	src := loadSources(cfg.Image.Ref(), true)
	var t wsTarget
	if idArg != "" {
		t, err = src.resolveID(idArg)
	} else {
		t, err = src.resolvePath(path)
	}
	if err != nil {
		fmt.Fprintf(stderr, "Agentbox: %v\n", err)
		return 1
	}
	p, err := buildUnmanagePlan(src, t)
	if err != nil {
		fmt.Fprintf(stderr, "Agentbox: cannot inspect workspace: %v\n", err)
		return 1
	}
	if !p.hasWorkspace() && p.home == nil {
		if p.homeErr != nil {
			fmt.Fprintf(stderr, "Agentbox: %s is not managed (HOME volume unreadable: %v)\n", t.Root, p.homeErr)
		} else if t.Root != "" {
			fmt.Fprintf(stderr, "Agentbox: %s is not managed\n", t.Root)
		} else {
			fmt.Fprintf(stderr, "Agentbox: nothing to remove for id %s\n", shortID(t.ID))
		}
		return 1
	}
	return runUnmanage(p, cfg.Image.Ref(), yes, deleteHome, true, stdout, stderr)
}

// pendingDetail is a container.PendingOperation error without its
// "unfinished maintenance: " prefix, for messages that name it themselves.
func pendingDetail(err error) string {
	return strings.TrimPrefix(err.Error(), container.ErrPendingOperation.Error()+": ")
}

// runUnmanage confirms and executes one plan. askHome=false is used by
// uninstall, which asks about HOME once for all workspaces.
func runUnmanage(p unmanagePlan, image string, yes, deleteHome, askHome bool, stdout, stderr io.Writer) int {
	if p.res.State != nil {
		if err := container.RemovalBlocker(p.res.State); err != nil {
			fmt.Fprintf(stderr, "Agentbox: %s has %v\nFinish it first; unmanage refuses while a maintenance journal is open.\n", p.label(), pendingDetail(err))
			return 1
		}
	}
	if sessions := container.ActiveSessions(p.res); len(sessions) > 0 {
		fmt.Fprintf(stderr, "Agentbox: %s has active sessions; unmanage needs them to end\n", p.label())
		printSessions(stderr, sessions)
		return 1
	}
	// HOME only: the workspace itself is already gone.
	if !p.hasWorkspace() {
		fmt.Fprintf(stdout, "HOME of %s (%s) is kept by an earlier unmanage\n", p.label(), humanBytes(p.home.Bytes))
		if !deleteHome && yes {
			fmt.Fprintln(stderr, "Agentbox: nothing else to remove; pass --delete-home to delete this HOME")
			return 1
		}
		if !deleteHome {
			switch prompt.Confirm(stderr, false, "unmanage", "Delete HOME?", []string{"delete HOME " + "of workspace " + shortID(p.t.ID) + " in " + homes.VolumeName}) {
			case prompt.NoTTY:
				return prompt.ExitNoTTY
			case prompt.No:
				fmt.Fprintln(stderr, "Agentbox: nothing removed")
				return 1
			}
		}
		if err := removeWorkspace(p.t.ID, stderr, func() error { return removeHome(image, p.t.ID) }); err != nil {
			return unmanageFailed(p, err, stderr)
		}
		fmt.Fprintf(stdout, "Deleted HOME of %s\n", p.label())
		return 0
	}

	fmt.Fprintf(stdout, "Workspace %s\n", p.label())
	fmt.Fprintln(stdout, "Will remove:")
	actions := p.actions()
	for _, a := range actions {
		fmt.Fprintln(stdout, "  "+a)
	}
	if p.home != nil {
		backup := "agentbox export --id " + shortID(p.t.ID)
		if p.t.Root != "" {
			backup = "agentbox export " + tildePath(p.t.Root)
		}
		name := filepath.Base(p.t.Root)
		if name == "" || name == "/" || name == "." {
			name = shortID(p.t.ID)
		}
		if deleteHome {
			fmt.Fprintf(stdout, "HOME (%s of Claude/Codex/Grok history and logins) is also deleted (--delete-home).\n", humanBytes(p.home.Bytes))
		} else {
			fmt.Fprintf(stdout, "HOME (%s of Claude/Codex/Grok history and logins) is kept unless you also delete it.\n", humanBytes(p.home.Bytes))
		}
		fmt.Fprintf(stdout, "To back it up first: %s > %s.tar\n", backup, name)
		if !deleteHome {
			fmt.Fprintf(stdout, "Note: %s\n", homes.PruneWarning)
		}
	} else if p.homeErr != nil {
		fmt.Fprintf(stdout, "HOME: unknown (%v); it is not deleted\n", p.homeErr)
		deleteHome = false
	}
	confirmActions := append([]string{}, actions...)
	if deleteHome && p.home != nil {
		confirmActions = append(confirmActions, "HOME       delete HOME of workspace "+shortID(p.t.ID)+" in "+homes.VolumeName)
	}
	switch prompt.Confirm(stderr, yes, "unmanage", "Remove workspace?", confirmActions) {
	case prompt.NoTTY:
		return prompt.ExitNoTTY
	case prompt.No:
		fmt.Fprintln(stderr, "Agentbox: nothing removed")
		return 1
	}
	if p.home != nil && !deleteHome && !yes && askHome {
		deleteHome = prompt.Ask(stderr, "Also delete HOME?")
	}
	if p.home == nil {
		deleteHome = false
	}

	err := removeWorkspace(p.t.ID, stderr, func() error {
		if p.grantPath != "" {
			if err := os.Remove(p.grantPath); err != nil && !errors.Is(err, os.ErrNotExist) {
				return fmt.Errorf("remove grant %s: %w", p.grantPath, err)
			}
		}
		if deleteHome {
			if err := removeHome(image, p.t.ID); err != nil {
				return fmt.Errorf("delete HOME: %w", err)
			}
		}
		if p.t.Managed {
			if _, err := workspace.Unmanage(p.t.Root); err != nil {
				return fmt.Errorf("update workspace registry: %w", err)
			}
		}
		return nil
	})
	if err != nil {
		return unmanageFailed(p, err, stderr)
	}
	fmt.Fprintf(stdout, "Removed workspace %s\n", p.label())
	if p.home != nil {
		if deleteHome {
			fmt.Fprintln(stdout, "HOME deleted")
		} else if p.t.Root != "" {
			fmt.Fprintf(stdout, "HOME kept: `agentbox manage %s` reuses it; `agentbox unmanage --id %s --delete-home` deletes it\n", tildePath(p.t.Root), shortID(p.t.ID))
		} else {
			fmt.Fprintf(stdout, "HOME kept: `agentbox unmanage --id %s --delete-home` deletes it\n", shortID(p.t.ID))
		}
	}
	return 0
}

func unmanageFailed(p unmanagePlan, err error, stderr io.Writer) int {
	if errors.Is(err, container.ErrActiveExec) {
		fmt.Fprintf(stderr, "Agentbox: %s has an active session; unmanage needs it to end\n", p.label())
		if res, ierr := container.InspectWorkspace(p.t.ID); ierr == nil {
			if sessions := container.ActiveSessions(res); len(sessions) > 0 {
				printSessions(stderr, sessions)
			}
		}
		return 1
	}
	fmt.Fprintf(stderr, "Agentbox: unmanage %s failed: %v\nRerun the same command to finish; resources already removed stay removed.\n", p.label(), err)
	return 1
}
