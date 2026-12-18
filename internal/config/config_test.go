package config

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
)

func TestTemplateRoundTrip(t *testing.T) {
	text, err := Template()
	if err != nil {
		t.Fatal(err)
	}
	if len(Validate(Default())) != 0 {
		t.Fatal(Validate(Default()))
	}
	path := isolatedConfig(t)
	var body strings.Builder
	inExample := false
	for _, comment := range strings.Split(text, "\n") {
		line, ok := strings.CutPrefix(comment, "# ")
		if ok && strings.HasPrefix(line, "[") {
			inExample = true
		} else if key, _, setting := strings.Cut(line, " = "); !ok || !setting || strings.ContainsAny(key, " \t") {
			inExample = false
		}
		if inExample {
			fmt.Fprintln(&body, line)
		}
	}
	if err := os.WriteFile(path, []byte(body.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.EnvRules().Allows("HF_TOKEN") || cfg.EnvRules().Allows("CLAUDE_CODE_ENTRYPOINT") {
		t.Fatalf("template env examples were not applied: %+v", cfg.EnvRules())
	}
	if cfg.Tools.Mirrors["github"] == "" || cfg.Tools.Mirrors["npm"] == "" {
		t.Fatalf("template mirror examples were not applied: %+v", cfg.Tools.Mirrors)
	}
}

func isolatedConfig(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "agentbox")
	t.Setenv("XDG_CONFIG_HOME", filepath.Dir(dir))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	return filepath.Join(dir, "config.toml")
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
	for _, k := range []string{"GEMINI_API_KEY", "GOOGLE_GEMINI_BASE_URL", "AGY_CLI_SAMPLE"} {
		if !cfg.EnvRules().Allows(k) {
			t.Errorf("default env rules do not allow %q", k)
		}
	}
	for _, k := range []string{"GOOGLE_API_KEY", "AGY_SAMPLE"} {
		if cfg.EnvRules().Allows(k) {
			t.Errorf("default env rules allow %q", k)
		}
	}
}

func TestMergedLists(t *testing.T) {
	body := `[session]
env = ["GITHUB_TOKEN", "HF_*", "TERM", "!X", "!PATH", "!TYPO", "CLAUDE_CODE_ENTRYPOINT", "!CLAUDE_CODE_ENTRYPOINT"]
[session.codex_config]
keys = ["!tui", "custom"]
[session.claude_settings]
keys = ["!theme", "extra"]
[routing.host_commands]
claude = ["!mcp"]
`
	if err := os.WriteFile(isolatedConfig(t), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	global, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if !global.EnvRules().Allows("HF_TOKEN") {
		t.Fatal("global HF_* was not added")
	}
	local := global.WithWorkspace(Lists{
		Session: SessionLists{Env: []string{"!HF_*", "X", "ABX_LOCAL", "!GEMINI_API_KEY"}},
		Routing: Routing{HostCommands: map[string][]string{"claude": {"mcp", "custom"}}},
	})
	for _, name := range []string{"GITHUB_TOKEN", "ABX_LOCAL", "CLAUDE_SAMPLE"} {
		if !local.EnvRules().Allows(name) {
			t.Errorf("%s should be allowed", name)
		}
	}
	for _, name := range []string{"HF_TOKEN", "X", "GEMINI_API_KEY", "CLAUDE_CODE_ENTRYPOINT", "PATH"} {
		if local.EnvRules().Allows(name) {
			t.Errorf("%s should be denied", name)
		}
	}
	if !slices.Contains(local.Session.CodexConfig.Keys, "tui.status_line") ||
		slices.Contains(local.Session.ClaudeSettings.Keys, "theme") ||
		!slices.Contains(local.Session.ClaudeSettings.Keys, "extra") ||
		slices.Contains(local.Routing.HostCommands["claude"], "mcp") ||
		!slices.Contains(local.Routing.HostCommands["claude"], "custom") {
		t.Fatalf("wrong merged projections or routes: %+v %+v", local.Session, local.Routing)
	}
	env := local.ListResults()[0]
	if !slices.Contains(env.Entries, ListEntry{Value: "X", Source: "workspace", DeniedBy: "global"}) ||
		!slices.Contains(env.Entries, ListEntry{Value: "GEMINI_API_KEY", Source: "built-in", DeniedBy: "workspace"}) {
		t.Fatalf("wrong denial provenance: %+v", env.Entries)
	}
	for _, want := range []string{"repeats a built-in entry", "already blocked", "matches no built-in", "both added and denied"} {
		if !strings.Contains(strings.Join(env.Info, "\n"), want) {
			t.Errorf("missing %q in %v", want, env.Info)
		}
	}
}

func TestListValidation(t *testing.T) {
	path := isolatedConfig(t)
	for _, tc := range []struct{ body, want string }{
		{`[session.env_passthrough]`, "use [session] env"},
		{`[session.env_passthrough]
keys = ["TERM"]`, "use [session] env"},
		{`session.env_passthrough.keys = ["TERM"]`, "use [session] env"},
		{`session.env = [""]`, "invalid list entry"},
		{`session.env = ["!"]`, "invalid list entry"},
		{`session.env = ["!*"]`, "invalid list entry"},
		{`session.env = ["HF_*TOKEN"]`, "invalid list entry"},
		{`session.env = ["HF_**"]`, "invalid list entry"},
		{`session.env = ["PATH", "AGENTBOX_CONTROL", "AGY_LLM_GATEWAY_*"]`, "reserved"},
		{`session.codex_config.keys = ["tui.*"]`, "invalid list entry"},
		{`session.codex_config.keys = ["model_provider"]`, "reserved"},
		{`routing.host_commands.claude = ["m*"]`, "invalid list entry"},
		{`routing.host_commands.unknown = []`, "unknown CLI"},
	} {
		if err := os.WriteFile(path, []byte(tc.body), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := Load(); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%q: got %v, want %q", tc.body, err, tc.want)
		}
	}
}

// These are the projection and host routing defaults from dc8b294.
func TestDefaultListsMatchBaseline(t *testing.T) {
	baseline := map[string][]string{
		"session.claude_settings.keys": {"model", "statusLine", "theme"},
		"session.codex_config.keys": {
			"model", "model_reasoning_effort", "model_verbosity",
			"model_context_window", "model_auto_compact_token_limit",
			"disable_response_storage", "personality",
			"tui.status_line", "tui.status_line_use_colors",
		},
		"session.grok_config.keys": {
			"models.default", "models.default_reasoning_effort", "ui.status_line",
			"ui.simple_mode", "ui.vim_mode", "ui.screen_mode",
		},
		"session.agy_settings.keys": {"model", "statusLine"},
		"routing.host_commands.claude": {
			"update", "doctor", "login", "logout", "auth", "mcp", "config", "setup-token", "--help", "-h",
		},
		"routing.host_commands.codex": {
			"login", "logout", "mcp", "completion", "completions", "update", "--help", "-h",
		},
		"routing.host_commands.grok": {
			"update", "login", "logout", "mcp", "plugin", "setup", "completions", "doctor",
			"leader", "clone", "cursor-worker", "--help", "-h",
		},
		"routing.host_commands.agy": {"update", "install", "changelog", "help", "--help", "-h", "--version"},
	}
	path := isolatedConfig(t)
	var body strings.Builder
	for _, spec := range Default().ListResults() {
		want, ok := baseline[spec.Name]
		if !ok {
			continue
		}
		var got []string
		for _, entry := range spec.Entries {
			got = append(got, entry.Value)
		}
		if !slices.Equal(got, want) {
			t.Errorf("%s = %v, baseline = %v", spec.Name, got, want)
		}
		delete(baseline, spec.Name)
		var quoted []string
		for _, value := range want {
			quoted = append(quoted, strconv.Quote(value))
		}
		fmt.Fprintf(&body, "%s = [%s]\n", spec.Name, strings.Join(quoted, ", "))
	}
	if len(baseline) != 0 {
		t.Fatalf("default lists missing: %v", baseline)
	}
	if err := os.WriteFile(path, []byte(body.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	for i, list := range Default().ListResults() {
		got := cfg.ListResults()[i]
		if list.Name != "session.env" && (!slices.Equal(list.Entries, got.Entries) || len(got.Info) != len(got.Entries)) {
			t.Errorf("copy of default list %s changed entries or lacked duplicate notices: %+v", list.Name, got)
		}
	}
}

func TestDefaultEnvMatchesBaseline(t *testing.T) {
	// Exact names and prefixes in the built-in rules, including hard exclusions.
	keys := strings.Fields(`
		ANTHROPIC_AUTH_TOKEN ANTHROPIC_API_KEY ANTHROPIC_BASE_URL GEMINI_API_KEY GOOGLE_GEMINI_BASE_URL
		NO_COLOR TERM LANG LC_ALL http_proxy https_proxy no_proxy HTTP_PROXY HTTPS_PROXY NO_PROXY ALL_PROXY all_proxy
	`)
	prefixes := strings.Fields("ANTHROPIC_ CLAUDE_ CODEX_ GROK_ XAI_ AGY_CLI_")
	never := strings.Fields(`
		PATH HOME USER LOGNAME NODE_OPTIONS SHELL CODEX_HOME CODEX_API_KEY CODEX_ACCESS_TOKEN CLAUDE_CONFIG_DIR
		GROK_HOME GROK_CONFIG GROK_CONFIG_PATH GROK_AUTH_PROVIDER_COMMAND GROK_LOG_FILE
		AGY_CLI_FORCE_FILE_TOKEN_STORAGE AGY_UNIFIED_LOGIN AGY_CLI_DISABLE_AUTO_UPDATE AGY_ACCOUNT AGY_ADC_AUTH
		GOOGLE_APPLICATION_CREDENTIALS GOOGLE_GENAI_USE_VERTEXAI
	`)
	neverPrefixes := strings.Fields("AGENTBOX_ ANTIGRAVITY_ AGY_LLM_GATEWAY_")
	hasPrefix := func(name string, prefixes []string) bool {
		return slices.ContainsFunc(prefixes, func(prefix string) bool { return strings.HasPrefix(name, prefix) })
	}
	cfg := Default()
	rules := cfg.EnvRules()
	corpus := slices.Concat(keys, never, []string{"GOOGLE_API_KEY", "AGY_OTHER", "FTP_PROXY", "AIONUI_SESSION", "UNLISTED"})
	for _, prefix := range slices.Concat(prefixes, neverPrefixes) {
		corpus = append(corpus, prefix, prefix+"FIXTURE", strings.TrimSuffix(prefix, "_"))
	}
	for _, pattern := range slices.Concat(cfg.Session.Env, neverEnv) {
		corpus = append(corpus, strings.ReplaceAll(pattern, "*", "FIXTURE"))
	}
	for _, name := range corpus {
		want := (slices.Contains(keys, name) || hasPrefix(name, prefixes)) &&
			!slices.Contains(never, name) && !hasPrefix(name, neverPrefixes)
		if got := rules.Allows(name); got != want {
			t.Errorf("%s forwarded = %v, want %v", name, got, want)
		}
	}
}

func TestGPUInject(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	path := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "agentbox", "config.toml")
	if got, err := LoadGPUInject(); err != nil || got != GPUInjectToolkit {
		t.Fatalf("missing file: %q, %v", got, err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ text, want, fail string }{
		{"", GPUInjectToolkit, ""},
		{"[gpu]\n", GPUInjectToolkit, ""},
		{"[gpu]\ninject = \"toolkit\"\n", GPUInjectToolkit, ""},
		{"[gpu]\ninject = \"cdi\"\n", GPUInjectCDI, ""},
		// Unrelated invalid keys do not block grant loading; Load reports them.
		{"[gpu]\ninject = \"cdi\"\n[image]\ntagg = \"x\"\n", GPUInjectCDI, ""},
		{"[gpu]\ninject = \"auto\"\n", "", `gpu.inject must be "toolkit" or "cdi"`},
		{"[gpu]\ninject = true\n", "", "invalid [gpu]"},
		{"[gpu]\ninjekt = \"cdi\"\n", GPUInjectToolkit, ""},
	} {
		if err := os.WriteFile(path, []byte(tc.text), 0o600); err != nil {
			t.Fatal(err)
		}
		got, err := LoadGPUInject()
		if tc.fail != "" {
			if err == nil || !strings.Contains(err.Error(), tc.fail) {
				t.Fatalf("%q: %v", tc.text, err)
			}
			continue
		}
		if err != nil || got != tc.want {
			t.Fatalf("%q: %q, %v", tc.text, got, err)
		}
	}
	for text, want := range map[string]string{
		"[gpu]\ninject = \"auto\"\n": `gpu.inject must be "toolkit" or "cdi"`,
		"[gpu]\ninjekt = \"cdi\"\n":  "unknown key gpu.injekt",
	} {
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := Load(); err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("Load %q: %v", text, err)
		}
	}
	if err := os.WriteFile(path, []byte("[gpu]\ninject = \"cdi\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if cfg, err := Load(); err != nil || cfg.GPUInject() != GPUInjectCDI {
		t.Fatalf("Load cdi: %+v, %v", cfg.GPU, err)
	}
}
