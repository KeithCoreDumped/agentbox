package cli

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"text/tabwriter"

	"github.com/KeithCoreDumped/agentbox/internal/config"
	"github.com/KeithCoreDumped/agentbox/internal/container"
	"github.com/KeithCoreDumped/agentbox/internal/fslock"
	"github.com/KeithCoreDumped/agentbox/internal/homes"
	"github.com/KeithCoreDumped/agentbox/internal/paths"
	"github.com/KeithCoreDumped/agentbox/internal/workspace"
	"golang.org/x/term"
)

const homeUsage = `agentbox home — per-workspace CLI HOME on the shared Docker volume

Usage:
  agentbox home list                     list HOME directories in the volume
  agentbox home export [PATH|--id ID]    write homes/<id> as a tar to stdout
  agentbox home import                   read a workspace HOME tar from stdin
  agentbox home import --replace --id ID replace one stopped workspace's entire HOME
  agentbox home rm [PATH|--id ID] --yes  delete homes/<id> after checking references
  agentbox home backup                   tar the entire ` + "`" + homes.VolumeName + "`" + ` volume to stdout
  agentbox home restore                  extract a volume tar from stdin (refuses ID conflicts)
`

func cmdHome(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(stderr, homeUsage)
		return 2
	}
	switch args[0] {
	case "list":
		return cmdHomeList(args[1:], stdout, stderr)
	case "export":
		return cmdHomeExport(args[1:], stdout, stderr)
	case "import":
		return cmdHomeImport(args[1:], stdout, stderr)
	case "rm":
		return cmdHomeRm(args[1:], stdout, stderr)
	case "backup":
		return cmdHomeBackup(args[1:], stdout, stderr)
	case "restore":
		return cmdHomeRestore(args[1:], stdout, stderr)
	case "help", "--help", "-h":
		fmt.Fprint(stdout, homeUsage)
		return 0
	default:
		fmt.Fprintf(stderr, "Agentbox: unknown home command %q\n\n%s", args[0], homeUsage)
		return 2
	}
}

func loadHomeCfg(stderr io.Writer) (config.Config, int) {
	cfg, err := config.Load()
	if err != nil {
		fmt.Fprintf(stderr, "Agentbox: config error: %v\n", err)
		return config.Config{}, 95
	}
	return cfg, 0
}

func cmdHomeList(args []string, stdout, stderr io.Writer) int {
	if len(args) > 0 {
		fmt.Fprintf(stderr, "Agentbox: home list takes no arguments\n")
		return 2
	}
	cfg, err := config.Load()
	if err != nil {
		fmt.Fprintf(stderr, "Agentbox: config error: %v\n", err)
		cfg = config.Default()
	}
	ents, err := container.ListHomeEntries(cfg.Image.Ref())
	if err != nil {
		fmt.Fprintf(stderr, "Agentbox: %v\n", err)
		return 1
	}
	registry, _ := workspace.Entries()
	roots := map[string]string{}
	for root, e := range registry {
		roots[root] = e.Profile
	}
	infos, _ := container.List()
	referenced := map[string]bool{}
	for _, c := range infos {
		if id := c.HomeID(); id != "" {
			referenced[id] = true
		} else if c.WorkspaceID() != "" && c.HomeLayout() == homes.LayoutVersion {
			referenced[c.WorkspaceID()] = true
		}
	}
	tw := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "ID\tWORKSPACE\tPROFILE\tBYTES\tNOTE")
	for _, e := range ents {
		note := string(homes.ClassifyEntry(e, roots, referenced[e.ID], pathExists))
		if e.Error != "" {
			note = homes.NoteError
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%d\t%s\n", e.ID, e.Identity.Workspace, e.Identity.Profile, e.Bytes, note)
	}
	tw.Flush()
	fmt.Fprintf(stderr, "agentbox: %s\n", homes.PruneWarning)
	return 0
}

func pathExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

// isTerminal reports whether a tar stream would go to or come from an
// interactive terminal instead of a file or pipe.
var isTerminal = func(v any) bool {
	f, ok := v.(*os.File)
	return ok && term.IsTerminal(int(f.Fd()))
}

func refuseTerminalOut(stdout, stderr io.Writer, example string) bool {
	if !isTerminal(stdout) {
		return false
	}
	fmt.Fprintf(stderr, "Agentbox: refusing to write a tar to the terminal; redirect stdout, e.g. `%s`\n", example)
	return true
}

func refuseTerminalIn(stderr io.Writer, example string) bool {
	if !isTerminal(os.Stdin) {
		return false
	}
	fmt.Fprintf(stderr, "Agentbox: refusing to read a tar from the terminal; redirect stdin, e.g. `%s`\n", example)
	return true
}

func cmdHomeExport(args []string, stdout, stderr io.Writer) int {
	if refuseTerminalOut(stdout, stderr, "agentbox home export > home.tar") {
		return 2
	}
	cfg, code := loadHomeCfg(stderr)
	if code != 0 {
		return code
	}
	id, err := homeTargetID(args)
	if err != nil {
		fmt.Fprintf(stderr, "Agentbox: %v\n", err)
		return 1
	}
	if err := requireStoppedHomes(id); err != nil {
		fmt.Fprintf(stderr, "Agentbox: %v\n", err)
		return 1
	}
	if err := container.ExportHome(cfg.Image.Ref(), id, stdout); err != nil {
		fmt.Fprintf(stderr, "Agentbox: %v\n", err)
		return 1
	}
	return 0
}

func cmdHomeImport(args []string, stdout, stderr io.Writer) int {
	replaceID := ""
	if len(args) > 0 {
		if len(args) != 3 || args[0] != "--replace" || args[1] != "--id" || !homes.ValidID(args[2]) {
			fmt.Fprintf(stderr, "Agentbox: use `home import --replace --id ID` to replace an existing HOME\n")
			return 2
		}
		replaceID = args[2]
	}
	if refuseTerminalIn(stderr, "agentbox home import < home.tar") {
		return 2
	}
	var unlock func() error
	if replaceID != "" {
		var err error
		unlock, err = fslock.Lock(filepath.Join(paths.LocksDir(), replaceID+".lock"))
		if err != nil {
			fmt.Fprintf(stderr, "Agentbox: locking workspace: %v\n", err)
			return 1
		}
		defer unlock()
		if err := requireStoppedHomes(replaceID); err != nil {
			fmt.Fprintf(stderr, "Agentbox: %v\n", err)
			return 1
		}
		fmt.Fprintf(stderr, "agentbox: replacing the complete HOME for %s; files absent from the archive will be removed\n", replaceID)
	}
	cfg, code := loadHomeCfg(stderr)
	if code != 0 {
		return code
	}
	id, err := container.ImportHome(cfg.Image.Ref(), os.Stdin, replaceID)
	if err != nil {
		fmt.Fprintf(stderr, "Agentbox: %v\n", err)
		return 1
	}
	fmt.Fprintf(stdout, "imported homes/%s\n", id)
	return 0
}

func cmdHomeRm(args []string, stdout, stderr io.Writer) int {
	yes := false
	var pathArgs []string
	for _, a := range args {
		if a == "--yes" {
			yes = true
			continue
		}
		pathArgs = append(pathArgs, a)
	}
	id, err := homeTargetID(pathArgs)
	if err != nil {
		fmt.Fprintf(stderr, "Agentbox: %v\n", err)
		return 1
	}
	referrers, err := container.HomeReferrers(id)
	if err != nil {
		fmt.Fprintf(stderr, "Agentbox: %v\n", err)
		return 1
	}
	if len(referrers) > 0 {
		fmt.Fprintf(stderr, "Agentbox: container %s still references homes/%s; remove it first\n", referrers[0], id)
		return 1
	}
	cfg, code := loadHomeCfg(stderr)
	if code != 0 {
		return code
	}
	ents, err := container.ListHomeEntries(cfg.Image.Ref())
	if err != nil {
		fmt.Fprintf(stderr, "Agentbox: %v\n", err)
		return 1
	}
	var target *homes.Entry
	for i := range ents {
		if ents[i].ID == id {
			target = &ents[i]
			break
		}
	}
	if target == nil || target.Error != "" || !target.Home {
		fmt.Fprintf(stderr, "Agentbox: homes/%s is missing or invalid; refusing to delete\n", id)
		if target != nil {
			reason := target.Error
			if reason == "" {
				reason = "home/ is missing"
			}
			// Without a valid identity Agentbox cannot confirm what the
			// directory is; leave the decision and the deletion to the user.
			fmt.Fprintf(stderr, "agentbox: homes/%s: %s\n", id, reason)
			fmt.Fprintf(stderr, "agentbox: if its contents are not needed, delete it manually: docker run --rm --network none --user 0 --mount type=volume,src=%s,dst=/v --entrypoint rm %s -rf -- /v/%s\n",
				homes.VolumeName, cfg.Image.Ref(), homes.EntryRel(id))
		}
		return 1
	}
	fmt.Fprintf(stderr, "agentbox: delete homes/%s (workspace %s, profile %s, %d bytes)\n", id, target.Identity.Workspace, target.Identity.Profile, target.Bytes)
	if !yes {
		fmt.Fprintf(stderr, "Agentbox: pass --yes to delete this HOME\n")
		return 2
	}
	if err := container.RemoveHome(cfg.Image.Ref(), id); err != nil {
		fmt.Fprintf(stderr, "Agentbox: %v\n", err)
		return 1
	}
	fmt.Fprintf(stdout, "removed homes/%s\n", id)
	return 0
}

func homeTargetID(args []string) (string, error) {
	if len(args) == 2 && args[0] == "--id" {
		if !homes.ValidID(args[1]) {
			return "", fmt.Errorf("invalid workspace ID %q", args[1])
		}
		return args[1], nil
	}
	root, _, entry, err := resolveManaged(args)
	if err != nil {
		return "", err
	}
	return workspace.ID(root, entry.Profile), nil
}

func containerMountsHomeID(c container.Info, id string) bool {
	for _, m := range c.HostMounts {
		if m.Type == "volume" && m.Source == homes.VolumeName && m.Subpath == homes.HomeRel(id) {
			return true
		}
	}
	return false
}

func cmdHomeBackup(args []string, stdout, stderr io.Writer) int {
	if len(args) > 0 {
		fmt.Fprintf(stderr, "Agentbox: home backup writes a tar of %s to stdout\n", homes.VolumeName)
		return 2
	}
	if refuseTerminalOut(stdout, stderr, "agentbox home backup > "+homes.VolumeName+".tar") {
		return 2
	}
	cfg, code := loadHomeCfg(stderr)
	if code != 0 {
		return code
	}
	if err := requireStoppedHomes(""); err != nil {
		fmt.Fprintf(stderr, "Agentbox: %v\n", err)
		return 1
	}
	if err := container.BackupVolume(cfg.Image.Ref(), stdout); err != nil {
		fmt.Fprintf(stderr, "Agentbox: %v\n", err)
		return 1
	}
	return 0
}

func cmdHomeRestore(args []string, stdout, stderr io.Writer) int {
	if len(args) > 0 {
		fmt.Fprintf(stderr, "Agentbox: home restore reads a tar from stdin\n")
		return 2
	}
	if refuseTerminalIn(stderr, "agentbox home restore < "+homes.VolumeName+".tar") {
		return 2
	}
	cfg, code := loadHomeCfg(stderr)
	if code != 0 {
		return code
	}
	if err := requireStoppedHomes(""); err != nil {
		fmt.Fprintf(stderr, "Agentbox: %v\n", err)
		return 1
	}
	if err := container.RestoreVolume(cfg.Image.Ref(), os.Stdin); err != nil {
		fmt.Fprintf(stderr, "Agentbox: %v\n", err)
		return 1
	}
	fmt.Fprintf(stdout, "restored %s\n", homes.VolumeName)
	return 0
}

func requireStoppedHomes(id string) error {
	if id != "" {
		running, err := container.RunningHomeReferrers(id)
		if err != nil {
			return err
		}
		if len(running) > 0 {
			return fmt.Errorf("container %s is running; stop it before exporting or replacing HOME data", running[0])
		}
	}
	infos, err := container.List()
	if err != nil {
		return err
	}
	for _, c := range infos {
		if !c.Running() {
			continue
		}
		if (id == "" && c.HomeLayout() == homes.LayoutVersion) || (id != "" && (c.HomeID() == id || containerMountsHomeID(c, id))) {
			return fmt.Errorf("container %s is running; stop it before exporting or backing up HOME data", c.Name)
		}
	}
	return nil
}
