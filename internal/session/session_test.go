//go:build darwin || linux

package session

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/KeithCoreDumped/agentbox/internal/config"
	"github.com/KeithCoreDumped/agentbox/internal/container"
	"github.com/KeithCoreDumped/agentbox/internal/paths"
	"github.com/KeithCoreDumped/agentbox/internal/proxy"
)

func testWhitelist() config.EnvRules {
	return config.Default().EnvRules()
}

func TestPassthroughEnv(t *testing.T) {
	env := []string{
		"ANTHROPIC_API_KEY=sk-secret",
		"CLAUDE_CODE_ENTRYPOINT=cli",                 // prefix CLAUDE_
		"AIONUI_SESSION=abc",                         // custom rule only
		"TERM=xterm-256color",                        // exact key
		"PATH=/usr/bin",                              // never
		"HOME=/Users/alice",                          // never
		"USER=intruder",                              // never
		"LOGNAME=intruder",                           // never
		"SHELL=/bin/zsh",                             // never
		"NODE_OPTIONS=--inspect",                     // never
		"AGENTBOX_MANAGED=0",                         // never (prefix)
		"AGENTBOX_EXEC_ID=spoofed",                   // never (prefix)
		"AGENTBOX_CODEX_API_KEY=x",                   // never (internal, bridge-generated)
		"CODEX_HOME=/Users/alice/.codex",             // never, despite CODEX_ prefix
		"CODEX_API_KEY=sk-bypass",                    // never, despite CODEX_ prefix
		"CODEX_ACCESS_TOKEN=tok",                     // never, despite CODEX_ prefix
		"OPENAI_API_KEY=sk-openai",                   // no longer whitelisted
		"CODEX_INTERNAL_ORIGINATOR_OVERRIDE=example", // prefix CODEX_
		"CLAUDE_CONFIG_DIR=/Users/alice/.claude",     // never, despite CLAUDE_ prefix
		"GROK_HOME=/Users/alice/.grok",               // never, despite GROK_ prefix
		"GROK_CONFIG=inline",                         // never: overlay unsupported
		"GROK_CONFIG_PATH=/tmp/g.toml",               // never
		"GROK_AUTH_PROVIDER_COMMAND=/bin/auth",       // never
		"GROK_LOG_FILE=/tmp/grok.log",                // never
		"XAI_API_KEY=sk-xai",                         // prefix XAI_, like ANTHROPIC_API_KEY
		"GROK_XAI_API_BASE_URL=https://gw/v1",        // prefix GROK_
		"UNRELATED=x",                                // not whitelisted
		"NO_EQUALS_SIGN",                             // malformed, skipped
	}
	got := passthroughEnv(env, testWhitelist())
	joined := strings.Join(got, "\n")
	for _, want := range []string{
		"ANTHROPIC_API_KEY=sk-secret",
		"CLAUDE_CODE_ENTRYPOINT=cli",
		"TERM=xterm-256color",
		"CODEX_INTERNAL_ORIGINATOR_OVERRIDE=example",
		"XAI_API_KEY=sk-xai",
		"GROK_XAI_API_BASE_URL=https://gw/v1",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("passthroughEnv missing %q: %v", want, got)
		}
	}
	for _, banned := range []string{"PATH=", "HOME=", "USER=", "LOGNAME=", "SHELL=", "NODE_OPTIONS=", "AGENTBOX_",
		"CODEX_HOME=", "CODEX_API_KEY=", "CODEX_ACCESS_TOKEN=", "OPENAI_", "AIONUI_", "CLAUDE_CONFIG_DIR=",
		"GROK_HOME=", "GROK_CONFIG=", "GROK_CONFIG_PATH=", "GROK_AUTH_PROVIDER_COMMAND=",
		"GROK_LOG_FILE="} {
		for _, kv := range got {
			if strings.HasPrefix(kv, banned) {
				t.Errorf("passthroughEnv forwarded %q", kv)
			}
		}
	}
	custom := testWhitelist()
	custom.Allow = append(custom.Allow, "AIONUI_*")
	if got := passthroughEnv([]string{"AIONUI_SESSION=abc"}, custom); len(got) != 1 || got[0] != "AIONUI_SESSION=abc" {
		t.Errorf("explicit AIONUI_* forwarding = %v", got)
	}
	if strings.Contains(joined, "UNRELATED") {
		t.Errorf("passthroughEnv forwarded non-whitelisted var: %v", got)
	}
}

func TestIdentityEnvNeverForwardedEvenWhenWhitelisted(t *testing.T) {
	wl := config.EnvRules{Allow: []string{"HOME", "USER", "LOGNAME", "TERM"}}
	got := passthroughEnv([]string{
		"HOME=/other", "USER=other", "LOGNAME=other", "TERM=xterm",
	}, wl)
	if strings.Join(got, ",") != "TERM=xterm" {
		t.Fatalf("passthroughEnv = %v, want only TERM", got)
	}
}

func TestAgyEnvPassthroughAndNever(t *testing.T) {
	// Default config forwards GEMINI_API_KEY, GOOGLE_GEMINI_BASE_URL, and AGY_CLI_*,
	// while blocking AGY_CLI_FORCE_FILE_TOKEN_STORAGE and AGY_CLI_DISABLE_AUTO_UPDATE
	// from caller env (only extraEnv injected by Agentbox sets them).
	env := []string{
		"GEMINI_API_KEY=gm-secret",
		"GOOGLE_GEMINI_BASE_URL=https://gemini.example",
		"AGY_CLI_THEME=dark",
		"AGY_CLI_FORCE_FILE_TOKEN_STORAGE=0",
		"AGY_UNIFIED_LOGIN=true",
		"AGY_CLI_DISABLE_AUTO_UPDATE=0",
		"AGY_ACCOUNT=alice@example.com",
		"AGY_ADC_AUTH=1",
		"GOOGLE_APPLICATION_CREDENTIALS=/tmp/adc.json",
		"GOOGLE_GENAI_USE_VERTEXAI=true",
		"GOOGLE_API_KEY=should-not-pass",
		"AGY_OTHER=should-not-pass",
		"ANTIGRAVITY_TOKEN=secret",
		"AGY_LLM_GATEWAY_URL=https://gw.example",
	}
	got := passthroughEnv(env, testWhitelist())
	want := []string{
		"AGY_CLI_THEME=dark",
		"GEMINI_API_KEY=gm-secret",
		"GOOGLE_GEMINI_BASE_URL=https://gemini.example",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("passthroughEnv(default) = %v, want %v", got, want)
	}

	// Even when explicitly whitelisted via keys and prefixes, all new envNever keys
	// and ANTIGRAVITY_* / AGY_LLM_GATEWAY_* prefixes remain blocked.
	explicitWL := config.EnvRules{
		Allow: []string{
			"AGY_CLI_FORCE_FILE_TOKEN_STORAGE",
			"AGY_UNIFIED_LOGIN",
			"AGY_CLI_DISABLE_AUTO_UPDATE",
			"AGY_ACCOUNT",
			"AGY_ADC_AUTH",
			"GOOGLE_APPLICATION_CREDENTIALS",
			"GOOGLE_GENAI_USE_VERTEXAI",
			"TERM",
			"ANTIGRAVITY_*",
			"AGY_LLM_GATEWAY_*",
			"AGENTBOX_*",
		},
	}
	blockedEnv := []string{
		"AGY_CLI_FORCE_FILE_TOKEN_STORAGE=1",
		"AGY_UNIFIED_LOGIN=false",
		"AGY_CLI_DISABLE_AUTO_UPDATE=1",
		"AGY_ACCOUNT=alice",
		"AGY_ADC_AUTH=1",
		"GOOGLE_APPLICATION_CREDENTIALS=/etc/creds.json",
		"GOOGLE_GENAI_USE_VERTEXAI=1",
		"ANTIGRAVITY_SESSION=abc",
		"ANTIGRAVITY_HTTP_PROXY=http://127.0.0.1:8080",
		"AGY_LLM_GATEWAY_KEY=k",
		"AGY_LLM_GATEWAY_HTTP_PROXY=http://127.0.0.1:8080",
		"AGENTBOX_HTTP_PROXY=http://127.0.0.1:8080",
		"TERM=xterm",
	}
	if got := passthroughEnv(blockedEnv, explicitWL); strings.Join(got, ",") != "TERM=xterm" {
		t.Fatalf("passthroughEnv(explicit) = %v, want only TERM=xterm", got)
	}
	if dropped := DroppedLoopbackProxies(blockedEnv, explicitWL); len(dropped) != 0 {
		t.Fatalf("DroppedLoopbackProxies reported envNever vars: %v", dropped)
	}
}

func TestLoopbackProxyWithheld(t *testing.T) {
	env := []string{
		"http_proxy=http://127.0.0.1:7890",
		"HTTPS_PROXY=http://10.0.0.2:3128",       // non-loopback: forwarded
		"https_proxy=127.0.0.1:7890",             // no scheme
		"HTTP_PROXY=http://localhost:7890",       // localhost
		"ALL_PROXY=socks5://[::1]:1080",          // IPv6, extra whitelisted key
		"FTP_PROXY=http://user:pw@0.0.0.0:8080/", // unspecified, userinfo
		"NO_PROXY=127.*,localhost",               // never a proxy address
		"no_proxy=localhost",
		"ANTHROPIC_BASE_URL=http://127.0.0.1:8080", // not a proxy variable
	}
	wl := testWhitelist()
	wl.Allow = append(wl.Allow, "ALL_PROXY", "FTP_PROXY")
	got := passthroughEnv(env, wl)
	want := []string{
		"ANTHROPIC_BASE_URL=http://127.0.0.1:8080",
		"HTTPS_PROXY=http://10.0.0.2:3128",
		"NO_PROXY=127.*,localhost",
		"no_proxy=localhost",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("passthroughEnv = %v, want %v", got, want)
	}
	dropped := DroppedLoopbackProxies(env, wl)
	if d := strings.Join(dropped, ","); d != "ALL_PROXY,FTP_PROXY,HTTP_PROXY,http_proxy,https_proxy" {
		t.Errorf("DroppedLoopbackProxies = %v", dropped)
	}
	// Not whitelisted: neither forwarded nor reported.
	if d := DroppedLoopbackProxies([]string{"FTP_PROXY=http://127.0.0.1:1"}, testWhitelist()); len(d) != 0 {
		t.Errorf("reported non-whitelisted var: %v", d)
	}
}

func TestLoopbackProxy(t *testing.T) {
	for v, want := range map[string]bool{
		"http://127.0.0.1:7890":            true,
		"http://127.1.2.3":                 true,
		"127.0.0.1:7890":                   true,
		"http://LOCALHOST.:7890":           true,
		"http://proxy.localhost:1":         true,
		"http://[::1]:7890":                true,
		"http://[::ffff:127.0.0.1]:1":      true,
		"http://0.0.0.0:7890":              true,
		"http://192.168.1.10:7890":         false,
		"http://host.docker.internal:7890": false,
		"http://localhost-proxy:1":         false,
		"":                                 false,
		"http://[bad":                      false,
	} {
		if got := loopbackProxy("https_proxy=" + v); got != want {
			t.Errorf("loopbackProxy(%q) = %v, want %v", v, got, want)
		}
	}
}

func TestDockerExitClassification(t *testing.T) {
	for _, code := range []int{125, 126, 127} {
		if container.DockerExitCause(code, "Error response from daemon: x", "") == "" {
			t.Errorf("DockerExitCause(%d, daemon-stderr) = \"\"", code)
		}
	}
	for _, s := range []string{
		"Error response from daemon: Container is not running",
		"OCI runtime exec failed: exec failed: unable to start",
		`exec: "claude": executable file not found`,
	} {
		if container.DockerExitCause(126, s, "") == "" {
			t.Errorf("DockerExitCause(126, %q) = \"\"", s)
		}
	}
	// A non-docker exit code or CLI-flavored stderr must pass through.
	if c := container.DockerExitCause(1, "Error response from daemon: x", ""); c != "" {
		t.Errorf("DockerExitCause(1, ...) = %q", c)
	}
	if c := container.DockerExitCause(127, "claude: some CLI-level failure", ""); c != "" {
		t.Errorf("DockerExitCause(127, cli-stderr) = %q", c)
	}
}

// execStub records the docker exec argv and replays a canned stderr/exit.
// inspect always reports a running container.
const execStub = `#!/bin/sh
dir="$(dirname "$0")"
case "$1" in
  inspect)
    state="$(cat "$dir/state" 2>/dev/null || echo running)"
    printf '[{"Id":"cid123","Name":"/c","State":{"Status":"%s"},"Config":{"Labels":{}}}]\n' "$state" ;;
  exec)
    echo "$@" > "$dir/execargs"
    env > "$dir/execenv"
    if [ -p /dev/stdout ]; then kind=pipe; else kind=direct; fi
    echo "$kind" > "$dir/stdoutkind"
    [ -f "$dir/stderr" ] && cat "$dir/stderr" >&2
    exit "$(cat "$dir/code" 2>/dev/null || echo 0)" ;;
esac
exit 0
`

// installDockerStub drops the stub into a temp dir and prepends that dir
// to PATH so both session.dockerBin and container.dockerBin ("docker")
// resolve to it via LookPath. XDG_STATE_HOME is redirected too so the
// exec-id flock lands in a temp dir instead of the real state dir.
func installDockerStub(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte(execStub), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	// Pin pipe mode: whether `go test` itself has a terminal must not
	// leak into the docker argv under test.
	setTerminal(t, false)
	return dir
}

func setTerminal(t *testing.T, tty bool) {
	t.Helper()
	orig := isTerminal
	isTerminal = func(*os.File) bool { return tty }
	t.Cleanup(func() { isTerminal = orig })
}

func runningInfo() container.Info {
	return container.Info{ID: "cid123", Name: "c", State: "running"}
}

func TestExecArgLayout(t *testing.T) {
	dir := installDockerStub(t)
	// A stale internal value in the shim's own environment must neither
	// reach the container nor shadow the bridge-provided one.
	t.Setenv("AGENTBOX_CODEX_API_KEY", "spoofed")
	env := []string{"ANTHROPIC_API_KEY=sk-anthropic", "UNRELATED=x", "PATH=/x"}
	code, err := Exec(runningInfo(), "execid1", "/work/dir",
		[]string{"/usr/local/bin/claude", "--version"}, env, testWhitelist(),
		[]string{"AGENTBOX_CODEX_API_KEY=sk-bridge"})
	if err != nil || code != 0 {
		t.Fatalf("Exec = %d, %v", code, err)
	}
	data, err := os.ReadFile(filepath.Join(dir, "execargs"))
	if err != nil {
		t.Fatal(err)
	}
	got := string(data)
	for _, want := range []string{
		"exec -i -w /work/dir",
		"-e AGENTBOX_EXEC_ID=execid1",
		"-e AGENTBOX_CODEX_API_KEY -e ANTHROPIC_API_KEY ",
		// The real CLI runs under the in-container wrapper (docs/design/session-execution.md §4).
		"cid123 /usr/local/bin/agentbox-exec -- /usr/local/bin/claude --version",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("docker exec args missing %q:\n%s", want, got)
		}
	}
	// Values must never appear in docker argv (docs/design/session-execution.md §2.1).
	for _, banned := range []string{"sk-anthropic", "sk-bridge", "spoofed", "UNRELATED", "-e PATH"} {
		if strings.Contains(got, banned) {
			t.Errorf("docker exec argv contains %q:\n%s", banned, got)
		}
	}

	// The docker client resolves -e NAME from its own environment.
	data, err = os.ReadFile(filepath.Join(dir, "execenv"))
	if err != nil {
		t.Fatal(err)
	}
	clientEnv := string(data)
	for _, want := range []string{"ANTHROPIC_API_KEY=sk-anthropic\n", "AGENTBOX_CODEX_API_KEY=sk-bridge\n"} {
		if !strings.Contains(clientEnv, want) {
			t.Errorf("docker client env missing %q", strings.TrimSpace(want))
		}
	}
	if strings.Contains(clientEnv, "spoofed") {
		t.Errorf("docker client env kept the stale internal value")
	}
}

func TestExecTTYOnlyForInteractiveTerminal(t *testing.T) {
	dir := installDockerStub(t)
	// A regular file stands in for the shim's terminal stdout, so the stub
	// can tell whether docker got it directly or through the sampling pipe.
	out, err := os.Create(filepath.Join(t.TempDir(), "stdout"))
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	origStdout := os.Stdout
	os.Stdout = out
	t.Cleanup(func() { os.Stdout = origStdout })

	for _, tc := range []struct {
		tty        bool
		wantArgs   string
		wantStdout string
	}{
		// Pipe mode: argv identical to the pre-TTY layout,
		// stdout sampled for docker-error classification.
		{false, "exec -i -w /w ", "pipe"},
		// Interactive terminal: docker must own the terminal as stdout to
		// read and track the window size (docs/design/session-execution.md §1.1).
		{true, "exec -i -t -w /w ", "direct"},
	} {
		setTerminal(t, tc.tty)
		if code, err := Exec(runningInfo(), "e", "/w", []string{"claude"}, nil, testWhitelist(), nil); err != nil || code != 0 {
			t.Fatalf("tty=%v: Exec = %d, %v", tc.tty, code, err)
		}
		data, err := os.ReadFile(filepath.Join(dir, "execargs"))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(string(data), tc.wantArgs) {
			t.Errorf("tty=%v: docker args = %q, want prefix %q", tc.tty, data, tc.wantArgs)
		}
		kind, err := os.ReadFile(filepath.Join(dir, "stdoutkind"))
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.TrimSpace(string(kind)); got != tc.wantStdout {
			t.Errorf("tty=%v: docker stdout = %s, want %s", tc.tty, got, tc.wantStdout)
		}
	}
}

func TestExecEmptyRequiredEnvIsProvisionError(t *testing.T) {
	dir := installDockerStub(t)
	code, err := Exec(runningInfo(), "e", "/w", []string{"codex"}, nil, testWhitelist(),
		[]string{"AGENTBOX_CODEX_API_KEY="})
	var pe *ProvisionError
	if !errors.As(err, &pe) {
		t.Fatalf("Exec = %d, %v; want *ProvisionError", code, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "execargs")); !os.IsNotExist(err) {
		t.Fatal("docker exec ran with an empty required value")
	}
}

// TestExecLockLifecycle: the exec-id flock under run/<container>/exec/ is
// held for the session and removed on a clean exit (docs/design/session-execution.md §4).
func TestExecLockLifecycle(t *testing.T) {
	installDockerStub(t)
	code, err := Exec(runningInfo(), "lockid1", "/w",
		[]string{"/usr/local/bin/claude"}, nil, testWhitelist(), nil)
	if err != nil || code != 0 {
		t.Fatalf("Exec = %d, %v", code, err)
	}
	lockPath := filepath.Join(paths.RunExecDir("c"), "lockid1.lock")
	if _, err := os.Stat(lockPath); !os.IsNotExist(err) {
		t.Fatalf("exec lock file still present after clean exit: %v", err)
	}
}

// TestExecLockFailureIsProvisionError: an unacquirable exec lock means
// docker exec never runs.
func TestExecLockFailureIsProvisionError(t *testing.T) {
	dir := installDockerStub(t)
	// Block the exec dir with an unwritable parent lock path: make the
	// run dir a file so MkdirAll under it fails.
	runDir := paths.RunDir("c")
	if err := os.MkdirAll(filepath.Dir(runDir), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(runDir, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	code, err := Exec(runningInfo(), "e", "/w", []string{"claude"}, nil, testWhitelist(), nil)
	var pe *ProvisionError
	if !errors.As(err, &pe) {
		t.Fatalf("Exec = %d, %v; want *ProvisionError", code, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "execargs")); !os.IsNotExist(err) {
		t.Fatal("docker exec ran despite the exec lock failing")
	}
}

func TestExecDockerFailureIsProvisionError(t *testing.T) {
	dir := installDockerStub(t)
	if err := os.WriteFile(filepath.Join(dir, "stderr"),
		[]byte("Error response from daemon: Container cid123 is not running\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "code"), []byte("125"), 0o644); err != nil {
		t.Fatal(err)
	}
	code, err := Exec(runningInfo(), "e", "/w", []string{"claude"}, nil, testWhitelist(), nil)
	var pe *ProvisionError
	if !errors.As(err, &pe) {
		t.Fatalf("Exec = %d, %v; want *ProvisionError", code, err)
	}
}

func TestExecCLIExit127Forwarded(t *testing.T) {
	dir := installDockerStub(t)
	if err := os.WriteFile(filepath.Join(dir, "stderr"),
		[]byte("claude: some CLI-level failure\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "code"), []byte("127"), 0o644); err != nil {
		t.Fatal(err)
	}
	code, err := Exec(runningInfo(), "e", "/w", []string{"claude"}, nil, testWhitelist(), nil)
	if err != nil || code != 127 {
		t.Fatalf("Exec = %d, %v; want 127, nil", code, err)
	}
}

func TestExecNotRunning(t *testing.T) {
	dir := installDockerStub(t)
	if err := os.WriteFile(filepath.Join(dir, "state"), []byte("exited"), 0o644); err != nil {
		t.Fatal(err)
	}
	code, err := Exec(runningInfo(), "e", "/w", []string{"claude"}, nil, testWhitelist(), nil)
	var pe *ProvisionError
	if !errors.As(err, &pe) {
		t.Fatalf("Exec = %d, %v; want *ProvisionError", code, err)
	}
	if !strings.Contains(pe.Cause, "not running") {
		t.Fatalf("Cause = %q", pe.Cause)
	}
	// docker exec must never have been attempted.
	if _, err := os.Stat(filepath.Join(dir, "execargs")); !os.IsNotExist(err) {
		t.Fatal("docker exec ran for a stopped container")
	}
}

func TestProxyWorkspaceFiltersAllProxyVariables(t *testing.T) {
	got := FilterProxyEnv([]string{"HTTP_PROXY=http://remote:9", "NO_PROXY=localhost", "ALL_PROXY=socks5://remote:9", "https_proxy=http://remote:9", "ANTHROPIC_API_KEY=token"})
	if len(got) != 1 || got[0] != "ANTHROPIC_API_KEY=token" {
		t.Fatalf("proxy environment=%v", got)
	}
}

// With the gateway on, only tokens reach the workspace: known keys are
// replaced and any other forwarded credential is withheld.
func TestGatewayPlanKeepsRealKeysOnHost(t *testing.T) {
	wl := config.Default().EnvRules()
	env := []string{
		"ANTHROPIC_API_KEY=real-anthropic", "ANTHROPIC_BASE_URL=https://api.private.example",
		"XAI_API_KEY=real-xai", "CODEX_API_KEY=real-codex", "CLAUDE_CODE_OAUTH_TOKEN=real-oauth",
		"GROK_MODEL=grok-4", "ANTHROPIC_CUSTOM_HEADERS=x: y", "UNLISTED_API_KEY=not-forwarded",
	}
	p := planGateway(env, wl, &CodexCredential{Endpoint: "https://api.openai.com/v1", Env: "AGENTBOX_CODEX_API_KEY", Key: "real-bridge"})
	got := map[string]proxy.Credential{}
	for _, c := range p.creds {
		got[c.Env] = c
	}
	if got["ANTHROPIC_API_KEY"].Endpoint != "https://api.private.example" || got["ANTHROPIC_API_KEY"].Style != "api-key" ||
		got["XAI_API_KEY"].Endpoint != "https://api.x.ai/v1" || got["AGENTBOX_CODEX_API_KEY"].Value != "real-bridge" {
		t.Fatalf("credentials=%+v", p.creds)
	}
	if fmt.Sprint(p.urls) != "[ANTHROPIC_BASE_URL GROK_XAI_API_BASE_URL]" {
		t.Fatalf("urls=%v", p.urls)
	}
	if fmt.Sprint(p.withheld) != "[CLAUDE_CODE_OAUTH_TOKEN]" {
		t.Fatalf("withheld=%v", p.withheld)
	}
	g := Gateway{Withheld: p.withheld}
	if out := strings.Join(passthroughEnv(g.Filter(env), wl), " "); strings.Contains(out, "real-codex") || strings.Contains(out, "real-oauth") {
		t.Fatalf("filter kept a withheld credential: %s", out)
	}

	p = planGateway([]string{"CLAUDE_CODE_USE_BEDROCK=1", "ANTHROPIC_API_KEY=real", "CODEX_API_KEY=real-codex"}, wl, nil)
	if len(p.creds) != 0 || len(p.urls) != 0 || len(p.withheld) != 0 || len(p.warnings) != 1 {
		t.Fatalf("bedrock plan=%+v", p)
	}
}

func TestDeniedAndAddedEnvAtGatewayAndProxy(t *testing.T) {
	wl := config.Default().WithWorkspace(config.Lists{Session: config.SessionLists{Env: []string{
		"!ANTHROPIC_*", "!CLAUDE_CODE_USE_BEDROCK", "!HTTP_PROXY", "!GROK_XAI_API_BASE_URL", "GITHUB_TOKEN",
	}}}).EnvRules()
	env := []string{
		"ANTHROPIC_API_KEY=fixture-key", "ANTHROPIC_BASE_URL=https://example.test",
		"CLAUDE_CODE_USE_BEDROCK=1", "GITHUB_TOKEN=fixture-token", "XAI_API_KEY=fixture-xai",
		"HTTP_PROXY=http://127.0.0.1:9",
	}
	plan := planGateway(env, wl, nil)
	if len(plan.creds) != 0 || len(plan.urls) != 0 ||
		strings.Join(plan.withheld, ",") != "XAI_API_KEY" || len(plan.warnings) != 0 {
		t.Fatalf("unexpected gateway plan: %+v", plan)
	}
	if got := strings.Join(passthroughEnv(env, wl), " "); got != "GITHUB_TOKEN=fixture-token XAI_API_KEY=fixture-xai" {
		t.Fatalf("forwarded = %s", got)
	}
	if len(ProbeLoopbackProxies(env, wl)) != 0 || len(DroppedLoopbackProxies(env, wl)) != 0 ||
		len(DroppedProxyEnv(container.Info{Labels: map[string]string{container.LabelNetwork: "proxy"}}, env, wl)) != 0 {
		t.Fatal("denied HTTP_PROXY participated in proxy detection")
	}
}
