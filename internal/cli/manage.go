package cli

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/KeithCoreDumped/agentbox/internal/config"
	"github.com/KeithCoreDumped/agentbox/internal/container"
	"github.com/KeithCoreDumped/agentbox/internal/envstate"
	"github.com/KeithCoreDumped/agentbox/internal/grants"
	"github.com/KeithCoreDumped/agentbox/internal/homes"
	"github.com/KeithCoreDumped/agentbox/internal/platform"
	"github.com/KeithCoreDumped/agentbox/internal/prompt"
	"github.com/KeithCoreDumped/agentbox/internal/tools"
	"github.com/KeithCoreDumped/agentbox/internal/workspace"
)

// startWorkspace provisions the container for `manage`'s "create now";
// tests replace it.
var startWorkspace = container.StartWorkspace

// cmdManage implements `agentbox manage [PATH]` (plan
// 261102-cli-workspace-unit §3.2): canonicalize, reject unshareable
// paths, register the workspace and write the grant template. The
// container is created on the first session or `agentbox exec`; in a
// terminal the user may create it now.
func cmdManage(args []string, stdout, stderr io.Writer) int {
	if len(args) > 1 || (len(args) == 1 && strings.HasPrefix(args[0], "-")) {
		fmt.Fprintf(stderr, "Agentbox: usage: agentbox manage [PATH]\n")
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

	profile := workspace.DefaultProfile
	id := workspace.ID(canonical, profile)
	st, err := envstate.Load(id)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	} else if st != nil {
		if err := container.CheckWritable(id); err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
	}
	created, err := workspace.Manage(canonical, profile)
	if err != nil {
		fmt.Fprintf(stderr, "Agentbox: cannot update workspace state: %v\n", err)
		return 1
	}
	if abs, err := workspace.AbsClean(target); err == nil && abs != canonical {
		fmt.Fprintf(stderr, "Agentbox: using canonical path %s\n", canonical)
	}
	if sensitive := grants.SensitiveHomeDir(canonical, home); sensitive != "" {
		fmt.Fprintf(stderr, "Agentbox: warning: workspace %s is in sensitive host directory %s and is writable by its container\n", canonical, sensitive)
	}
	if !created {
		// A newly registered path keeps its journal for the session,
		// `agentbox exec` or "create now" below to resume or report.
		if err := container.PendingOperation(st); err != nil {
			fmt.Fprintf(stderr, "Agentbox: %s (id %s): %s\n", canonical, shortID(id), pendingDetail(err))
			return 1
		}
		fmt.Fprintf(stdout, "%s is already managed (id %s)\n", canonical, shortID(id))
		return 0
	}
	fmt.Fprintf(stdout, "Managed %s (id %s)\n", canonical, shortID(id))
	grantPath, made, err := grants.Init(canonical, profile)
	if err != nil {
		fmt.Fprintf(stderr, "Agentbox: cannot create grant template: %v\n", err)
		return 1
	}
	if made {
		fmt.Fprintf(stdout, "Grant: %s\n", tildePath(grantPath))
	} else {
		summary := grants.Summary(grantPath, canonical)
		fmt.Fprintf(stdout, "Grant: %s (existing, modified %s)\n", tildePath(grantPath), summary.Modified.Format("2006-01-02 15:04"))
		if summary.Err != nil {
			fmt.Fprintf(stderr, "agentbox: grant error: %v\n", summary.Err)
		} else {
			fmt.Fprintf(stdout, "  %d mounts, %d devices, gpu %s\n", len(summary.Grant.Mounts), len(summary.Grant.Devices), container.ExpectedGPU(summary.Grant.GPU))
			if c, err := container.Find(id); err == nil && c != nil && c.GrantsDigest() != summary.Digest {
				fmt.Fprintln(stdout, "The grant differs from the existing container; run `agentbox grant apply` to apply it")
			}
		}
	}
	if c, err := container.Find(id); err == nil && c != nil {
		// A container left from an older install is reused as is.
		return 0
	}
	fmt.Fprintln(stdout, "The container is created on the first claude/codex/grok or `agentbox exec` run;")
	fmt.Fprintln(stdout, "edit the grant before then (agentbox grant edit) to add mounts or devices.")
	if !prompt.Interactive() || !prompt.Ask(stderr, "Create the container now?") {
		return 0
	}
	cfg, cfgErr := config.Load()
	if cfgErr != nil {
		return configFailure(cfgErr, canonical, stderr)
	}
	if _, _, err := startWorkspace(canonical, profile, cfg.Image.Ref(), stderr); err != nil {
		if errors.Is(err, tools.ErrInterrupted) {
			fmt.Fprintf(stderr, "Agentbox: tool download interrupted; nothing was published\nhint: %s\n", tools.MirrorHint)
			return 130
		}
		var grantErr *grants.FileError
		var proxyErr *container.ProxyConfigError
		if errors.As(err, &grantErr) || errors.As(err, &proxyErr) {
			return configFailure(err, canonical, stderr)
		}
		// Another operation's journal names its own recovery command;
		// reset does not finish it.
		if errors.Is(err, container.ErrPendingOperation) {
			fmt.Fprintf(stderr, "Agentbox: %s (id %s): %s\n", canonical, shortID(id), pendingDetail(err))
			return 1
		}
		fmt.Fprintf(stderr, "Agentbox: cannot create the container: %v\nThe workspace stays managed; run `agentbox reset %s` to retry.\n", err, tildePath(canonical))
		return 1
	}
	return 0
}
