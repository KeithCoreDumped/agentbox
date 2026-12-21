package sshbridge

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/KeithCoreDumped/agentbox/internal/atomicfile"
	"github.com/KeithCoreDumped/agentbox/internal/paths"
)

// Sentinels around the probe result; rc files may print anything else.
const (
	probeBegin = "__AGENTBOX_PATH_BEGIN__"
	probeEnd   = "__AGENTBOX_PATH_END__"
)

// probeScript is fed to the remote `sh -s` on stdin, so it works under
// any remote login shell (fish, csh, ...). Everything runs inside main()
// so sh parses the whole script before any command could read stdin.
// Order (plan §5.2): non-login PATH, ~/.local/bin/agentbox, login shell,
// interactive shell (stdin /dev/null, 5 s timeout when available).
const probeScript = `main() {
found= via=
try() { case $1 in /*) [ -f "$1" ] && [ -x "$1" ] && found=$1 ;; esac; [ -n "$found" ]; }
try "$(command -v agentbox 2>/dev/null)" && via=path
[ -z "$found" ] && try "$HOME/.local/bin/agentbox" && via=default
to=
command -v timeout >/dev/null 2>&1 && to="timeout 5"
if [ -z "$found" ] && [ -n "$SHELL" ]; then
  try "$($to "$SHELL" -lc 'command -v agentbox' </dev/null 2>/dev/null | tail -n 1)" && via=login
fi
if [ -z "$found" ] && [ -n "$SHELL" ]; then
  try "$($to "$SHELL" -ic 'command -v agentbox' </dev/null 2>/dev/null | tail -n 1)" && via=interactive
fi
echo ` + probeBegin + `
if [ -n "$found" ]; then
  printf 'path=%s\n' "$found"
  printf 'via=%s\n' "$via"
  printf 'version=%s\n' "$("$found" version </dev/null 2>/dev/null | head -n 1)"
fi
echo ` + probeEnd + `
}
main </dev/null
`

// ProbeScript returns the discovery script (for tests).
func ProbeScript() string { return probeScript }

// Remote is a discovered remote agentbox.
type Remote struct {
	Host    string    `json:"host"`
	Path    string    `json:"path"`
	Version string    `json:"version,omitempty"` // first line of `agentbox version`
	Via     string    `json:"via,omitempty"`     // path|default|login|interactive
	Checked time.Time `json:"checked"`
}

// Result is the outcome of one ssh invocation.
type Result struct {
	Stdout   []byte
	Stderr   []byte
	ExitCode int
}

// Runner runs argv with stdin and returns its output and exit status. err
// is reserved for failing to run argv at all (ssh missing, context
// cancelled); a non-zero exit is reported in Result.
type Runner func(ctx context.Context, argv []string, stdin []byte) (Result, error)

// ExecRunner runs argv as a local process.
func ExecRunner(ctx context.Context, argv []string, stdin []byte) (Result, error) {
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Stdin = bytes.NewReader(stdin)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	err := cmd.Run()
	res := Result{Stdout: out.Bytes(), Stderr: errb.Bytes()}
	var ee *exec.ExitError
	if errors.As(err, &ee) && ctx.Err() == nil {
		res.ExitCode = ee.ExitCode()
		return res, nil
	}
	if err != nil {
		return res, err
	}
	return res, nil
}

// ProbeCommand is the remote command of the discovery ssh; the probe
// script follows on its stdin.
const ProbeCommand = "sh -s"

// ParseProbe extracts the result between the sentinels. found is false
// when the probe ran but found no agentbox. ok is false when no complete
// sentinel block is present.
func ParseProbe(out []byte) (r Remote, found, ok bool) {
	in := false
	for _, line := range strings.Split(string(out), "\n") {
		line = strings.TrimSuffix(line, "\r")
		switch {
		case line == probeBegin:
			in, r = true, Remote{}
		case line == probeEnd && in:
			return r, r.Path != "", true
		case in:
			k, v, _ := strings.Cut(line, "=")
			switch k {
			case "path":
				r.Path = v
			case "via":
				r.Via = v
			case "version":
				r.Version = SanitizeLine(v, 200)
			}
		}
	}
	return Remote{}, false, false
}

// Discover probes a host for agentbox in one ssh call (argv, normally
// OuterArgvVia(d, socket, ProbeCommand)), caches a found path under host
// and returns it. Failures are *Failure: KindConnect (ssh exit 255),
// KindNotFound (probe found nothing), KindIncompatible (no sentinel block).
func Discover(ctx context.Context, host string, argv []string, run Runner) (Remote, error) {
	res, err := run(ctx, argv, []byte(probeScript))
	if err != nil {
		return Remote{}, fmt.Errorf("ssh %s: %w", host, err)
	}
	r, found, ok := ParseProbe(res.Stdout)
	tail := tailText(res.Stderr, 400)
	if !ok {
		if res.ExitCode == 255 {
			return Remote{}, ExitFailure(255, tail)
		}
		return Remote{}, &Failure{Kind: KindIncompatible, Detail: "discovery probe produced no result", ExitCode: res.ExitCode, Stderr: tail}
	}
	if !found {
		return Remote{}, &Failure{Kind: KindNotFound, Detail: "probed PATH, ~/.local/bin, login and interactive shells", ExitCode: -1}
	}
	if !ValidRemotePath(r.Path) {
		return Remote{}, &Failure{Kind: KindNotFound, Detail: "found " + SanitizeLine(r.Path, 200) + ", whose characters the bridge does not pass to a remote shell; set agentbox in the [[remote]] entry", ExitCode: -1}
	}
	r.Host = host
	r.Checked = now()
	if err := store(r); err != nil {
		return r, fmt.Errorf("caching remote agentbox path: %w", err)
	}
	return r, nil
}

// ResolvePath returns the remote agentbox to run on host: explicit when
// the grant sets it, otherwise the cached path, otherwise a fresh
// discovery through argv (see Discover). Callers that fail to open a
// bridge with a cached path should Forget(host) and retry once.
func ResolvePath(ctx context.Context, host, explicit string, argv []string, run Runner) (string, error) {
	if explicit != "" {
		return explicit, nil
	}
	if r, ok := Cached(host); ok {
		return r.Path, nil
	}
	r, err := Discover(ctx, host, argv, run)
	if r.Path != "" {
		return r.Path, nil // a cache write failure still yields the path
	}
	return "", err
}

func tailText(b []byte, max int) string {
	s := strings.TrimSpace(string(b))
	if len(s) > max {
		s = s[len(s)-max:]
	}
	return s
}

var now = time.Now

var remotePathRE = regexp.MustCompile(`^/[A-Za-z0-9._/~+@:=-]*$`)

// ValidRemotePath reports whether a discovered path is absolute and uses
// only the character set grants allow for agentbox (grants.RemoteGrant).
func ValidRemotePath(p string) bool { return len(p) <= 1024 && remotePathRE.MatchString(p) }

// CacheFile is the per-host discovery cache: StateDir()/ssh-remote-paths.json.
func CacheFile() string { return filepath.Join(paths.StateDir(), "ssh-remote-paths.json") }

// cacheMu serializes this process's read-modify-write of the cache; a
// lost update between processes only costs a later re-discovery.
var cacheMu sync.Mutex

type cacheFile struct {
	Version int               `json:"version"`
	Hosts   map[string]Remote `json:"hosts"`
}

func readCache() cacheFile {
	c := cacheFile{Version: 1, Hosts: map[string]Remote{}}
	data, err := os.ReadFile(CacheFile())
	if err != nil {
		return c
	}
	var f cacheFile
	if json.Unmarshal(data, &f) != nil || f.Version != 1 || f.Hosts == nil {
		return c // unreadable cache: rediscover
	}
	return f
}

func writeCache(c cacheFile) error {
	data, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(CacheFile()), 0o700); err != nil {
		return err
	}
	return atomicfile.Write(CacheFile(), append(data, '\n'), 0o600)
}

func store(r Remote) error {
	cacheMu.Lock()
	defer cacheMu.Unlock()
	c := readCache()
	c.Hosts[r.Host] = r
	return writeCache(c)
}

// Cached returns the cached discovery for host. Entries whose path is
// not absolute (a tampered or corrupt cache) are ignored.
func Cached(host string) (Remote, bool) {
	cacheMu.Lock()
	defer cacheMu.Unlock()
	r, ok := readCache().Hosts[host]
	if !ok || !ValidRemotePath(r.Path) {
		return Remote{}, false
	}
	return r, true
}

// Forget drops host from the cache. A missing cache is not an error.
func Forget(host string) error {
	cacheMu.Lock()
	defer cacheMu.Unlock()
	c := readCache()
	if _, ok := c.Hosts[host]; !ok {
		return nil
	}
	delete(c.Hosts, host)
	err := writeCache(c)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}
