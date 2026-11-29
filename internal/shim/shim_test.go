package shim

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/KeithCoreDumped/agentbox/internal/config"
	"github.com/KeithCoreDumped/agentbox/internal/container"
	"github.com/KeithCoreDumped/agentbox/internal/logging"
	"github.com/KeithCoreDumped/agentbox/internal/paths"
	"github.com/KeithCoreDumped/agentbox/internal/session"
)

func TestSanitizePathDropsShimDir(t *testing.T) {
	tmp := t.TempDir()
	shimDir := filepath.Join(tmp, "shim")
	real := filepath.Join(tmp, "real")
	for _, d := range []string{shimDir, real} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// A symlinked spelling of the shim dir must be caught too.
	alias := filepath.Join(tmp, "alias")
	if err := os.Symlink(shimDir, alias); err != nil {
		t.Fatal(err)
	}
	got := sanitizePath(strings.Join([]string{shimDir, "/usr/bin", alias, real}, string(os.PathListSeparator)), shimDir)
	want := []string{"/usr/bin", real}
	if strings.Join(got, ":") != strings.Join(want, ":") {
		t.Fatalf("sanitizePath = %v, want %v", got, want)
	}
}

func TestResolveCLISkipsSelfAndNonExecutable(t *testing.T) {
	tmp := t.TempDir()
	self := filepath.Join(tmp, "agentbox")
	if err := os.WriteFile(self, []byte("bin"), 0o755); err != nil {
		t.Fatal(err)
	}

	d1 := filepath.Join(tmp, "d1") // contains a hardlink to self as "claude"
	d2 := filepath.Join(tmp, "d2") // contains a non-executable claude
	d3 := filepath.Join(tmp, "d3") // contains the real claude
	for _, d := range []string{d1, d2, d3} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Link(self, filepath.Join(d1, "claude")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(d2, "claude"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	real := filepath.Join(d3, "claude")
	if err := os.WriteFile(real, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	if got := resolveCLI("claude", []string{d1, d2, d3}, self); got != real {
		t.Fatalf("resolveCLI = %q, want %q", got, real)
	}
	if got := resolveCLI("codex", []string{d1, d2, d3}, self); got != "" {
		t.Fatalf("resolveCLI for missing cli = %q, want \"\"", got)
	}
}

func TestResolveCLISkipsSymlinkToSelf(t *testing.T) {
	tmp := t.TempDir()
	self := filepath.Join(tmp, "agentbox")
	if err := os.WriteFile(self, []byte("bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(self, filepath.Join(tmp, "claude")); err != nil {
		t.Fatal(err)
	}
	if got := resolveCLI("claude", []string{tmp}, self); got != "" {
		t.Fatalf("resolveCLI should skip symlink to self, got %q", got)
	}
}

func TestChildEnv(t *testing.T) {
	env := []string{
		"PATH=/shim:/usr/bin",
		"HOME=/home/u",
		"AGENTBOX_MODE=managed",
		"AGENTBOX_SHIM_DEPTH=0",
		"AGENTBOX_MANAGED=1",
	}
	got := childEnv(env, "/usr/bin:/bin", 1)
	joined := strings.Join(got, "\n")
	if !strings.Contains(joined, "PATH=/usr/bin:/bin") {
		t.Errorf("sanitized PATH missing: %v", got)
	}
	for _, banned := range []string{"AGENTBOX_MODE"} {
		for _, kv := range got {
			if strings.HasPrefix(kv, banned+"=") {
				t.Errorf("%s must not propagate: %v", banned, got)
			}
		}
	}
	if !strings.Contains(joined, "AGENTBOX_SHIM_DEPTH=2") {
		t.Errorf("depth should increment to 2: %v", got)
	}
	if n := strings.Count(joined, "AGENTBOX_SHIM_DEPTH="); n != 1 {
		t.Errorf("AGENTBOX_SHIM_DEPTH must be replaced, not duplicated (%d occurrences): %v", n, got)
	}
	if !strings.Contains(joined, "AGENTBOX_MANAGED=1") {
		t.Errorf("AGENTBOX_MANAGED should be preserved: %v", got)
	}
}

// A subcommand config group must contain the credential boundary even when
// the caller also supplied global config, and later caller options must win.
func TestCodexSubcommandConfigKeepsCredentialBoundary(t *testing.T) {
	defaults := []string{"-c", `model_provider="gateway"`, "-c", `model_providers.gateway.base_url="http://gw.agentbox:8080"`, "-c", `shell_environment_policy.exclude=["AGENTBOX_CODEX_API_KEY"]`, "-c", `model="default"`}
	for _, input := range [][]string{
		{"exec", "-c", `model="chosen"`, "hello"},
		{"-c", `model="global"`, "exec", "--config", `model="chosen"`, "hello"},
		{"--model", "global", "review", `--config=model="chosen"`},
	} {
		got := codexConfigScopes(defaults, input)
		command := 0
		for i, arg := range got {
			if arg == "exec" || arg == "review" {
				command = i
				break
			}
		}
		group := strings.Join(got[command+1:], " ")
		for _, boundary := range []string{`model_provider="gateway"`, `base_url="http://gw.agentbox:8080"`, `exclude=["AGENTBOX_CODEX_API_KEY"]`} {
			if !strings.Contains(group, boundary) {
				t.Fatalf("subcommand lost %s: %s", boundary, group)
			}
		}
		if strings.LastIndex(group, `model="chosen"`) < strings.LastIndex(group, `model="default"`) {
			t.Fatal("defaults replaced caller model")
		}
	}
	input := []string{"exec", "--", "-c"}
	if got := codexConfigScopes(defaults, input); strings.Join(got, " ") != strings.Join(input, " ") {
		t.Fatal("prompt altered")
	}
}

func TestCollectNoticesKeepsFallbackWarnings(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("XDG_STATE_HOME", filepath.Join(dir, "state"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(dir, "config"))
	warnings := []string{
		"parse uv.toml: unsupported syntax; keeping the previously generated uv.toml",
		"read pip.conf: denied; no previously generated pip.conf, host settings ignored",
		"cannot prepare gh (version probe: unsupported); using currently published version /tools/gh/1",
	}
	want := []string{"package-config-fallback", "package-config-fallback", "tool-fallback"}
	var got []string
	for _, n := range collectNotices(container.Info{}, config.Config{}, nil, false, nil, warnings) {
		if n.Code != "upgrade" {
			got = append(got, n.Code)
		}
	}
	if strings.Join(got, " ") != strings.Join(want, " ") {
		t.Fatalf("notices = %v, want %v", got, want)
	}
}

func TestUVNoticeTakesPrecedenceOverEmbeddedHostError(t *testing.T) {
	warnings := []string{"uv-cache-unavailable: host cache unsupported; previously generated status_line", "uv-link-unavailable: previously generated status_line"}
	notices := collectNotices(container.Info{}, config.Config{}, nil, false, nil, warnings)
	found := false
	linkFound := false
	for _, n := range notices {
		if n.Code == "uv-link-unavailable" {
			linkFound = true
		}
		if n.Code == "uv-cache-unavailable" {
			found = true
		}
		if n.Code == "package-config-fallback" || n.Code == "statusline-dropped" {
			t.Fatal("uv warning misclassified", n)
		}
	}
	if !found || !linkFound {
		t.Fatal("missing uv notice")
	}
}

func TestCollectNoticesAgy(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("XDG_STATE_HOME", filepath.Join(dir, "state"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(dir, "config"))
	warnings := []string{
		"agy remote-control is not supported in managed sessions and may fail",
		"agy --remote-agent is not supported in managed sessions and may fail",
	}
	notices := collectNotices(container.Info{}, config.Config{}, nil, false, []string{"model", "toolPermission"}, warnings)
	var skippedFound bool
	var argUnsupported int
	for _, n := range notices {
		switch n.Code {
		case "agy-settings-skipped":
			skippedFound = true
			if !strings.Contains(n.Message, "model") || !strings.Contains(n.Message, "toolPermission") {
				t.Errorf("agy-settings-skipped message missing keys: %q", n.Message)
			}
		case "agy-arg-unsupported":
			argUnsupported++
		case "codex-key-unsupported":
			t.Errorf("agy arg warning misclassified as codex-key-unsupported: %+v", n)
		}
	}
	if !skippedFound {
		t.Errorf("missing agy-settings-skipped notice in %+v", notices)
	}
	if argUnsupported != 2 {
		t.Errorf("want 2 agy-arg-unsupported notices, got %d (%+v)", argUnsupported, notices)
	}
}

func TestLogSessionForwardFailureCategoryAndCause(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	for _, tc := range []struct {
		code       int
		cause, cat string
	}{
		{92, "proxy reaper unavailable", "provisioning"},
		{95, "at most 8 distinct proxy targets per container", "config"},
	} {
		err := &session.ForwardError{Code: tc.code, Cause: errors.New(tc.cause)}
		logSession(sessionLog{name: "claude", argv: []string{"claude"}, root: "/ws", profile: "default", start: time.Now(), err: err})
		data, e := os.ReadFile(paths.LogFile())
		if e != nil {
			t.Fatal(e)
		}
		lines := strings.Split(strings.TrimSpace(string(data)), "\n")
		var ev logging.Event
		if e := json.Unmarshal([]byte(lines[len(lines)-1]), &ev); e != nil {
			t.Fatal(e)
		}
		if ev.ErrorCategory == nil || *ev.ErrorCategory != tc.cat || !strings.Contains(ev.Error, tc.cause) {
			t.Errorf("code %d: %+v", tc.code, ev)
		}
	}
}
