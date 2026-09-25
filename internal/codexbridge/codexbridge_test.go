//go:build darwin || linux

package codexbridge

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/KeithCoreDumped/agentbox/internal/config"
)

const testKey = "sk-test-SECRET-value"

func writeFile(t *testing.T, path, content string, mode os.FileMode) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
}

func TestReadAPIKeyAccepts(t *testing.T) {
	for _, body := range []string{
		`{"OPENAI_API_KEY":"` + testKey + `"}`,
		`{"OPENAI_API_KEY":"` + testKey + `","tokens":null,"last_refresh":null}`,
		`{"auth_mode":"apikey","OPENAI_API_KEY":"` + testKey + `"}`,
	} {
		p := filepath.Join(t.TempDir(), "auth.json")
		writeFile(t, p, body, 0o600)
		key, warnings, err := ReadAPIKey(p)
		if err != nil || key != testKey || len(warnings) != 0 {
			t.Errorf("ReadAPIKey(%s) = %q, %v, %v", body, key, warnings, err)
		}
	}
}

func TestReadAPIKeyRejects(t *testing.T) {
	for name, body := range map[string]string{
		"oauth":        `{"OPENAI_API_KEY":null,"tokens":{"id_token":"x","access_token":"` + testKey + `"}}`,
		"oauth+key":    `{"OPENAI_API_KEY":"` + testKey + `","tokens":{"access_token":"y"}}`,
		"chatgpt mode": `{"auth_mode":"chatgpt","OPENAI_API_KEY":"` + testKey + `"}`,
		"empty key":    `{"OPENAI_API_KEY":""}`,
		"no key":       `{"tokens":null}`,
		"number key":   `{"OPENAI_API_KEY":42}`,
		"unknown":      `{"OPENAI_API_KEY":"` + testKey + `","extra":1}`,
		"secret field": `{"OPENAI_API_KEY":"` + testKey + `","` + testKey + `":1}`,
		"not object":   `["` + testKey + `"]`,
		"garbage":      `{"OPENAI_API_KEY":"` + testKey,
	} {
		p := filepath.Join(t.TempDir(), "auth.json")
		writeFile(t, p, body, 0o600)
		_, _, err := ReadAPIKey(p)
		if err == nil {
			t.Errorf("%s: ReadAPIKey accepted %s", name, body)
			continue
		}
		if strings.Contains(err.Error(), testKey) {
			t.Errorf("%s: error leaks the key: %v", name, err)
		}
	}
}

func TestReadAPIKeyFileChecks(t *testing.T) {
	dir := t.TempDir()
	real := filepath.Join(dir, "real.json")
	writeFile(t, real, `{"OPENAI_API_KEY":"`+testKey+`"}`, 0o600)

	link := filepath.Join(dir, "auth.json")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	if _, _, err := ReadAPIKey(link); err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Errorf("symlink: err = %v", err)
	}

	if _, _, err := ReadAPIKey(dir); err == nil || !strings.Contains(err.Error(), "regular file") {
		t.Errorf("directory: err = %v", err)
	}

	big := filepath.Join(dir, "big.json")
	writeFile(t, big, `{"OPENAI_API_KEY":"`+strings.Repeat("a", maxAuthSize)+`"}`, 0o600)
	if _, _, err := ReadAPIKey(big); err == nil || !strings.Contains(err.Error(), "larger") {
		t.Errorf("oversized: err = %v", err)
	}

	if _, _, err := ReadAPIKey(filepath.Join(dir, "missing.json")); err == nil || !strings.Contains(err.Error(), "--with-api-key") {
		t.Errorf("missing: err = %v", err)
	}

	loose := filepath.Join(dir, "loose.json")
	writeFile(t, loose, `{"OPENAI_API_KEY":"`+testKey+`"}`, 0o644)
	key, warnings, err := ReadAPIKey(loose)
	if err != nil || key != testKey || len(warnings) != 1 || !strings.Contains(warnings[0], "chmod 600") {
		t.Errorf("loose perms: %q, %v, %v", key, warnings, err)
	}
}

func TestBaseURL(t *testing.T) {
	env := func(v string) func(string) string {
		return func(k string) string {
			if k == BaseURLEnv {
				return v
			}
			return ""
		}
	}
	if u, err := BaseURL(env("https://gw.example/v1")); err != nil || u != "https://gw.example/v1" {
		t.Errorf("BaseURL = %q, %v", u, err)
	}
	for _, bad := range []string{"", "gw.example/v1", "ftp://gw.example", "https://user:pw@gw.example"} {
		if _, err := BaseURL(env(bad)); err == nil {
			t.Errorf("BaseURL(%q) accepted", bad)
		}
	}
}

func testKeys() []string { return config.Default().Session.CodexConfig.Keys }

func project(t *testing.T, config string) ([]string, error) {
	t.Helper()
	args, _, err := projectKeys(t, config, testKeys())
	return args, err
}

func projectKeys(t *testing.T, config string, keys []string) ([]string, []string, error) {
	t.Helper()
	p := filepath.Join(t.TempDir(), "config.toml")
	if config != "" {
		writeFile(t, p, config, 0o600)
	}
	return Project(p, "https://gw.example/v1", keys)
}

func TestProjectCustomProvider(t *testing.T) {
	args, err := project(t, `
model = "gpt-5"
model_provider = "OpenAI"
model_reasoning_effort = "high"
model_context_window = 200000
disable_response_storage = true
approval_policy = "never"
sandbox_mode = "danger-full-access"

[model_providers.OpenAI]
name = "OpenAI"
base_url = "https://host-only.example"
env_key = "HOST_KEY"
wire_api = "responses"
requires_openai_auth = true
http_headers = { "X-Secret" = "v" }
`)
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(args, " ")
	for _, want := range []string{
		`-c model="gpt-5"`,
		`-c model_reasoning_effort="high"`,
		`-c model_context_window=200000`,
		`-c disable_response_storage=true`,
		`-c model_provider="OpenAI"`,
		`-c model_providers.OpenAI.name="OpenAI"`,
		`-c model_providers.OpenAI.base_url="https://gw.example/v1"`,
		`-c model_providers.OpenAI.env_key="AGENTBOX_CODEX_API_KEY"`,
		`-c model_providers.OpenAI.wire_api="responses"`,
		`-c model_providers.OpenAI.supports_websockets=false`,
		`-c model_providers.OpenAI.requires_openai_auth=false`,
		`-c shell_environment_policy.exclude=["AGENTBOX_CODEX_API_KEY"]`,
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("projection missing %s:\n%s", want, joined)
		}
	}
	for _, banned := range []string{"host-only", "HOST_KEY", "X-Secret", "approval_policy", "sandbox_mode"} {
		if strings.Contains(joined, banned) {
			t.Errorf("projection leaked %s:\n%s", banned, joined)
		}
	}
}

func TestProjectDefaultProvider(t *testing.T) {
	for _, cfg := range []string{"", `model = "gpt-5"`, `model_provider = "openai"`} {
		args, err := project(t, cfg)
		if err != nil {
			t.Fatalf("%q: %v", cfg, err)
		}
		joined := strings.Join(args, " ")
		if !strings.Contains(joined, `-c model_provider="OpenAI"`) ||
			!strings.Contains(joined, `-c model_providers.OpenAI.name="OpenAI"`) ||
			!strings.Contains(joined, `model_providers.OpenAI.base_url="https://gw.example/v1"`) {
			t.Errorf("%q: want the OpenAI provider mapped directly:\n%s", cfg, joined)
		}
	}
}

func TestProjectRejects(t *testing.T) {
	for name, cfg := range map[string]string{
		"chat wire":           "model_provider = \"x\"\n[model_providers.x]\nwire_api = \"chat\"\n",
		"no wire":             "model_provider = \"x\"\n[model_providers.x]\nname = \"X\"\n",
		"no table":            `model_provider = "x"`,
		"azure":               "model_provider = \"az\"\n[model_providers.az]\nname = \"Azure\"\nwire_api = \"responses\"\n",
		"query params":        "model_provider = \"x\"\n[model_providers.x]\nwire_api = \"responses\"\nquery_params = { api-version = \"1\" }\n",
		"auth command":        "model_provider = \"x\"\n[model_providers.x]\nwire_api = \"responses\"\nauth.command = [\"get-token\", \"secret\"]\n",
		"quoted auth command": "model_provider = \"x\"\n[model_providers.x]\nwire_api = \"responses\"\n\"auth.command\" = \"get-token\"\n",
		"builtin oss":         `model_provider = "ollama"`,
		"bad id":              "model_provider = \"a.b\"\n[model_providers.\"a.b\"]\nwire_api = \"responses\"\n",
		"profile":             `profile = "work"`,
		"bad toml":            `model = `,
	} {
		if _, err := project(t, cfg); err == nil {
			t.Errorf("%s: Project accepted:\n%s", name, cfg)
		}
	}
}

// TestProjectNestedKeys: dotted whitelist keys read nested TOML tables
// and keep the dotted form as the -c key name (design 02 §8.1).
func TestProjectNestedKeys(t *testing.T) {
	args, err := project(t, `
personality = "friendly"

[tui]
status_line = ["model-with-reasoning", "current-dir"]
status_line_use_colors = true
`)
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(args, " ")
	for _, want := range []string{
		`-c personality="friendly"`,
		`-c tui.status_line=["model-with-reasoning","current-dir"]`,
		`-c tui.status_line_use_colors=true`,
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("projection missing %s:\n%s", want, joined)
		}
	}
}

// TestProjectDeniedKeysWarn: a reserved key in the whitelist is skipped
// with a warning rather than projected or fatal, and a denied key
// present in the host config must not leak its value (design 02 §8.1).
func TestProjectDeniedKeysWarn(t *testing.T) {
	for _, denied := range []string{
		"model_provider", "model_providers.x.base_url", "profile",
		"profiles.work", "shell_environment_policy.exclude",
		"approval_policy", "approvals_reviewer", "sandbox_mode",
		"sandbox_workspace_write.network_access", "mcp_servers.fs",
		"projects./tmp/ws",
	} {
		args, warns, err := projectKeys(t, "model = \"gpt-5\"\n", []string{"model", denied})
		if err != nil {
			t.Fatalf("%s: %v", denied, err)
		}
		if len(warns) != 1 || !strings.Contains(warns[0], denied) {
			t.Errorf("%s: missing denial warning: %v", denied, warns)
		}
		if !strings.Contains(strings.Join(args, " "), `-c model="gpt-5"`) {
			t.Errorf("%s: whitelisted keys must still project:\n%s", denied, args)
		}
	}
	// Denied keys present in the host config must not leak values — the
	// bridge's own provider/exclusion -c overrides are not the host's.
	args, warns, err := projectKeys(t, `
model = "gpt-5"
approval_policy = "SENTINEL"
sandbox_mode = "SENTINEL"
approvals_reviewer = "SENTINEL"
shell_environment_policy.exclude = ["SENTINEL"]
sandbox_workspace_write.network_access = true

[mcp_servers.fs]
command = "SENTINEL"
`, []string{"model", "approval_policy", "sandbox_mode", "approvals_reviewer",
		"shell_environment_policy.exclude", "sandbox_workspace_write.network_access",
		"mcp_servers.fs"})
	if err != nil {
		t.Fatal(err)
	}
	if len(warns) != 6 {
		t.Errorf("want 6 denial warnings, got %v", warns)
	}
	if strings.Contains(strings.Join(args, " "), "SENTINEL") {
		t.Errorf("denied host values leaked:\n%s", args)
	}
}

// TestProjectUnsupportedTypeWarns: listing a table (e.g. tui) instead of
// a scalar/array key skips that entry with a warning rather than
// refusing the whole session.
func TestProjectUnsupportedTypeWarns(t *testing.T) {
	args, warns, err := projectKeys(t, `
model = "gpt-5"

[tui]
status_line = ["model"]
`, []string{"model", "tui"})
	if err != nil {
		t.Fatal(err)
	}
	if len(warns) != 1 || !strings.Contains(warns[0], `"tui"`) || !strings.Contains(warns[0], "unsupported") {
		t.Fatalf("want unsupported-type warning, got %v", warns)
	}
	if !strings.Contains(strings.Join(args, " "), `-c model="gpt-5"`) {
		t.Errorf("whitelisted keys must still project:\n%s", args)
	}
}

func TestLoadEndToEnd(t *testing.T) {
	home := t.TempDir()
	writeFile(t, filepath.Join(home, "auth.json"), `{"OPENAI_API_KEY":"`+testKey+`"}`, 0o600)
	env := map[string]string{"CODEX_HOME": home, BaseURLEnv: "https://gw.example/v1"}
	b, err := Load(func(k string) string { return env[k] }, testKeys())
	if err != nil {
		t.Fatal(err)
	}
	if b.APIKey != testKey {
		t.Errorf("APIKey not loaded")
	}
	if strings.Contains(strings.Join(b.Args, " "), testKey) {
		t.Errorf("key leaked into args: %v", b.Args)
	}
}

func TestCheckUserArgs(t *testing.T) {
	for _, ok := range [][]string{
		{"exec", "hi"},
		{"-c", "shell_environment_policy.include_only=[]", "app-server"},
		{"-c", "model=\"o3\""},
		{"--", "-c", "shell_environment_policy.exclude=[]"},
	} {
		if err := CheckUserArgs(ok); err != nil {
			t.Errorf("CheckUserArgs(%v) = %v", ok, err)
		}
	}
	for _, bad := range [][]string{
		{"-c", "shell_environment_policy.exclude=[]"},
		{"-cshell_environment_policy.exclude=[]"},
		{"--config", "shell_environment_policy={inherit=\"all\"}"},
		{"exec", "--config=shell_environment_policy.exclude=[]", "hi"},
	} {
		if err := CheckUserArgs(bad); err == nil {
			t.Errorf("CheckUserArgs(%v) accepted", bad)
		}
	}
}
