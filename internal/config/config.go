// Package config loads ~/.config/agentbox/config.toml: image tag/digest,
// routing whitelists, env passthrough, logging switches.
// See docs/design/01-shim-and-routing.md §6 and 02 §§5,8.
package config

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/BurntSushi/toml"

	"github.com/KeithCoreDumped/agentbox/internal/auxfiles"
	"github.com/KeithCoreDumped/agentbox/internal/paths"
	"github.com/KeithCoreDumped/agentbox/internal/proxy"
	"github.com/KeithCoreDumped/agentbox/internal/reserved"
)

// Config mirrors config.toml. Missing file or keys fall back to Default.
type Config struct {
	Tools   Tools         `toml:"tools"`
	Proxy   *proxy.Config `toml:"proxy,omitempty"`
	Image   Image         `toml:"image"`
	Routing Routing       `toml:"routing"`
	Session Session       `toml:"session"`
	Logging Logging       `toml:"logging"`
}

type Tools struct {
	Mirrors map[string]string `toml:"mirrors"`
}

// Image pins the managed image shared by all workspaces (design 02 §5).
type Image struct {
	Tag    string `toml:"tag"`
	Digest string `toml:"digest"`
}

// Routing holds the per-CLI host-management whitelist (design 01 §6).
type Routing struct {
	HostCommands map[string][]string `toml:"host_commands"`
}

// Session holds the docker-exec passthrough whitelists: env vars
// (design 03 §2), CLI config keys (design 02 §§8.1,8.3), and auxiliary
// config files (design 02 §8.4).
type Session struct {
	EnvPassthrough EnvPassthrough `toml:"env_passthrough"`
	ClaudeSettings ClaudeSettings `toml:"claude_settings"`
	CodexConfig    CodexConfig    `toml:"codex_config"`
	GrokConfig     GrokConfig     `toml:"grok_config"`
	AgySettings    AgySettings    `toml:"agy_settings"`
	Files          []AuxFile      `toml:"files"`
}

// EnvPassthrough selects which host env vars are forwarded via -e NAME.
type EnvPassthrough struct {
	Keys     []string `toml:"keys"`
	Prefixes []string `toml:"prefixes"`
}

// ClaudeSettings selects the top-level keys projected from the host
// Claude settings.json into each session's ephemeral --settings file
// (design 02 §8.3). Reserved keys are refused regardless of this list.
type ClaudeSettings struct {
	Keys []string `toml:"keys"`
}

// CodexConfig selects the host config.toml keys the Codex bridge
// projects as `-c` overrides; dotted paths read nested tables
// (design 02 §8.1). Reserved keys are refused regardless of this list.
type CodexConfig struct {
	Keys []string `toml:"keys"`
}

// GrokConfig selects the host $GROK_HOME/config.toml keys the Grok
// bridge projects into the generated container config; dotted paths
// read nested tables (design 02 §8.5). Reserved keys are refused
// regardless of this list.
type GrokConfig struct {
	Keys []string `toml:"keys"`
}

// AgySettings selects the top-level keys projected from the host
// Antigravity settings.json into the container settings.json.
// Reserved keys are refused regardless of this list.
type AgySettings struct {
	Keys []string `toml:"keys"`
}

// AuxFile is one auxiliary config file snapshotted into the container
// $HOME before each session (design 02 §8.4). The host file is
// authoritative: in-container edits are overwritten on the next exec.
type AuxFile struct {
	// Host is the source path; a leading ~ expands to the user home.
	Host string `toml:"host"`
	// Guest is the destination path relative to the container $HOME.
	Guest    string `toml:"guest"`
	Optional bool   `toml:"optional"`
}

// BuiltinDuplicate reports the built-in delivery the file repeats, if any.
func (f AuxFile) BuiltinDuplicate() (auxfiles.BuiltinFile, bool, error) {
	for _, builtin := range auxfiles.BuiltinFiles() {
		if filepath.Clean(f.Guest) != builtin.Guest {
			continue
		}
		host, err := auxfiles.ExpandHome(f.Host)
		expected, builtinErr := auxfiles.ExpandHome(builtin.Host())
		if f.Host == builtin.Host() || (err == nil && builtinErr == nil && filepath.Clean(host) == filepath.Clean(expected)) {
			return builtin, true, nil
		}
		return builtin, false, fmt.Errorf("guest %q conflicts with built-in %s delivery from %s", f.Guest, builtin.Integration, builtin.Host())
	}
	return auxfiles.BuiltinFile{}, false, nil
}

// DuplicateNote describes where a repeated built-in entry is ignored.
func DuplicateNote(builtin auxfiles.BuiltinFile) string {
	if builtin.CLI == "" {
		return "repeats a built-in delivery; ignored"
	}
	return "repeats a built-in delivery; ignored in " + builtin.CLI + " sessions"
}

// Logging controls execution logging (design 04 §§4–5).
type Logging struct {
	// Sensitive enables the opt-in debug mode that may record more detail.
	// Default off; prompts/argv values stay redacted regardless.
	Sensitive bool `toml:"sensitive"`
}

// defaultImage is overridden via -ldflags "-X .../config.defaultImage=..."
// so a released CLI pins the environment it was released against.
var defaultImage = "ghcr.io/keithcoredumped/agentbox-base:dev"

// Default returns the built-in defaults from the design docs.
func Default() Config {
	return Config{
		Image: Image{Tag: defaultImage},
		Routing: Routing{HostCommands: map[string][]string{
			"claude": {"update", "doctor", "login", "logout", "auth", "mcp", "config", "setup-token", "--help", "-h"},
			"codex":  {"login", "logout", "mcp", "completion", "completions", "update", "--help", "-h"},
			"grok":   {"update", "login", "logout", "mcp", "plugin", "setup", "completions", "doctor", "leader", "clone", "cursor-worker", "--help", "-h"},
			"agy":    {"update", "install", "changelog", "help", "--help", "-h", "--version"},
		}},
		Session: Session{
			EnvPassthrough: EnvPassthrough{
				Keys: []string{
					"ANTHROPIC_AUTH_TOKEN", "ANTHROPIC_API_KEY", "ANTHROPIC_BASE_URL",
					"GEMINI_API_KEY", "GOOGLE_GEMINI_BASE_URL",
					"NO_COLOR", "TERM", "LANG", "LC_ALL",
					"http_proxy", "https_proxy", "no_proxy",
					"HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY", "ALL_PROXY", "all_proxy",
				},
				// Codex credentials do not ride the passthrough: they come
				// from the host auth.json via the config bridge (design 02 §8).
				// Grok keys and endpoints ride these like Claude's
				// (design 02 §8.5).
				Prefixes: []string{"ANTHROPIC_", "AIONUI_", "CLAUDE_", "CODEX_", "GROK_", "XAI_", "AGY_CLI_"},
			},
			ClaudeSettings: ClaudeSettings{Keys: []string{
				"model", "statusLine", "theme",
			}},
			CodexConfig: CodexConfig{Keys: []string{
				"model", "model_reasoning_effort", "model_verbosity",
				"model_context_window", "model_auto_compact_token_limit",
				"disable_response_storage", "personality",
				"tui.status_line", "tui.status_line_use_colors",
			}},
			GrokConfig: GrokConfig{Keys: []string{
				"models.default", "models.default_reasoning_effort",
				"ui.status_line", "ui.simple_mode", "ui.vim_mode", "ui.screen_mode",
			}},
			AgySettings: AgySettings{Keys: []string{"model", "statusLine"}},
		},
	}
}

// Load reads ~/.config/agentbox/config.toml over Default(). A missing file
// is not an error; keys absent from the file keep their defaults.
func Load() (Config, error) {
	cfg := Default()
	path := filepath.Join(paths.ConfigDir(), "config.toml")
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return cfg, nil
	}
	if err != nil {
		return cfg, err
	}
	// Decoding into the pre-populated struct leaves unset keys at their
	// defaults. Callers must not use the merged result after an error.
	md, err := toml.Decode(string(data), &cfg)
	if err != nil {
		var parse toml.ParseError
		if errors.As(err, &parse) {
			return cfg, fmt.Errorf("%s:%d:%d: invalid TOML", path, parse.Position.Line, parse.Position.Col)
		}
		return cfg, fmt.Errorf("%s: invalid configuration value type", path)
	}
	if md.IsDefined("proxy") {
		defaults := proxy.Default()
		cfg.Proxy = &defaults
		if _, err := toml.Decode(string(data), &cfg); err != nil {
			return cfg, fmt.Errorf("invalid proxy configuration")
		}
		cfg.Proxy.FinalExplicit = md.IsDefined("proxy", "final")
	}
	var problems []string
	for _, k := range md.Undecoded() {
		line := keyLine(data, k)
		problems = append(problems, fmt.Sprintf("%s:%d: unknown key %s", path, line, k.String()))
	}
	for _, e := range Validate(cfg) {
		problems = append(problems, fmt.Sprintf("%s: %v", path, e))
	}
	if len(problems) > 0 {
		return cfg, errors.New(strings.Join(problems, "\n"))
	}
	return cfg, nil
}

func keyLine(data []byte, key toml.Key) int {
	if len(key) == 0 {
		return 0
	}
	section := ""
	for i, line := range strings.Split(string(data), "\n") {
		s := strings.TrimSpace(line)
		if strings.HasPrefix(s, "[") {
			section = strings.Trim(strings.SplitN(s, "#", 2)[0], " []")
			if section == key.String() {
				return i + 1
			}
			continue
		}
		j := strings.IndexByte(s, '=')
		if j < 0 {
			continue
		}
		name := strings.TrimSpace(s[:j])
		if strings.HasPrefix(name, "\"") {
			if v, err := strconv.Unquote(name); err == nil {
				name = v
			}
		} else if strings.HasPrefix(name, "'") && strings.HasSuffix(name, "'") {
			name = strings.Trim(name, "'")
		}
		wantSection := strings.Join(key[:len(key)-1], ".")
		if section == wantSection && name == key[len(key)-1] {
			return i + 1
		}
	}
	return 0
}

// Validate checks rules shared by loading, config check, and doctor.
func Validate(c Config) []error {
	var errs []error
	add := func(format string, args ...any) { errs = append(errs, fmt.Errorf(format, args...)) }
	if strings.TrimSpace(c.Image.Tag) == "" {
		add("image.tag is empty")
	}
	for _, k := range c.Session.ClaudeSettings.Keys {
		if reserved.Claude(k) {
			add("session.claude_settings key %q is reserved", k)
		}
	}
	for _, k := range c.Session.CodexConfig.Keys {
		if reserved.Codex(k) {
			add("session.codex_config key %q is reserved", k)
		}
	}
	for _, k := range c.Session.GrokConfig.Keys {
		if reserved.Grok(k) {
			add("session.grok_config key %q is reserved", k)
		}
	}
	for _, k := range c.Session.AgySettings.Keys {
		if reserved.Agy(k) {
			add("session.agy_settings key %q is reserved", k)
		}
	}
	for _, k := range c.Session.EnvPassthrough.Keys {
		if k == "" {
			add("session.env_passthrough.keys contains an empty name")
		}
	}
	for _, p := range c.Session.EnvPassthrough.Prefixes {
		if p == "" {
			add("session.env_passthrough.prefixes contains an empty prefix")
		}
	}
	for key, value := range c.Tools.Mirrors {
		if key != "github" && key != "claude" && key != "npm" {
			add("tools.mirrors contains unsupported key %s", key)
			continue
		}
		u, e := url.Parse(value)
		if e != nil || u == nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
			add("tools.mirrors.%s must be an HTTP(S) base URL without credentials, query or fragment", key)
		}
	}
	seen := map[string]bool{}
	for i, f := range c.Session.Files {
		if !filepath.IsAbs(f.Host) && f.Host != "~" && !strings.HasPrefix(f.Host, "~/") {
			add("session.files[%d].host must be absolute or start with ~/", i)
		}
		if !auxfiles.ValidGuestPath(f.Guest) {
			add("session.files[%d].guest is not a safe relative path", i)
		}
		_, duplicate, err := f.BuiltinDuplicate()
		if err != nil {
			add("session.files[%d]: %v", i, err)
		}
		if duplicate {
			continue
		}
		guest := filepath.Clean(f.Guest)
		if seen[guest] {
			add("session.files[%d].guest %q is duplicated", i, f.Guest)
		}
		seen[guest] = true
	}
	return errs
}

// Template keeps every default commented so later built-in changes still apply.
func Template() (string, error) {
	var b bytes.Buffer
	if err := toml.NewEncoder(&b).Encode(Default()); err != nil {
		return "", err
	}
	return "# Agentbox configuration. Uncomment a setting to override its built-in default.\n" +
		"# Lists replace their complete built-in list. Compatible image updates use `agentbox upgrade`;\n" +
		"# Workspace grants apply with `agentbox grant apply`; [proxy] with `agentbox config apply`.\n" +
		"# Other settings apply on the next invocation.\n" +
		"# Extra files are appended to built-in deliveries. optional defaults to false.\n" +
		"# [[session.files]]\n# host = \"~/example.json\"\n# guest = \".config/example.json\"\n# optional = false\n" +
		"# Optional network proxy: workspace grant network = \"proxy\".\n" +
		"# [proxy]\n# mode = \"host\"\n# final = \"proxy\"\n# reject = []\n# direct = []\n# proxy = []\n# [proxy.host]\n# upstream = \"socks5://127.0.0.1:7890\"\n# relay_port = 17890\n# [proxy.gateway]\n# enable = false\n# port = 18080\n# Whitelist: final=reject; blacklist: reject=[...]; split: direct=[...].\n" +
		"# " + strings.ReplaceAll(strings.TrimSuffix(b.String(), "\n"), "\n", "\n# ") + "\n", nil
}

// Ref returns a configured immutable digest when present, otherwise the tag.
func (i Image) Ref() string {
	if i.Digest != "" {
		if strings.Contains(i.Digest, "@") {
			return i.Digest
		}
		name := i.Tag
		if n := strings.LastIndex(name, ":"); n > strings.LastIndex(name, "/") {
			name = name[:n]
		}
		return name + "@" + i.Digest
	}
	return i.Tag
}
