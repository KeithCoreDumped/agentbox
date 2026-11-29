package config

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/BurntSushi/toml"
)

func TestTemplateRoundTrip(t *testing.T) {
	text, err := Template()
	if err != nil {
		t.Fatal(err)
	}
	if len(Validate(Default())) != 0 {
		t.Fatal(Validate(Default()))
	}
	var got Config
	var body []string
	started := false
	for _, line := range strings.Split(text, "\n") {
		if line == "# [image]" {
			started = true
		}
		if started && strings.HasPrefix(line, "# ") {
			body = append(body, strings.TrimPrefix(line, "# "))
		}
	}
	if _, err := toml.Decode(strings.Join(body, "\n"), &got); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, Default()) {
		t.Fatalf("template differs from defaults: %#v", got)
	}
}

func TestLoadRejectsUnknownAndReserved(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	path := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "agentbox", "config.toml")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ text, want string }{
		{"[image]\ntagg = \"x\"\n", "unknown key image.tagg"},
		{"[session.claude_settings]\nkeys = [\"env\"]\n", "reserved"},
		{"[session.grok_config]\nkeys = [\"auth\"]\n", "reserved"},
		{"[session.agy_settings]\nkeys = [\"sandbox\"]\n", "reserved"},
		{"[session.agy_settings]\nkeys = [\"mcp.servers\"]\n", "reserved"},
		{"[[session.files]]\nhost = \"relative\"\nguest = \"../escape\"\n", "must be absolute"},
	} {
		if err := os.WriteFile(path, []byte(tc.text), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := Load(); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("input %q: got %v, want %q", tc.text, err, tc.want)
		}
	}
}

func TestLoadParseErrorDoesNotEchoInput(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	path := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "agentbox", "config.toml")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("[image]\ntag = 2026-99-99-secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := Load()
	if err == nil || strings.Contains(err.Error(), "secret") {
		t.Fatalf("unsafe parse error: %v", err)
	}
}

func TestAuxFileOmittedOptionalDefaultsFalse(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	path := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "agentbox", "config.toml")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("[[session.files]]\nhost = \"/tmp/missing\"\nguest = \"required.json\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Session.Files) != 1 || cfg.Session.Files[0].Optional {
		t.Fatalf("custom file became optional: %#v", cfg.Session.Files)
	}
}

func TestQuotedUnknownKeyLine(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	path := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "agentbox", "config.toml")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("[image]\n\"bad.key\" = true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := Load()
	if err == nil || !strings.Contains(err.Error(), ":2: unknown key") {
		t.Fatalf("line position: %v", err)
	}
}

// A semantically invalid [proxy] is reported by proxied workspaces and
// config check, not by every Load.
func TestLoadDefersProxyValidation(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	path := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "agentbox", "config.toml")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("[proxy]\nmode = \"standalone\"\n[proxy.standalone]\nconfig = \"/nonexistent.yaml\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load()
	if err != nil || cfg.Proxy == nil || cfg.Proxy.Mode != "standalone" {
		t.Fatalf("Load = %+v, %v", cfg.Proxy, err)
	}
}

func TestAgyDefaults(t *testing.T) {
	cfg := Default()
	wantCmds := []string{"update", "install", "changelog", "help", "--help", "-h", "--version"}
	if !reflect.DeepEqual(cfg.Routing.HostCommands["agy"], wantCmds) {
		t.Fatalf("routing.host_commands.agy = %v, want %v", cfg.Routing.HostCommands["agy"], wantCmds)
	}
	wantSettings := []string{"model", "statusLine"}
	if !reflect.DeepEqual(cfg.Session.AgySettings.Keys, wantSettings) {
		t.Fatalf("session.agy_settings.keys = %v, want %v", cfg.Session.AgySettings.Keys, wantSettings)
	}
	has := func(list []string, target string) bool {
		for _, v := range list {
			if v == target {
				return true
			}
		}
		return false
	}
	for _, k := range []string{"GEMINI_API_KEY", "GOOGLE_GEMINI_BASE_URL"} {
		if !has(cfg.Session.EnvPassthrough.Keys, k) {
			t.Errorf("env_passthrough.keys missing %q", k)
		}
	}
	if has(cfg.Session.EnvPassthrough.Keys, "GOOGLE_API_KEY") {
		t.Error("env_passthrough.keys must not include GOOGLE_API_KEY")
	}
	if !has(cfg.Session.EnvPassthrough.Prefixes, "AGY_CLI_") {
		t.Error("env_passthrough.prefixes missing AGY_CLI_")
	}
	for _, forbidden := range []string{"GOOGLE_", "AGY_"} {
		if has(cfg.Session.EnvPassthrough.Prefixes, forbidden) {
			t.Errorf("env_passthrough.prefixes must not include %q", forbidden)
		}
	}
}
