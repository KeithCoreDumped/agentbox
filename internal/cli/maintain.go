package cli

import (
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"

	"github.com/KeithCoreDumped/agentbox/internal/config"
	"github.com/KeithCoreDumped/agentbox/internal/container"
	"github.com/KeithCoreDumped/agentbox/internal/grants"
	"github.com/KeithCoreDumped/agentbox/internal/prompt"
	"github.com/KeithCoreDumped/agentbox/internal/workspace"
)

// maintenanceOptions answers confirmations with --yes, or asks on the
// terminal (prompt.Interactive). Otherwise a needed confirmation fails
// with exit 2 (plan 261102-cli-workspace-unit §4).
func maintenanceOptions(yes bool, stderr io.Writer) container.Options {
	o := container.Options{Yes: yes}
	if !yes && prompt.Interactive() {
		o.Confirm = func(p container.Prompt) (bool, error) {
			fmt.Fprint(stderr, p.Text())
			return prompt.Ask(stderr, p.Question), nil
		}
	}
	return o
}

// maintenanceFailure maps maintenance errors to exit codes: 2 for a
// confirmation that needs --yes, 95 for configuration errors, 1 otherwise.
func maintenanceFailure(command string, err error, root string, stderr io.Writer) int {
	var need *container.ConfirmationRequiredError
	if errors.As(err, &need) {
		fmt.Fprintf(stderr, "Agentbox: %v\n", err)
		return 2
	}
	if errors.Is(err, container.ErrActiveExec) {
		fmt.Fprintf(stderr, "Agentbox: %v\n", err)
		profile := workspace.DefaultProfile
		if entries, eerr := workspace.Entries(); eerr == nil {
			if entry, ok := entries[root]; ok {
				profile = entry.Profile
			}
		}
		if res, ierr := container.InspectWorkspace(workspace.ID(root, profile)); ierr == nil {
			printSessions(stderr, container.ActiveSessions(res))
		}
		return 1
	}
	var restored *container.ReplayRestoredError
	if errors.Is(err, container.ErrDeclined) || errors.As(err, &restored) {
		fmt.Fprintf(stderr, "Agentbox: %v\n", err)
		return 1
	}
	var grantErr *grants.FileError
	var proxyErr *container.ProxyConfigError
	if errors.As(err, &grantErr) || errors.As(err, &proxyErr) {
		return configFailure(err, root, stderr)
	}
	fmt.Fprintf(stderr, "Agentbox: %s failed: %v\n", command, err)
	return 1
}

// parseMaintenanceArgs accepts PATH, --yes/-y and, when allowAll, --all.
func parseMaintenanceArgs(args []string, allowAll bool, stderr io.Writer) (paths []string, yes, all bool, code int) {
	for _, a := range args {
		switch {
		case a == "--yes" || a == "-y":
			yes = true
		case a == "--all" && allowAll:
			all = true
		case strings.HasPrefix(a, "-"):
			fmt.Fprintf(stderr, "Agentbox: unknown option %s\n", a)
			return nil, false, false, 2
		default:
			paths = append(paths, a)
		}
	}
	if all && len(paths) > 0 {
		fmt.Fprintln(stderr, "Agentbox: --all cannot be combined with PATH")
		return nil, false, false, 2
	}
	return paths, yes, all, 0
}

// cmdUpgrade implements `agentbox upgrade [PATH|--all] [--yes]` (plan
// 261102-container-replacement §2): pull the configured image and its
// environment manifest, migrate earlier-version state, then migrate in
// place or create a new system environment across epochs. With --all every
// workspace's plan is shown and confirmed once.
func cmdUpgrade(args []string, stdout, stderr io.Writer) int {
	pathArgs, yes, all, code := parseMaintenanceArgs(args, true, stderr)
	if code != 0 {
		return code
	}
	var root string
	var entry workspace.Entry
	if !all {
		var err error
		root, _, entry, err = resolveManaged(pathArgs)
		if err != nil {
			fmt.Fprintf(stderr, "Agentbox: %v\n", err)
			return 1
		}
	}
	cfg, cfgErr := config.Load()
	if cfgErr != nil {
		return configFailure(cfgErr, root, stderr)
	}
	ref := cfg.Image.Ref()
	if err := container.PullImageAndRelease(ref, stderr); err != nil {
		fmt.Fprintf(stderr, "Agentbox: upgrade failed: %v\n", err)
		return 1
	}
	if cfg.Proxy != nil {
		if err := container.PullImage(cfg.Proxy.Ref(), stderr); err != nil {
			fmt.Fprintf(stderr, "Agentbox: warning: proxy image pull failed: %v\n", err)
		}
	}
	opts := maintenanceOptions(yes, stderr)
	if !all {
		return upgradeOne(root, entry.Profile, ref, opts, stdout, stderr)
	}
	return maintainAll("upgrade", "Upgrade", yes, opts, stdout, stderr,
		func(r, profile string) (*container.Plan, error) { return container.PlanUpgrade(r, profile, ref) },
		func(r, profile string, o container.Options) int {
			return upgradeOne(r, profile, ref, o, stdout, stderr)
		})
}

// cmdPull implements `agentbox pull` (plan 261107-image-pull §2): pull the
// configured base image, its environment manifest and, when [proxy] is
// set, the sidecar image. Unlike upgrade, a failed pull is an error even
// when the image is present locally. No workspace, state or container is
// touched.
func cmdPull(args []string, stdout, stderr io.Writer) int {
	if len(args) > 0 {
		fmt.Fprintln(stderr, "Agentbox: pull takes no arguments")
		return 2
	}
	cfg, err := config.Load()
	if err != nil {
		return configFailure(err, "", stderr)
	}
	ref := cfg.Image.Ref()
	if err := container.PullImage(ref, stderr); err != nil {
		fmt.Fprintf(stderr, "Agentbox: pull failed: pull %s: %v\n", ref, err)
		return 1
	}
	pulled := []string{ref}
	if err := container.PullRelease(ref, stderr); err != nil {
		fmt.Fprintf(stderr, "Agentbox: pull failed: %v\n", err)
		return 1
	}
	// Only a versioned image's manifest is known to be pulled here; for an
	// unversioned one PullRelease notes a missing env image on stderr.
	if container.ImageVersion(ref).Versioned() {
		pulled = append(pulled, container.EnvManifestRef(ref))
	}
	if cfg.Proxy != nil {
		proxyRef := cfg.Proxy.Ref()
		if err := container.PullImage(proxyRef, stderr); err != nil {
			fmt.Fprintf(stderr, "Agentbox: pull failed: pull %s: %v\n", proxyRef, err)
			return 1
		}
		pulled = append(pulled, proxyRef)
	}
	for _, r := range pulled {
		fmt.Fprintf(stdout, "Pulled %s\n", r)
	}
	return 0
}

// maintainAll runs a maintenance command on every managed workspace: it
// shows every plan, confirms once for all of them (plan
// 261102-cli-workspace-unit §4), then runs each workspace with the
// confirmations already given.
func maintainAll(command, verb string, yes bool, opts container.Options, stdout, stderr io.Writer,
	planFn func(root, profile string) (*container.Plan, error),
	runFn func(root, profile string, o container.Options) int) int {
	entries, err := workspace.Entries()
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	roots := make([]string, 0, len(entries))
	for r := range entries {
		roots = append(roots, r)
	}
	sort.Strings(roots)
	plans := map[string]*container.Plan{}
	var prompts []container.Prompt
	failed := 0
	for _, r := range roots {
		fmt.Fprintf(stdout, "Workspace: %s\n", r)
		plan, err := planFn(r, entries[r].Profile)
		if err != nil {
			fmt.Fprintf(stdout, "  cannot %s: %v\n", command, err)
			failed++
			continue
		}
		if plan.Busy() {
			// Planning tolerates sessions; applying does not.
			fmt.Fprintf(stdout, "  cannot %s: %v\n", command, container.ErrActiveExec)
			failed++
			continue
		}
		plans[r] = plan
		for _, a := range plan.Actions {
			fmt.Fprintf(stdout, "  %s\n", a)
		}
		prompts = append(prompts, plan.Prompts...)
	}
	var estimate container.ReplacementEstimate
	for _, p := range prompts {
		if e := p.Estimate; e != nil {
			estimate.Tmp += e.Tmp
			estimate.TmpUnknown = estimate.TmpUnknown || e.TmpUnknown
			estimate.Other += e.Other
			estimate.Snapshot += e.Snapshot
			estimate.Space = max(estimate.Space, e.Space)
			estimate.Free = max(estimate.Free, e.Free)
		}
	}
	if estimate.Space > 0 {
		fmt.Fprintln(stdout, "Total data for container replacements (temporary space is peak):")
		for _, line := range estimate.Items() {
			fmt.Fprintf(stdout, "  %s\n", line)
		}
	}

	keys := map[string]bool{}
	if len(prompts) > 0 && !yes {
		summary := container.Prompt{Kind: "all", Summary: "The " + command + " needs these confirmations:", Question: fmt.Sprintf("%s %d workspaces?", verb, len(plans))}
		for _, p := range prompts {
			summary.Items = append(summary.Items, strings.ReplaceAll(strings.TrimRight(p.Text(), "\n"), "\n", "\n  ")+" -> "+p.Question)
		}
		if opts.Confirm == nil {
			fmt.Fprintf(stderr, "Agentbox: %v\n", &container.ConfirmationRequiredError{Prompt: summary})
			return 2
		}
		ok, err := opts.Confirm(summary)
		if err != nil || !ok {
			fmt.Fprintf(stderr, "Agentbox: %v\n", container.ErrDeclined)
			return 1
		}
		for _, p := range prompts {
			keys[p.Key()] = true
		}
	}
	for _, r := range roots {
		if plans[r] == nil {
			continue
		}
		fmt.Fprintf(stdout, "Workspace: %s\n", r)
		o := container.Options{Yes: yes, Confirm: container.AcceptKeys(keys, opts.Confirm)}
		if runFn(r, entries[r].Profile, o) != 0 {
			failed++
		}
	}
	fmt.Fprintf(stdout, "Processed %d workspaces: %d succeeded, %d failed or busy\n", len(roots), len(roots)-failed, failed)
	if failed > 0 {
		return 1
	}
	return 0
}

func upgradeOne(root, profile, ref string, opts container.Options, stdout, stderr io.Writer) int {
	c, err := container.Upgrade(root, profile, ref, opts, stderr)
	if err != nil {
		return maintenanceFailure("upgrade", err, root, stderr)
	}
	if c == nil {
		fmt.Fprintf(stdout, "%s: container not created; it is created from the current image on first use\n", root)
		return 0
	}
	fmt.Fprintf(stdout, "upgraded %s (%s)\n", c.Name, container.AppliedVersion(c.WorkspaceID(), *c))
	return 0
}

// cmdReset implements `agentbox reset [PATH] [--yes]`: a new container
// from the current image and grant, discarding the writable layer after
// confirmation (none when the container is already gone).
func cmdReset(args []string, out, errout io.Writer) int {
	paths, yes, _, code := parseMaintenanceArgs(args, false, errout)
	if code != 0 {
		return code
	}
	root, _, e, err := resolveManaged(paths)
	if err != nil {
		fmt.Fprintf(errout, "Agentbox: %v\n", err)
		return 1
	}
	cfg, err := config.Load()
	if err != nil {
		return configFailure(err, root, errout)
	}
	c, err := container.Reset(root, e.Profile, cfg.Image.Ref(), maintenanceOptions(yes, errout), errout)
	if err != nil {
		return maintenanceFailure("reset", err, root, errout)
	}
	fmt.Fprintf(out, "reset %s\n", c.Name)
	return 0
}

// runAll keeps processing other managed workspaces after a busy or failed
// one. Commands that need one summarized confirmation (upgrade --all) plan
// first instead.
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
	for _, a := range flags {
		if !strings.HasPrefix(a, "-") {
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
