// Package grokbridge builds the effective Grok configuration for a
// managed session: an allowlisted projection of the host
// $GROK_HOME/config.toml written as a generated file, plus argv warnings.
// Credentials and endpoints are not bridged: like Claude's ANTHROPIC_*,
// XAI_API_KEY and friends ride the env passthrough. See
// docs/design/agent-config.md §8.
package grokbridge

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/BurntSushi/toml"

	"github.com/KeithCoreDumped/agentbox/internal/hostinput"
	"github.com/KeithCoreDumped/agentbox/internal/paths"
	"github.com/KeithCoreDumped/agentbox/internal/reserved"
	"github.com/KeithCoreDumped/agentbox/internal/rundir"
)

const (
	// APIKeyEnv is Grok's API key variable. It reaches the container via
	// the env passthrough and is excluded from tool subprocesses by the
	// generated block.
	APIKeyEnv = "XAI_API_KEY"

	// GuestConfig is the $HOME-relative path the projection is installed
	// at inside the container.
	GuestConfig = ".grok/config.toml"
)

// DeniedKey reports whether a whitelist key is reserved and must not be
// projected.
func DeniedKey(key string) bool {
	return reserved.Grok(key)
}

// Bridge is the per-process effective Grok configuration.
type Bridge struct {
	// Config is the generated TOML (generated block + projected keys).
	Config []byte
	// Projected are the whitelist keys actually present in Config.
	Projected []string
	// ConfigWarnings are static whitelist issues (unsupported types,
	// dropped status_line) and dropped caller overlays. They become
	// notices, not CLI stderr, and carry key or variable names only.
	ConfigWarnings []string
}

// Home returns the host Grok home: $GROK_HOME, else ~/.grok.
func Home(getenv func(string) string) string {
	if v := getenv("GROK_HOME"); v != "" {
		return v
	}
	h, _ := os.UserHomeDir()
	return filepath.Join(h, ".grok")
}

// ConfigPath is Home's config.toml.
func ConfigPath(getenv func(string) string) string {
	return filepath.Join(Home(getenv), "config.toml")
}

// overlayEnv are Grok's config overlay variables. Managed sessions do
// not support caller overlays: they are never forwarded (session
// the built-in env rules) and the projection is always installed (docs/design/agent-config.md §8).
var overlayEnv = []string{"GROK_CONFIG", "GROK_CONFIG_PATH"}

// DroppedOverlays returns the names of caller Grok config overlays that
// are set and will be ignored by a managed session.
func DroppedOverlays(getenv func(string) string) []string {
	var out []string
	for _, n := range overlayEnv {
		if strings.TrimSpace(getenv(n)) != "" {
			out = append(out, n)
		}
	}
	return out
}

// OverlayWarning describes dropped caller overlays by name; shim notices
// and doctor share the wording.
func OverlayWarning(names []string) string {
	return fmt.Sprintf("caller Grok config overlay %s is not supported in managed sessions and was not forwarded", strings.Join(names, ", "))
}

// Load assembles the bridge from the caller's environment and host Grok
// state, projecting the config keys whitelisted in [session.grok_config].
// Errors never contain file content.
func Load(getenv func(string) string, keys []string, fullAccess bool, input ...*hostinput.Reader) (*Bridge, error) {
	b := &Bridge{}
	if names := DroppedOverlays(getenv); len(names) > 0 {
		b.ConfigWarnings = append(b.ConfigWarnings, OverlayWarning(names))
	}
	host, err := ReadConfig(ConfigPath(getenv), input...)
	if err != nil {
		return nil, err
	}
	root, projected, warnings := Project(host, keys)
	ApplyPermission(root, fullAccess)
	data, err := Encode(root)
	if err != nil {
		return nil, err
	}
	b.Config = data
	b.Projected = projected
	b.ConfigWarnings = append(b.ConfigWarnings, warnings...)
	return b, nil
}

// ReadConfig parses the host config.toml; a missing file means defaults.
// Parse errors include only the path and line/column, never content.
func ReadConfig(configPath string, input ...*hostinput.Reader) (map[string]any, error) {
	host := map[string]any{}
	data, err := hostinput.ReadFile(hostinput.First(input), configPath, hostinput.MaxConfigSize)
	switch {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return nil, fmt.Errorf("cannot read %s: %v", configPath, err)
	default:
		if _, err := toml.Decode(string(data), &host); err != nil {
			var parse toml.ParseError
			if errors.As(err, &parse) {
				return nil, fmt.Errorf("cannot parse %s:%d:%d as TOML", configPath, parse.Position.Line, parse.Position.Col)
			}
			return nil, fmt.Errorf("cannot parse %s as TOML", configPath)
		}
	}
	return host, nil
}

// Project returns the generated config map (auth + shell-env exclusion
// plus projected whitelist keys), the names of keys actually taken from
// the host, and warnings for keys that could not be projected.
func Project(host map[string]any, keys []string) (root map[string]any, projected []string, warnings []string) {
	root = map[string]any{
		"auth": map[string]any{"preferred_method": "api_key"},
		"shell_environment_policy": map[string]any{
			"exclude": []string{APIKeyEnv},
		},
	}
	for _, k := range keys {
		if DeniedKey(k) {
			warnings = append(warnings, fmt.Sprintf("session.grok_config key %q is reserved by Agentbox and is not projected", k))
			continue
		}
		v, ok := lookupPath(host, k)
		if !ok {
			continue
		}
		if k == "ui.status_line" {
			table, w := projectStatusLine(v)
			if w != "" {
				warnings = append(warnings, w)
				continue
			}
			if table == nil {
				continue
			}
			setPath(root, k, table)
			projected = append(projected, k)
			continue
		}
		pv, ok := projectValue(v)
		if !ok {
			warnings = append(warnings, fmt.Sprintf("session.grok_config key %q has an unsupported value type and is not projected", k))
			continue
		}
		setPath(root, k, pv)
		projected = append(projected, k)
	}
	return root, projected, warnings
}

// ApplyPermission writes the full-access approval default after the host
// projection (docs/design/agent-config.md §5). ui.permission_mode is honoured from the
// user config this file becomes; --permission-mode and --always-approve
// still override it. The sandbox already defaults to off.
func ApplyPermission(root map[string]any, fullAccess bool) {
	if fullAccess {
		setPath(root, "ui.permission_mode", "always-approve")
	}
}

func projectStatusLine(v any) (map[string]any, string) {
	m, ok := v.(map[string]any)
	if !ok {
		return nil, fmt.Sprintf("session.grok_config key %q has an unsupported value type and is not projected", "ui.status_line")
	}
	typeStr, _ := m["type"].(string)
	if !StatusLineTypeUnrestricted(typeStr) {
		cmd, _ := m["command"].(string)
		f := strings.Fields(cmd)
		if len(f) > 0 && strings.ContainsAny(f[0], "/~$") {
			return nil, "ui.status_line command names a host path that cannot run inside the container; ui.status_line is not projected"
		}
	}
	out := map[string]any{}
	for _, k := range []string{"type", "items", "padding", "refresh_interval", "command"} {
		fv, ok := m[k]
		if !ok {
			continue
		}
		pv, ok := projectValue(fv)
		if !ok {
			return nil, fmt.Sprintf("session.grok_config key %q has an unsupported value type and is not projected", "ui.status_line")
		}
		out[k] = pv
	}
	if len(out) == 0 {
		return nil, fmt.Sprintf("session.grok_config key %q has an unsupported value type and is not projected", "ui.status_line")
	}
	return out, ""
}

// StatusLineTypeUnrestricted reports whether a ui.status_line type runs
// no command. Any other type, including an absent one, is treated as a
// command form whose command must be a bare name.
func StatusLineTypeUnrestricted(t string) bool {
	switch strings.ToLower(t) {
	case "builtin", "disabled", "off", "none", "hidden":
		return true
	default:
		return false
	}
}

func projectValue(v any) (any, bool) {
	switch x := v.(type) {
	case string, bool:
		return x, true
	case int:
		return int64(x), true
	case int64:
		return x, true
	case []string:
		return x, true
	case []any:
		strs := make([]string, 0, len(x))
		for _, e := range x {
			s, ok := e.(string)
			if !ok {
				return nil, false
			}
			strs = append(strs, s)
		}
		return strs, true
	default:
		return nil, false
	}
}

func lookupPath(host map[string]any, key string) (any, bool) {
	cur := host
	parts := strings.Split(key, ".")
	for i, p := range parts {
		v, ok := cur[p]
		if !ok {
			return nil, false
		}
		if i == len(parts)-1 {
			return v, true
		}
		if cur, ok = v.(map[string]any); !ok {
			return nil, false
		}
	}
	return nil, false
}

func setPath(root map[string]any, key string, v any) {
	cur := root
	parts := strings.Split(key, ".")
	for i, p := range parts {
		if i == len(parts)-1 {
			cur[p] = v
			return
		}
		next, ok := cur[p].(map[string]any)
		if !ok {
			next = map[string]any{}
			cur[p] = next
		}
		cur = next
	}
}

// Encode serializes a projection map as TOML.
func Encode(root map[string]any) ([]byte, error) {
	var b bytes.Buffer
	if err := toml.NewEncoder(&b).Encode(root); err != nil {
		return nil, fmt.Errorf("cannot encode Grok config projection: %v", err)
	}
	return b.Bytes(), nil
}

// ArgWarnings flags a few caller argv patterns that are known not to
// work in a managed session (docs/design/agent-config.md §8). It matches literal tokens
// only and does not parse Grok's options, so it can miss or over-match;
// the invocation still runs unchanged. Warnings name the pattern, never
// other argv content.
func ArgWarnings(args []string) []string {
	var out []string
	for i, a := range args {
		if a == "--" {
			break
		}
		if name, _, _ := strings.Cut(a, "="); name == "--leader" || name == "--leader-socket" {
			out = append(out, fmt.Sprintf("grok %s: managed sessions cannot reach a host Grok leader", name))
		}
		if a == "agent" && i+1 < len(args) {
			switch sub := args[i+1]; sub {
			case "serve", "headless", "leader":
				out = append(out, fmt.Sprintf("grok agent %s is not supported in managed sessions and may fail", sub))
			}
		}
	}
	return out
}

// FileName is the per-session projection file name under the run dir's
// exec/ directory.
func FileName(execID string) string {
	return execID + ".grok-config.toml"
}

// GuestFile is the $HOME-relative guest path of the projection.
func GuestFile() string {
	return GuestConfig
}

// WriteFile atomically writes the projection TOML (mode 0600) to
// exec/<execID>.grok-config.toml of the container-writable run directory
// rw and returns its rw-relative name; the caller removes it when the
// session ends.
func WriteFile(rw *rundir.Dir, execID string, data []byte) (string, error) {
	rel := paths.GuestExecDirName + "/" + FileName(execID)
	if err := rw.WriteFile(rel, data, 0o600); err != nil {
		return "", err
	}
	return rel, nil
}
