// Package session runs a managed CLI inside its container via docker exec:
// env whitelist forwarding, byte-level stdio passthrough, and exit-code
// handling. See docs/design/03-session-execution.md.
package session

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"sort"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/KeithCoreDumped/agentbox/internal/auxfiles"
	"github.com/KeithCoreDumped/agentbox/internal/config"
	"github.com/KeithCoreDumped/agentbox/internal/container"
	"github.com/KeithCoreDumped/agentbox/internal/paths"
	"github.com/KeithCoreDumped/agentbox/internal/rundir"
	"golang.org/x/term"
)

// dockerBin names the docker CLI; tests point it at a stub.
var dockerBin = "docker"

// isTerminal reports whether f is a real terminal. A char-device check is
// not enough: /dev/null would pass and docker would reject -t
// (design 03 §1.1). Tests override it.
var isTerminal = func(f *os.File) bool { return term.IsTerminal(int(f.Fd())) }

// ProvisionError is a failure to start the session inside the container —
// a docker client/daemon error or a container that is not running —
// as opposed to the CLI itself exiting non-zero (design 03 §§3,5).
type ProvisionError struct {
	Cause string
}

func (e *ProvisionError) Error() string { return e.Cause }

// NewExecID returns a random session identifier, passed to the container
// as AGENTBOX_EXEC_ID and recorded in the execution log.
func NewExecID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("exec-%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(b[:])
}

// Exec runs argv inside c with cwd as the working directory (design 03 §1):
// stdin/stdout/stderr pass through untouched, whitelisted env vars are
// forwarded one -e NAME at a time, and the child's exit code is returned
// unchanged. extraEnv holds Agentbox-generated K=V pairs (e.g. the Codex
// bridge key) that bypass the caller whitelist but travel the same way;
// each must be non-empty. A non-nil error means provisioning/docker failed — the CLI
// never ran; *ProvisionError distinguishes it from a CLI exit.
//
// A TTY is allocated only when the shim's stdin and stdout are both
// terminals — a user running the CLI from a shell. AionCore always pipes
// stdio (NDJSON), where a TTY would inject ANSI/line-editing bytes; its
// argv is unchanged (design 03 §1.1).
//
// Cancellation (design 03 §4): the session holds an exec-id flock for its
// whole lifetime — the kernel releases it on any exit, SIGKILL included,
// which is what the per-container reaper blocks on. On TERM/INT/HUP the
// shim additionally runs the reverse-kill fast path before exiting.
func Exec(c container.Info, execID, cwd string, argv, environ []string, wl config.EnvPassthrough, extraEnv []string) (int, error) {
	return execSession(c, execID, cwd, argv, environ, wl, extraEnv, false, nil)
}
func ExecHeld(c container.Info, execID, cwd string, argv, environ []string, wl config.EnvPassthrough, extraEnv []string) (int, error) {
	return execSession(c, execID, cwd, argv, environ, wl, extraEnv, true, nil)
}
func LockExec(runDir, id string) (func(), error) { return LockExecAs(runDir, id, "") }

// LockExecAs is LockExec recording the CLI name in the lock file, so
// commands refused by an active session can list it (CLI, exec ID and
// start time from the file's mtime).
//
// runRW is the container-writable run directory (container.Info.RunRW);
// the lock file is reached only through a handle confined to it, and a
// link or special file planted at exec/ or the lock name is replaced.
func LockExecAs(runRW, id, cli string) (func(), error) {
	// runRW itself is a host-made directory (its parent is host-only),
	// so creating it by path is safe; everything below goes through d.
	if e := os.MkdirAll(runRW, 0o700); e != nil {
		return nil, e
	}
	d, e := rundir.Open(runRW)
	if e != nil {
		return nil, e
	}
	rel := paths.GuestExecDirName + "/" + id + ".lock"
	f, e := d.Lock(rel)
	if e != nil {
		d.Close()
		return nil, e
	}
	if cli != "" {
		if f.Truncate(0) == nil {
			_, _ = f.WriteAt([]byte(cli+"\n"), 0)
		}
	}
	return func() { _ = rundir.Unlock(f); _ = d.Remove(rel); _ = d.Close() }, nil
}
func execSession(c container.Info, execID, cwd string, argv, environ []string, wl config.EnvPassthrough, extraEnv []string, held bool, report *ExecReport) (int, error) {
	if len(argv) == 0 || argv[0] == "" {
		return 0, &ProvisionError{Cause: "empty command"}
	}
	// Required values are checked before docker runs (design 03 §2.1).
	for _, kv := range extraEnv {
		if k, v, _ := strings.Cut(kv, "="); v == "" {
			return 0, &ProvisionError{Cause: "required environment variable " + k + " is empty"}
		}
	}
	// Confirm the container is running so a 125/126/127 from docker exec
	// can be attributed correctly (design 03 §3).
	running, err := container.Running(c.ID)
	if err != nil {
		return 0, &ProvisionError{Cause: err.Error()}
	}
	if !running {
		return 0, &ProvisionError{Cause: "container " + c.Name + " is not running"}
	}

	// Hold the exec-id flock until the session ends. On a clean exit the
	// file is removed; on SIGKILL only the kernel release remains, which
	// is precisely what the reaper needs to observe (design 03 §4).
	if !held {
		unlock, e := LockExec(c.RunRW(), execID)
		if e != nil {
			return 0, &ProvisionError{Cause: "exec lock: " + e.Error()}
		}
		defer unlock()
	}

	// Values never enter docker argv, which any local process can read:
	// argv carries only -e NAME and the docker client resolves each value
	// from its own environment (design 03 §2.1).
	if report == nil {
		report = &ExecReport{}
	}
	proxyEnv, e := forwardedProxyEnv(c, environ, wl, report)
	if e != nil {
		return 0, e
	}
	forwarded := append(passthroughEnv(environ, wl), proxyEnv...)
	forwarded = append(forwarded, extraEnv...)
	if c.Labels[container.LabelNetwork] == "proxy" {
		forwarded = FilterProxyEnv(forwarded)
	}
	names, clientEnv := dockerEnv(os.Environ(), forwarded)
	tty := isTerminal(os.Stdin) && isTerminal(os.Stdout)
	args := []string{"exec", "-i"}
	if tty {
		args = append(args, "-t")
	}
	args = append(args, "-w", cwd, "-e", "AGENTBOX_EXEC_ID="+execID)
	for _, name := range names {
		args = append(args, "-e", name)
	}
	// The in-container wrapper puts the real CLI in its own process group
	// and records its PID for the --kill path (design 03 §4).
	args = append(args, c.ID, container.GuestExecBin, "--")
	args = append(args, argv...)

	// Sample the head of both streams for docker-error classification
	// while passing them through untouched. Both must be sampled: the
	// runtime's exec failure (e.g. bad -w) arrives on stdout under -i.
	// Under -t the docker client must hold the terminal itself as stdout —
	// it reads the window size and tracks SIGWINCH there — so stdout is
	// not sampled and runtime exec failures go unclassified; daemon errors
	// still arrive on the sampled stderr (design 03 §1.1).
	var outHead, errHead container.SampleWriter
	cmd := exec.Command(dockerBin, args...)
	cmd.Env = clientEnv
	cmd.Stdin = os.Stdin
	if tty {
		cmd.Stdout = os.Stdout
	} else {
		cmd.Stdout = io.MultiWriter(os.Stdout, &outHead)
	}
	cmd.Stderr = io.MultiWriter(os.Stderr, &errHead)

	// Reverse-kill fast path (design 03 §4): on TERM/INT/HUP, ask the
	// in-container wrapper to kill the session's process group, then
	// drop the local docker client so this process can actually exit.
	// SIGKILL cannot be caught; the reaper covers it via the released
	// flock. Notify is registered before Start so an early signal sits
	// buffered; the watcher only starts once cmd.Process exists.
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
	var killedBy atomic.Int32
	if err := cmd.Start(); err != nil {
		signal.Stop(sigCh)
		close(sigCh)
		if errors.Is(err, exec.ErrNotFound) || errors.Is(err, fs.ErrNotExist) {
			return 0, &ProvisionError{Cause: container.ErrDockerNotFound.Error()}
		}
		return 0, &ProvisionError{Cause: "docker: " + err.Error()}
	}
	go func() {
		s, ok := <-sigCh
		if !ok {
			return
		}
		if sc, ok := s.(syscall.Signal); ok {
			killedBy.Store(int32(sc))
		}
		_ = container.KillExec(c.ID, execID)
		_ = cmd.Process.Kill()
	}()

	err = cmd.Wait()
	signal.Stop(sigCh)
	close(sigCh)
	if err == nil {
		return 0, nil
	}
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) {
		return 0, &ProvisionError{Cause: "docker: " + err.Error()}
	}
	code := exitErr.ExitCode()
	if code < 0 {
		// The local docker client was killed by a signal — typically the
		// reverse-kill path above finishing a TERM/INT/HUP. Report the
		// conventional 128+signal code.
		if s := killedBy.Load(); s > 0 {
			return 128 + int(s), nil
		}
		return 0, &ProvisionError{Cause: "docker exec terminated by signal"}
	}
	if cause := container.DockerExitCause(code, errHead.String(), outHead.String()); cause != "" {
		return 0, &ProvisionError{Cause: "docker: " + cause}
	}
	// The real CLI exited non-zero: forward the code untouched and leave
	// its stderr unmodified (design 03 §3).
	return code, nil
}

// envNever lists variables never forwarded into the container
// (design 03 §2): PATH/HOME/USER/LOGNAME/SHELL/NODE_OPTIONS would corrupt the
// container environment, and AGENTBOX_* is fixed at docker create (or,
// like AGENTBOX_CODEX_*, a Codex bridge input whose key is re-injected
// by agentbox itself). CODEX_HOME and
// CLAUDE_CONFIG_DIR would carry a host path into the Linux container
// (host Claude settings are projected by file instead, design 02 §8.3),
// and CODEX_API_KEY / CODEX_ACCESS_TOKEN would bypass the single Codex
// credential bridge (design 02 §8) — all despite matching the CODEX_ /
// CLAUDE_ prefixes. GROK_HOME / GROK_CONFIG_PATH / GROK_LOG_FILE /
// GROK_AUTH_PROVIDER_COMMAND carry host paths or host commands, and
// GROK_CONFIG is a caller overlay managed sessions do not support
// (design 02 §8.5) — despite the GROK_ prefix. Grok keys and endpoints
// (XAI_API_KEY, GROK_XAI_API_BASE_URL, ...) are forwarded like Claude's.
var envNever = map[string]bool{
	"PATH":                             true,
	"HOME":                             true,
	"USER":                             true,
	"LOGNAME":                          true,
	"NODE_OPTIONS":                     true,
	"SHELL":                            true,
	"CODEX_HOME":                       true,
	"CODEX_API_KEY":                    true,
	"CODEX_ACCESS_TOKEN":               true,
	"CLAUDE_CONFIG_DIR":                true,
	"GROK_HOME":                        true,
	"GROK_CONFIG":                      true,
	"GROK_CONFIG_PATH":                 true,
	"GROK_AUTH_PROVIDER_COMMAND":       true,
	"GROK_LOG_FILE":                    true,
	"AGY_CLI_FORCE_FILE_TOKEN_STORAGE": true,
	"AGY_CLI_DISABLE_AUTO_UPDATE":      true,
	"AGY_ACCOUNT":                      true,
	"AGY_ADC_AUTH":                     true,
	"GOOGLE_APPLICATION_CREDENTIALS":   true,
	"GOOGLE_GENAI_USE_VERTEXAI":        true,
}

var envNeverPrefixes = []string{"AGENTBOX_", "ANTIGRAVITY_", "AGY_LLM_GATEWAY_"}

func isEnvNever(key string) bool {
	if envNever[key] {
		return true
	}
	for _, p := range envNeverPrefixes {
		if strings.HasPrefix(key, p) {
			return true
		}
	}
	return false
}

// passthroughEnv selects K=V strings from environ per the whitelist —
// exact keys plus prefix matches, minus the never-forward list and any
// loopback proxy (see DroppedLoopbackProxies). Sorted
// for determinism. Values never reach the log or docker argv
// (design 03 §2).
func passthroughEnv(environ []string, wl config.EnvPassthrough) []string {
	var out []string
	for _, kv := range environ {
		key, _, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		if isEnvNever(key) {
			continue
		}
		if envAllowed(key, wl) && !loopbackProxy(kv) {
			out = append(out, kv)
		}
	}
	sort.Strings(out)
	return out
}

// DroppedLoopbackProxies returns the sorted names of whitelisted proxy
// variables that passthroughEnv withholds because they point at a
// loopback address: inside the container that is the container's own
// loopback, never the host proxy (design 03 §2.2). Names only — the
// values stay out of logs and doctor output.
func DroppedLoopbackProxies(environ []string, wl config.EnvPassthrough) []string {
	var names []string
	for _, kv := range environ {
		key, _, ok := strings.Cut(kv, "=")
		if !ok || isEnvNever(key) {
			continue
		}
		if envAllowed(key, wl) && loopbackProxy(kv) {
			names = append(names, key)
		}
	}
	sort.Strings(names)
	return names
}

// loopbackProxy reports whether kv is a *_proxy variable (any case,
// NO_PROXY excluded) whose value names a literal loopback or unspecified
// host. Only literals are recognised — no DNS lookup. A value without a
// scheme ("127.0.0.1:7890") is read as http://; an unparseable value is
// not ours to judge and is forwarded unchanged.
func loopbackProxy(kv string) bool {
	key, v, _ := strings.Cut(kv, "=")
	key = strings.ToLower(key)
	if !strings.HasSuffix(key, "_proxy") || key == "no_proxy" {
		return false
	}
	v = strings.TrimSpace(v)
	if v == "" {
		return false
	}
	if !strings.Contains(v, "://") {
		v = "http://" + v
	}
	u, err := url.Parse(v)
	if err != nil {
		return false
	}
	host := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	if host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && (ip.IsLoopback() || ip.IsUnspecified())
}

// dockerEnv builds the docker client's environment from base with each
// forwarded K=V overriding any same-named entry, and returns the sorted,
// de-duplicated names to pass as bare `-e NAME` (design 03 §2.1). A name
// absent from forwarded gets no -e, so a stray value in base never
// reaches the container.
func dockerEnv(base, forwarded []string) (names, env []string) {
	values := map[string]string{}
	for _, kv := range forwarded {
		if k, v, ok := strings.Cut(kv, "="); ok {
			values[k] = v // later entries win
		}
	}
	for _, kv := range base {
		k, _, _ := strings.Cut(kv, "=")
		if _, override := values[k]; !override {
			env = append(env, kv)
		}
	}
	for k, v := range values {
		names = append(names, k)
		env = append(env, k+"="+v)
	}
	sort.Strings(names)
	return names, env
}

func envAllowed(key string, wl config.EnvPassthrough) bool {
	for _, k := range wl.Keys {
		if key == k {
			return true
		}
	}
	for _, p := range wl.Prefixes {
		if strings.HasPrefix(key, p) {
			return true
		}
	}
	return false
}

func FilterProxyEnv(environ []string) []string {
	var out []string
	for _, kv := range environ {
		k, _, _ := strings.Cut(kv, "=")
		if !strings.HasSuffix(strings.ToLower(k), "_proxy") {
			out = append(out, kv)
		}
	}
	return out
}
func DroppedProxyEnv(c container.Info, environ []string, wl config.EnvPassthrough) []string {
	if c.Labels[container.LabelNetwork] != "proxy" {
		if proto, e := container.AppliedProtocol(c); e == nil && proto >= auxfiles.TunnelProtocol {
			return nil
		}
		return DroppedLoopbackProxies(environ, wl)
	}
	var names []string
	for _, kv := range environ {
		k, _, _ := strings.Cut(kv, "=")
		if envAllowed(k, wl) && strings.HasSuffix(strings.ToLower(k), "_proxy") {
			names = append(names, k)
		}
	}
	sort.Strings(names)
	return names
}

func ExecHeldReport(c container.Info, execID, cwd string, argv, environ []string, wl config.EnvPassthrough, extraEnv []string, report *ExecReport) (int, error) {
	return execSession(c, execID, cwd, argv, environ, wl, extraEnv, true, report)
}
