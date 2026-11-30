package cli

import (
	"bufio"
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/KeithCoreDumped/agentbox/internal/container"
	"github.com/KeithCoreDumped/agentbox/internal/logging"
	"github.com/KeithCoreDumped/agentbox/internal/paths"
)

const logsUsage = "usage: agentbox logs [EXEC-ID|--last] [--errors] [--workspace PATH] [-f] [--json]\n       agentbox logs --proxy [-f]"

// proxyLogs prints the sidecar and keeper logs; tests replace it.
var proxyLogs = container.ProxyLogs

type logLine struct {
	event logging.Event
	raw   []byte
}

func readLogs() ([]logLine, error) {
	path := paths.LogFile()
	var all []logLine
	for i := 3; i >= 0; i-- {
		p := path
		if i > 0 {
			p = fmt.Sprintf("%s.%d", path, i)
		}
		f, err := os.Open(p)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		s := bufio.NewScanner(f)
		s.Buffer(make([]byte, 4096), 1<<20)
		for s.Scan() {
			var e logging.Event
			b := append([]byte(nil), s.Bytes()...)
			if json.Unmarshal(b, &e) == nil {
				all = append(all, logLine{e, b})
			}
		}
		err = s.Err()
		f.Close()
		if err != nil {
			return nil, err
		}
	}
	return all, nil
}

func cmdLogs(args []string, stdout, stderr io.Writer) int {
	// The ID may appear before flags, unlike the standard flag parser.
	var positional []string
	var flags []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--workspace" || a == "-workspace" {
			if i+1 >= len(args) {
				fmt.Fprintln(stderr, "--workspace needs a path")
				return 2
			}
			flags = append(flags, a, args[i+1])
			i++
			continue
		}
		if strings.HasPrefix(a, "-") {
			flags = append(flags, a)
		} else {
			positional = append(positional, a)
		}
	}
	fs := flag.NewFlagSet("logs", flag.ContinueOnError)
	fs.SetOutput(stderr)
	errorsOnly := fs.Bool("errors", false, "failures and notices")
	ws := fs.String("workspace", "", "workspace path")
	follow := fs.Bool("f", false, "follow")
	asJSON := fs.Bool("json", false, "JSONL")
	last := fs.Bool("last", false, "last record")
	sidecar := fs.Bool("proxy", false, "proxy sidecar and keeper logs")
	if err := fs.Parse(flags); err != nil {
		return 2
	}
	if len(positional) > 1 || *sidecar && (len(positional) > 0 || *errorsOnly || *ws != "" || *asJSON || *last) {
		fmt.Fprintln(stderr, logsUsage)
		return 2
	}
	if *sidecar {
		if err := proxySupport(); err != nil {
			fmt.Fprintln(stderr, "Agentbox:", err)
			return 95
		}
		return proxyExit(proxyLogs(*follow, stdout, stderr), stderr)
	}
	id := ""
	if len(positional) == 1 {
		id = positional[0]
	}
	if *ws != "" {
		if abs, err := filepath.Abs(*ws); err == nil {
			*ws = filepath.Clean(abs)
		}
	}
	printed := 0
	show := func(lines []logLine) {
		for _, l := range lines {
			e := l.event
			if id != "" && !strings.HasPrefix(e.ExecID, id) {
				continue
			}
			if *ws != "" && e.Workspace != *ws {
				continue
			}
			if *errorsOnly && e.ErrorCategory == nil && len(e.Notices) == 0 {
				continue
			}
			if *asJSON {
				fmt.Fprintln(stdout, string(l.raw))
			} else if id != "" || *last {
				fmt.Fprintf(stdout, "%s %s %s (%s)\nexecId: %s\nworkspace: %s\nreason: %s\n", e.Time, e.CLI, e.Mode, e.Event, shortID(e.ExecID), e.Workspace, e.Reason)
				if e.ExitCode != nil {
					fmt.Fprintf(stdout, "exitCode: %d\n", *e.ExitCode)
				}
				if e.ErrorCategory != nil {
					fmt.Fprintf(stdout, "errorCategory: %s\n", *e.ErrorCategory)
				}
				if e.Error != "" {
					fmt.Fprintf(stdout, "error: %s\n", e.Error)
				}
				for _, n := range e.Notices {
					fmt.Fprintf(stdout, "notice %s: %s\n", n.Code, n.Message)
				}
				for _, guest := range e.OptionalMissing {
					fmt.Fprintf(stdout, "optionalMissing: %s\n", guest)
				}
				if e.Cwd != "" {
					fmt.Fprintf(stdout, "cwd: %s\n", e.Cwd)
				}
				if advice := logAdvice(e); advice != "" {
					fmt.Fprintf(stdout, "hint: %s\n", advice)
				}
			} else {
				mark := ""
				if e.ErrorCategory != nil {
					mark = "error"
				} else if len(e.Notices) > 0 {
					mark = "notice"
				}
				code := "-"
				if e.ExitCode != nil {
					code = fmt.Sprint(*e.ExitCode)
				}
				fmt.Fprintf(stdout, "%s %-8s %-8s %-8s %-6s %s %s\n", e.Time, e.CLI, e.Mode, e.Event, code, shortID(e.ExecID), strings.TrimSpace(e.Workspace+" "+mark))
			}
			printed++
		}
	}
	lines, err := readLogs()
	if err != nil {
		fmt.Fprintf(stderr, "Agentbox: cannot read logs: %v\n", err)
		return 1
	}
	filtered := lines[:0]
	for _, l := range lines {
		if (id == "" || strings.HasPrefix(l.event.ExecID, id)) && (*ws == "" || l.event.Workspace == *ws) && (!*errorsOnly || l.event.ErrorCategory != nil || len(l.event.Notices) > 0) {
			filtered = append(filtered, l)
		}
	}
	lines = filtered
	if *last {
		if len(lines) == 0 {
			fmt.Fprintln(stderr, "Agentbox: no logs")
			return 1
		}
		lines = lines[len(lines)-1:]
	} else if id == "" && !*follow && len(lines) > 20 {
		lines = lines[len(lines)-20:]
	}
	show(lines)
	if id != "" && printed == 0 {
		fmt.Fprintf(stderr, "Agentbox: no log entry for %s\n", id)
		return 1
	}
	if !*follow {
		return 0
	}
	// Keep the previous file open across rotation so its unread tail can
	// be drained before switching to the new active log.
	path := paths.LogFile()
	active, _ := os.Open(path)
	defer func() {
		if active != nil {
			active.Close()
		}
	}()
	var previous os.FileInfo
	var offset int64
	if active != nil {
		previous, _ = active.Stat()
		if previous != nil {
			offset = previous.Size()
		}
	}
	drain := func(f *os.File, at *int64) error {
		if f == nil {
			return nil
		}
		info, err := f.Stat()
		if err != nil {
			return err
		}
		if info.Size() < *at {
			*at = 0
		}
		chunk, err := io.ReadAll(io.NewSectionReader(f, *at, info.Size()-*at))
		if err != nil {
			return err
		}
		end := bytes.LastIndexByte(chunk, '\n')
		if end < 0 {
			return nil
		}
		var fresh []logLine
		for _, raw := range bytes.Split(chunk[:end], []byte{'\n'}) {
			var e logging.Event
			if json.Unmarshal(raw, &e) == nil {
				fresh = append(fresh, logLine{e, raw})
			}
		}
		show(fresh)
		*at += int64(end + 1)
		return nil
	}
	for {
		time.Sleep(500 * time.Millisecond)
		info, err := os.Stat(path)
		if os.IsNotExist(err) {
			if err := drain(active, &offset); err != nil {
				fmt.Fprintln(stderr, err)
				return 1
			}
			if active != nil {
				active.Close()
				active = nil
			}
			previous = nil
			offset = 0
			continue
		}
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		if previous == nil || !os.SameFile(previous, info) {
			if err := drain(active, &offset); err != nil {
				fmt.Fprintln(stderr, err)
				return 1
			}
			if active != nil {
				active.Close()
			}
			active, err = os.Open(path)
			if err != nil {
				fmt.Fprintln(stderr, err)
				return 1
			}
			offset = 0
		}
		previous = info
		if err := drain(active, &offset); err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
	}
}

func logAdvice(e logging.Event) string {
	if e.ErrorCategory != nil {
		switch *e.ErrorCategory {
		case "config":
			if strings.Contains(e.Error, "proxy registration limit") {
				return "run `agentbox stop` and retry"
			}
			if strings.Contains(e.Error, "workspace grant") || strings.Contains(e.Error, "/workspaces/") {
				return "run `agentbox grant check` and fix the workspace grant"
			}
			if strings.Contains(e.Error, "Codex") || strings.Contains(e.Error, "/.codex/") || strings.Contains(e.Error, "profile-based provider") {
				return "run `agentbox doctor` and fix host Codex config"
			}
			if strings.Contains(e.Error, "Grok") || strings.Contains(e.Error, "/.grok/") {
				return "run `agentbox doctor` and fix host Grok config"
			}
			if strings.Contains(e.Error, "agy") || strings.Contains(e.Error, "Agy") || strings.Contains(e.Error, "/.gemini/antigravity-cli/") {
				if strings.Contains(e.Error, "credential gateway") {
					return "unset GEMINI_API_KEY to use the host agy OAuth sign-in, or turn off [proxy.gateway]"
				}
				if strings.Contains(e.Error, "auth_method") {
					return "sign in on the host with a personal consumer account using `agy` or set GEMINI_API_KEY"
				}
				if strings.Contains(e.Error, "secret-tool") {
					return "install libsecret-tools, use file-based token storage on the host, or set GEMINI_API_KEY"
				}
				if strings.Contains(e.Error, "settings.json") {
					return "run `agentbox doctor` and fix host Agy settings.json"
				}
				return "run `agentbox doctor`, sign in on the host with `agy`, or set GEMINI_API_KEY"
			}
			return "run `agentbox config check`"
		case "docker", "provisioning":
			if strings.Contains(e.Error, "proxy tunnel") {
				return "run agentbox doctor; verify the host proxy and retry the session"
			}
			return "run `agentbox doctor`"
		}
	}
	for _, n := range e.Notices {
		switch n.Code {
		case "stale-grant":
			return "run `agentbox grant apply`"
		case "stale-image", "aux-protocol":
			return "run `agentbox upgrade`"
		case "legacy-shared-home":
			return "run `agentbox upgrade` to use isolated HOME; old history will not carry over"
		case "home-error", "package-config-fallback", "tool-fallback", "uv-cache-unavailable", "uv-link-unavailable":
			return "run `agentbox doctor`"
		case "grant-error":
			return "run `agentbox grant check`"
		case "statusline-dropped":
			if e.CLI == "agy" {
				return "review host Agy statusLine with `agentbox doctor`"
			}
			if strings.Contains(n.Message, "ui.status_line") {
				return "review host Grok config"
			}
			return "review host Claude settings"
		case "settings-skipped":
			return "review host Claude settings"
		case "codex-key-unsupported":
			return "review host Codex config"
		case "grok-key-unsupported":
			return "review host Grok config"
		case "grok-overlay-dropped":
			return "move the overlay settings into host Grok config and [session.grok_config] keys"
		case "grok-arg-unsupported":
			return "run the invocation outside the managed workspace"
		case "agy-settings-skipped":
			return "omit --settings to let Agentbox project Agy settings and defaults, or include them in your --settings file"
		case "agy-arg-unsupported":
			return "run the invocation outside the managed workspace"
		case "dropped-proxy":
			return "run agentbox upgrade for loopback forwarding; proxy workspaces do not forward proxy variables"
		case "aux-file-skipped":
			return "run `agentbox doctor`; fix or remove the host file or its [[session.files]] entry"
		}
	}
	return ""
}
