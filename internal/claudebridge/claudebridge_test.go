//go:build darwin || linux

package claudebridge

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/KeithCoreDumped/agentbox/internal/config"
	"github.com/KeithCoreDumped/agentbox/internal/paths"
	"github.com/KeithCoreDumped/agentbox/internal/rundir"
)

func testKeys() []string { return config.Default().Session.ClaudeSettings.Keys }

func projectFile(t *testing.T, body string) (map[string]any, []string, error) {
	t.Helper()
	p := filepath.Join(t.TempDir(), "settings.json")
	if body != "" {
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return Project(p, testKeys())
}

func TestProjectWhitelistedKeys(t *testing.T) {
	proj, warns, err := projectFile(t, `{
		"model": "claude-opus-4-1",
		"theme": "dark",
		"statusLine": {"type": "command", "command": "ccstatusline", "padding": 2},
		"permissions": {"allow": ["Bash(*)"]},
		"env": {"SECRET": "x"},
		"other": true
	}`)
	if err != nil {
		t.Fatal(err)
	}
	if len(warns) != 0 {
		t.Fatalf("warnings = %v", warns)
	}
	for _, k := range []string{"model", "theme", "statusLine"} {
		if _, ok := proj[k]; !ok {
			t.Errorf("projection missing %q: %v", k, proj)
		}
	}
	// Keys outside the whitelist are not projected even when present.
	for _, banned := range []string{"permissions", "env", "other"} {
		if _, ok := proj[banned]; ok {
			t.Errorf("projection leaked %q", banned)
		}
	}
}

func TestProjectMissingFileIsEmpty(t *testing.T) {
	proj, warns, err := Project(filepath.Join(t.TempDir(), "absent.json"), testKeys())
	if err != nil || len(proj) != 0 || len(warns) != 0 {
		t.Fatalf("missing file: proj=%v warns=%v err=%v", proj, warns, err)
	}
}

func TestProjectBadJSON(t *testing.T) {
	secret := "sk-do-not-echo"
	_, _, err := projectFile(t, `{"model": "`+secret+`"`)
	if err == nil || strings.Contains(err.Error(), secret) {
		t.Fatalf("parse error must not echo content: %v", err)
	}
	if _, _, err := projectFile(t, `["x"]`); err == nil {
		t.Fatal("non-object JSON accepted")
	}
}

func TestProjectDeniedKeysWarn(t *testing.T) {
	keys := append(append([]string{}, testKeys()...), "env", "permissions", "apiKeyHelper")
	p := filepath.Join(t.TempDir(), "settings.json")
	if err := os.WriteFile(p, []byte(`{"env":{"A":"b"},"permissions":{},"model":"m"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	proj, warns, err := Project(p, keys)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := proj["env"]; ok {
		t.Error("denied key env was projected")
	}
	if _, ok := proj["permissions"]; ok {
		t.Error("denied key permissions was projected")
	}
	if len(warns) != 3 {
		t.Fatalf("want 3 denial warnings, got %v", warns)
	}
	if proj["model"] != "m" {
		t.Errorf("whitelisted model not projected: %v", proj)
	}
}

func TestProjectStatusLineHostPathDropped(t *testing.T) {
	for _, cmd := range []string{
		"/Users/alice/.nvm/bin/ccstatusline",
		"~/.local/bin/ccstatusline",
		"$HOME/bin/ccstatusline",
	} {
		proj, warns, err := projectFile(t,
			`{"statusLine": {"type":"command","command": "`+cmd+`"}, "theme":"dark"}`)
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := proj["statusLine"]; ok {
			t.Errorf("%q: path-bound statusLine was projected", cmd)
		}
		if len(warns) != 1 || !strings.Contains(warns[0], "statusLine") {
			t.Errorf("%q: missing drop warning: %v", cmd, warns)
		}
		if len(warns) > 0 && strings.Contains(warns[0], cmd) {
			t.Errorf("%q: command value leaked into warning: %v", cmd, warns)
		}
		if proj["theme"] != "dark" {
			t.Errorf("%q: unrelated keys must still project", cmd)
		}
	}
	// Bare command names pass.
	proj, warns, err := projectFile(t,
		`{"statusLine": {"type":"command","command":"ccstatusline --foo"}}`)
	if err != nil || len(warns) != 0 {
		t.Fatalf("bare command: warns=%v err=%v", warns, err)
	}
	if _, ok := proj["statusLine"]; !ok {
		t.Error("bare-command statusLine was dropped")
	}
}

func TestCallerSettings(t *testing.T) {
	for _, yes := range [][]string{
		{"--settings", "/tmp/s.json"},
		{"--settings=/tmp/s.json"},
		{"-p", "hi", "--settings", "{}"},
	} {
		if !CallerSettings(yes) {
			t.Errorf("CallerSettings(%v) = false", yes)
		}
	}
	for _, no := range [][]string{
		{},
		{"--print", "hi"},
		{"--settings-json", "x"},
		{"--", "--settings", "/tmp/s.json"},
		{"-p", "--", "--settings=x"},
	} {
		if CallerSettings(no) {
			t.Errorf("CallerSettings(%v) = true", no)
		}
	}
}

func TestSettingsPath(t *testing.T) {
	env := func(v string) func(string) string {
		return func(k string) string {
			if k == "CLAUDE_CONFIG_DIR" {
				return v
			}
			return ""
		}
	}
	if got := SettingsPath(env("/tmp/cc")); got != "/tmp/cc/settings.json" {
		t.Errorf("SettingsPath = %q", got)
	}
	home, _ := os.UserHomeDir()
	if got := SettingsPath(env("")); got != filepath.Join(home, ".claude", "settings.json") {
		t.Errorf("SettingsPath = %q", got)
	}
}

func TestProjectableKeysOmitsDenied(t *testing.T) {
	got := ProjectableKeys(append(append([]string{}, testKeys()...), "env", "permissions"))
	if strings.Join(got, ",") != strings.Join(testKeys(), ",") {
		t.Fatalf("ProjectableKeys = %v, want %v", got, testKeys())
	}
}

func TestWriteFile(t *testing.T) {
	runDir := t.TempDir()
	rw, err := rundir.Open(runDir)
	if err != nil {
		t.Fatal(err)
	}
	defer rw.Close()
	rel, err := WriteFile(rw, "exec1", map[string]any{"model": "m"})
	if err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(runDir, rel)
	if filepath.Base(p) != "exec1.claude-settings.json" {
		t.Errorf("path = %q", p)
	}
	if GuestFile("exec1") != paths.GuestExecDir+"/exec1.claude-settings.json" {
		t.Errorf("GuestFile = %q", GuestFile("exec1"))
	}
	fi, err := os.Stat(p)
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode = %v, %v", fi, err)
	}
	var got map[string]any
	data, _ := os.ReadFile(p)
	if err := json.Unmarshal(data, &got); err != nil || got["model"] != "m" {
		t.Fatalf("content = %s, %v", data, err)
	}
}

func TestPermissionEnv(t *testing.T) {
	unset := func(string) (string, bool) { return "", false }
	empty := func(string) (string, bool) { return "", true }
	allow := func(string) bool { return true }
	deny := func(string) bool { return false }
	for _, tc := range []struct {
		name   string
		full   bool
		lookup func(string) (string, bool)
		allows func(string) bool
		want   string
	}{
		{"full", true, unset, allow, RmWaiverEnv + "=1"},
		{"ask", false, unset, allow, ""},
		{"caller value kept", true, empty, allow, ""},
		{"denied by env rules", true, unset, deny, ""},
	} {
		if got := strings.Join(PermissionEnv(tc.full, tc.lookup, tc.allows), ","); got != tc.want {
			t.Errorf("%s: got %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestApplyPermission(t *testing.T) {
	proj := map[string]any{"model": "opus"}
	ApplyPermission(proj, false)
	if len(proj) != 1 {
		t.Fatalf("ask wrote keys: %v", proj)
	}
	ApplyPermission(proj, true)
	perms, _ := proj["permissions"].(map[string]any)
	// The dialog key is top-level in Claude's schema, not under permissions.
	if perms["defaultMode"] != "bypassPermissions" || len(perms) != 1 ||
		proj["skipDangerousModePermissionPrompt"] != true || proj["model"] != "opus" {
		t.Fatalf("full: %v", proj)
	}
}
