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
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"sort"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/KeithCoreDumped/agentbox/internal/config"
	"github.com/KeithCoreDumped/agentbox/internal/container"
	"github.com/KeithCoreDumped/agentbox/internal/fslock"
	"github.com/KeithCoreDumped/agentbox/internal/paths"
)

// dockerBin names the docker CLI; tests point it at a stub.
var dockerBin = "docker"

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
// forwarded one -e at a time, and the child's exit code is returned
// unchanged. A non-nil error means provisioning/docker failed — the CLI
// never ran; *ProvisionError distinguishes it from a CLI exit.
//
// No TTY is allocated: AionCore speaks NDJSON over piped stdio and a TTY
// would inject ANSI/line-editing bytes (design 03 §1).
//
// Cancellation (design 03 §4): the session holds an exec-id flock for its
// whole lifetime — the kernel releases it on any exit, SIGKILL included,
// which is what the per-container reaper blocks on. On TERM/INT/HUP the
// shim additionally runs the reverse-kill fast path before exiting.
func Exec(c container.Info, execID, cwd string, argv, environ []string, wl config.EnvPassthrough) (int, error) {
	if len(argv) == 0 || argv[0] == "" {
		return 0, &ProvisionError{Cause: "empty command"}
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
	lockPath := filepath.Join(paths.RunDir(c.Name), "exec", execID+".lock")
	unlock, err := fslock.Lock(lockPath)
	if err != nil {
		return 0, &ProvisionError{Cause: "exec lock: " + err.Error()}
	}
	defer func() {
		_ = unlock()
		_ = os.Remove(lockPath)
	}()

	args := []string{"exec", "-i", "-w", cwd, "-e", "AGENTBOX_EXEC_ID=" + execID}
	for _, kv := range passthroughEnv(environ, wl) {
		args = append(args, "-e", kv)
	}
	// The in-container wrapper puts the real CLI in its own process group
	// and records its PID for the --kill path (design 03 §4).
	args = append(args, c.ID, container.GuestExecBin, "--")
	args = append(args, argv...)

	// Sample the head of both streams for docker-error classification
	// while passing them through untouched. Both must be sampled: the
	// runtime's exec failure (e.g. bad -w) arrives on stdout under -i.
	var outHead, errHead container.SampleWriter
	cmd := exec.Command(dockerBin, args...)
	cmd.Stdin = os.Stdin
	cmd.Stdout = io.MultiWriter(os.Stdout, &outHead)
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
// (design 03 §2): PATH/HOME/SHELL/NODE_OPTIONS would corrupt the
// container environment, and AGENTBOX_* is fixed at docker create.
var envNever = map[string]bool{
	"PATH":         true,
	"HOME":         true,
	"NODE_OPTIONS": true,
	"SHELL":        true,
}

const envNeverPrefix = "AGENTBOX_"

// passthroughEnv selects K=V strings from environ per the whitelist —
// exact keys plus prefix matches, minus the never-forward list. Sorted
// for deterministic docker exec argv. Values never reach the log
// (design 03 §2).
func passthroughEnv(environ []string, wl config.EnvPassthrough) []string {
	var out []string
	for _, kv := range environ {
		key, _, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		if envNever[key] || strings.HasPrefix(key, envNeverPrefix) {
			continue
		}
		if envAllowed(key, wl) {
			out = append(out, kv)
		}
	}
	sort.Strings(out)
	return out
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
