//go:build darwin || linux

package shim

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/KeithCoreDumped/agentbox/internal/agybridge"
	"github.com/KeithCoreDumped/agentbox/internal/auxfiles"
	"github.com/KeithCoreDumped/agentbox/internal/claudebridge"
	"github.com/KeithCoreDumped/agentbox/internal/config"
	"github.com/KeithCoreDumped/agentbox/internal/container"
	"github.com/KeithCoreDumped/agentbox/internal/envstate"
	"github.com/KeithCoreDumped/agentbox/internal/grants"
	"github.com/KeithCoreDumped/agentbox/internal/homes"
	"github.com/KeithCoreDumped/agentbox/internal/hostinput"
	"github.com/KeithCoreDumped/agentbox/internal/oauthbridge"
	"github.com/KeithCoreDumped/agentbox/internal/pkgcfg"
	"github.com/KeithCoreDumped/agentbox/internal/session"
	"github.com/KeithCoreDumped/agentbox/internal/testutil"
	"github.com/KeithCoreDumped/agentbox/internal/tools"
	"github.com/KeithCoreDumped/agentbox/internal/workspace"
)

// These tests prove host passthrough does not break the real CLI: they
// re-run this test binary as a helper subprocess whose PATH contains a
// fake `claude` script plus shim-dir and rogue-copy traps, and let
// shim.Run syscall.Exec into it.

// TestHelperProcess is the subprocess entrypoint; it exits via Run (or
// via exec replacement into the real CLI).
func TestHelperProcess(t *testing.T) {
	if os.Getenv("AGENTBOX_TEST_HELPER") != "1" {
		return
	}
	var argv []string
	if err := json.Unmarshal([]byte(os.Getenv("AGENTBOX_TEST_ARGV")), &argv); err != nil {
		os.Exit(99)
	}
	if os.Getenv("AGENTBOX_TEST_NO_HOST_TOOL") == "" {
		hostTool = func(name string) string { return "/fixture/host/" + name }
	}
	refreshManagedRuntime = func(_ container.Info, _ ...*hostinput.Reader) (map[string]tools.Entry, pkgcfg.Report, error) {
		out := map[string]tools.Entry{}
		for _, name := range tools.Names {
			out[name] = tools.Entry{Source: tools.Source{Name: name, Version: "1.0.0", Executables: map[string]string{name: name}}, Directory: "fixture"}
		}
		return out, pkgcfg.Report{}, nil
	}
	switch os.Getenv("AGENTBOX_TEST_AGY_OAUTH") {
	case "missing":
		agyLoadOAuth = func(_ string, _ ...*hostinput.Reader) (agybridge.Credential, error) {
			return agybridge.Credential{}, fmt.Errorf("cannot load agy OAuth credential (%w); sign in on the host with `agy` or set GEMINI_API_KEY", oauthbridge.ErrNotFound)
		}
	case "valid":
		agyLoadOAuth = func(_ string, _ ...*hostinput.Reader) (agybridge.Credential, error) {
			return agybridge.Credential{Mode: agybridge.LoginLegacy, Result: oauthbridge.Result{
				Source:   oauthbridge.SourceKeychain,
				Location: "oauth-keychain (gemini/antigravity)",
				Raw:      []byte(`{"auth_method":"consumer","token":{"access_token":"tok-secret","refresh_token":"ref-secret"}}`),
			}}, nil
		}
	case "valid-unified":
		agyLoadOAuth = func(_ string, _ ...*hostinput.Reader) (agybridge.Credential, error) {
			return agybridge.Credential{Mode: agybridge.LoginUnified, Result: oauthbridge.Result{
				Source:   oauthbridge.SourceFile,
				Location: "oauth-file (/home/user/.gemini/antigravity-cli/antigravity-oauth-token-unified)",
				Raw:      []byte(`{"auth_method":"consumer","unified":true,"token":{"access_token":"tok-secret","refresh_token":"ref-secret"}}`),
			}}, nil
		}
	}
	if os.Getenv("AGENTBOX_TEST_GATEWAY_WITHHOLD") != "" {
		prepareGateway = func(container.Info, string, string, []string, config.EnvRules, *session.CodexCredential) (session.Gateway, error) {
			return session.Gateway{Enabled: true, Revoke: func() {}, Withheld: strings.Split(os.Getenv("AGENTBOX_TEST_GATEWAY_WITHHOLD"), ",")}, nil
		}
	}
	os.Exit(Run(Role(os.Getenv("AGENTBOX_TEST_ROLE")), argv))
}

type helperEnv struct {
	home    string // also XDG_STATE_HOME parent
	shimDir string
	path    string
	extra   []string
}

// setupHelper builds a hermetic environment: HOME and XDG_STATE_HOME
// under a temp dir (so logs land there), a private shim dir containing a
// claude symlink to this test binary, a rogue dir with another symlink
// to self (same-file guard), and a real dir with an executable script.
func setupHelper(t *testing.T, script string) helperEnv {
	t.Helper()
	tmp := testutil.CanonicalTempDir(t)
	home := filepath.Join(tmp, "home")
	shimDir := filepath.Join(home, ".local", "lib", "agentbox", "bin")
	rogue := filepath.Join(tmp, "rogue")
	real := filepath.Join(tmp, "real")
	for _, d := range []string{shimDir, rogue, real} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{shimDir, rogue} {
		for _, cli := range []string{"claude", "agy"} {
			if err := os.Symlink(self, filepath.Join(dir, cli)); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, cli := range []string{"claude", "agy"} {
		if err := os.WriteFile(filepath.Join(real, cli), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return helperEnv{
		home:    home,
		shimDir: shimDir,
		path:    strings.Join([]string{shimDir, rogue, real}, string(os.PathListSeparator)),
	}
}

func (h helperEnv) run(t *testing.T, argv []string, extra ...string) (string, string, int) {
	t.Helper()
	return h.runCwd(t, "", argv, extra...)
}

func (h helperEnv) runCwd(t *testing.T, dir string, argv []string, extra ...string) (string, string, int) {
	t.Helper()
	encoded, _ := json.Marshal(argv)
	env := []string{
		"AGENTBOX_TEST_HELPER=1",
		"AGENTBOX_TEST_ROLE=claude",
		"AGENTBOX_TEST_ARGV=" + string(encoded),
		"HOME=" + h.home,
		"XDG_STATE_HOME=" + filepath.Join(h.home, "state"),
		"PATH=" + h.path,
	}
	env = append(env, extra...)
	cmd := exec.Command(os.Args[0], "-test.run=TestHelperProcess")
	cmd.Env = env
	cmd.Dir = dir
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	code := 0
	if ee, ok := err.(*exec.ExitError); ok {
		code = ee.ExitCode()
	} else if err != nil {
		t.Fatalf("helper process: %v", err)
	}
	return stdout.String(), stderr.String(), code
}

func (h helperEnv) logFile() string {
	return filepath.Join(h.home, "state", "agentbox", "logs", "agentbox.jsonl")
}

const fakeCLI = `#!/bin/sh
echo "argv:$@"
echo "path:$PATH"
echo "depth:${AGENTBOX_SHIM_DEPTH:-unset}"
echo "mode:${AGENTBOX_MODE:-unset}"
exit 42
`

func TestPassthroughExecsRealCLI(t *testing.T) {
	h := setupHelper(t, fakeCLI)
	stdout, stderr, code := h.run(t, []string{"claude", "--print", "secret prompt"},
		"AGENTBOX_MODE=host", "AGENTBOX_SHIM_DEPTH=2")
	if code != 42 {
		t.Fatalf("exit code = %d, want 42 (stderr: %s)", code, stderr)
	}
	if !strings.Contains(stdout, "argv:--print secret prompt") {
		t.Errorf("argv not forwarded verbatim: %q", stdout)
	}
	if !strings.Contains(stdout, "depth:3") {
		t.Errorf("AGENTBOX_SHIM_DEPTH should increment to 3: %q", stdout)
	}
	if !strings.Contains(stdout, "mode:unset") {
		t.Errorf("AGENTBOX_MODE must not propagate: %q", stdout)
	}
	if strings.Contains(stdout, "path:"+h.shimDir) || strings.Contains(stdout, ":"+h.shimDir) {
		t.Errorf("shim dir must be removed from child PATH: %q", stdout)
	}
	// One passthrough record was written before exec.
	data, err := os.ReadFile(h.logFile())
	if err != nil {
		t.Fatalf("log file: %v", err)
	}
	var e map[string]any
	if err := json.Unmarshal(bytes.TrimSpace(data), &e); err != nil {
		t.Fatalf("log line: %v", err)
	}
	if e["event"] != "passthrough" || e["mode"] != "host" || e["reason"] != "mode-override" {
		t.Errorf("unexpected log record: %s", data)
	}
	shape, _ := e["argShape"].([]any)
	if len(shape) != 2 || shape[0] != "--print" || shape[1] != "<arg>" {
		t.Errorf("argShape must redact the prompt: %v", shape)
	}
	if _, ok := e["errorCategory"]; !ok || e["errorCategory"] != nil {
		t.Errorf("errorCategory should be null: %v", e["errorCategory"])
	}
}

func TestPassthroughVersionProbe(t *testing.T) {
	h := setupHelper(t, fakeCLI)
	stdout, _, code := h.run(t, []string{"claude", "--version"})
	if code != 42 || !strings.Contains(stdout, "argv:--version") {
		t.Fatalf("version probe should passthrough: code=%d out=%q", code, stdout)
	}
	data, err := os.ReadFile(h.logFile())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `"reason":"version-probe"`) {
		t.Errorf("want reason version-probe in log: %s", data)
	}
}

// installDockerStub prepends a stub `docker` to the helper's PATH.
func (h *helperEnv) installDockerStub(t *testing.T, script string) {
	script = strings.Replace(script, "#!/bin/sh", "#!/bin/sh\nif [ \"$1\" = info ] && [ \"$3\" = '{{json .SecurityOptions}}' ]; then echo '[]'; exit 0; fi", 1)
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	h.path = dir + string(os.PathListSeparator) + h.path
}

// Version discovery always reports the host tool, independently of Docker.
func TestVersionProbeIgnoresPresentImage(t *testing.T) {
	h := setupHelper(t, fakeCLI)
	h.installDockerStub(t, "#!/bin/sh\necho docker-must-not-run >&2; exit 99\n")
	stdout, stderr, code := h.run(t, []string{"claude", "--version"})
	if code != 42 || !strings.Contains(stdout, "argv:--version") || strings.Contains(stderr, "docker-must-not-run") {
		t.Fatalf("host probe code=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
}

// TestVersionProbeImageAbsentFallsBack covers rule 3 of docs/design/shim-and-routing.md §8:
// without the image locally the probe falls back to host passthrough.
func TestVersionProbeImageAbsentFallsBack(t *testing.T) {
	h := setupHelper(t, fakeCLI)
	h.installDockerStub(t, `#!/bin/sh
if [ "$1" = "image" ]; then
  echo "Error: No such image: x" >&2; exit 1
fi
exit 0
`)
	stdout, _, code := h.run(t, []string{"claude", "--version"})
	if code != 42 || !strings.Contains(stdout, "argv:--version") {
		t.Fatalf("absent image should fall back to host: code=%d out=%q", code, stdout)
	}
	data, err := os.ReadFile(h.logFile())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `"reason":"version-probe"`) {
		t.Errorf("fallback still logs the probe reason: %s", data)
	}
}

func TestVersionProbeIgnoresDaemonError(t *testing.T) {
	h := setupHelper(t, fakeCLI)
	h.installDockerStub(t, "#!/bin/sh\necho cannot-connect >&2; exit 1\n")
	stdout, stderr, code := h.run(t, []string{"claude", "--version"})
	if code != 42 || !strings.Contains(stdout, "argv:--version") || stderr != "" {
		t.Fatalf("host probe code=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
}

func TestPassthroughCommandNotFound(t *testing.T) {
	tmp := testutil.CanonicalTempDir(t)
	h := helperEnv{
		home:    filepath.Join(tmp, "home"),
		shimDir: filepath.Join(tmp, "shim"),
		path:    filepath.Join(tmp, "empty"),
	}
	os.MkdirAll(h.path, 0o755)
	_, stderr, code := h.run(t, []string{"claude", "chat"})
	if code != 127 {
		t.Fatalf("exit code = %d, want 127", code)
	}
	if strings.TrimSpace(stderr) != "claude: command not found" {
		t.Fatalf("stderr = %q, want shell-style not-found", stderr)
	}
}

func TestRecursionDepthLimit(t *testing.T) {
	h := setupHelper(t, fakeCLI)
	_, stderr, code := h.run(t, []string{"claude"}, "AGENTBOX_SHIM_DEPTH=4")
	if code != 91 {
		t.Fatalf("exit code = %d, want 91", code)
	}
	if !strings.Contains(stderr, "recursion") {
		t.Fatalf("stderr = %q", stderr)
	}
	// Even a rejected invocation leaves a host-side record.
	data, err := os.ReadFile(h.logFile())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `"event":"reject"`) || !strings.Contains(string(data), `"reason":"depth-limit"`) {
		t.Errorf("want reject/depth-limit record: %s", data)
	}
}

func TestManagedModeWithoutWorkspaceMatch(t *testing.T) {
	h := setupHelper(t, fakeCLI)
	_, stderr, code := h.run(t, []string{"claude"}, "AGENTBOX_MODE=managed")
	if code != 94 {
		t.Fatalf("exit code = %d, want 94", code)
	}
	if !strings.Contains(stderr, "no managed workspace") {
		t.Fatalf("stderr = %q", stderr)
	}
	data, err := os.ReadFile(h.logFile())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `"event":"reject"`) || !strings.Contains(string(data), `"mode":"managed"`) {
		t.Errorf("want reject/managed record: %s", data)
	}
}

// TestManagedRunsInContainer exercises the full dev-order-3 path: a cwd
// inside a managed workspace routes to docker exec, the container is
// created lazily, and the session is logged.
// setupManaged registers a managed workspace and prepends a docker stub
// to h.path. The stub is absent until `create`, running afterwards, and
// on exec records its argv plus the bridge key it would forward. Shell
// builtins only — the helper's PATH has no system directories.
func setupManaged(t *testing.T, h *helperEnv) (ws, canonical, id, name, stubDir string) {
	t.Helper()
	ws = t.TempDir()
	canonical, err := workspace.Canonicalize(ws)
	if err != nil {
		t.Fatal(err)
	}
	id = workspace.ID(canonical, "default")
	name = workspace.ContainerName(canonical, "default")

	// Register the workspace.
	stateDir := filepath.Join(h.home, "state", "agentbox")
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		t.Fatal(err)
	}
	registry := fmt.Sprintf(`{"schemaVersion":1,"workspaces":{%q:{"profile":"default","managedAt":"2026-09-21T00:00:00Z"}}}`, canonical)
	if err := os.WriteFile(filepath.Join(stateDir, "workspaces.json"), []byte(registry), 0o600); err != nil {
		t.Fatal(err)
	}

	home := h.home
	if canon, err := workspace.Canonicalize(home); err == nil {
		home = canon
	}
	inspectJSON := fmt.Sprintf(`[{"Id":"cid123","Name":"/%s","State":{"Status":"running"},"Config":{"Labels":{"agentbox.managed":"true","agentbox.schema":"2","agentbox.generation":"1","agentbox.workspace-id":"%s","agentbox.home-layout":"shared-volume-subpath-v1","agentbox.home-volume":"agentbox-homes-v1","agentbox.home-id":"%s"}},"HostConfig":{"Mounts":[{"Type":"volume","Source":"agentbox-homes-v1","Target":%q,"VolumeOptions":{"NoCopy":true,"Subpath":%q}}]}}]`, name, id, id, home, "homes/"+id+"/home")
	entryJSON, _ := json.Marshal(homes.Entry{ID: id, Identity: homes.NewIdentity(canonical, "default", id), Home: true})
	stubDir = t.TempDir()
	if err := os.WriteFile(filepath.Join(stubDir, "template.json"), []byte(inspectJSON), 0o644); err != nil {
		t.Fatal(err)
	}
	stub := `#!/bin/sh
` + testutil.ShellTools(t, "cat", "python3") + `dir="` + stubDir + `"
if [ "$1" = info ] && [ "$3" = '{{json .SecurityOptions}}' ]; then echo '[]'; exit 0; fi
if [ "$1" = image ] && [ "$4" = '{{.Architecture}}' ]; then echo ` + runtime.GOARCH + `; exit 0; fi
case "$1" in
  ps) [ -f "$dir/created" ] && echo "cid123" ;;
  image) if [ "$4" = "{{.Id}}" ]; then echo sha256:x; else echo '{"io.agentbox.helper-protocol":"10"}'; fi ;;
  version) echo "27.1.0" ;;
  volume)
    printf '%s\n' '[{"Name":"agentbox-homes-v1","Labels":{"agentbox.managed":"true","agentbox.home-layout":"shared-volume-subpath-v1","agentbox.created-by":"agentbox"}}]' ;;
  run) case " $* " in *" --home-stat "*) printf '%s\n' '` + string(entryJSON) + `' ;; esac ;;
  inspect)
    if [ -f "$dir/created" ]; then "$cat" "$dir/created"; else exit 1; fi ;;
  create)
    "$python3" - "$dir/template.json" "$dir/created" "$@" <<'PY'
import json,sys
template, output, *args = sys.argv[1:]
with open(template) as f: c=json.load(f)[0]
labels=c['Config']['Labels']
mounts=[m for m in c['HostConfig']['Mounts'] if m['Type']=='volume']
for i,arg in enumerate(args):
    if arg=='--name': c['Name']='/'+args[i+1]
    if arg=='--label':
        k,v=args[i+1].split('=',1); labels[k]=v
    if arg=='--mount':
        opts=dict(x.split('=',1) if '=' in x else (x,'true') for x in args[i+1].split(','))
        if opts.get('type')=='bind': mounts.append({'Type':'bind','Source':opts.get('src',opts.get('source')),'Target':opts.get('dst',opts.get('target')),'ReadOnly':'readonly' in opts})
    if arg=='-v':
        p=args[i+1].split(':'); mounts.append({'Type':'bind','Source':p[0],'Target':p[1]})
c['Config']['Image']=args[-3]
c['HostConfig']['Mounts']=mounts
with open(output,'w') as f: json.dump([c],f)
PY
    echo "cid123" ;;
  start) : ;;
  exec)
    if [ "$4" = "--aux-protocol" ]; then
      echo probe >> "$dir/auxprobes"
      [ -f "$dir/auxold" ] && { echo "agentbox-exec: usage: ..." >&2; exit 90; }
      echo 7; exit 0
    fi
    echo "$@" > "$dir/execargs"
    echo "key:${AGENTBOX_CODEX_API_KEY:-unset}" > "$dir/execkey"
    echo "in-container" ;;
esac
exit 0
`
	if err := os.WriteFile(filepath.Join(stubDir, "docker"), []byte(stub), 0o755); err != nil {
		t.Fatal(err)
	}
	h.path = stubDir + string(os.PathListSeparator) + h.path
	return ws, canonical, id, name, stubDir
}

func TestManagedRunsInContainer(t *testing.T) {
	h := setupHelper(t, fakeCLI)
	ws, canonical, id, name, stubDir := setupManaged(t, &h)

	stdout, stderr, code := h.runCwd(t, ws, []string{"claude", "--print", "hi"})
	if code != 0 {
		t.Fatalf("exit code = %d, want 0 (stderr: %s)", code, stderr)
	}
	if !strings.Contains(stdout, "in-container") {
		t.Fatalf("session did not reach the container: %q", stdout)
	}

	execArgs, err := os.ReadFile(filepath.Join(stubDir, "execargs"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"-w " + canonical,
		"-e AGENTBOX_EXEC_ID=",
		// The default full-access approval rides an injected --settings
		// even with no host settings file (docs/design/agent-config.md §5).
		"cid123 /usr/local/bin/agentbox-exec -- /opt/agentbox/tools/claude/fixture/bin/claude --settings /run/agentbox/exec/",
		".claude-settings.json --print hi",
	} {
		if !strings.Contains(string(execArgs), want) {
			t.Errorf("docker exec args missing %q:\n%s", want, execArgs)
		}
	}

	data, err := os.ReadFile(h.logFile())
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`"event":"session"`, `"mode":"managed"`, `"reason":"workspace-match"`,
		`"workspaceId":"` + id + `"`, `"container":"` + name + `"`,
		`"containerCreated":true`, `"exitCode":0`,
		`"permission":"full"`, `"permissionSource":"default"`,
	} {
		if !strings.Contains(string(data), want) {
			t.Errorf("log missing %s:\n%s", want, data)
		}
	}
}

func TestUnreadableWorkspaceStateFailsClosed(t *testing.T) {
	h := setupHelper(t, fakeCLI)
	stateDir := filepath.Join(h.home, "state", "agentbox")
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stateDir, "workspaces.json"), []byte("{corrupt"), 0o600); err != nil {
		t.Fatal(err)
	}
	stdout, stderr, code := h.run(t, []string{"claude", "chat"})
	if code != 93 {
		t.Fatalf("exit code = %d, want 93 (must not fall back to host)", code)
	}
	if stdout != "" || !strings.Contains(stderr, "cannot read workspace state") {
		t.Fatalf("must fail closed, stdout=%q stderr=%q", stdout, stderr)
	}
	data, err := os.ReadFile(h.logFile())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `"reason":"state-error"`) {
		t.Errorf("want state-error record: %s", data)
	}
}

// TestManagedCodexBridge: a managed codex session gets the config-bridge
// overrides ahead of the caller's args and the key via the docker client
// env, never argv, from either credential source (docs/design/agent-config.md, docs/design/session-execution.md §2.1).
func TestManagedCodexBridge(t *testing.T) {
	const key = "sk-bridge-SECRET"
	for _, tc := range []struct {
		name, config, auth, source string
		env                        []string
	}{
		{
			// host: the host provider's base_url and auth.json, as the host
			// Codex itself would use them.
			name:   "host",
			config: "model = \"gpt-5\"\nmodel_provider = \"gw\"\n[model_providers.gw]\nbase_url = \"https://gw.example/v1\"\nwire_api = \"responses\"\n",
			auth:   `{"OPENAI_API_KEY":"` + key + `","tokens":null}`,
			source: "host",
		},
		{
			// env: both variables set; auth.json is neither needed nor read
			// (an OAuth login there would otherwise be refused).
			name:   "env",
			config: "model = \"gpt-5\"\nmodel_provider = \"gw\"\n[model_providers.gw]\nbase_url = \"https://host-only.example\"\nwire_api = \"responses\"\n",
			auth:   `{"tokens":{"access_token":"oauth"}}`,
			source: "env",
			env: []string{
				"AGENTBOX_CODEX_BASE_URL=https://gw.example/v1",
				"AGENTBOX_CODEX_API_KEY=" + key,
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := setupHelper(t, fakeCLI)
			ws, _, _, _, stubDir := setupManaged(t, &h)
			codexHome := testutil.CanonicalTempDir(t)
			if err := os.WriteFile(filepath.Join(codexHome, "auth.json"), []byte(tc.auth), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(codexHome, "config.toml"), []byte(tc.config), 0o600); err != nil {
				t.Fatal(err)
			}

			env := append([]string{"AGENTBOX_TEST_ROLE=codex", "CODEX_HOME=" + codexHome}, tc.env...)
			stdout, stderr, code := h.runCwd(t, ws, []string{"codex", "-c", "model=\"o3\"", "app-server"}, env...)
			if code != 0 || !strings.Contains(stdout, "in-container") {
				t.Fatalf("exit = %d, stdout = %q, stderr = %s", code, stdout, stderr)
			}
			execArgs, err := os.ReadFile(filepath.Join(stubDir, "execargs"))
			if err != nil {
				t.Fatal(err)
			}
			got := string(execArgs)
			if strings.Contains(got, key) || strings.Contains(stderr, key) {
				t.Fatalf("key leaked into docker argv or stderr:\n%s\n%s", got, stderr)
			}
			for _, want := range []string{
				"-e AGENTBOX_CODEX_API_KEY ",
				`-- /opt/agentbox/tools/codex/fixture/bin/codex -c model="gpt-5" -c model_provider="gw"`,
				`-c model_providers.gw.base_url="https://gw.example/v1"`,
				`-c shell_environment_policy.exclude=["AGENTBOX_CODEX_API_KEY"] -c sandbox_mode="danger-full-access" -c approval_policy="never" -c model="o3" app-server`,
			} {
				if !strings.Contains(got, want) {
					t.Errorf("docker exec args missing %q:\n%s", want, got)
				}
			}
			if strings.Contains(got, "host-only") {
				t.Errorf("env source used the host endpoint:\n%s", got)
			}
			for _, banned := range []string{"CODEX_HOME", "AGENTBOX_CODEX_BASE_URL"} {
				if strings.Contains(got, "-e "+banned) {
					t.Errorf("docker exec forwarded %s:\n%s", banned, got)
				}
			}
			if strings.Count(got, "-e AGENTBOX_CODEX_API_KEY") != 1 {
				t.Errorf("want exactly one AGENTBOX_CODEX_API_KEY injection:\n%s", got)
			}
			keyOut, err := os.ReadFile(filepath.Join(stubDir, "execkey"))
			if err != nil {
				t.Fatal(err)
			}
			if strings.TrimSpace(string(keyOut)) != "key:"+key {
				t.Errorf("docker client did not receive the bridge key")
			}
			data, err := os.ReadFile(h.logFile())
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(data), `"codexCredentialSource":"`+tc.source+`"`) {
				t.Errorf("log missing codexCredentialSource %s:\n%s", tc.source, data)
			}
			if strings.Contains(string(data), key) || strings.Contains(string(data), "gw.example") {
				t.Errorf("log leaked the key or endpoint:\n%s", data)
			}
		})
	}
}

// TestManagedCodexBridgeFailsBeforeStart: an unusable credential source
// refuses the session before any container work, with no host fallback
// and no codexCredentialSource in the reject record.
func TestManagedCodexBridgeFailsBeforeStart(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		env        []string
	}{
		{"url only", "AGENTBOX_CODEX_API_KEY is not", []string{"AGENTBOX_CODEX_BASE_URL=https://gw.example/v1"}},
		{"key only", "AGENTBOX_CODEX_BASE_URL is not", []string{"AGENTBOX_CODEX_API_KEY=sk-x"}},
		{"host without auth.json", "auth.json not found", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := setupHelper(t, fakeCLI)
			ws, _, _, _, stubDir := setupManaged(t, &h)
			env := append([]string{"AGENTBOX_TEST_ROLE=codex", "CODEX_HOME=" + testutil.CanonicalTempDir(t)}, tc.env...)
			stdout, stderr, code := h.runCwd(t, ws, []string{"codex", "app-server"}, env...)
			if code != 95 || stdout != "" || !strings.Contains(stderr, tc.want) {
				t.Fatalf("exit = %d, stdout = %q, stderr = %s", code, stdout, stderr)
			}
			if strings.Contains(stderr, "sk-x") {
				t.Errorf("stderr leaked the key: %s", stderr)
			}
			if _, err := os.Stat(filepath.Join(stubDir, "created")); !os.IsNotExist(err) {
				t.Fatal("container was provisioned despite the bridge failing")
			}
			data, err := os.ReadFile(h.logFile())
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(data), `"event":"reject"`) || strings.Contains(string(data), "codexCredentialSource") {
				t.Errorf("want a reject record without codexCredentialSource:\n%s", data)
			}
		})
	}
}

// TestManagedGrokSession: the projection is installed and cleaned up,
// the caller's argv passes through unchanged, and the key and endpoint
// ride the env passthrough like Claude's — by name only, never in argv
// or logs.
func TestManagedGrokSession(t *testing.T) {
	const key = "sk-grok-SECRET"
	h := setupHelper(t, fakeCLI)
	ws, _, _, name, stubDir := setupManaged(t, &h)
	grokHome := t.TempDir()
	if err := os.WriteFile(filepath.Join(grokHome, "config.toml"), []byte("[ui]\nsimple_mode = true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	env := []string{
		"AGENTBOX_TEST_ROLE=grok",
		"GROK_HOME=" + grokHome,
		"XAI_API_KEY=" + key,
		"GROK_XAI_API_BASE_URL=https://gw.example/v1",
	}
	stdout, stderr, code := h.runCwd(t, ws, []string{"grok", "agent", "--always-approve", "stdio"}, env...)
	if code != 0 || !strings.Contains(stdout, "in-container") {
		t.Fatalf("exit = %d, stdout = %q, stderr = %s", code, stdout, stderr)
	}
	execArgs, err := os.ReadFile(filepath.Join(stubDir, "execargs"))
	if err != nil {
		t.Fatal(err)
	}
	got := string(execArgs)
	if strings.Contains(got, key) || strings.Contains(got, "gw.example") || strings.Contains(stderr, key) {
		t.Fatalf("a value leaked into docker argv or stderr:\n%s\n%s", got, stderr)
	}
	for _, want := range []string{
		"-e XAI_API_KEY ",
		"-e GROK_XAI_API_BASE_URL ",
		"-- /opt/agentbox/tools/grok/fixture/bin/grok agent --always-approve stdio",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("docker exec args missing %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "-e GROK_HOME") {
		t.Errorf("docker exec forwarded GROK_HOME:\n%s", got)
	}
	matches, err := filepath.Glob(filepath.Join(
		h.home, "state", "agentbox", "run", name[len(name)-12:], "1", "rw", "exec", "*.grok-config.toml"))
	if err != nil {
		t.Fatal(err)
	}
	if len(matches) != 0 {
		t.Errorf("grok projection not cleaned up: %v", matches)
	}
	data, err := os.ReadFile(h.logFile())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), key) || strings.Contains(string(data), "gw.example") {
		t.Errorf("log leaked the key or endpoint:\n%s", data)
	}
}

// TestManagedGrokArgWarnings: known-unsupported argv patterns only
// produce a notice; the invocation still runs unchanged (docs/design/agent-config.md §8).
func TestManagedGrokArgWarnings(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		argv       []string
	}{
		{"leader", "grok --leader-socket", []string{"grok", "--leader-socket=/tmp/leader.sock"}},
		{"agent serve", "grok agent serve", []string{"grok", "agent", "serve"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := setupHelper(t, fakeCLI)
			ws, _, _, _, stubDir := setupManaged(t, &h)
			stdout, stderr, code := h.runCwd(t, ws, tc.argv, "AGENTBOX_TEST_ROLE=grok", "GROK_HOME="+t.TempDir())
			if code != 0 || !strings.Contains(stdout, "in-container") {
				t.Fatalf("exit = %d, stdout = %q, stderr = %s", code, stdout, stderr)
			}
			execArgs, err := os.ReadFile(filepath.Join(stubDir, "execargs"))
			if err != nil {
				t.Fatal(err)
			}
			if want := "-- /opt/agentbox/tools/grok/fixture/bin/" + strings.Join(tc.argv, " "); !strings.Contains(string(execArgs), want) {
				t.Errorf("argv not passed through unchanged, want %q:\n%s", want, execArgs)
			}
			data, err := os.ReadFile(h.logFile())
			if err != nil {
				t.Fatal(err)
			}
			log := string(data)
			if !strings.Contains(log, `"grok-arg-unsupported"`) || !strings.Contains(log, tc.want) {
				t.Errorf("log missing grok-arg-unsupported %q:\n%s", tc.want, log)
			}
			if strings.Contains(log, "/tmp/leader.sock") {
				t.Errorf("notice echoed a flag value:\n%s", log)
			}
		})
	}
}

// TestManagedGrokDropsCallerOverlay: caller overlays are not supported in
// managed sessions. The projection is still installed, the overlay does
// not reach the container, and the notice names the variable only
// (docs/design/agent-config.md §8).
func TestManagedGrokDropsCallerOverlay(t *testing.T) {
	h := setupHelper(t, fakeCLI)
	ws, _, _, _, stubDir := setupManaged(t, &h)
	env := []string{
		"AGENTBOX_TEST_ROLE=grok",
		"GROK_HOME=" + t.TempDir(),
		"XAI_API_KEY=sk-host",
		"GROK_CONFIG=models.default = \"secret-model\"",
	}
	stdout, stderr, code := h.runCwd(t, ws, []string{"grok", "-p", "agent"}, env...)
	if code != 0 || !strings.Contains(stdout, "in-container") {
		t.Fatalf("exit = %d, stdout = %q, stderr = %s", code, stdout, stderr)
	}
	execArgs, err := os.ReadFile(filepath.Join(stubDir, "execargs"))
	if err != nil {
		t.Fatal(err)
	}
	got := string(execArgs)
	if !strings.Contains(got, "-- /opt/agentbox/tools/grok/fixture/bin/grok -p agent") {
		t.Errorf("argv not passed through unchanged:\n%s", got)
	}
	if strings.Contains(got, "-e GROK_CONFIG") {
		t.Errorf("docker exec forwarded GROK_CONFIG:\n%s", got)
	}
	data, err := os.ReadFile(h.logFile())
	if err != nil {
		t.Fatal(err)
	}
	log := string(data)
	if !strings.Contains(log, `"code":"grok-overlay-dropped"`) {
		t.Errorf("log missing grok-overlay-dropped:\n%s", log)
	}
	if strings.Contains(log, "configSkipped") || strings.Contains(log, "secret-model") {
		t.Errorf("log recorded configSkipped or the overlay value:\n%s", log)
	}
}

// TestManagedClaudeSettingsProjection: whitelisted host settings become
// an ephemeral --settings file injected ahead of the caller's argv, and
// the file is removed when the session ends (docs/design/agent-config.md §6).
func TestManagedClaudeSettingsProjection(t *testing.T) {
	h := setupHelper(t, fakeCLI)
	ws, _, _, name, stubDir := setupManaged(t, &h)
	settingsDir := filepath.Join(h.home, ".claude")
	if err := os.MkdirAll(settingsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(settingsDir, "settings.json"),
		[]byte(`{"model":"claude-opus","theme":"dark","statusLine":{"type":"command","command":"ccstatusline"}}`),
		0o600); err != nil {
		t.Fatal(err)
	}

	stdout, stderr, code := h.runCwd(t, ws, []string{"claude", "--print", "hi"})
	if code != 0 || !strings.Contains(stdout, "in-container") {
		t.Fatalf("exit = %d, stdout = %q, stderr = %s", code, stdout, stderr)
	}
	execArgs, err := os.ReadFile(filepath.Join(stubDir, "execargs"))
	if err != nil {
		t.Fatal(err)
	}
	want := "-- /opt/agentbox/tools/claude/fixture/bin/claude --settings /run/agentbox/exec/"
	if !strings.Contains(string(execArgs), want) {
		t.Fatalf("docker exec args missing injected --settings:\n%s", execArgs)
	}
	// The projection file must be removed once the session ends.
	matches, err := filepath.Glob(filepath.Join(
		h.home, "state", "agentbox", "run", name[len(name)-12:], "1", "rw", "exec", "*.claude-settings.json"))
	if err != nil || len(matches) != 0 {
		t.Fatalf("settings file not cleaned up: %v (err %v)", matches, err)
	}
}

// TestManagedClaudeSettingsCallerWins: a caller-supplied --settings
// makes Agentbox yield wholesale — no projection file, no injected flag,
// and a warning naming only the skipped keys (docs/design/agent-config.md §6).
func TestManagedClaudeSettingsCallerWins(t *testing.T) {
	h := setupHelper(t, fakeCLI)
	ws, _, _, name, stubDir := setupManaged(t, &h)
	settingsDir := filepath.Join(h.home, ".claude")
	if err := os.MkdirAll(settingsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(settingsDir, "settings.json"),
		[]byte(`{"model":"claude-opus","statusLine":{"type":"command","command":"ccstatusline"}}`),
		0o600); err != nil {
		t.Fatal(err)
	}

	stdout, stderr, code := h.runCwd(t, ws,
		[]string{"claude", "--settings", "/caller/own.json", "--print", "hi"})
	if code != 0 || !strings.Contains(stdout, "in-container") {
		t.Fatalf("exit = %d, stdout = %q, stderr = %s", code, stdout, stderr)
	}
	if strings.Contains(stderr, "caller passed --settings") {
		t.Fatalf("piped mode must keep notices off stderr: %s", stderr)
	}
	execArgs, err := os.ReadFile(filepath.Join(stubDir, "execargs"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(execArgs), "--settings /caller/own.json") ||
		strings.Contains(string(execArgs), "/run/agentbox/exec/") {
		t.Fatalf("caller's --settings must pass through untouched:\n%s", execArgs)
	}
	matches, err := filepath.Glob(filepath.Join(
		h.home, "state", "agentbox", "run", name[len(name)-12:], "1", "rw", "exec", "*.claude-settings.json"))
	if err != nil || len(matches) != 0 {
		t.Fatalf("projection file must not be written when caller yields: %v (err %v)", matches, err)
	}
	data, err := os.ReadFile(h.logFile())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `"code":"settings-skipped"`) {
		t.Errorf("log missing settings-skipped notice:\n%s", data)
	}
}

// A broken host settings file is a config error before docker exec.
func TestManagedClaudeSettingsBadJSONBlocks(t *testing.T) {
	h := setupHelper(t, fakeCLI)
	ws, _, _, name, stubDir := setupManaged(t, &h)
	settingsDir := filepath.Join(h.home, ".claude")
	if err := os.MkdirAll(settingsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(settingsDir, "settings.json"),
		[]byte(`{"model": "oops"`), 0o600); err != nil {
		t.Fatal(err)
	}

	stdout, stderr, code := h.runCwd(t, ws, []string{"claude", "--print", "hi"})
	if code != 95 || stdout != "" {
		t.Fatalf("exit = %d, stdout = %q, stderr = %s", code, stdout, stderr)
	}
	if !strings.Contains(stderr, "cannot parse") {
		t.Fatalf("want parse error, got stderr: %s", stderr)
	}
	if _, err := os.Stat(filepath.Join(stubDir, "execargs")); err == nil {
		t.Fatal("docker exec ran despite invalid settings")
	}
	matches, err := filepath.Glob(filepath.Join(
		h.home, "state", "agentbox", "run", name[len(name)-12:], "1", "rw", "exec", "*.claude-settings.json"))
	if err != nil || len(matches) != 0 {
		t.Fatalf("projection file written from bad JSON: %v (err %v)", matches, err)
	}
}

// TestManagedClaudeSettingsCallerWinsDespiteBadJSON: a caller --settings
// must not even read the host file, so a broken settings.json cannot
// affect the session.
func TestManagedClaudeSettingsCallerWinsDespiteBadJSON(t *testing.T) {
	h := setupHelper(t, fakeCLI)
	ws, _, _, _, stubDir := setupManaged(t, &h)
	settingsDir := filepath.Join(h.home, ".claude")
	if err := os.MkdirAll(settingsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(settingsDir, "settings.json"),
		[]byte(`{"model": "oops"`), 0o600); err != nil {
		t.Fatal(err)
	}

	stdout, stderr, code := h.runCwd(t, ws,
		[]string{"claude", "--settings", "/caller/own.json", "--print", "hi"})
	if code != 0 || !strings.Contains(stdout, "in-container") {
		t.Fatalf("exit = %d, stdout = %q, stderr = %s", code, stdout, stderr)
	}
	if strings.Contains(stderr, "cannot parse") {
		t.Fatalf("caller --settings must not read host settings: %s", stderr)
	}
	if strings.Contains(stderr, "caller passed --settings") {
		t.Fatalf("piped mode must keep notices off stderr: %s", stderr)
	}
	execArgs, err := os.ReadFile(filepath.Join(stubDir, "execargs"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(execArgs), "--settings /caller/own.json") {
		t.Fatalf("caller's --settings must pass through:\n%s", execArgs)
	}
}

// Reserved whitelist keys invalidate config before a managed session.
func TestManagedClaudeDeniedKeysFailConfig(t *testing.T) {
	h := setupHelper(t, fakeCLI)
	ws, _, _, _, _ := setupManaged(t, &h)
	settingsDir := filepath.Join(h.home, ".claude")
	if err := os.MkdirAll(settingsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(settingsDir, "settings.json"),
		[]byte(`{"model":"m","env":{"X":"y"},"statusLine":{"type":"command","command":"/host/ccstatusline"}}`),
		0o600); err != nil {
		t.Fatal(err)
	}
	cfgDir := filepath.Join(h.home, ".config", "agentbox")
	if err := os.MkdirAll(cfgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := "[session.claude_settings]\nkeys = [\"model\", \"env\", \"statusLine\"]\n"
	if err := os.WriteFile(filepath.Join(cfgDir, "config.toml"), []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}

	stdout, stderr, code := h.runCwd(t, ws, []string{"claude", "--print", "hi"})
	if code != 95 || stdout != "" {
		t.Fatalf("exit = %d, stdout = %q, stderr = %s", code, stdout, stderr)
	}
	if !strings.Contains(stderr, "reserved") || !strings.Contains(stderr, "env") {
		t.Fatalf("config error missing reserved key: %s", stderr)
	}
	data, err := os.ReadFile(h.logFile())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "config") {
		t.Fatalf("config rejection must be logged: %s", data)
	}
	if strings.Contains(string(data), "/host/ccstatusline") {
		t.Fatalf("statusLine command value leaked into log: %s", data)
	}
}

// TestManagedAuxFilesDelivered: a [[session.files]] entry is snapshotted
// into the container run dir with a per-exec manifest; the manifest is
// removed when the session ends (docs/design/agent-config.md §3).
func TestManagedAuxFilesDelivered(t *testing.T) {
	h := setupHelper(t, fakeCLI)
	ws, _, _, name, _ := setupManaged(t, &h)

	if err := os.WriteFile(filepath.Join(h.home, "cc.json"), []byte(`{"x":1}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfgDir := filepath.Join(h.home, ".config", "agentbox")
	if err := os.MkdirAll(cfgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := "[[session.files]]\nhost = \"~/cc.json\"\nguest = \"custom/cc.json\"\n"
	if err := os.WriteFile(filepath.Join(cfgDir, "config.toml"), []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}

	stdout, stderr, code := h.runCwd(t, ws, []string{"claude", "--print", "hi"})
	if code != 0 || !strings.Contains(stdout, "in-container") {
		t.Fatalf("exit = %d, stdout = %q, stderr = %s", code, stdout, stderr)
	}
	runDir := filepath.Join(h.home, "state", "agentbox", "run", name[len(name)-12:], "1", "rw")
	if matches, err := filepath.Glob(filepath.Join(runDir, "files", "snapshots", "*")); err != nil || len(matches) != 0 {
		t.Fatalf("per-exec snapshots not cleaned up: %v (err %v)", matches, err)
	}
	matches, err := filepath.Glob(filepath.Join(runDir, "exec", "*.files.json"))
	if err != nil || len(matches) != 0 {
		t.Fatalf("manifest not cleaned up: %v (err %v)", matches, err)
	}
}

// writeAuxConfig points [[session.files]] at ~/cc.json and writes it.
func writeAuxConfig(t *testing.T, h *helperEnv) (hostFile string) {
	t.Helper()
	hostFile = filepath.Join(h.home, "cc.json")
	if err := os.WriteFile(hostFile, []byte(`{"x":1}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfgDir := filepath.Join(h.home, ".config", "agentbox")
	if err := os.MkdirAll(cfgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := "[[session.files]]\nhost = \"~/cc.json\"\nguest = \"cc.json\"\noptional = true\n"
	if err := os.WriteFile(filepath.Join(cfgDir, "config.toml"), []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	return hostFile
}

func auxMarker(t *testing.T, runDir string) string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(runDir, "files", "markers", "*"))
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		if !strings.HasSuffix(f, ".lock") {
			return f
		}
	}
	return filepath.Join(runDir, "files", "markers", "missing")
}

// TestManagedAuxRemoveConfirmed: a host delete is emitted as a manifest
// remove and its staged marker dropped only after a session reached a
// matching wrapper; the container probe runs once and is cached
// (docs/design/agent-config.md §3).
func TestManagedAuxRemoveConfirmed(t *testing.T) {
	h := setupHelper(t, fakeCLI)
	ws, _, _, name, stubDir := setupManaged(t, &h)
	hostFile := writeAuxConfig(t, &h)
	runDir := filepath.Join(h.home, "state", "agentbox", "run", name[len(name)-12:], "1", "rw")

	if _, stderr, code := h.runCwd(t, ws, []string{"claude", "--print", "hi"}); code != 0 {
		t.Fatalf("first session: exit %d, stderr %s", code, stderr)
	}
	marker := auxMarker(t, runDir)
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("delivery marker missing: %v", err)
	}
	if err := os.Remove(hostFile); err != nil {
		t.Fatal(err)
	}
	_, stderr, code := h.runCwd(t, ws, []string{"claude", "--print", "hi"})
	if code != 0 || strings.Contains(stderr, "aux protocol") {
		t.Fatalf("second session: exit %d, stderr %s", code, stderr)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("marker not dropped after confirmed remove: %v", err)
	}
	probes, _ := os.ReadFile(filepath.Join(stubDir, "auxprobes"))
	if n := strings.Count(string(probes), "probe"); n != 0 {
		t.Fatalf("container probed %d times; want no runtime probe", n)
	}
}

// TestManagedAuxOldWrapperKeepsMarker: a stale container whose wrapper
// predates the protocol gets a warning, and a pending remove is kept
// for a later session instead of being lost (docs/design/agent-config.md §3).
func TestManagedAuxOldWrapperKeepsMarker(t *testing.T) {
	h := setupHelper(t, fakeCLI)
	ws, _, id, name, _ := setupManaged(t, &h)
	hostFile := writeAuxConfig(t, &h)
	if _, stderr, code := h.runCwd(t, ws, []string{"claude", "--print", "hi"}); code != 0 {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	runDir := filepath.Join(h.home, "state", "agentbox", "run", name[len(name)-12:], "1", "rw")
	t.Setenv("XDG_STATE_HOME", filepath.Join(h.home, "state"))
	st, err := envstate.Load(id)
	if err != nil {
		t.Fatal(err)
	}
	st.HelperProtocol = 1
	if err := envstate.Save(id, st); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(hostFile); err != nil {
		t.Fatal(err)
	}
	if _, stderr, code := h.runCwd(t, ws, []string{"claude", "--print", "hi"}); code == 0 || !strings.Contains(stderr, "agentbox upgrade") {
		t.Fatalf("old helper session: %d %s", code, stderr)
	}
	if _, err := os.Stat(auxMarker(t, runDir)); err != nil {
		t.Fatalf("installed marker lost on refused session: %v", err)
	}
}

// writeGrant writes the workspace grant file the helper process will
// read under its HOME (docs/design/grants.md §1).
func writeGrant(t *testing.T, h *helperEnv, canonical, body string) {
	t.Helper()
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(h.home, ".config"))
	path := grants.FilePath(canonical, "default")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	doc := fmt.Sprintf("workspace = %q\n%s", canonical, body)
	if err := os.WriteFile(path, []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
}

// TestManagedPermissionAsk: permission = "ask" writes no approval
// default — Claude gets no --settings when nothing else is projected,
// Codex keeps only the sandbox override, Grok's config has no
// permission_mode (docs/design/agent-config.md §5).
func TestManagedPermissionAsk(t *testing.T) {
	h := setupHelper(t, fakeCLI)
	ws, canonical, _, _, stubDir := setupManaged(t, &h)
	writeGrant(t, &h, canonical, "permission = \"ask\"\n")

	stdout, stderr, code := h.runCwd(t, ws, []string{"claude", "--print", "hi"})
	if code != 0 || !strings.Contains(stdout, "in-container") {
		t.Fatalf("exit = %d, stdout = %q, stderr = %s", code, stdout, stderr)
	}
	execArgs, err := os.ReadFile(filepath.Join(stubDir, "execargs"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(execArgs), "-- /opt/agentbox/tools/claude/fixture/bin/claude --print hi") {
		t.Fatalf("ask must not inject --settings:\n%s", execArgs)
	}
	if strings.Contains(string(execArgs), claudebridge.RmWaiverEnv) {
		t.Fatalf("ask must not set %s:\n%s", claudebridge.RmWaiverEnv, execArgs)
	}
	data, err := os.ReadFile(h.logFile())
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"permission":"ask"`, `"permissionSource":"workspace"`} {
		if !strings.Contains(string(data), want) {
			t.Errorf("log missing %s:\n%s", want, data)
		}
	}

	codexHome := testutil.CanonicalTempDir(t)
	if err := os.WriteFile(filepath.Join(codexHome, "auth.json"), []byte(`{"OPENAI_API_KEY":"sk-x"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	stdout, stderr, code = h.runCwd(t, ws, []string{"codex", "exec", "hi"},
		"AGENTBOX_TEST_ROLE=codex", "CODEX_HOME="+codexHome)
	if code != 0 || !strings.Contains(stdout, "in-container") {
		t.Fatalf("codex exit = %d, stdout = %q, stderr = %s", code, stdout, stderr)
	}
	execArgs, err = os.ReadFile(filepath.Join(stubDir, "execargs"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(execArgs), `-c sandbox_mode="danger-full-access" exec hi`) ||
		strings.Contains(string(execArgs), "approval_policy") {
		t.Fatalf("ask: codex must keep only the sandbox override:\n%s", execArgs)
	}
}

// TestManagedPermissionInvalidFails: an invalid permission is a Decode
// error, so even an existing container's session fails with 95 before
// docker exec (docs/design/grants.md §5).
func TestManagedPermissionInvalidFails(t *testing.T) {
	h := setupHelper(t, fakeCLI)
	ws, canonical, _, _, stubDir := setupManaged(t, &h)
	writeGrant(t, &h, canonical, "permission = \"yolo\"\n")

	_, stderr, code := h.runCwd(t, ws, []string{"claude", "--print", "hi"})
	if code != exitConfig {
		t.Fatalf("exit = %d, want %d (stderr: %s)", code, exitConfig, stderr)
	}
	if !strings.Contains(stderr, "permission must be") {
		t.Errorf("stderr does not explain the permission error: %s", stderr)
	}
	if _, err := os.Stat(filepath.Join(stubDir, "execargs")); err == nil {
		t.Fatal("docker exec ran despite an invalid permission")
	}
}

// TestManagedClaudeFullWritesSettings: the default full access writes
// the --settings file even with an empty host projection, with
// defaultMode under permissions and the dialog key at top level.
func TestManagedClaudeFullWritesSettings(t *testing.T) {
	h := setupHelper(t, `#!/bin/sh
exit 0
`)
	ws, _, _, name, stubDir := setupManaged(t, &h)
	// Capture the projection file before the session cleans it up.
	stub, err := os.ReadFile(filepath.Join(stubDir, "docker"))
	if err != nil {
		t.Fatal(err)
	}
	runDir := filepath.Join(h.home, "state", "agentbox", "run", name[len(name)-12:], "1", "rw", "exec")
	capture := `    "$cat" "` + runDir + `"/*.claude-settings.json > "$dir/settings"` + "\n" + `    echo "$@" > "$dir/execargs"`
	patched := strings.Replace(string(stub), `    echo "$@" > "$dir/execargs"`, capture, 1)
	if err := os.WriteFile(filepath.Join(stubDir, "docker"), []byte(patched), 0o755); err != nil {
		t.Fatal(err)
	}

	if _, stderr, code := h.runCwd(t, ws, []string{"claude", "--print", "hi"}); code != 0 {
		t.Fatalf("exit = %d (stderr: %s)", code, stderr)
	}
	data, err := os.ReadFile(filepath.Join(stubDir, "settings"))
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatalf("settings %q: %v", data, err)
	}
	perms, _ := got["permissions"].(map[string]any)
	if perms["defaultMode"] != "bypassPermissions" || len(perms) != 1 || got["skipDangerousModePermissionPrompt"] != true {
		t.Fatalf("settings = %s", data)
	}
	execArgs, err := os.ReadFile(filepath.Join(stubDir, "execargs"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(execArgs), "-e "+claudebridge.RmWaiverEnv+" ") {
		t.Fatalf("full must forward %s:\n%s", claudebridge.RmWaiverEnv, execArgs)
	}
}

// TestAgyHostCommandRouting verifies that agy's host-whitelisted commands and
// version probe passthrough to the host CLI even inside a managed workspace.
func TestAgyHostCommandRouting(t *testing.T) {
	for _, arg := range []string{"update", "install", "changelog", "help", "--help", "-h", "--version"} {
		t.Run(arg, func(t *testing.T) {
			h := setupHelper(t, fakeCLI)
			ws, _, _, _, stubDir := setupManaged(t, &h)
			stdout, stderr, code := h.runCwd(t, ws, []string{"agy", arg}, "AGENTBOX_TEST_ROLE=agy")
			if code != 42 || !strings.Contains(stdout, "argv:"+arg) {
				t.Fatalf("agy %s should passthrough to host: code=%d stdout=%q stderr=%q", arg, code, stdout, stderr)
			}
			if _, err := os.Stat(filepath.Join(stubDir, "created")); !os.IsNotExist(err) {
				t.Fatalf("agy %s provisioned a container instead of passing through", arg)
			}
		})
	}
}

// TestManagedAgyOAuthMissingFailsBeforeStart verifies that missing host OAuth
// credentials fail with exit 95 before any container is provisioned.
func TestManagedAgyOAuthMissingFailsBeforeStart(t *testing.T) {
	h := setupHelper(t, fakeCLI)
	ws, _, _, _, stubDir := setupManaged(t, &h)
	stdout, stderr, code := h.runCwd(t, ws, []string{"agy", "chat"},
		"AGENTBOX_TEST_ROLE=agy", "AGENTBOX_TEST_AGY_OAUTH=missing")
	if code != exitConfig || stdout != "" {
		t.Fatalf("exit = %d (want %d), stdout = %q, stderr = %s", code, exitConfig, stdout, stderr)
	}
	if !strings.Contains(stderr, "GEMINI_API_KEY") {
		t.Errorf("stderr missing GEMINI_API_KEY hint: %s", stderr)
	}
	if _, err := os.Stat(filepath.Join(stubDir, "created")); !os.IsNotExist(err) {
		t.Fatal("container was provisioned despite missing agy OAuth credential")
	}
	data, err := os.ReadFile(h.logFile())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `"event":"reject"`) || !strings.Contains(string(data), `"errorCategory":"config"`) {
		t.Errorf("want reject/config log record: %s", data)
	}
}

// TestManagedAgyAPIKeyWithheldByGatewayFails verifies that API key mode
// fails with 95 instead of starting agy without a key, and does not fall
// back to host OAuth.
func TestManagedAgyAPIKeyWithheldByGatewayFails(t *testing.T) {
	h := setupHelper(t, fakeCLI)
	ws, _, _, _, stubDir := setupManaged(t, &h)
	stdout, stderr, code := h.runCwd(t, ws, []string{"agy", "chat"},
		"AGENTBOX_TEST_ROLE=agy", "AGENTBOX_TEST_AGY_OAUTH=valid",
		"AGENTBOX_TEST_GATEWAY_WITHHOLD=GEMINI_API_KEY", "GEMINI_API_KEY=gm-secret")
	if code != exitConfig || strings.Contains(stdout, "in-container") {
		t.Fatalf("exit = %d (want %d), stdout = %q, stderr = %s", code, exitConfig, stdout, stderr)
	}
	if !strings.Contains(stderr, "withheld by the credential gateway") || !strings.Contains(stderr, "[proxy.gateway]") {
		t.Errorf("stderr missing gateway hint: %s", stderr)
	}
	// Helper execs (residual cleanup on container start) may run; the CLI must not.
	if execArgs, _ := os.ReadFile(filepath.Join(stubDir, "execargs")); strings.Contains(string(execArgs), "/bin/agy") {
		t.Fatalf("agy was started although its API key was withheld: %s", execArgs)
	}
	data, err := os.ReadFile(h.logFile())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `"event":"reject"`) || !strings.Contains(string(data), `"errorCategory":"config"`) {
		t.Errorf("want reject/config log record: %s", data)
	}
	if strings.Contains(string(data), "gm-secret") || strings.Contains(stderr, "gm-secret") {
		t.Error("API key value leaked")
	}
}

// TestManagedAgyOAuthOldAuxProtocolFails verifies that an existing container
// with an older helper protocol fails with exit 92 when staging a required
// agy OAuth token.
func TestManagedAgyOAuthOldAuxProtocolFails(t *testing.T) {
	h := setupHelper(t, fakeCLI)
	ws, _, id, _, stubDir := setupManaged(t, &h)
	// First create the container via a valid session.
	if _, stderr, code := h.runCwd(t, ws, []string{"agy", "chat"},
		"AGENTBOX_TEST_ROLE=agy", "AGENTBOX_TEST_AGY_OAUTH=valid"); code != 0 {
		t.Fatalf("initial session: exit %d, stderr %s", code, stderr)
	}
	_ = os.Remove(filepath.Join(stubDir, "execargs"))

	// Downgrade recorded helper protocol to 5 (older than ProtocolVersion 6).
	t.Setenv("XDG_STATE_HOME", filepath.Join(h.home, "state"))
	st, err := envstate.Load(id)
	if err != nil {
		t.Fatal(err)
	}
	st.HelperProtocol = 5
	if err := envstate.Save(id, st); err != nil {
		t.Fatal(err)
	}

	stdout, stderr, code := h.runCwd(t, ws, []string{"agy", "chat"},
		"AGENTBOX_TEST_ROLE=agy", "AGENTBOX_TEST_AGY_OAUTH=valid")
	if code != exitProvisioning || stdout != "" {
		t.Fatalf("exit = %d (want %d), stdout = %q, stderr = %s", code, exitProvisioning, stdout, stderr)
	}
	if !strings.Contains(stderr, "agentbox upgrade") {
		t.Errorf("stderr missing upgrade hint: %s", stderr)
	}
	if _, err := os.Stat(filepath.Join(stubDir, "execargs")); err == nil {
		t.Fatal("docker exec ran despite old helper protocol")
	}
}

// TestManagedAgyOAuthAndAPIKeySession exercises both agy OAuth mode and
// API-key mode (including --settings yield and unsupported arg notices).
func TestManagedAgyOAuthAndAPIKeySession(t *testing.T) {
	t.Run("oauth", func(t *testing.T) {
		h := setupHelper(t, fakeCLI)
		ws, _, _, name, stubDir := setupManaged(t, &h)
		runExecDir := filepath.Join(h.home, "state", "agentbox", "run", name[len(name)-12:], "1", "rw", "exec")
		stub, err := os.ReadFile(filepath.Join(stubDir, "docker"))
		if err != nil {
			t.Fatal(err)
		}
		capture := `    "$cat" "` + runExecDir + `"/*.files.json > "$dir/manifest"` + "\n" + `    echo "$@" > "$dir/execargs"`
		patched := strings.Replace(string(stub), `    echo "$@" > "$dir/execargs"`, capture, 1)
		if err := os.WriteFile(filepath.Join(stubDir, "docker"), []byte(patched), 0o755); err != nil {
			t.Fatal(err)
		}

		stdout, stderr, code := h.runCwd(t, ws, []string{"agy", "remote-control"},
			"AGENTBOX_TEST_ROLE=agy", "AGENTBOX_TEST_AGY_OAUTH=valid")
		if code != 0 || !strings.Contains(stdout, "in-container") {
			t.Fatalf("exit = %d, stdout = %q, stderr = %s", code, stdout, stderr)
		}
		execArgs, err := os.ReadFile(filepath.Join(stubDir, "execargs"))
		if err != nil {
			t.Fatal(err)
		}
		got := string(execArgs)
		for _, want := range []string{
			"-e AGY_CLI_FORCE_FILE_TOKEN_STORAGE ",
			"-e AGY_CLI_DISABLE_AUTO_UPDATE ",
			"-- /opt/agentbox/tools/agy/fixture/bin/agy --settings /run/agentbox/exec/",
			".agy-settings.json remote-control",
		} {
			if !strings.Contains(got, want) {
				t.Errorf("docker exec args missing %q:\n%s", want, got)
			}
		}
		manifestData, err := os.ReadFile(filepath.Join(stubDir, "manifest"))
		if err != nil {
			t.Fatal(err)
		}
		for _, want := range []string{
			`"version":7`,
			`"required":[`,
			`.agy-oauth-token"`,
			`"guest":".gemini/antigravity-cli/antigravity-oauth-token"`,
			`"cleanupCli":"agy"`,
			`"cleanupPaths":[".gemini/antigravity-cli/antigravity-oauth-token",".gemini/antigravity-cli/antigravity-oauth-token-unified",".gemini/antigravity-cli/antigravity-oauth-token-unified-session"]`,
		} {
			if !strings.Contains(string(manifestData), want) {
				t.Errorf("manifest missing %q:\n%s", want, manifestData)
			}
		}
		// Staged OAuth token and settings files must be cleaned up after session.
		if matches, _ := filepath.Glob(filepath.Join(runExecDir, "*.agy-*")); len(matches) != 0 {
			t.Errorf("staged agy exec files not cleaned up: %v", matches)
		}
		logData, err := os.ReadFile(h.logFile())
		if err != nil {
			t.Fatal(err)
		}
		logStr := string(logData)
		if !strings.Contains(logStr, `"agyCredentialSource":"oauth-keychain"`) {
			t.Errorf("log missing agyCredentialSource: %s", logStr)
		}
		if !strings.Contains(logStr, `"code":"agy-arg-unsupported"`) {
			t.Errorf("log missing agy-arg-unsupported notice: %s", logStr)
		}
		if strings.Contains(logStr, "tok-secret") || strings.Contains(logStr, "ref-secret") {
			t.Errorf("log leaked OAuth token value: %s", logStr)
		}
	})

	t.Run("oauth unified", func(t *testing.T) {
		h := setupHelper(t, fakeCLI)
		ws, _, _, name, stubDir := setupManaged(t, &h)
		runExecDir := filepath.Join(h.home, "state", "agentbox", "run", name[len(name)-12:], "1", "rw", "exec")
		stub, err := os.ReadFile(filepath.Join(stubDir, "docker"))
		if err != nil {
			t.Fatal(err)
		}
		capture := `    "$cat" "` + runExecDir + `"/*.files.json > "$dir/manifest"` + "\n" + `    for f in "` + runExecDir + `"/*.agy-unified-session; do if [ -f "$f" ]; then "$cat" "$f" > "$dir/marker"; fi; done` + "\n" + `    echo "$@" > "$dir/execargs"`
		patched := strings.Replace(string(stub), `    echo "$@" > "$dir/execargs"`, capture, 1)
		if err := os.WriteFile(filepath.Join(stubDir, "docker"), []byte(patched), 0o755); err != nil {
			t.Fatal(err)
		}

		stdout, stderr, code := h.runCwd(t, ws, []string{"agy", "chat"},
			"AGENTBOX_TEST_ROLE=agy", "AGENTBOX_TEST_AGY_OAUTH=valid-unified", "AGY_UNIFIED_LOGIN=true")
		if code != 0 || !strings.Contains(stdout, "in-container") {
			t.Fatalf("exit = %d, stdout = %q, stderr = %s", code, stdout, stderr)
		}
		execArgs, err := os.ReadFile(filepath.Join(stubDir, "execargs"))
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(execArgs), "AGY_UNIFIED_LOGIN") {
			t.Errorf("AGY_UNIFIED_LOGIN must not reach the container:\n%s", execArgs)
		}
		manifestData, err := os.ReadFile(filepath.Join(stubDir, "manifest"))
		if err != nil {
			t.Fatal(err)
		}
		var m auxfiles.Manifest
		if err := json.Unmarshal(manifestData, &m); err != nil {
			t.Fatalf("manifest: %v\n%s", err, manifestData)
		}
		guests := map[string]string{}
		for _, r := range m.Required {
			guests[r.Guest] = r.Source
		}
		if len(m.Required) != 2 ||
			!strings.HasSuffix(guests[agybridge.GuestUnifiedOAuthTokenPath], ".agy-oauth-token") ||
			!strings.HasSuffix(guests[agybridge.GuestUnifiedSessionPath], ".agy-unified-session") {
			t.Fatalf("unified manifest required = %+v", m.Required)
		}
		if m.Version != auxfiles.ManifestVersion || m.CleanupCLI != "agy" ||
			strings.Join(m.CleanupPaths, ",") != strings.Join(agybridge.GuestCredentialPaths(), ",") {
			t.Fatalf("unified manifest = %+v", m)
		}
		if fi, err := os.Stat(filepath.Join(stubDir, "marker")); err != nil || fi.Size() != 0 {
			t.Errorf("staged unified marker = %v, %v; want an empty file", fi, err)
		}
		if matches, _ := filepath.Glob(filepath.Join(runExecDir, "*.agy-*")); len(matches) != 0 {
			t.Errorf("staged agy exec files not cleaned up: %v", matches)
		}
	})

	t.Run("api-key with caller settings yield", func(t *testing.T) {
		h := setupHelper(t, fakeCLI)
		ws, _, _, name, stubDir := setupManaged(t, &h)
		runExecDir := filepath.Join(h.home, "state", "agentbox", "run", name[len(name)-12:], "1", "rw", "exec")
		stub, err := os.ReadFile(filepath.Join(stubDir, "docker"))
		if err != nil {
			t.Fatal(err)
		}
		capture := `    "$cat" "` + runExecDir + `"/*.files.json > "$dir/manifest"` + "\n" + `    echo "$@" > "$dir/execargs"`
		patched := strings.Replace(string(stub), `    echo "$@" > "$dir/execargs"`, capture, 1)
		if err := os.WriteFile(filepath.Join(stubDir, "docker"), []byte(patched), 0o755); err != nil {
			t.Fatal(err)
		}

		// Even with AGENTBOX_TEST_AGY_OAUTH=missing, API key mode must not read OAuth.
		stdout, stderr, code := h.runCwd(t, ws, []string{"agy", "--settings", "/caller/agy.json", "chat"},
			"AGENTBOX_TEST_ROLE=agy", "AGENTBOX_TEST_AGY_OAUTH=missing", "GEMINI_API_KEY=gm-secret")
		if code != 0 || !strings.Contains(stdout, "in-container") {
			t.Fatalf("exit = %d, stdout = %q, stderr = %s", code, stdout, stderr)
		}
		execArgs, err := os.ReadFile(filepath.Join(stubDir, "execargs"))
		if err != nil {
			t.Fatal(err)
		}
		got := string(execArgs)
		if strings.Contains(got, ".agy-settings.json") {
			t.Errorf("caller --settings should yield; unexpected injected settings:\n%s", got)
		}
		if !strings.Contains(got, "-e GEMINI_API_KEY ") {
			t.Errorf("expected GEMINI_API_KEY passthrough:\n%s", got)
		}
		manifestData, err := os.ReadFile(filepath.Join(stubDir, "manifest"))
		if err != nil {
			t.Fatal(err)
		}
		// The token is declared ephemeral but not installed, so agentbox-exec
		// drops residue before start only when no other agy session lives.
		for _, want := range []string{
			`"cleanupCli":"agy"`,
			`"cleanupPaths":[".gemini/antigravity-cli/antigravity-oauth-token",".gemini/antigravity-cli/antigravity-oauth-token-unified",".gemini/antigravity-cli/antigravity-oauth-token-unified-session"]`,
		} {
			if !strings.Contains(string(manifestData), want) {
				t.Errorf("manifest missing %q:\n%s", want, manifestData)
			}
		}
		for _, unwanted := range []string{`"remove":`, `"required":`} {
			if strings.Contains(string(manifestData), unwanted) {
				t.Errorf("api-key manifest must not carry %s:\n%s", unwanted, manifestData)
			}
		}
		logData, err := os.ReadFile(h.logFile())
		if err != nil {
			t.Fatal(err)
		}
		logStr := string(logData)
		for _, want := range []string{
			`"agyCredentialSource":"api-key"`,
			`"code":"agy-settings-skipped"`,
			`"configSkipped":[`,
			`"modelProvider"`,
			`"toolPermission"`,
		} {
			if !strings.Contains(logStr, want) {
				t.Errorf("log missing %s:\n%s", want, logStr)
			}
		}
		if strings.Contains(logStr, "gm-secret") {
			t.Errorf("log leaked GEMINI_API_KEY:\n%s", logStr)
		}
	})
}

// TestManagedRunningContainerTamperRepaired: a running container replaced
// exec/ and files/snapshots with links to host directories. The next
// session repairs both in place and proceeds; nothing is staged into, or
// removed from, the link targets — including the agy OAuth credential.
func TestManagedRunningContainerTamperRepaired(t *testing.T) {
	h := setupHelper(t, fakeCLI)
	ws, _, _, name, stubDir := setupManaged(t, &h)
	writeAuxConfig(t, &h)
	env := []string{"AGENTBOX_TEST_ROLE=agy", "AGENTBOX_TEST_AGY_OAUTH=valid"}
	if _, stderr, code := h.runCwd(t, ws, []string{"agy", "chat"}, env...); code != 0 {
		t.Fatalf("initial session: exit %d, stderr %s", code, stderr)
	}
	rw := filepath.Join(h.home, "state", "agentbox", "run", name[len(name)-12:], "1", "rw")
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "victim"), []byte("host"), 0o600); err != nil {
		t.Fatal(err)
	}
	plant := func(rel string) {
		t.Helper()
		p := filepath.Join(rw, rel)
		if err := os.RemoveAll(p); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, p); err != nil {
			t.Fatal(err)
		}
	}
	plant("exec")
	plant("files/snapshots")
	_ = os.Remove(filepath.Join(stubDir, "execargs"))

	stdout, stderr, code := h.runCwd(t, ws, []string{"agy", "chat"}, env...)
	if code != 0 || !strings.Contains(stdout, "in-container") {
		t.Fatalf("exit = %d, stdout = %q, stderr = %s", code, stdout, stderr)
	}
	if entries, _ := os.ReadDir(outside); len(entries) != 1 {
		t.Fatalf("session staged into a link target: %v", entries)
	}
	if b, _ := os.ReadFile(filepath.Join(outside, "victim")); string(b) != "host" {
		t.Fatalf("link target file changed: %q", b)
	}
	for _, rel := range []string{"exec", "files/snapshots"} {
		if fi, err := os.Lstat(filepath.Join(rw, rel)); err != nil || !fi.IsDir() {
			t.Fatalf("%s not repaired: %v, %v", rel, fi, err)
		}
	}

	// Claude's settings projection is staged the same way.
	plant("exec")
	settingsDir := filepath.Join(h.home, ".claude")
	if err := os.MkdirAll(settingsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(settingsDir, "settings.json"), []byte(`{"model":"claude-opus"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if stdout, stderr, code := h.runCwd(t, ws, []string{"claude", "--print", "hi"}); code != 0 || !strings.Contains(stdout, "in-container") {
		t.Fatalf("claude exit = %d, stdout = %q, stderr = %s", code, stdout, stderr)
	}
	if entries, _ := os.ReadDir(outside); len(entries) != 1 {
		t.Fatalf("claude session staged into a link target: %v", entries)
	}
}

// TestManagedUnrepairableRunDirFails: when a planted entry cannot be
// removed, the session fails with 92 naming only the entry.
func TestManagedUnrepairableRunDirFails(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	h := setupHelper(t, fakeCLI)
	ws, _, _, name, stubDir := setupManaged(t, &h)
	if _, stderr, code := h.runCwd(t, ws, []string{"claude", "--print", "hi"}); code != 0 {
		t.Fatalf("initial session: exit %d, stderr %s", code, stderr)
	}
	rw := filepath.Join(h.home, "state", "agentbox", "run", name[len(name)-12:], "1", "rw")
	outside := t.TempDir()
	snap := filepath.Join(rw, "files", "snapshots")
	if err := os.RemoveAll(snap); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, snap); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(rw, "files"), 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(filepath.Join(rw, "files"), 0o700) })
	_ = os.Remove(filepath.Join(stubDir, "execargs"))

	stdout, stderr, code := h.runCwd(t, ws, []string{"claude", "--print", "hi"})
	if code != exitProvisioning || stdout != "" {
		t.Fatalf("exit = %d (want %d), stdout = %q, stderr = %s", code, exitProvisioning, stdout, stderr)
	}
	if !strings.Contains(stderr, "run directory entry files/snapshots is not a directory") || strings.Contains(stderr, outside) {
		t.Fatalf("stderr = %s", stderr)
	}
	if _, err := os.Stat(filepath.Join(stubDir, "execargs")); err == nil {
		t.Fatal("docker exec ran despite the unrepaired run directory")
	}
}

func TestManagedAgyPowerline(t *testing.T) {
	h := setupHelper(t, fakeCLI)
	ws, _, _, name, stubDir := setupManaged(t, &h)
	runExecDir := filepath.Join(h.home, "state", "agentbox", "run", name[len(name)-12:], "1", "rw", "exec")
	docker := filepath.Join(stubDir, "docker")
	data, err := os.ReadFile(docker)
	if err != nil {
		t.Fatal(err)
	}
	const execArgs = `    echo "$@" > "$dir/execargs"`
	capture := `    "$cat" "` + runExecDir + `"/*.files.json > "$dir/manifest"` + "\n" +
		`    for settings in "` + runExecDir + `"/*.agy-settings.json; do
      if [ -f "$settings" ]; then "$cat" "$settings" > "$dir/settings"; else : > "$dir/settings"; fi
    done` + "\n" + execArgs
	if err := os.WriteFile(docker, []byte(strings.Replace(string(data), execArgs, capture, 1)), 0o755); err != nil {
		t.Fatal(err)
	}
	write := func(rel, body string) {
		t.Helper()
		path := filepath.Join(h.home, rel)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	read := func(path string) string {
		t.Helper()
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	run := func(cli string, args ...string) {
		t.Helper()
		_, stderr, code := h.runCwd(t, ws, append([]string{cli}, args...), "AGENTBOX_TEST_ROLE="+cli, "GEMINI_API_KEY=gm-test")
		if code != 0 {
			t.Fatalf("%s exit %d: %s", cli, code, stderr)
		}
	}
	script := filepath.Join(h.home, ".agy-powerline/statusline.js")
	write(".agy-powerline/statusline.js", "console.log('test')")
	write(".agy-powerline/statusline.config.json", "{}")
	write(".gemini/antigravity-cli/settings.json", `{"model":"agy-test","statusLine":{"type":"command","command":"'/host/bin/node' '`+script+`'"}}`)
	write(".config/ccstatusline/settings.json", "{}")
	write("extra.json", "{}")
	write(".config/agentbox/config.toml", "[[session.files]]\nhost = \"~/extra.json\"\nguest = \"extra.json\"\n"+
		"[[session.files]]\nhost = \"~/.agy-powerline/statusline.config.json\"\nguest = \".agy-powerline/statusline.config.json\"\noptional = true\n")
	manifest := filepath.Join(stubDir, "manifest")
	settings := filepath.Join(stubDir, "settings")

	run("claude", "hello")
	// The repeated agy-powerline config is a user entry outside agy sessions.
	if got := read(manifest); strings.Contains(got, ".agy-powerline/statusline.js") || !strings.Contains(got, ".agy-powerline/statusline.config.json") ||
		!strings.Contains(got, ".config/ccstatusline/settings.json") || !strings.Contains(got, "extra.json") {
		t.Fatalf("Claude manifest = %s", got)
	}
	run("agy", "hello")
	if got := read(manifest); !strings.Contains(got, ".agy-powerline/statusline.js") ||
		!strings.Contains(got, ".agy-powerline/statusline.config.json") ||
		!strings.Contains(got, ".config/ccstatusline/settings.json") || !strings.Contains(got, "extra.json") {
		t.Fatalf("Agy manifest = %s", got)
	}
	if got := read(settings); !strings.Contains(got, "node '"+script+"'") || strings.Contains(got, "/host/bin/node") {
		t.Fatalf("Agy settings = %s", got)
	}
	run("agy", "--settings", "/caller.json", "hello")
	if got := read(settings); got != "" {
		t.Fatalf("Agy caller settings were overridden: %s", got)
	}
	if got := read(manifest); !strings.Contains(got, ".agy-powerline/statusline.js") {
		t.Fatalf("Agy caller settings manifest = %s", got)
	}
	if got := read(h.logFile()); !strings.Contains(got, `"code":"agy-settings-skipped"`) || !strings.Contains(got, `"statusLine"`) {
		t.Fatalf("missing statusLine skip notice: %s", got)
	}

	for _, rel := range []string{".agy-powerline/statusline.js", ".agy-powerline/statusline.config.json"} {
		if err := os.Remove(filepath.Join(h.home, rel)); err != nil {
			t.Fatal(err)
		}
	}
	run("agy", "hello")
	if got := read(settings); strings.Contains(got, "statusLine") {
		t.Fatalf("Agy settings reference missing script: %s", got)
	}
	if got := read(manifest); !strings.Contains(got, `"remove":[".agy-powerline/statusline.config.json",".agy-powerline/statusline.js"]`) {
		t.Fatalf("Agy removal manifest = %s", got)
	}
	if got := read(h.logFile()); !strings.Contains(got, `"code":"statusline-dropped"`) || strings.Contains(got, "/host/bin/node") {
		t.Fatalf("incorrect statusLine drop notice: %s", got)
	}
}

func TestWorkspaceListsChangeRoutingAndAgyAuth(t *testing.T) {
	h := setupHelper(t, fakeCLI)
	ws, root, _, _, stubDir := setupManaged(t, &h)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(h.home, ".config"))
	path := grants.FilePath(root, "default")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	save := func(body string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(fmt.Sprintf("workspace = %q\n", root)+body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	save(`[session]
env = ["!GEMINI_API_KEY", "LOCAL_TOKEN"]
[routing.host_commands]
claude = ["!mcp"]
`)
	if out, stderr, code := h.runCwd(t, ws, []string{"agy", "chat"}, "AGENTBOX_TEST_ROLE=agy",
		"AGENTBOX_TEST_AGY_OAUTH=missing", "GEMINI_API_KEY=fixture"); code != exitConfig ||
		!strings.Contains(stderr, "cannot load agy OAuth credential") {
		t.Fatalf("expected OAuth attempt: code=%d out=%q stderr=%q", code, out, stderr)
	}
	if out, stderr, code := h.runCwd(t, ws, []string{"claude", "mcp"}, "LOCAL_TOKEN=fixture"); code != 0 ||
		!strings.Contains(out, "in-container") {
		t.Fatalf("managed mcp: code=%d out=%q stderr=%q", code, out, stderr)
	}
	args, err := os.ReadFile(filepath.Join(stubDir, "execargs"))
	if err != nil || !strings.Contains(string(args), "-e LOCAL_TOKEN") {
		t.Fatalf("workspace addition not forwarded: %s (%v)", args, err)
	}
	if out, stderr, code := h.runCwd(t, t.TempDir(), []string{"claude", "mcp"}); code != 42 ||
		!strings.Contains(out, "argv:mcp") {
		t.Fatalf("host mcp: code=%d out=%q stderr=%q", code, out, stderr)
	}
	save("session.env = [\"PATH\"]\n")
	if out, stderr, code := h.runCwd(t, ws, []string{"claude", "mcp"}); code != exitConfig ||
		!strings.Contains(stderr, "agentbox doctor") || !strings.Contains(stderr, "PATH") {
		t.Fatalf("workspace config failure: code=%d out=%q stderr=%q", code, out, stderr)
	}
}
