package cli

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"text/tabwriter"

	"github.com/KeithCoreDumped/agentbox/internal/container"
	"github.com/KeithCoreDumped/agentbox/internal/grants"
	"github.com/KeithCoreDumped/agentbox/internal/workspace"
)

const grantUsage = "usage: agentbox grant path|show|edit|check|apply [PATH|--all]"

func cmdGrant(args []string, stdout, stderr io.Writer) int {
	if len(args) < 1 {
		fmt.Fprintln(stderr, grantUsage)
		return 2
	}
	verb, rest := args[0], args[1:]
	var one func(root, profile string, stdout, stderr io.Writer) int
	allowAll := false
	switch verb {
	case "path":
		one = func(root, profile string, stdout, _ io.Writer) int {
			fmt.Fprintln(stdout, grants.FilePath(root, profile))
			return 0
		}
	case "show":
		one = grantShow
	case "edit":
		one = grantEdit
	case "check":
		one, allowAll = grantCheck, true
	case "apply":
		return cmdGrantApply(rest, stdout, stderr)
	default:
		fmt.Fprintln(stderr, grantUsage)
		return 2
	}
	single := func(a []string, stdout, stderr io.Writer) int {
		for _, x := range a {
			if strings.HasPrefix(x, "-") {
				fmt.Fprintf(stderr, "Agentbox: unknown option %s\n%s\n", x, grantUsage)
				return 2
			}
		}
		if len(a) > 1 {
			fmt.Fprintln(stderr, grantUsage)
			return 2
		}
		root, _, entry, err := resolveManaged(a)
		if err != nil {
			fmt.Fprintf(stderr, "Agentbox: %v\n", err)
			return 1
		}
		profile := entry.Profile
		if profile == "" {
			profile = workspace.DefaultProfile
		}
		return one(root, profile, stdout, stderr)
	}
	if allowAll {
		if code, handled := runAll(rest, stdout, stderr, single); handled {
			return code
		}
	}
	return single(rest, stdout, stderr)
}

// findContainer resolves the active container; a container removed outside
// Agentbox is reported as an error. Tests replace it.
var findContainer = func(root, profile string) (*container.Info, error) {
	return container.Find(workspace.ID(root, profile))
}

// checkGrantFile validates the grant like create does: syntax, paths,
// platform support and the [proxy] configuration network = "proxy" needs.
// It returns the parsed grant and 0, or the exit code after reporting.
// Without Docker the platform part is a warning.
func checkGrantFile(root, profile string, c *container.Info, stderr io.Writer) (grants.Grant, int) {
	path := grants.FilePath(root, profile)
	g, err := grants.LoadWithConda(root, profile, container.RecordedCondaPrefix(c))
	if err != nil {
		fmt.Fprintf(stderr, "Agentbox: grant error: %v\n", err)
		return g, 95
	}
	if err := container.CheckGrantRequirements(g); err != nil {
		var proxyErr *container.ProxyConfigError
		if errors.As(err, &proxyErr) {
			fmt.Fprintf(stderr, "Agentbox: grant error: %s: %v\n", path, err)
			return g, 95
		}
		fmt.Fprintf(stderr, "agentbox: warning: %s: cannot check platform support: %v\n", path, err)
	}
	return g, 0
}

func grantCheck(root, profile string, stdout, stderr io.Writer) int {
	c, err := findContainer(root, profile)
	if err != nil && !errors.Is(err, container.ErrActiveMissing) {
		fmt.Fprintf(stderr, "agentbox: warning: cannot inspect the container: %v\n", err)
	}
	g, code := checkGrantFile(root, profile, c, stderr)
	if code != 0 {
		return code
	}
	if err := grants.CheckRemoteFiles(g.Remote); err != nil {
		fmt.Fprintf(stderr, "Agentbox: grant error: %v\n", err)
		return 95
	}
	fmt.Fprintf(stdout, "grant valid: %s\n", grants.FilePath(root, profile))
	return 0
}

// grantShow prints the file, the host-derived resources, and whether each
// item is in effect in the container.
func grantShow(root, profile string, stdout, stderr io.Writer) int {
	path := grants.FilePath(root, profile)
	fmt.Fprintf(stdout, "# file: %s\n", path)
	data, err := os.ReadFile(path)
	switch {
	case errors.Is(err, os.ErrNotExist):
		fmt.Fprintln(stdout, "# (absent; empty grant)")
	case err != nil:
		fmt.Fprintf(stderr, "Agentbox: %v\n", err)
		return 1
	default:
		data = grants.RedactPasswords(data)
		stdout.Write(data)
		if len(data) > 0 && data[len(data)-1] != '\n' {
			fmt.Fprintln(stdout)
		}
	}
	fmt.Fprintln(stdout)
	c, ferr := findContainer(root, profile)
	if ferr != nil {
		fmt.Fprintf(stdout, "Container: %v\n", ferr)
		c = nil
	} else if c == nil {
		fmt.Fprintln(stdout, "Container: not created (the grant applies when it is created)")
	} else {
		fmt.Fprintf(stdout, "Container: %s (%s)\n", c.Name, c.State)
	}
	g, code := checkGrantFile(root, profile, c, stderr)
	if code != 0 {
		return code
	}
	tw := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
	items := container.GrantItems(g, c)
	for _, host := range []bool{false, true} {
		if host {
			fmt.Fprintln(tw, "\nHost-derived\t\t")
		} else {
			fmt.Fprintln(tw, "Grant\t\t")
		}
		for _, it := range items {
			if it.Host != host {
				continue
			}
			applied := "applied: " + it.Applied
			if it.Applied == "each session" || it.Applied == "not created" {
				applied = it.Applied
			}
			fmt.Fprintf(tw, "  %s\t%s\t%s\n", it.Key, it.Value, applied)
		}
	}
	tw.Flush()
	return 0
}

// grantEdit writes the template when the file is missing, opens the editor,
// checks the result and, for an existing container that needs replacing,
// offers to apply it.
func grantEdit(root, profile string, stdout, stderr io.Writer) int {
	if !requireTerminal("agentbox grant path", stderr) {
		return 2
	}
	path, _, err := grants.Init(root, profile)
	if err != nil {
		fmt.Fprintf(stderr, "Agentbox: cannot create grant template: %v\n", err)
		return 1
	}
	before, after, code := editFile(path, stderr)
	if code != 0 {
		return code
	}
	if bytes.Equal(before, after) {
		fmt.Fprintln(stdout, "no changes")
		return 0
	}
	c, ferr := findContainer(root, profile)
	if ferr != nil && !errors.Is(ferr, container.ErrActiveMissing) {
		fmt.Fprintf(stderr, "agentbox: warning: cannot inspect the container: %v\n", ferr)
	}
	g, code := checkGrantFile(root, profile, c, stderr)
	if code != 0 {
		return code
	}
	if err := grants.CheckRemoteFiles(g.Remote); err != nil {
		fmt.Fprintf(stderr, "Agentbox: grant error: %v\n", err)
		return 95
	}
	fmt.Fprintf(stdout, "grant valid: %s\n", path)
	fmt.Fprintln(stdout, "Session list changes apply on the next exec. Resource changes to an existing container require `agentbox grant apply`.")
	state, err := grantApplyState(root, profile)
	if err != nil {
		fmt.Fprintf(stderr, "Agentbox: cannot tell whether the container needs the change: %v\nhint: run `agentbox grant apply` to apply it\n", err)
		return 1
	}
	switch state.need {
	case grantNotCreated:
		fmt.Fprintln(stdout, "The container is not created; the grant will apply when the container is created.")
	case grantInEffect:
		fmt.Fprintln(stdout, "The container needs no change; session settings such as permission apply on the next session.")
	case grantNeedsContainer, grantInPlace:
		if state.busy {
			grantEditBusy(root, profile, state, stdout)
			return 0
		}
		question := "Apply now? This creates a new container and keeps its writable layer."
		if state.need == grantInPlace {
			question = "Apply now? This reconnects the container's network in place; the container is kept."
		}
		if !confirmVerb(question, stderr) {
			fmt.Fprintln(stdout, "Not applied; run `agentbox grant apply` later.")
			return 0
		}
		return runApplyGrant(root, profile, maintenanceOptions(false, stderr), stdout, stderr)
	}
	return 0
}

// grantEditBusy reports a grant that needs a new container while sessions
// hold the workspace: the edit is saved, applying waits for the sessions.
func grantEditBusy(root, profile string, state grantApplyStatus, stdout io.Writer) {
	if state.resume {
		fmt.Fprintln(stdout, "An unfinished `agentbox grant apply` needs to be resumed.")
	} else if state.need == grantInPlace {
		fmt.Fprintf(stdout, "The container's network needs reconnecting to apply the grant: %s.\n", strings.Join(state.changes, ", "))
	} else {
		fmt.Fprintf(stdout, "The container needs replacing to apply the grant: %s.\n", strings.Join(state.changes, ", "))
	}
	fmt.Fprintln(stdout, "Not applied: the workspace has an active session.")
	if sessions := workspaceSessions(root, profile); len(sessions) > 0 {
		fmt.Fprintln(stdout, "Active sessions:")
		for _, s := range sessions {
			fmt.Fprintln(stdout, "  "+sessionLine(s))
		}
	}
	fmt.Fprintln(stdout, "End the sessions, then run `agentbox grant apply`.")
}

// cmdGrantApply implements `agentbox grant apply [PATH|--all] [--yes]`.
func cmdGrantApply(args []string, stdout, stderr io.Writer) int {
	pathArgs, yes, all, code := parseMaintenanceArgs(args, true, stderr)
	if code != 0 {
		return code
	}
	if len(pathArgs) > 1 {
		fmt.Fprintln(stderr, grantUsage)
		return 2
	}
	opts := maintenanceOptions(yes, stderr)
	if all {
		return maintainAll("grant apply", "Apply grants to", yes, opts, stdout, stderr,
			planApplyGrant,
			func(root, profile string, o container.Options) int {
				return grantApply(root, profile, o, stdout, stderr)
			})
	}
	root, _, entry, err := resolveManaged(pathArgs)
	if err != nil {
		fmt.Fprintf(stderr, "Agentbox: %v\n", err)
		return 1
	}
	profile := entry.Profile
	if profile == "" {
		profile = workspace.DefaultProfile
	}
	return grantApply(root, profile, opts, stdout, stderr)
}

func grantApply(root, profile string, opts container.Options, stdout, stderr io.Writer) int {
	c, ferr := findContainer(root, profile)
	if ferr != nil && !errors.Is(ferr, container.ErrActiveMissing) {
		fmt.Fprintf(stderr, "agentbox: warning: cannot inspect the container: %v\n", ferr)
	}
	if _, code := checkGrantFile(root, profile, c, stderr); code != 0 {
		return code
	}
	return runApplyGrant(root, profile, opts, stdout, stderr)
}

func runApplyGrant(root, profile string, opts container.Options, stdout, stderr io.Writer) int {
	res, err := applyGrant(root, profile, opts, stderr)
	if err != nil {
		return maintenanceFailure("grant apply", err, root, stderr)
	}
	switch {
	case res.NotCreated:
		fmt.Fprintln(stdout, "container not created; the grant will apply when the container is created")
	case res.Reconnected:
		name := ""
		if res.Container != nil {
			name = " to " + res.Container.Name
		}
		fmt.Fprintf(stdout, "grant applied in place%s (network reconnected)\n", name)
	case !res.Replaced:
		fmt.Fprintln(stdout, "grant already in effect; session settings such as permission apply on the next session")
	default:
		name := ""
		if res.Container != nil {
			name = " to " + res.Container.Name
		}
		fmt.Fprintf(stdout, "grant applied%s\n", name)
	}
	// [[remote]] names are runtime authorization: push them to a running
	// container whether or not it was replaced.
	if c, err := findContainer(root, profile); err == nil && c != nil && c.Running() {
		syncSSH(*c, stderr)
	}
	return 0
}
