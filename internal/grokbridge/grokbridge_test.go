package grokbridge

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/KeithCoreDumped/agentbox/internal/paths"
	"github.com/KeithCoreDumped/agentbox/internal/rundir"
)

func envOf(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

func testKeys() []string {
	return []string{
		"models.default", "models.default_reasoning_effort",
		"ui.status_line", "ui.simple_mode", "ui.vim_mode", "ui.screen_mode",
	}
}

func TestLoadMissingConfigEmptyProjection(t *testing.T) {
	home := t.TempDir()
	b, err := Load(envOf(map[string]string{
		"GROK_HOME": home,
	}), testKeys(), true)
	if err != nil {
		t.Fatal(err)
	}
	if string(b.Config) == "" {
		t.Fatalf("bridge: %+v", b)
	}
	got := string(b.Config)
	for _, want := range []string{
		"preferred_method", "api_key",
		"exclude", APIKeyEnv,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("generated block missing %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "models") || strings.Contains(got, "simple_mode") {
		t.Errorf("empty host projected keys:\n%s", got)
	}
	if len(b.Projected) != 0 {
		t.Errorf("projected %v", b.Projected)
	}
}

func TestLoadBadTOMLDoesNotEchoContent(t *testing.T) {
	home := t.TempDir()
	path := filepath.Join(home, "config.toml")
	secret := "sk-secret-in-toml"
	if err := os.WriteFile(path, []byte("[models\n"+secret+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := Load(envOf(map[string]string{"GROK_HOME": home}), testKeys(), true)
	if err == nil || !strings.Contains(err.Error(), path) {
		t.Fatalf("want path in error, got %v", err)
	}
	if strings.Contains(err.Error(), secret) || strings.Contains(err.Error(), "[models") {
		t.Fatalf("error echoed file content: %v", err)
	}
}

func TestProjectReservedAndUnsupported(t *testing.T) {
	host := map[string]any{
		"auth":   map[string]any{"preferred_method": "oauth"},
		"models": map[string]any{"default": map[string]any{"id": "nested"}},
		"ui":     map[string]any{"simple_mode": true},
	}
	_, projected, warnings := Project(host, []string{"auth", "models.default", "ui.simple_mode", "sandbox"})
	joined := strings.Join(warnings, "\n")
	if !strings.Contains(joined, `session.grok_config key "auth" is reserved`) {
		t.Errorf("want reserved warning: %v", warnings)
	}
	if !strings.Contains(joined, `session.grok_config key "sandbox" is reserved`) {
		t.Errorf("want reserved sandbox: %v", warnings)
	}
	if !strings.Contains(joined, `session.grok_config key "models.default" has an unsupported value type`) {
		t.Errorf("want unsupported type: %v", warnings)
	}
	if len(projected) != 1 || projected[0] != "ui.simple_mode" {
		t.Errorf("projected %v", projected)
	}
}

func TestProjectDropsPathStatusLine(t *testing.T) {
	host := map[string]any{
		"ui": map[string]any{
			"status_line": map[string]any{
				"type":    "command",
				"command": "/usr/local/bin/ccstatusline",
			},
		},
	}
	_, projected, warnings := Project(host, []string{"ui.status_line"})
	if len(projected) != 0 {
		t.Errorf("projected dropped status_line: %v", projected)
	}
	joined := strings.Join(warnings, "\n")
	if !strings.Contains(joined, "ui.status_line") || !strings.Contains(joined, "host path") {
		t.Errorf("want status_line drop: %v", warnings)
	}
	if strings.Contains(joined, "/usr/local/bin") || strings.Contains(joined, "ccstatusline") {
		t.Errorf("warning echoed command: %v", warnings)
	}
}

func TestProjectKeepsBuiltinStatusLine(t *testing.T) {
	host := map[string]any{
		"ui": map[string]any{
			"status_line": map[string]any{
				"type":             "builtin",
				"items":            []any{"model", "context"},
				"padding":          int64(1),
				"refresh_interval": int64(1000),
			},
		},
	}
	root, projected, warnings := Project(host, []string{"ui.status_line"})
	if len(warnings) != 0 || len(projected) != 1 {
		t.Fatalf("projected=%v warnings=%v", projected, warnings)
	}
	data, err := Encode(root)
	if err != nil {
		t.Fatal(err)
	}
	got := string(data)
	for _, want := range []string{`type = "builtin"`, "model", "context"} {
		if !strings.Contains(got, want) {
			t.Errorf("encoded status_line missing %q:\n%s", want, got)
		}
	}
}

func TestLoadDropsCallerOverlay(t *testing.T) {
	home := t.TempDir()
	if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte("[ui]\nsimple_mode = true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	b, err := Load(envOf(map[string]string{
		"GROK_HOME":        home,
		"GROK_CONFIG":      "models.default = \"x\"",
		"GROK_CONFIG_PATH": "/tmp/x.toml",
	}), testKeys(), true)
	if err != nil {
		t.Fatal(err)
	}
	got := string(b.Config)
	if !strings.Contains(got, "simple_mode") || !strings.Contains(got, "preferred_method") {
		t.Errorf("projection not written despite overlay:\n%s", got)
	}
	warnings := strings.Join(b.ConfigWarnings, "\n")
	if !strings.Contains(warnings, "overlay GROK_CONFIG, GROK_CONFIG_PATH") {
		t.Errorf("warnings missing overlay names:\n%s", warnings)
	}
	if strings.Contains(warnings, "models.default") || strings.Contains(warnings, "/tmp/x.toml") {
		t.Errorf("warnings echoed a value:\n%s", warnings)
	}
}

func TestArgWarnings(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"--leader"}, "--leader"},
		{[]string{"agent", "--leader", "stdio"}, "--leader"},
		{[]string{"--leader-socket", "/tmp/x"}, "--leader-socket"},
		{[]string{"--leader-socket=/tmp/x"}, "--leader-socket"},
		{[]string{"agent", "serve"}, "grok agent serve"},
		{[]string{"agent", "headless"}, "grok agent headless"},
		{[]string{"agent", "leader"}, "grok agent leader"},
	} {
		got := strings.Join(ArgWarnings(tc.args), "\n")
		if !strings.Contains(got, tc.want) {
			t.Errorf("%v: got %q, want %q", tc.args, got, tc.want)
		}
		if strings.Contains(got, "/tmp/x") {
			t.Errorf("%v: warning echoed a value: %q", tc.args, got)
		}
	}
	for _, args := range [][]string{
		{"agent", "stdio"},
		{"agent", "--always-approve", "stdio"},
		{"agent"},
		{"-p", "serve"},
		{"--", "--leader"},
		{"--", "agent", "serve"},
	} {
		if w := ArgWarnings(args); len(w) != 0 {
			t.Errorf("%v: unexpected warnings %v", args, w)
		}
	}
}

func TestWriteFileAndGuestPath(t *testing.T) {
	runDir := t.TempDir()
	rw, err := rundir.Open(runDir)
	if err != nil {
		t.Fatal(err)
	}
	defer rw.Close()
	rel, err := WriteFile(rw, "exec1", []byte("x = 1\n"))
	if err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(runDir, rel)
	if filepath.Base(p) != "exec1.grok-config.toml" {
		t.Errorf("name: %s", p)
	}
	data, err := os.ReadFile(p)
	if err != nil || string(data) != "x = 1\n" {
		t.Fatalf("wrote %q (%v)", data, err)
	}
	if GuestFile() != ".grok/config.toml" {
		t.Errorf("guest: %s", GuestFile())
	}
	if !strings.HasSuffix(p, filepath.Join(paths.GuestExecDirName, FileName("exec1"))) {
		t.Errorf("path layout: %s", p)
	}
}

func TestProjectHostKeys(t *testing.T) {
	host := map[string]any{
		"models": map[string]any{
			"default":                  "grok-4",
			"default_reasoning_effort": "high",
		},
		"ui": map[string]any{
			"simple_mode": true,
			"vim_mode":    false,
			"screen_mode": "full",
		},
	}
	root, projected, warnings := Project(host, testKeys())
	if len(warnings) != 0 {
		t.Fatalf("warnings %v", warnings)
	}
	if strings.Join(projected, ",") != "models.default,models.default_reasoning_effort,ui.simple_mode,ui.vim_mode,ui.screen_mode" {
		t.Errorf("projected %v", projected)
	}
	data, err := Encode(root)
	if err != nil {
		t.Fatal(err)
	}
	got := string(data)
	for _, want := range []string{
		`default = "grok-4"`,
		`default_reasoning_effort = "high"`,
		"simple_mode = true",
		`preferred_method = "api_key"`,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q:\n%s", want, got)
		}
	}
}

func TestLoadPermissionMode(t *testing.T) {
	home := t.TempDir()
	if err := os.WriteFile(filepath.Join(home, "config.toml"),
		[]byte("[ui]\nsimple_mode = true\npermission_mode = \"ask\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	keys := append(testKeys(), "ui.permission_mode")
	b, err := Load(envOf(map[string]string{"GROK_HOME": home}), keys, true)
	if err != nil {
		t.Fatal(err)
	}
	got := string(b.Config)
	if !strings.Contains(got, `permission_mode = "always-approve"`) || !strings.Contains(got, "simple_mode = true") {
		t.Errorf("full:\n%s", got)
	}
	if !strings.Contains(strings.Join(b.ConfigWarnings, "\n"), `"ui.permission_mode" is reserved`) {
		t.Errorf("ui.permission_mode must be reserved: %v", b.ConfigWarnings)
	}
	b, err = Load(envOf(map[string]string{"GROK_HOME": home}), testKeys(), false)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b.Config), "permission_mode") {
		t.Errorf("ask wrote permission_mode:\n%s", b.Config)
	}
	if DeniedKey("ui") || DeniedKey("ui.status_line") || !DeniedKey("ui.permission_mode") {
		t.Error("only the exact ui.permission_mode key is reserved")
	}
}
