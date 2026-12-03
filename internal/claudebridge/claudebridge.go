// Package claudebridge projects a whitelist of keys from the host Claude
// settings.json into each managed session as an ephemeral --settings
// file under the container's /run/agentbox mount (docs/design/agent-config.md §6).
// Credentials and hook/permission configuration never travel this path:
// they sit in a hard-deny table that beats the whitelist.
package claudebridge

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/KeithCoreDumped/agentbox/internal/hostinput"
	"github.com/KeithCoreDumped/agentbox/internal/paths"
	"github.com/KeithCoreDumped/agentbox/internal/reserved"
	"github.com/KeithCoreDumped/agentbox/internal/rundir"
)

// maxSettingsSize bounds the host settings.json read; a real file is far
// under this.
const maxSettingsSize = 1 << 20

// DeniedKey reports a setting reserved by Agentbox.
func DeniedKey(key string) bool { return reserved.Claude(key) }

// SettingsPath resolves the host settings file: $CLAUDE_CONFIG_DIR/
// settings.json, else ~/.claude/settings.json. CLAUDE_CONFIG_DIR is read
// here on the host only — it is never forwarded into the container
// (docs/design/session-execution.md §2).
func SettingsPath(getenv func(string) string) string {
	if v := getenv("CLAUDE_CONFIG_DIR"); v != "" {
		return filepath.Join(v, "settings.json")
	}
	h, _ := os.UserHomeDir()
	return filepath.Join(h, ".claude", "settings.json")
}

// CallerSettings reports whether the caller's own argv already carries
// --settings (space-separated or = form), scanning only up to a `--`
// separator. When it does, Agentbox does not inject its projection at
// all: relying on undocumented double---settings semantics or rewriting
// caller argv is worse than yielding wholesale (docs/design/agent-config.md §6).
func CallerSettings(args []string) bool {
	for _, a := range args {
		if a == "--" {
			return false
		}
		if a == "--settings" || strings.HasPrefix(a, "--settings=") {
			return true
		}
	}
	return false
}

// ProjectableKeys returns the whitelist entries that Agentbox would
// attempt to project, in sorted order: reserved keys are omitted so a
// caller-yield warning can name keys without reading the host file.
func ProjectableKeys(keys []string) []string {
	var out []string
	for _, k := range keys {
		if !DeniedKey(k) {
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out
}

// Project reads the host settings file (a missing one means an empty
// projection) and returns the whitelisted top-level keys. Denied
// whitelist entries and an unusable statusLine produce warnings — key
// names only, never values. A parse
// error is fatal for managed sessions and never echoes file content.
func Project(path string, keys []string, input ...*hostinput.Reader) (projection map[string]any, warnings []string, err error) {
	data, err := hostinput.ReadFile(hostinput.First(input), path, hostinput.MaxConfigSize)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return map[string]any{}, nil, nil
	case err != nil:
		return nil, nil, fmt.Errorf("cannot read %s: %v", path, err)
	}
	if len(data) > maxSettingsSize {
		return nil, nil, fmt.Errorf("%s is larger than %d bytes", path, maxSettingsSize)
	}
	var host map[string]any
	if err := json.Unmarshal(data, &host); err != nil {
		var syntax *json.SyntaxError
		if errors.As(err, &syntax) {
			line, col := jsonPosition(data, syntax.Offset)
			return nil, nil, fmt.Errorf("cannot parse %s:%d:%d as JSON", path, line, col)
		}
		return nil, nil, fmt.Errorf("cannot parse %s as JSON", path)
	}
	if host == nil {
		return nil, nil, fmt.Errorf("cannot parse %s as a JSON object", path)
	}
	projection = map[string]any{}
	for _, k := range keys {
		if DeniedKey(k) {
			warnings = append(warnings, fmt.Sprintf("session.claude_settings key %q is reserved by Agentbox and is not projected", k))
			continue
		}
		v, ok := host[k]
		if !ok {
			continue
		}
		if k == "statusLine" {
			if w := checkStatusLine(v); w != "" {
				warnings = append(warnings, w)
				continue
			}
		}
		projection[k] = v
	}
	return projection, warnings, nil
}

func jsonPosition(data []byte, offset int64) (int, int) {
	line, col := 1, 1
	for i := int64(0); i < offset && i < int64(len(data)); i++ {
		if data[i] == '\n' {
			line++
			col = 1
		} else {
			col++
		}
	}
	return line, col
}

// checkStatusLine rejects a statusLine whose command's first token names
// a host path (containing /, ~ or $): it could never resolve inside the
// container (docs/design/agent-config.md §6). Other shapes pass through — Claude
// validates them itself.
func checkStatusLine(v any) string {
	m, ok := v.(map[string]any)
	if !ok {
		return ""
	}
	cmd, _ := m["command"].(string)
	f := strings.Fields(cmd)
	if len(f) == 0 {
		return ""
	}
	if strings.ContainsAny(f[0], "/~$") {
		return "statusLine command names a host path that cannot run inside the container; statusLine is not projected"
	}
	return ""
}

// KeyNames returns the sorted key names of a projection, for warning
// text that must list keys without values.
func KeyNames(projection map[string]any) []string {
	names := make([]string, 0, len(projection))
	for k := range projection {
		names = append(names, k)
	}
	sort.Strings(names)
	return names
}

// ApplyPermission adds the Agentbox approval default to a projection
// (docs/design/agent-config.md §5). With full access, Claude starts in bypassPermissions
// — --settings is flag-level, so unlike project settings it may set
// that mode — and the first-bypass confirmation dialog is pre-accepted
// so non-TTY callers can continue. The dialog key is
// top-level, not under permissions. Only permissions.defaultMode is
// written so user/project allow and deny rules survive the deep merge;
// --permission-mode and Shift+Tab still override it.
func ApplyPermission(projection map[string]any, fullAccess bool) {
	if !fullAccess {
		return
	}
	projection["permissions"] = map[string]any{"defaultMode": "bypassPermissions"}
	projection["skipDangerousModePermissionPrompt"] = true
}

// RmWaiverEnv is Claude Code's variable (v2.1.311+) that turns off the
// critical-path removal prompt for Bash rm/rmdir in bypassPermissions
// mode. bypass alone keeps that prompt, and a subagent of an unattended
// session waits on it forever (docs/design/agent-config.md §5). Claude reads it from the
// launch environment only, not from a settings env block, so it travels
// as session environment rather than in the --settings projection.
const RmWaiverEnv = "CLAUDE_CODE_EVEN_MORE_DANGEROUSLY_SKIP_PERMISSIONS"

// PermissionEnv returns the environment Agentbox adds to a Claude
// session for the approval default. With full access it sets
// RmWaiverEnv=1 unless the caller already set the variable (any value,
// including empty, which turns the waiver off; the env rules forward it)
// or the env rules deny it.
func PermissionEnv(fullAccess bool, lookup func(string) (string, bool), allows func(string) bool) []string {
	if !fullAccess || !allows(RmWaiverEnv) {
		return nil
	}
	if _, set := lookup(RmWaiverEnv); set {
		return nil
	}
	return []string{RmWaiverEnv + "=1"}
}

// FileName is the per-session projection file name under the run dir's
// exec/ directory (and, in-container, under GuestExecDir).
func FileName(execID string) string {
	return execID + ".claude-settings.json"
}

// GuestFile is the in-container path of the projection file, always
// slash-separated (Linux guest).
func GuestFile(execID string) string {
	return paths.GuestExecDir + "/" + FileName(execID)
}

// WriteFile atomically writes the projection JSON (mode 0600) to
// exec/<execID>.claude-settings.json of the container-writable run
// directory rw and returns its rw-relative name; the caller removes it
// when the session ends.
func WriteFile(rw *rundir.Dir, execID string, projection map[string]any) (string, error) {
	data, err := json.Marshal(projection)
	if err != nil {
		return "", fmt.Errorf("cannot encode Claude settings projection: %v", err)
	}
	rel := paths.GuestExecDirName + "/" + FileName(execID)
	if err := rw.WriteFile(rel, data, 0o600); err != nil {
		return "", err
	}
	return rel, nil
}
