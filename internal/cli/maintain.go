package cli

import (
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"

	"github.com/KeithCoreDumped/agentbox/internal/config"
	"github.com/KeithCoreDumped/agentbox/internal/container"
	"github.com/KeithCoreDumped/agentbox/internal/envstate"
	"github.com/KeithCoreDumped/agentbox/internal/envver"
	"github.com/KeithCoreDumped/agentbox/internal/grants"
	"github.com/KeithCoreDumped/agentbox/internal/workspace"
)

func cmdStatus(args []string, stdout, stderr io.Writer) int {
	root, _, entry, err := resolveManaged(args)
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
	st, err := envstate.Load(id)
	if err != nil {
		fmt.Fprintf(stderr, "Agentbox: %v\n", err)
		return 1
	}
	c, ferr := container.Find(id)
	fmt.Fprintf(stdout, "Workspace:    %s\n", root)
	applied := envver.Version{}
	if st != nil {
		applied = st.Version()
	} else if c != nil {
		applied = c.Version()
	}
	latest := container.LatestVersion(cfg.Image.Tag)
	fmt.Fprintf(stdout, "Environment:  %s\n", applied)
	fmt.Fprintf(stdout, "Latest:       %s\n", latest)
	if st != nil {
		fmt.Fprintf(stdout, "Generation:   %d (active)\n", st.ActiveGeneration)
		if st.Operation != nil {
			fmt.Fprintf(stdout, "Operation:    %s %s %s\n", st.Operation.Kind, st.Operation.Status, st.Operation.Phase)
			if st.Operation.Error != "" {
				fmt.Fprintf(stdout, "Error:        %s\n", st.Operation.Error)
			}
		}
	}
	if c != nil {
		fmt.Fprintf(stdout, "Container:    %s  %s\n", c.Name, c.State)
		if c.SnapshotImage() != "" {
			fmt.Fprintf(stdout, "Source:       snapshot %s\n", c.SnapshotImage())
		}
	} else if ferr != nil {
		fmt.Fprintf(stdout, "Container:    %v\n", ferr)
	} else {
		fmt.Fprintf(stdout, "Container:    not created\n")
	}
	fmt.Fprintln(stdout)
	fmt.Fprintln(stdout, "Upgrade:")
	switch {
	case !applied.Versioned() || !latest.Versioned():
		fmt.Fprintln(stdout, "  Image is unversioned")
		fmt.Fprintln(stdout, "  Switching to a published GHCR environment requires `agentbox upgrade --rebuild`")
	case latest.Epoch > applied.Epoch:
		fmt.Fprintln(stdout, "  Breaking environment upgrade available")
		fmt.Fprintln(stdout, "  Container rebuild required")
		fmt.Fprintln(stdout, "  Old container will be retained for rollback.")
	case latest.Revision > applied.Revision:
		fmt.Fprintln(stdout, "  Compatible in-place upgrade available")
		fmt.Fprintln(stdout, "  Container rebuild not required")
	default:
		fmt.Fprintln(stdout, "  Environment is current")
	}
	return 0
}

func cmdUpgrade(args []string, stdout, stderr io.Writer) int {
	opts := container.UpgradeOptions{}
	var pathArgs []string
	for _, a := range args {
		switch a {
		case "--rebuild":
			opts.Rebuild = true
		case "--retry":
			opts.Retry = true
		case "--overwrite-components":
			opts.OverwriteComponents = true
		default:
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
	c, err := container.Upgrade(root, entry.Profile, cfg.Image.Tag, opts, stderr)
	if err != nil {
		var grantErr *grants.FileError
		if errors.As(err, &grantErr) {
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
		fmt.Fprintf(stderr, "Agentbox: rollback failed: %v\n", err)
		return 1
	}
	fmt.Fprintf(stdout, "rolled back to %s\n", c.Name)
	return 0
}

func cmdContainer(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprintf(stderr, "Agentbox: usage: agentbox container remove --generation N [PATH]\n")
		return 2
	}
	switch args[0] {
	case "remove", "rm":
		gen, pathArgs, err := parseGenerationFlag(args[1:])
		if err != nil {
			fmt.Fprintf(stderr, "Agentbox: %v\n", err)
			return 2
		}
		root, _, entry, err := resolveManaged(pathArgs)
		if err != nil {
			fmt.Fprintf(stderr, "Agentbox: %v\n", err)
			return 1
		}
		if err := container.RemoveGeneration(root, entry.Profile, gen, stderr); err != nil {
			fmt.Fprintf(stderr, "Agentbox: %v\n", err)
			return 1
		}
		fmt.Fprintf(stdout, "removed generation %d\n", gen)
		return 0
	default:
		fmt.Fprintf(stderr, "Agentbox: unknown container command %q\n", args[0])
		return 2
	}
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
