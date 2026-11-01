package cli

import (
	"errors"
	"fmt"
	"io"
	"sort"
	"strconv"
	"strings"

	"github.com/KeithCoreDumped/agentbox/internal/config"
	"github.com/KeithCoreDumped/agentbox/internal/container"
	"github.com/KeithCoreDumped/agentbox/internal/grants"
	"github.com/KeithCoreDumped/agentbox/internal/workspace"
)

func cmdStatus(args []string, stdout, stderr io.Writer) int {
	details := false
	var paths []string
	for _, a := range args {
		if a == "--details" {
			details = true
		} else if strings.HasPrefix(a, "--") {
			fmt.Fprintf(stderr, "Agentbox: unknown option %s\n", a)
			return 2
		} else {
			paths = append(paths, a)
		}
	}
	root, _, entry, err := resolveManaged(paths)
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
	if a.Unknown != "" {
		fmt.Fprintf(stdout, "Workspace: %s\nEnvironment: unknown (%s)\n", root, a.Unknown)
	} else {
		fmt.Fprintf(stdout, "Workspace: %s\nEnvironment: %s -> %s\n", root, a.Applied, a.Target)
	}
	if a.Blocked {
		fmt.Fprintln(stdout, "Status: blocked")
	} else {
		fmt.Fprintln(stdout, "Status: usable")
	}
	for _, f := range a.Findings {
		fmt.Fprintln(stdout, "  "+f.Message)
	}
	if details {
		if a.Container != nil {
			p, _ := container.AppliedProtocol(*a.Container)
			fmt.Fprintf(stdout, "Helper protocol: %d\n", p)
		}
		labels, _ := container.ImageLabels(cfg.Image.Ref())
		fmt.Fprintf(stdout, "CLI commit: %s\nImage commit: %s\n", version, labels[container.LabelCommit])
		if a.State != nil {
			fmt.Fprintf(stdout, "State schema: %d\n", a.State.SchemaVersion)
			var nums []int
			for k := range a.State.Generations {
				n, _ := strconv.Atoi(k)
				nums = append(nums, n)
			}
			sort.Ints(nums)
			for _, n := range nums {
				g, _ := a.State.Generation(n)
				fmt.Fprintf(stdout, "Generation %d: %s, e%d-r%d, snapshot %s\n", n, g.Name, g.CompatEpoch, g.Revision, g.SnapshotImageID)
			}
		}
		if a.Container != nil {
			for _, m := range a.Container.LiveMounts() {
				fmt.Fprintf(stdout, "Mount: %s -> %s (%s, %s)\n", m.Source, m.Destination, m.Type, m.Mode)
			}
		}
		cmdInspect(paths, stdout, stderr)
	}
	if a.Blocked {
		return 1
	}
	return 0
}

func cmdUpgrade(args []string, stdout, stderr io.Writer) int {
	if code, handled := runAll(args, stdout, stderr, cmdUpgrade); handled {
		return code
	}
	opts := container.UpgradeOptions{}
	var pathArgs []string
	for _, a := range args {
		switch a {
		case "--rebuild":
			opts.Rebuild = true
		case "--allow-shadow":
			opts.AllowShadow = true
		case "--overwrite-components":
			opts.OverwriteComponents = true
		default:
			if strings.HasPrefix(a, "--") {
				fmt.Fprintf(stderr, "unknown option %s\n", a)
				return 2
			}
			pathArgs = append(pathArgs, a)
		}
	}
	root, _, entry, err := resolveManaged(pathArgs)
	if err != nil {
		fmt.Fprintf(stderr, "Agentbox: %v\n", err)
		return 1
	}
	cfg, cfgErr := config.Load()
	if cfgErr != nil {
		return configFailure(cfgErr, root, stderr)
	}
	c, err := container.Upgrade(root, entry.Profile, cfg.Image.Ref(), opts, stderr)
	if err != nil {
		var grantErr *grants.FileError
		var proxyErr *container.ProxyConfigError
		if errors.As(err, &grantErr) || errors.As(err, &proxyErr) {
			return configFailure(err, root, stderr)
		}
		if errors.Is(err, container.ErrActiveExec) {
			fmt.Fprintf(stderr, "Agentbox: %v\n", err)
			return 1
		}
		fmt.Fprintf(stderr, "Agentbox: upgrade failed: %v\n", err)
		return 1
	}
	fmt.Fprintf(stdout, "upgraded %s (%s)\n", c.Name, container.AppliedVersion(c.WorkspaceID(), *c))
	return 0
}

func cmdRollback(args []string, stdout, stderr io.Writer) int {
	gen, pathArgs, err := parseGenerationFlag(args)
	if err != nil {
		fmt.Fprintf(stderr, "Agentbox: %v\n", err)
		return 2
	}
	root, _, entry, err := resolveManaged(pathArgs)
	if err != nil {
		fmt.Fprintf(stderr, "Agentbox: %v\n", err)
		return 1
	}
	c, err := container.Rollback(root, entry.Profile, gen, stderr)
	if err != nil {
		var proxyErr *container.ProxyConfigError
		if errors.As(err, &proxyErr) {
			return configFailure(err, root, stderr)
		}
		fmt.Fprintf(stderr, "Agentbox: rollback failed: %v\n", err)
		return 1
	}
	fmt.Fprintf(stdout, "rolled back to %s\n", c.Name)
	return 0
}

func parseGenerationFlag(args []string) (int, []string, error) {
	gen := 0
	var path []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--generation" || a == "-g":
			if i+1 >= len(args) {
				return 0, nil, fmt.Errorf("usage: --generation N")
			}
			n, err := strconv.Atoi(args[i+1])
			if err != nil || n <= 0 {
				return 0, nil, fmt.Errorf("invalid generation %q", args[i+1])
			}
			gen = n
			i++
		case strings.HasPrefix(a, "--generation="):
			n, err := strconv.Atoi(strings.TrimPrefix(a, "--generation="))
			if err != nil || n <= 0 {
				return 0, nil, fmt.Errorf("invalid generation %q", a)
			}
			gen = n
		default:
			path = append(path, a)
		}
	}
	if gen == 0 {
		return 0, nil, fmt.Errorf("usage: --generation N")
	}
	return gen, path, nil
}

// runAll keeps processing other managed workspaces after a busy or failed one.
func runAll(args []string, out, errout io.Writer, command func([]string, io.Writer, io.Writer) int) (int, bool) {
	all := false
	var flags []string
	for _, a := range args {
		if a == "--all" {
			all = true
		} else {
			flags = append(flags, a)
		}
	}
	if !all {
		return 0, false
	}
	// Only options (and prune option values) may accompany --all.
	for i := 0; i < len(flags); i++ {
		a := flags[i]
		if a == "--keep" || a == "--generation" {
			i++
			continue
		}
		if !strings.HasPrefix(a, "--") {
			fmt.Fprintln(errout, "--all cannot be combined with PATH")
			return 2, true
		}
	}
	entries, err := workspace.Entries()
	if err != nil {
		fmt.Fprintln(errout, err)
		return 1, true
	}
	roots := make([]string, 0, len(entries))
	for root := range entries {
		roots = append(roots, root)
	}
	sort.Strings(roots)
	failed := 0
	for _, root := range roots {
		fmt.Fprintf(out, "Workspace: %s\n", root)
		a := append(append([]string{}, flags...), root)
		if command(a, out, errout) != 0 {
			failed++
		}
	}
	fmt.Fprintf(out, "Processed %d workspaces: %d succeeded, %d failed or busy\n", len(roots), len(roots)-failed, failed)
	if failed > 0 {
		return 1, true
	}
	return 0, true
}
func cmdReset(args []string, out, errout io.Writer) int {
	opts := container.RecreateOptions{}
	var paths []string
	for _, a := range args {
		if a == "--allow-shadow" {
			opts.AllowShadow = true
		} else if strings.HasPrefix(a, "--") {
			fmt.Fprintf(errout, "unknown option %s\n", a)
			return 2
		} else {
			paths = append(paths, a)
		}
	}
	root, _, e, err := resolveManaged(paths)
	if err != nil {
		fmt.Fprintln(errout, err)
		return 1
	}
	cfg, err := config.Load()
	if err != nil {
		return configFailure(err, root, errout)
	}
	c, err := container.Reset(root, e.Profile, cfg.Image.Ref(), opts, errout)
	if err != nil {
		var proxyErr *container.ProxyConfigError
		if errors.As(err, &proxyErr) {
			return configFailure(err, root, errout)
		}
		fmt.Fprintln(errout, err)
		return 1
	}
	fmt.Fprintf(out, "reset to %s; previous generation retained\n", c.Name)
	return 0
}
func cmdPrune(args []string, out, errout io.Writer) int {
	if code, handled := runAll(args, out, errout, cmdPrune); handled {
		return code
	}
	keep, gen := 0, 0
	hasKeep, hasGen := false, false
	var paths []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--keep" || a == "--generation" {
			if i+1 == len(args) {
				fmt.Fprintln(errout, "option requires a number")
				return 2
			}
			n, err := strconv.Atoi(args[i+1])
			if err != nil || n < 0 || (a == "--generation" && n == 0) {
				fmt.Fprintln(errout, "invalid number")
				return 2
			}
			i++
			if a == "--keep" {
				keep = n
				hasKeep = true
			} else {
				gen = n
				hasGen = true
			}
		} else if strings.HasPrefix(a, "--") {
			fmt.Fprintf(errout, "unknown option %s\n", a)
			return 2
		} else {
			paths = append(paths, a)
		}
	}
	if hasKeep && hasGen {
		fmt.Fprintln(errout, "--keep and --generation are mutually exclusive")
		return 2
	}
	root, _, e, err := resolveManaged(paths)
	if err != nil {
		fmt.Fprintln(errout, err)
		return 1
	}
	if err := container.Prune(root, e.Profile, keep, gen, errout); err != nil {
		fmt.Fprintln(errout, err)
		return 1
	}
	return 0
}
