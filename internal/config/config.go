// Package config loads ~/.config/agentbox/config.toml: image tag/digest,
// routing whitelists, env passthrough, logging switches.
// See docs/design/01-shim-and-routing.md §6 and 02 §§5,8.
package config

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/BurntSushi/toml"

	"github.com/KeithCoreDumped/agentbox/internal/paths"
)

// Config mirrors config.toml. Missing file or keys fall back to Default.
type Config struct {
	Image   Image   `toml:"image"`
	Routing Routing `toml:"routing"`
	Session Session `toml:"session"`
	Logging Logging `toml:"logging"`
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

// Session holds the docker-exec env passthrough whitelist (design 03 §2).
type Session struct {
	EnvPassthrough EnvPassthrough `toml:"env_passthrough"`
}

// EnvPassthrough selects which host env vars are forwarded via -e NAME.
type EnvPassthrough struct {
	Keys     []string `toml:"keys"`
	Prefixes []string `toml:"prefixes"`
}

// Logging controls execution logging (design 04 §§4–5).
type Logging struct {
	// Sensitive enables the opt-in debug mode that may record more detail.
	// Default off; prompts/argv values stay redacted regardless.
	Sensitive bool `toml:"sensitive"`
}

// Default returns the built-in defaults from the design docs.
func Default() Config {
	return Config{
		Image: Image{Tag: "ghcr.io/keithcoredumped/agentbox-base:dev"},
		Routing: Routing{HostCommands: map[string][]string{
			"claude": {"update", "doctor", "login", "logout", "auth", "mcp", "config", "setup-token", "--help", "-h"},
			"codex":  {"login", "logout", "mcp", "--help", "-h"},
		}},
		Session: Session{EnvPassthrough: EnvPassthrough{
			Keys: []string{
				"ANTHROPIC_API_KEY", "ANTHROPIC_BASE_URL",
				"NO_COLOR", "TERM", "LANG", "LC_ALL",
				"http_proxy", "https_proxy", "no_proxy",
				"HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY",
			},
			// Codex credentials do not ride the passthrough: they come
			// from the host auth.json via the config bridge (design 02 §8).
			Prefixes: []string{"ANTHROPIC_", "AIONUI_", "CLAUDE_", "CODEX_"},
		}},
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
	// defaults; a decode error still returns whatever merged so far.
	_, err = toml.Decode(string(data), &cfg)
	return cfg, err
}
