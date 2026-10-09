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
