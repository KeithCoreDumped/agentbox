// Package session runs a managed CLI inside its container via docker exec:
// env whitelist forwarding, byte-level stdio passthrough, and exit-code
// handling. See docs/design/03-session-execution.md.
package session

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"sort"
	"strings"
	"time"

	"github.com/KeithCoreDumped/agentbox/internal/config"
	"github.com/KeithCoreDumped/agentbox/internal/container"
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
// TODO(dev-order 5): wrap argv with /usr/local/bin/agentbox-exec, hold
// the exec-id flock for the session's lifetime, and wire the
// reverse-kill/reaper cancellation path (design 03 §4).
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

	args := []string{"exec", "-i", "-w", cwd, "-e", "AGENTBOX_EXEC_ID=" + execID}
	for _, kv := range passthroughEnv(environ, wl) {
		args = append(args, "-e", kv)
	}
	args = append(args, c.ID)
	args = append(args, argv...)

	// Sample the head of both streams for docker-error classification
	// while passing them through untouched. Both must be sampled: the
	// runtime's exec failure (e.g. bad -w) arrives on stdout under -i.
	var outHead, errHead cappedWriter
	cmd := exec.Command(dockerBin, args...)
	cmd.Stdin = os.Stdin
	cmd.Stdout = io.MultiWriter(os.Stdout, &outHead)
	cmd.Stderr = io.MultiWriter(os.Stderr, &errHead)
	err = cmd.Run()
	if err == nil {
		return 0, nil
	}
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) {
		// The docker client itself could not start.
		if errors.Is(err, exec.ErrNotFound) || errors.Is(err, fs.ErrNotExist) {
			return 0, &ProvisionError{Cause: "docker CLI not found in PATH"}
		}
		return 0, &ProvisionError{Cause: "docker: " + err.Error()}
	}
	code := exitErr.ExitCode()
	if isDockerExit(code) && (looksLikeDockerStderr(errHead.String()) || looksLikeDockerStderr(outHead.String())) {
		cause := firstLine(errHead.String())
		if cause == "" {
			cause = firstLine(outHead.String())
		}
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

// maxStderrSample bounds how much of each output stream is kept for
// docker-error classification; the full stream still reaches the user
// untouched (design 03 §§1,3).
const maxStderrSample = 4096

// cappedWriter retains only the first maxStderrSample bytes written to
// it. Used via io.MultiWriter so sampling never alters the passthrough.
type cappedWriter struct{ buf bytes.Buffer }

func (w *cappedWriter) Write(p []byte) (int, error) {
	if rem := maxStderrSample - w.buf.Len(); rem > 0 {
		n := len(p)
		if n > rem {
			n = rem
		}
		w.buf.Write(p[:n])
	}
	return len(p), nil
}

func (w *cappedWriter) String() string { return w.buf.String() }

// isDockerExit reports whether code is one of docker client's own
// failure codes (design 03 §3) — ambiguous with CLI exit codes, hence
// the stderr check.
func isDockerExit(code int) bool {
	return code == 125 || code == 126 || code == 127
}

// dockerStderrPrefixes identify stderr produced by the docker
// client/daemon rather than by the CLI (design 03 §3).
var dockerStderrPrefixes = []string{
	"Error response from daemon",
	"docker: Error response from daemon",
	"OCI runtime exec failed",
	`exec: "`,
}

func looksLikeDockerStderr(sample string) bool {
	s := strings.TrimSpace(sample)
	for _, p := range dockerStderrPrefixes {
		if strings.HasPrefix(s, p) {
			return true
		}
	}
	return false
}

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	return s
}
