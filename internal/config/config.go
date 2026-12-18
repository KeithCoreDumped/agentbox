// Package config loads ~/.config/agentbox/config.toml: image tag/digest,
// routing whitelists, env passthrough, logging switches.
// See docs/design/shim-and-routing.md §6, docs/design/image.md,
// and docs/design/agent-config.md.
package config

import (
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
)

// Config mirrors config.toml. Missing file or keys fall back to Default.
type Config struct {
	Tools   Tools         `toml:"tools"`
	Proxy   *proxy.Config `toml:"proxy,omitempty"`
	Image   Image         `toml:"image"`
	Routing Routing       `toml:"routing"`
	Session Session       `toml:"session"`
	Logging Logging       `toml:"logging"`
	GPU     GPU           `toml:"gpu"`
	global  Lists
	lists   []ListResult
}

// GPU injection methods for workspaces with gpu = true (docs/design/gpu.md §1).
const (
	GPUInjectToolkit = "toolkit"
	GPUInjectCDI     = "cdi"
)

// GPU selects how GPU workspaces receive NVIDIA GPUs on this host:
// "toolkit" (default, docker --gpus) or "cdi" (--device nvidia.com/gpu=all).
type GPU struct {
	Inject string `toml:"inject"`
}

// GPUInject returns the effective injection method.
func (c Config) GPUInject() string {
	if c.GPU.Inject == "" {
		return GPUInjectToolkit
	}
	return c.GPU.Inject
}

// LoadGPUInject reads only [gpu] inject from config.toml, so grant loading
// does not depend on unrelated configuration. A missing file or key is
// "toolkit"; invalid TOML or an unknown value is an error.
func LoadGPUInject() (string, error) {
	path := filepath.Join(paths.ConfigDir(), "config.toml")
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return GPUInjectToolkit, nil
	}
	if err != nil {
		return "", err
	}
	var c struct {
		GPU GPU `toml:"gpu"`
	}
	if _, err := toml.Decode(string(data), &c); err != nil {
		return "", fmt.Errorf("%s: invalid [gpu] configuration", path)
	}
	if err := validateGPU(c.GPU); err != nil {
		return "", fmt.Errorf("%s: %v", path, err)
	}
	return Config{GPU: c.GPU}.GPUInject(), nil
}

func validateGPU(g GPU) error {
	switch g.Inject {
	case "", GPUInjectToolkit, GPUInjectCDI:
		return nil
	}
	return fmt.Errorf(`gpu.inject must be "toolkit" or "cdi"`)
}

type Tools struct {
	Mirrors map[string]string `toml:"mirrors"`
}

// Image pins the managed image shared by all workspaces (docs/design/image.md §6).
type Image struct {
	Tag    string `toml:"tag"`
	Digest string `toml:"digest"`
}

// Routing holds the per-CLI host-management whitelist (docs/design/shim-and-routing.md §6).
type Routing struct {
	HostCommands map[string][]string `toml:"host_commands"`
}

// Session holds the docker-exec passthrough whitelists: env vars
// (docs/design/session-execution.md §2), CLI config keys (docs/design/agent-config.md §7.1; docs/design/agent-config.md §6), and auxiliary
// config files (docs/design/agent-config.md §3).
type Session struct {
	SessionLists
	Files []AuxFile `toml:"files"`
}

// ClaudeSettings selects the top-level keys projected from the host
// Claude settings.json into each session's ephemeral --settings file
// (docs/design/agent-config.md §6). Reserved keys are refused regardless of this list.
type ClaudeSettings struct {
	Keys []string `toml:"keys"`
}

// CodexConfig selects the host config.toml keys the Codex bridge
// projects as `-c` overrides; dotted paths read nested tables
// (docs/design/agent-config.md §7.1). Reserved keys are refused regardless of this list.
type CodexConfig struct {
	Keys []string `toml:"keys"`
}

// GrokConfig selects the host $GROK_HOME/config.toml keys the Grok
// bridge projects into the generated container config; dotted paths
// read nested tables (docs/design/agent-config.md §8). Reserved keys are refused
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
// $HOME before each session (docs/design/agent-config.md §3). The host file is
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

// Logging controls execution logging (docs/design/host-state-and-logging.md §§4–5).
type Logging struct {
	// Sensitive enables the opt-in debug mode that may record more detail.
	// Default off; prompts/argv values stay redacted regardless.
	Sensitive bool `toml:"sensitive"`
}

// defaultImage is overridden via -ldflags "-X .../config.defaultImage=..."
// so a released CLI pins the environment it was released against.
var defaultImage = "ghcr.io/keithcoredumped/agentbox-base:dev"

var builtinLists = Lists{
	Routing: Routing{HostCommands: map[string][]string{
		"claude": {"update", "doctor", "login", "logout", "auth", "mcp", "config", "setup-token", "--help", "-h"},
		"codex":  {"login", "logout", "mcp", "completion", "completions", "update", "--help", "-h"},
		"grok":   {"update", "login", "logout", "mcp", "plugin", "setup", "completions", "doctor", "leader", "clone", "cursor-worker", "--help", "-h"},
		"agy":    {"update", "install", "changelog", "help", "--help", "-h", "--version"},
	}},
	Session: SessionLists{
		Env: builtinEnv,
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

// Default returns the effective configuration without any user layers.
func Default() Config {
	return (Config{Image: Image{Tag: defaultImage}, GPU: GPU{Inject: GPUInjectToolkit}}).WithWorkspace(Lists{})
}

// Load reads ~/.config/agentbox/config.toml over Default(). A missing file
// is not an error; keys absent from the file keep their defaults.
func Load() (Config, error) {
	cfg := Config{Image: Image{Tag: defaultImage}}
	path := filepath.Join(paths.ConfigDir(), "config.toml")
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return Default(), nil
	}
	if err != nil {
		return cfg, err
	}
	// Decode user lists separately from the built-in values.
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
	legacyReported := false
	for _, k := range md.Undecoded() {
		line := keyLine(data, k)
		problem := fmt.Sprintf("%s:%d: unknown key %s", path, line, k.String())
		if len(k) >= 2 && k[0] == "session" && k[1] == "env_passthrough" {
			if legacyReported {
				continue
			}
			legacyReported = true
			problem += " (removed; use [session] env as described in the user configuration documentation)"
		}
		problems = append(problems, problem)
	}
	for _, e := range Validate(cfg) {
		problems = append(problems, fmt.Sprintf("%s: %v", path, e))
	}
	if len(problems) > 0 {
		return cfg, errors.New(strings.Join(problems, "\n"))
	}
	cfg.GPU.Inject = cfg.GPUInject()
	cfg.global = Lists{Routing: cfg.Routing, Session: cfg.Session.SessionLists}
	return cfg.WithWorkspace(Lists{}), nil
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
	if err := validateGPU(c.GPU); err != nil {
		errs = append(errs, err)
	}
	lists := Lists{Routing: c.Routing, Session: c.Session.SessionLists}
	errs = append(errs, lists.Validate()...)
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

// Template documents list changes without copying the built-in lists.
func Template() (string, error) {
	return `# Agentbox configuration
# Lists extend the built-in values. Prefix entries with ! to deny them.
# The list examples also work in a workspace file (agentbox grant edit .).
# Workspace grant changes apply with agentbox grant apply.
# List changes apply on the next invocation.
#
# [session]
# env = ["GITHUB_TOKEN", "HF_*", "!CLAUDE_CODE_ENTRYPOINT"]
# [session.claude_settings]
# keys = ["!theme", "outputStyle"]
# [session.codex_config]
# keys = ["!personality", "tui.animations"]
# [session.grok_config]
# keys = ["!ui.vim_mode"]
# [session.agy_settings]
# keys = ["!model"]
# [routing.host_commands]
# claude = ["!mcp"]
#
# Managed image; the default is the one this CLI was released with.
# Move workspaces to a changed image with agentbox upgrade --all.
# [image]
# tag = "ghcr.io/keithcoredumped/agentbox-base:YOUR_TAG"
# digest = "sha256:..."
#
# Download mirrors for the tool layer: github, claude, npm.
# HTTP(S) base URLs without credentials, query or fragment.
# [tools.mirrors]
# github = "https://mirror.example/github"
# npm = "https://mirror.example/npm"
#
# [logging]
# sensitive = true
#
# Extra files are appended to built-in deliveries. optional defaults to false.
# [[session.files]]
# host = "~/example.json"
# guest = ".config/example.json"
# optional = true
#
# How workspaces with gpu = true get NVIDIA GPUs on this host: "toolkit"
# (default, NVIDIA Container Toolkit, docker --gpus) or "cdi" (a CDI spec
# generated with nvidia-ctk; no root install needed). Apply with
# agentbox grant apply in each GPU workspace.
# [gpu]
# inject = "cdi"
#
# Optional network proxy for workspaces with network = "proxy".
# Apply proxy changes with agentbox config apply. Other modes
# ([proxy.standalone]), subnets and the image override are described in
# the user configuration documentation.
# [proxy]
# mode = "host"
# final = "proxy"
# reject = []
# direct = []
# proxy = []
# [proxy.host]
# upstream = "socks5://127.0.0.1:7890"
# relay_port = 17890
# [proxy.gateway]
# enable = false
# port = 18080
`, nil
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
