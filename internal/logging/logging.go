// Package logging appends one JSON line per invocation to
// ~/.local/state/agentbox/logs/agentbox.jsonl. Privacy rules and field
// list: docs/design/host-state-and-logging.md §4; docs/design/host-state-and-logging.md §5.
//
// Logging is best-effort: a write failure must never break a CLI
// invocation, so callers ignore the returned error.
package logging

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/KeithCoreDumped/agentbox/internal/paths"
)

const (
	// maxLineBytes keeps single-line appends atomic across processes
	// (docs/design/host-state-and-logging.md §4).
	maxLineBytes = 4096
	// maxFileBytes triggers size-based rotation; maxBackups limits how
	// many rotated files are kept.
	maxFileBytes = 4 << 20
	maxBackups   = 3
)

// Event is one invocation record. Lines stay under 4 KB so concurrent
// appends are atomic.
type ProxyForward struct {
	Name string `json:"name"`
	Port uint16 `json:"port"`
}

type Event struct {
	ProxyForward          []ProxyForward `json:"proxyForward,omitempty"`
	GatewayEnv            []string       `json:"gatewayEnv,omitempty"`
	Time                  string         `json:"time"`
	Event                 string         `json:"event"` // "session" | "passthrough" | ...
	CLI                   string         `json:"cli"`
	Mode                  string         `json:"mode,omitempty"` // "host" | "managed" | "container" (ssh-proxy --container); empty for pre-routing rejects
	Reason                string         `json:"reason"`
	Cwd                   string         `json:"cwd,omitempty"`
	Workspace             string         `json:"workspace,omitempty"`
	WorkspaceID           string         `json:"workspaceId,omitempty"`
	Container             string         `json:"container,omitempty"`
	Profile               string         `json:"profile,omitempty"`
	ContainerCreated      bool           `json:"containerCreated,omitempty"`
	ExecID                string         `json:"execId,omitempty"`
	ArgShape              []string       `json:"argShape,omitempty"` // redacted argv, whitelist only
	Argc                  int            `json:"argc,omitempty"`
	ChildPID              int            `json:"childPid,omitempty"`
	DurationMs            int64          `json:"durationMs,omitempty"`
	ExitCode              *int           `json:"exitCode,omitempty"`
	ErrorCategory         *string        `json:"errorCategory"`                   // agentbox|docker|provisioning|cli|null
	DroppedEnv            []string       `json:"droppedEnv,omitempty"`            // names of loopback proxy vars withheld; never values
	CodexCredentialSource string         `json:"codexCredentialSource,omitempty"` // env|host; never the endpoint or key
	AgyCredentialSource   string         `json:"agyCredentialSource,omitempty"`   // api-key|oauth-keychain|oauth-secret-service|oauth-file; never secret values
	ConfigSkipped         []string       `json:"configSkipped,omitempty"`         // CLI settings keys not applied (caller --settings won); names only
	Permission            string         `json:"permission,omitempty"`            // full|ask approval default for managed sessions
	PermissionSource      string         `json:"permissionSource,omitempty"`      // default|workspace
	Error                 string         `json:"error,omitempty"`
	Notices               []Notice       `json:"notices,omitempty"`
	OptionalMissing       []string       `json:"optionalMissing,omitempty"`
}

type Notice struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// safeValueFlags are the only flags whose values may be recorded in
// ArgShape (docs/design/host-state-and-logging.md §5). Everything else is masked: prompts reach the
// CLI via argv (`claude -p "..."`), so values are private by default.
var safeValueFlags = map[string]bool{
	"--model":         true,
	"--output-format": true,
	"--input-format":  true,
}

// ArgShape renders argv (without argv[0]) for the log: flag names are
// kept, values of whitelisted flags are kept, other flag values become
// "<redacted>" and positional arguments become "<arg>".
//
// A whitelisted flag in space-separated form consumes the next token as
// its value; non-whitelisted flags never consume, so a following secret
// is still masked — it is recorded as "<arg>" rather than revealed.
func ArgShape(args []string) []string {
	shape := make([]string, 0, len(args))
	positionalOnly := false
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case positionalOnly:
			shape = append(shape, "<arg>")
		case a == "--":
			positionalOnly = true
			shape = append(shape, "--")
		case strings.HasPrefix(a, "--"):
			name, value, hasEq := a, "", false
			if j := strings.IndexByte(a, '='); j >= 0 {
				name, value, hasEq = a[:j], a[j+1:], true
			}
			switch {
			case !safeValueFlags[name]:
				if hasEq {
					shape = append(shape, name+"=<redacted>")
				} else {
					shape = append(shape, name)
				}
			case hasEq:
				shape = append(shape, name+"="+value)
			case i+1 < len(args) && !strings.HasPrefix(args[i+1], "-"):
				shape = append(shape, name, args[i+1])
				i++
			default:
				shape = append(shape, name)
			}
		case strings.HasPrefix(a, "-") && len(a) > 1:
			// Short option: keep the flag letter only. Anything attached
			// is an untrusted value — `-pPROMPT` carries a prompt, so it
			// is masked (`-p<redacted>` / `-p=<redacted>`). Bundled
			// booleans like `-vh` degrade to `-v<redacted>`, which stays
			// privacy-safe.
			switch {
			case len(a) == 2:
				shape = append(shape, a)
			case a[2] == '=':
				shape = append(shape, a[:2]+"=<redacted>")
			default:
				shape = append(shape, a[:2]+"<redacted>")
			}
		default:
			shape = append(shape, "<arg>")
		}
	}
	return shape
}

// Append writes e as one JSON line to the log file, rotating first if
// the file has grown past maxFileBytes.
func Append(e Event) error {
	if e.Time == "" {
		e.Time = time.Now().Format(time.RFC3339)
	}
	e.Error = Redact(e.Error)
	line, err := json.Marshal(e)
	if err != nil {
		return err
	}
	if len(line) >= maxLineBytes {
		// Keep the line under the atomic-append limit; argShape is the
		// only field that can plausibly blow it.
		e.ArgShape = nil
		if line, err = json.Marshal(e); err != nil {
			return err
		}
	}
	if len(line) >= maxLineBytes {
		e.Error = "[truncated]"
		e.Notices = nil
		e.ConfigSkipped = nil
		e.DroppedEnv = nil
		e.ProxyForward = nil
		e.OptionalMissing = nil
		if line, err = json.Marshal(e); err != nil {
			return err
		}
	}
	if len(line) >= maxLineBytes {
		// Extremely long paths or CLI names can still exceed the limit.
		// Retain identity and outcome while bounding every free-form field.
		e.Cwd = truncate(e.Cwd, 256)
		e.Workspace = truncate(e.Workspace, 256)
		e.Container = truncate(e.Container, 128)
		e.Reason = truncate(e.Reason, 128)
		e.CLI = truncate(e.CLI, 64)
		if line, err = json.Marshal(e); err != nil {
			return err
		}
	}
	if len(line) >= maxLineBytes {
		return fmt.Errorf("log record exceeds %d bytes", maxLineBytes)
	}

	path := paths.LogFile()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	if fi, err := os.Stat(path); err == nil && fi.Size()+int64(len(line)) > maxFileBytes {
		rotate(path)
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = f.Write(append(line, '\n'))
	return err
}

// Redact removes credential values inherited by the logging process.
func Redact(message string) string {
	for _, entry := range os.Environ() {
		name, value, _ := strings.Cut(entry, "=")
		name = strings.ToUpper(name)
		if value != "" && (strings.Contains(name, "KEY") || strings.Contains(name, "TOKEN") || strings.Contains(name, "SECRET") || strings.Contains(name, "PASSWORD")) {
			message = strings.ReplaceAll(message, value, "<redacted>")
		}
	}
	return message
}

func truncate(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	for limit > 0 && !utf8.ValidString(s[:limit]) {
		limit--
	}
	return s[:limit] + "…"
}

// rotate shifts agentbox.jsonl.N aside and moves the current file to .1.
// Best-effort: concurrent invocations may interleave, which is acceptable
// for a bounded-size diagnostic log.
func rotate(path string) {
	for i := maxBackups; i >= 1; i-- {
		old := path + "." + strconv.Itoa(i)
		if i == maxBackups {
			os.Remove(old)
		} else {
			os.Rename(old, path+"."+strconv.Itoa(i+1))
		}
	}
	os.Rename(path, path+".1")
}
