package shim

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/KeithCoreDumped/agentbox/internal/config"
	"github.com/KeithCoreDumped/agentbox/internal/logging"
	"github.com/KeithCoreDumped/agentbox/internal/paths"
	"github.com/KeithCoreDumped/agentbox/internal/platform"
	"github.com/KeithCoreDumped/agentbox/internal/routing"
	"github.com/KeithCoreDumped/agentbox/internal/workspace"
)

// Exit codes. 90–99 are reserved for agentbox itself so they can be told
// apart from CLI exit codes; 126/127 follow shell convention.
const (
	exitNotImplemented = 90
	exitRecursion      = 91
	exitStateError     = 93
	exitCannotExec     = 126
	exitNotFound       = 127

	// maxShimDepth bounds nested shim invocations (design 01 §4).
	maxShimDepth = 3
)

// Run executes a shim invocation: argv[0] is the managed CLI's name and
// args is the full original argv. It returns the process exit code.
//
// Host passthrough replaces this process with the real CLI
// (syscall.Exec), so it never returns on success.
func Run(role Role, argv []string) int {
	name := string(role)
	cwd, _ := os.Getwd()

	if depth := shimDepth(); depth > maxShimDepth {
		record(name, argv, cwd, "reject", "", string(routing.ReasonDepthLimit), "", "agentbox")
		fmt.Fprintf(os.Stderr, "Agentbox: shim recursion limit exceeded (AGENTBOX_SHIM_DEPTH=%d)\n", depth)
		return exitRecursion
	}

	cfg, _ := config.Load() // defaults are fine if unreadable
	roots, err := workspace.ManagedRoots()
	if err != nil {
		// Fail closed: with the registry unreadable we cannot tell a
		// managed workspace from an unmanaged one, so a passthrough
		// could silently run outside the sandbox.
		record(name, argv, cwd, "reject", "", string(routing.ReasonStateError), "", "agentbox")
		fmt.Fprintf(os.Stderr, "Agentbox: cannot read workspace state: %v\n", err)
		return exitStateError
	}
	decision := routing.Decide(name, argv[1:], os.Getenv, cwd, cfg.Routing.HostCommands[name], roots)

	if decision.Mode == routing.ModeManaged {
		// Container sessions arrive at dev-order 3. Fail closed: running
		// the host CLI here would execute outside the sandbox the user
		// asked for.
		record(name, argv, cwd, "reject", decision.Mode.String(), string(decision.Reason), decision.Workspace, "agentbox")
		fmt.Fprintf(os.Stderr, "Agentbox: managed mode is not yet implemented\n")
		return exitNotImplemented
	}
	return passthrough(name, argv, decision, cwd)
}

func shimDepth() int {
	n, _ := strconv.Atoi(os.Getenv("AGENTBOX_SHIM_DEPTH"))
	return n
}

// passthrough resolves the real host CLI and execs it, per design 01 §3.
func passthrough(name string, argv []string, d routing.Decision, cwd string) int {
	self, _ := os.Executable()
	dirs := sanitizePath(os.Getenv("PATH"), paths.ShimDir())
	real := resolveCLI(name, dirs, self)
	if real == "" {
		record(name, argv, cwd, "passthrough", routing.ModeHost.String(), string(d.Reason), d.Workspace, "cli")
		// Behave like the shell's command-not-found: bare message, no
		// Agentbox prefix, exit 127 (design 01 §3).
		fmt.Fprintf(os.Stderr, "%s: command not found\n", name)
		return exitNotFound
	}

	record(name, argv, cwd, "passthrough", routing.ModeHost.String(), string(d.Reason), d.Workspace, "")
	env := childEnv(os.Environ(), strings.Join(dirs, string(os.PathListSeparator)), shimDepth())
	if err := platform.ExecReplace(real, argv, env); err != nil {
		fmt.Fprintf(os.Stderr, "Agentbox: cannot execute %s: %v\n", real, err)
		return exitCannotExec
	}
	return exitNotFound // unreachable on success
}

// record writes one invocation record to the execution log. For host
// passthrough this is the single "start" record allowed, since after
// exec there is no process left to log the exit (design 01 §3). Logging
// failures are ignored by design — they must never break a CLI call.
func record(name string, argv []string, cwd, event, mode, reason, ws, errCategory string) {
	e := logging.Event{
		Event:     event,
		CLI:       name,
		Mode:      mode,
		Reason:    reason,
		Cwd:       cwd,
		Workspace: ws,
		ArgShape:  logging.ArgShape(argv[1:]),
		Argc:      len(argv) - 1,
	}
	if errCategory != "" {
		e.ErrorCategory = &errCategory
	}
	_ = logging.Append(e)
}

// sanitizePath drops the private shim directory from a PATH list,
// comparing canonical paths so symlinked spellings cannot smuggle it
// back in (design 01 §3).
func sanitizePath(pathEnv, shimDir string) []string {
	canonShim := canonicalDir(shimDir)
	var out []string
	for _, dir := range filepath.SplitList(pathEnv) {
		if dir != "" && canonicalDir(dir) == canonShim {
			continue
		}
		out = append(out, dir)
	}
	return out
}

func canonicalDir(dir string) string {
	if r, err := filepath.EvalSymlinks(dir); err == nil {
		dir = r
	}
	if a, err := filepath.Abs(dir); err == nil {
		dir = a
	}
	return filepath.Clean(dir)
}

// resolveCLI returns the first executable candidate named `name` in dirs
// that is not the same file as the agentbox binary itself (os.SameFile
// also catches hardlinks and symlink chains — design 01 §4). PATH is
// re-parsed on every invocation; no path is cached.
func resolveCLI(name string, dirs []string, self string) string {
	selfFI, err := os.Stat(self)
	if err != nil {
		selfFI = nil
	}
	for _, dir := range dirs {
		cand := filepath.Join(dir, name)
		fi, err := os.Stat(cand)
		if err != nil || !fi.Mode().IsRegular() || fi.Mode().Perm()&0o111 == 0 {
			continue
		}
		if selfFI != nil && os.SameFile(fi, selfFI) {
			continue
		}
		return cand
	}
	return ""
}

// childEnv builds the environment for the exec'd real CLI: PATH replaced
// with the sanitized list, AGENTBOX_MODE removed so an override cannot
// leak into the session, and AGENTBOX_SHIM_DEPTH replaced with the
// incremented counter (never duplicated) so a nested shim still dies at
// the limit (design 01 §4).
func childEnv(env []string, path string, depth int) []string {
	out := make([]string, 0, len(env)+2)
	seenPath := false
	for _, kv := range env {
		key := kv
		if i := strings.IndexByte(kv, '='); i >= 0 {
			key = kv[:i]
		}
		switch key {
		case "PATH":
			out = append(out, "PATH="+path)
			seenPath = true
		case "AGENTBOX_MODE", "AGENTBOX_SHIM_DEPTH":
			// stripped; SHIM_DEPTH is re-appended below with d+1
		default:
			out = append(out, kv)
		}
	}
	if !seenPath {
		out = append(out, "PATH="+path)
	}
	out = append(out, "AGENTBOX_SHIM_DEPTH="+strconv.Itoa(depth+1))
	return out
}
