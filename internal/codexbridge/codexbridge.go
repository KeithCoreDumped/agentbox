// Package codexbridge builds the effective Codex configuration for a
// managed session from a narrow slice of host state: the
// AGENTBOX_CODEX_BASE_URL endpoint, an allowlisted projection of the host
// $CODEX_HOME/config.toml, and the API key from $CODEX_HOME/auth.json.
// The result is a list of `-c key=value` overrides plus a key that is
// injected under an internal env name. See
// docs/design/02-workspace-and-container.md §§8.1–8.2.
package codexbridge

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/BurntSushi/toml"

	"github.com/KeithCoreDumped/agentbox/internal/platform"
)

const (
	// BaseURLEnv is the host input naming the Responses endpoint. It is
	// consumed by the shim and never forwarded into the container.
	BaseURLEnv = "AGENTBOX_CODEX_BASE_URL"
	// APIKeyEnv is the internal variable carrying the key into the
	// container; the provider's env_key points at it.
	APIKeyEnv = "AGENTBOX_CODEX_API_KEY"

	// maxAuthSize bounds auth.json; a real API-key file is well under 1 KiB.
	maxAuthSize = 64 << 10
	// openAIProviderID is what the host's OpenAI provider (model_provider
	// unset or "openai") maps to (design 02 §8.1). Codex does not let a
	// user table override the built-in lowercase "openai" — it would keep
	// its own auth.json/CODEX_API_KEY auth — and ids are case-sensitive,
	// so "OpenAI" is a distinct provider whose base_url/env_key apply.
	openAIProviderID = "OpenAI"
)

// deniedExact and deniedPrefixes list the config keys that are never
// projected even when whitelisted in [session.codex_config] (design 02
// §8.1): provider selection and profile switching are the bridge's own
// job, shell_environment_policy carries the key-exclusion guardrail, and
// the approval/sandbox keys are reserved for a future in-container
// layer.
var deniedExact = map[string]bool{
	"model_provider":           true,
	"model_providers":          true,
	"profile":                  true,
	"profiles":                 true,
	"shell_environment_policy": true,
	"approval_policy":          true,
	"approvals_reviewer":       true,
	"sandbox_mode":             true,
	"sandbox_workspace_write":  true,
	"mcp_servers":              true,
	"projects":                 true,
}

var deniedPrefixes = []string{
	"model_providers.", "profiles.", "shell_environment_policy.",
	"sandbox_workspace_write.", "mcp_servers.", "projects.",
}

// DeniedKey reports whether a whitelist key is reserved and must not be
// projected.
func DeniedKey(key string) bool {
	if deniedExact[key] {
		return true
	}
	for _, p := range deniedPrefixes {
		if strings.HasPrefix(key, p) {
			return true
		}
	}
	return false
}

// builtinProviders are Codex's built-in provider ids. A user table with
// the same id is ignored (or rejected) by Codex, so the bridge cannot
// redirect them; "openai" maps to openAIProviderID, the rest are
// unsupported.
var builtinProviders = map[string]bool{"openai": true, "oss": true, "ollama": true, "lmstudio": true}

var providerIDRe = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

// Bridge is the per-process effective Codex configuration.
type Bridge struct {
	// Args are `-c key=value` pairs to place before the caller's argv so
	// that explicit user overrides still win (design 02 §8.1).
	Args []string
	// APIKey is the value for APIKeyEnv. Never log or print it.
	APIKey string
	// Warnings are operational findings (e.g. loose auth.json permissions)
	// that go to stderr.
	Warnings []string
	// ConfigWarnings are static whitelist issues (reserved or unusable
	// keys). They are logged and shown by doctor, not written to the
	// CLI's stderr on a healthy session (design 03 §2.2).
	ConfigWarnings []string
}

// Home returns the host Codex home: $CODEX_HOME, else ~/.codex.
func Home(getenv func(string) string) string {
	if v := getenv("CODEX_HOME"); v != "" {
		return v
	}
	h, _ := os.UserHomeDir()
	return filepath.Join(h, ".codex")
}

// Load assembles the bridge from the host environment, projecting the
// config keys whitelisted in [session.codex_config]. Every error is
// actionable and never contains the key or auth.json content.
func Load(getenv func(string) string, keys []string) (*Bridge, error) {
	baseURL, err := BaseURL(getenv)
	if err != nil {
		return nil, err
	}
	home := Home(getenv)
	key, warnings, err := ReadAPIKey(filepath.Join(home, "auth.json"))
	if err != nil {
		return nil, err
	}
	args, pwarnings, err := Project(filepath.Join(home, "config.toml"), baseURL, keys)
	if err != nil {
		return nil, err
	}
	return &Bridge{Args: args, APIKey: key, Warnings: warnings, ConfigWarnings: pwarnings}, nil
}

// BaseURL returns the validated AGENTBOX_CODEX_BASE_URL.
func BaseURL(getenv func(string) string) (string, error) {
	v := strings.TrimSpace(getenv(BaseURLEnv))
	if v == "" {
		return "", fmt.Errorf("%s is not set; configure it as a custom environment variable in AionUI (the OpenAI Responses-compatible endpoint)", BaseURLEnv)
	}
	u, err := url.Parse(v)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", fmt.Errorf("%s must be an absolute http(s) URL", BaseURLEnv)
	}
	if u.User != nil {
		return "", fmt.Errorf("%s must not embed credentials", BaseURLEnv)
	}
	return v, nil
}

// ReadAPIKey reads the top-level OPENAI_API_KEY from a host auth.json.
// The file must be a regular file (not a symlink) owned by the current
// user and within maxAuthSize; permissions wider than 0600 only warn.
// Anything other than an API-key login is rejected rather than guessed
// at (design 02 §8.1).
func ReadAPIKey(path string) (key string, warnings []string, err error) {
	fi, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil, fmt.Errorf("%s not found; log in on the host with `codex login --with-api-key` (ChatGPT/OAuth login is not supported in managed sessions)", path)
	}
	if err != nil {
		return "", nil, fmt.Errorf("cannot stat %s: %v", path, err)
	}
	switch {
	case fi.Mode()&fs.ModeSymlink != 0:
		return "", nil, fmt.Errorf("%s is a symlink; refusing to read credentials through it", path)
	case !fi.Mode().IsRegular():
		return "", nil, fmt.Errorf("%s is not a regular file", path)
	case !platform.OwnedByCurrentUser(fi):
		return "", nil, fmt.Errorf("%s is not owned by the current user", path)
	case fi.Size() > maxAuthSize:
		return "", nil, fmt.Errorf("%s is larger than %d bytes; not a supported auth.json", path, maxAuthSize)
	}
	if fi.Mode().Perm()&0o077 != 0 {
		warnings = append(warnings, fmt.Sprintf("%s has mode %04o; restrict it with `chmod 600`", path, fi.Mode().Perm()))
	}

	// O_NOFOLLOW is not portable through os; re-check identity after open
	// so a swap between Lstat and Open is detected.
	f, err := os.Open(path)
	if err != nil {
		return "", nil, fmt.Errorf("cannot open %s: %v", path, err)
	}
	defer f.Close()
	ofi, err := f.Stat()
	if err != nil || !os.SameFile(fi, ofi) {
		return "", nil, fmt.Errorf("%s changed while being read", path)
	}
	data, err := io.ReadAll(io.LimitReader(f, maxAuthSize+1))
	if err != nil {
		return "", nil, fmt.Errorf("cannot read %s", path)
	}
	if len(data) > maxAuthSize {
		return "", nil, fmt.Errorf("%s is larger than %d bytes; not a supported auth.json", path, maxAuthSize)
	}
	key, err = parseAuth(data)
	if err != nil {
		return "", nil, fmt.Errorf("%s: %v", path, err)
	}
	return key, warnings, nil
}

// parseAuth accepts exactly Codex's API-key auth.json shape:
//
//	{"OPENAI_API_KEY": "sk-...", "tokens": null, "last_refresh": null, "auth_mode": "apikey"}
//
// where every key but OPENAI_API_KEY is optional. OAuth tokens, other
// auth modes, or unknown fields are rejected. Error text never echoes
// file content.
func parseAuth(data []byte) (string, error) {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil || raw == nil {
		return "", errors.New("not a JSON object; unsupported auth.json format")
	}
	names := make([]string, 0, len(raw))
	for k := range raw {
		names = append(names, k)
	}
	sort.Strings(names)
	for _, k := range names {
		v := raw[k]
		switch k {
		case "OPENAI_API_KEY":
		case "tokens":
			if !isNull(v) {
				return "", errors.New("contains ChatGPT/OAuth tokens; managed sessions only support `codex login --with-api-key`")
			}
		case "last_refresh":
			if !isNull(v) && !isString(v) {
				return "", errors.New("unsupported auth.json schema (last_refresh)")
			}
		case "auth_mode":
			var mode string
			if !isNull(v) && (json.Unmarshal(v, &mode) != nil || !strings.EqualFold(mode, "apikey")) {
				return "", errors.New("auth_mode is not \"apikey\"; managed sessions only support `codex login --with-api-key`")
			}
		default:
			return "", errors.New("unsupported auth.json schema (unknown field)")
		}
	}
	var key string
	if v, ok := raw["OPENAI_API_KEY"]; !ok || isNull(v) || json.Unmarshal(v, &key) != nil {
		return "", errors.New("no OPENAI_API_KEY string; log in on the host with `codex login --with-api-key` (keyring/in-memory credential stores are not supported)")
	}
	if strings.TrimSpace(key) == "" {
		return "", errors.New("OPENAI_API_KEY is empty; log in on the host with `codex login --with-api-key`")
	}
	return key, nil
}

func isNull(v json.RawMessage) bool { return strings.TrimSpace(string(v)) == "null" }

func isString(v json.RawMessage) bool {
	var s string
	return json.Unmarshal(v, &s) == nil
}

// Project reads the host config.toml (a missing file means defaults) and
// returns the `-c` overrides for the whitelisted keys — dotted paths
// like "tui.status_line" read nested tables and keep their dotted form
// as the `-c` key — plus the Agentbox-owned provider pointing at
// baseURL, followed by the shell environment exclusion that keeps the
// key out of tool subprocesses. Reserved whitelist entries are skipped
// with a warning (design 02 §8.1).
func Project(configPath, baseURL string, keys []string) (args []string, warnings []string, err error) {
	host := map[string]any{}
	data, err := os.ReadFile(configPath)
	switch {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return nil, nil, fmt.Errorf("cannot read %s: %v", configPath, err)
	default:
		if _, err := toml.Decode(string(data), &host); err != nil {
			return nil, nil, fmt.Errorf("cannot parse %s: %v", configPath, err)
		}
	}

	if p, ok := host["profile"]; ok && p != "" {
		return nil, nil, fmt.Errorf("%s selects profile %v; profile-based provider switching is not supported by the Codex bridge", configPath, p)
	}

	id, name, err := selectProvider(host, configPath)
	if err != nil {
		return nil, nil, err
	}

	add := func(key string, v any) error {
		lit, err := tomlLiteral(v)
		if err != nil {
			return fmt.Errorf("%s: %s: %v", configPath, key, err)
		}
		args = append(args, "-c", key+"="+lit)
		return nil
	}
	for _, k := range keys {
		if DeniedKey(k) {
			warnings = append(warnings, fmt.Sprintf("session.codex_config key %q is reserved by Agentbox and is not projected", k))
			continue
		}
		v, ok := lookupPath(host, k)
		if !ok {
			continue
		}
		if err := add(k, v); err != nil {
			// A table (e.g. tui) or other unsupported type must not
			// block the session; skip it like a reserved key.
			warnings = append(warnings, fmt.Sprintf("session.codex_config key %q has an unsupported value type and is not projected", k))
			continue
		}
	}
	prefix := "model_providers." + id + "."
	for _, kv := range []struct {
		k string
		v any
	}{
		{"model_provider", id},
		{prefix + "name", name},
		{prefix + "base_url", baseURL},
		{prefix + "env_key", APIKeyEnv},
		{prefix + "wire_api", "responses"},
		{prefix + "supports_websockets", false},
		{prefix + "requires_openai_auth", false},
		{"shell_environment_policy.exclude", []any{APIKeyEnv}},
	} {
		if err := add(kv.k, kv.v); err != nil {
			return nil, nil, err
		}
	}
	return args, warnings, nil
}

// lookupPath reads a dotted key (e.g. "tui.status_line") from nested
// TOML tables; a missing segment or a non-table intermediate means the
// key is absent.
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

// selectProvider resolves the effective provider id and display name.
// Only name/wire_api (and supports_websockets, which is forced off) are
// read from the host table; base_url, env_key, auth and headers are
// deliberately not projected. An auth.command token source is rejected
// rather than silently replaced (design 02 §8.1).
func selectProvider(host map[string]any, configPath string) (id, name string, err error) {
	hostID, _ := host["model_provider"].(string)
	if v, ok := host["model_provider"]; ok && hostID == "" {
		return "", "", fmt.Errorf("%s: model_provider must be a non-empty string (got %T)", configPath, v)
	}
	if hostID == "" || hostID == "openai" {
		return openAIProviderID, "OpenAI", nil
	}
	if builtinProviders[hostID] {
		return "", "", fmt.Errorf("%s: built-in provider %q is not supported; use an OpenAI Responses-compatible provider", configPath, hostID)
	}
	if !providerIDRe.MatchString(hostID) {
		return "", "", fmt.Errorf("%s: provider id %q must match [A-Za-z0-9_-]+", configPath, hostID)
	}
	providers, _ := host["model_providers"].(map[string]any)
	table, ok := providers[hostID].(map[string]any)
	if !ok {
		return "", "", fmt.Errorf("%s: model_provider %q has no [model_providers.%s] table", configPath, hostID, hostID)
	}
	if wire, _ := table["wire_api"].(string); wire != "responses" {
		return "", "", fmt.Errorf("%s: [model_providers.%s] must set wire_api = \"responses\"; other wire APIs are not supported", configPath, hostID)
	}
	if auth, ok := table["auth"].(map[string]any); ok {
		if _, hasCommand := auth["command"]; hasCommand {
			return "", "", fmt.Errorf("%s: [model_providers.%s] uses auth.command; command-based token acquisition is not supported by the Codex bridge", configPath, hostID)
		}
	}
	if _, hasCommand := table["auth.command"]; hasCommand {
		return "", "", fmt.Errorf("%s: [model_providers.%s] uses auth.command; command-based token acquisition is not supported by the Codex bridge", configPath, hostID)
	}
	if qp, ok := table["query_params"]; ok && qp != nil {
		return "", "", fmt.Errorf("%s: [model_providers.%s] uses query_params (Azure-style); not supported by the Codex bridge", configPath, hostID)
	}
	name = hostID
	if n, ok := table["name"].(string); ok && n != "" {
		name = n
	}
	if strings.Contains(strings.ToLower(name+" "+hostID), "azure") ||
		strings.Contains(strings.ToLower(name+" "+hostID), "bedrock") {
		return "", "", fmt.Errorf("%s: provider %q looks like Azure/Bedrock; not supported by the Codex bridge", configPath, hostID)
	}
	return hostID, name, nil
}

// tomlLiteral renders a scalar or string array as a TOML value for a
// Codex `-c key=value` override. JSON string escapes are valid TOML
// basic-string escapes.
func tomlLiteral(v any) (string, error) {
	switch x := v.(type) {
	case string:
		b, _ := json.Marshal(x)
		return string(b), nil
	case bool:
		return fmt.Sprint(x), nil
	case int64, int:
		return fmt.Sprint(x), nil
	case []any:
		parts := make([]string, 0, len(x))
		for _, e := range x {
			s, ok := e.(string)
			if !ok {
				return "", fmt.Errorf("unsupported array element type %T", e)
			}
			lit, _ := tomlLiteral(s)
			parts = append(parts, lit)
		}
		return "[" + strings.Join(parts, ",") + "]", nil
	default:
		return "", fmt.Errorf("unsupported value type %T", v)
	}
}

// CheckUserArgs rejects caller `-c`/`--config` overrides that would
// cancel the shell environment exclusion protecting APIKeyEnv
// (design 02 §8.2). Other overrides are left to the user.
func CheckUserArgs(args []string) error {
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			return nil
		}
		var kv string
		switch {
		case a == "-c" || a == "--config":
			if i+1 < len(args) {
				i++
				kv = args[i]
			}
		case strings.HasPrefix(a, "--config="):
			kv = strings.TrimPrefix(a, "--config=")
		case strings.HasPrefix(a, "-c") && !strings.HasPrefix(a, "--"):
			kv = strings.TrimPrefix(a, "-c")
		default:
			continue
		}
		key, _, _ := strings.Cut(kv, "=")
		key = strings.TrimSpace(key)
		if key == "shell_environment_policy" || strings.HasPrefix(key, "shell_environment_policy.exclude") {
			return fmt.Errorf("the `-c %s` override is reserved by Agentbox (it keeps %s out of tool subprocesses)", key, APIKeyEnv)
		}
	}
	return nil
}
