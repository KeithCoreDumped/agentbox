//go:build darwin || linux

package cli

import (
	"bytes"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"

	"github.com/KeithCoreDumped/agentbox/internal/auxfiles"
	"github.com/KeithCoreDumped/agentbox/internal/config"
	"github.com/KeithCoreDumped/agentbox/internal/container"
	"github.com/KeithCoreDumped/agentbox/internal/envstate"
	"github.com/KeithCoreDumped/agentbox/internal/grants"
	"github.com/KeithCoreDumped/agentbox/internal/hostinput"
	"github.com/KeithCoreDumped/agentbox/internal/oauthbridge"
	"github.com/KeithCoreDumped/agentbox/internal/paths"
	"github.com/KeithCoreDumped/agentbox/internal/platform"
	"github.com/KeithCoreDumped/agentbox/internal/proxy"
	"github.com/KeithCoreDumped/agentbox/internal/testutil"
	"github.com/KeithCoreDumped/agentbox/internal/workspace"
)

// setupDoctor builds the PATH layout doctor inspects: the private shim
// dir ($HOME/.local/lib/agentbox/bin) first, then a bin dir holding a
// stub docker and real claude/codex stubs that print cliVersion for
// --version. imageReply is what `docker run --rm <img> <cli> --version`
// prints; imageMissing makes `docker image inspect` fail.
func setupDoctor(t *testing.T, cliVersion, imageReply string, imageMissing bool) {
	t.Helper()
	home := testutil.CanonicalTempDir(t)
	t.Setenv("HOME", home)
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("CODEX_HOME", "")
	t.Setenv("AGENTBOX_CODEX_BASE_URL", "")
	t.Setenv("AGENTBOX_CODEX_API_KEY", "")
	t.Setenv("ANTHROPIC_AUTH_TOKEN", "")
	t.Setenv("ANTHROPIC_API_KEY", "")
	t.Setenv("GROK_HOME", "")
	t.Setenv("XAI_API_KEY", "")
	t.Setenv("GROK_CONFIG", "")
	t.Setenv("GROK_CONFIG_PATH", "")
	t.Setenv("GEMINI_API_KEY", "")
	t.Setenv("HTTP_PROXY", "")
	t.Setenv("HTTPS_PROXY", "")
	t.Setenv("http_proxy", "")
	t.Setenv("https_proxy", "")

	oldProbe := doctorProbeAgyOAuth
	doctorProbeAgyOAuth = func(string, ...*hostinput.Reader) (string, oauthbridge.ProbeResult) {
		return "legacy", oauthbridge.ProbeResult{}
	}
	t.Cleanup(func() { doctorProbeAgyOAuth = oldProbe })

	shimDir := filepath.Join(home, ".local", "lib", "agentbox", "bin")
	binDir := t.TempDir()
	if err := os.MkdirAll(shimDir, 0o755); err != nil {
		t.Fatal(err)
	}

	imageCase := fmt.Sprintf(`echo '{"io.agentbox.helper-protocol":"10","io.agentbox.claude-code.version":%q,"io.agentbox.codex.version":%q,"io.agentbox.grok.version":%q}'`, imageReply, imageReply, imageReply)
	if imageMissing {
		imageCase = `echo "Error: No such image: x" >&2; exit 1`
	}
	docker := fmt.Sprintf(`#!/bin/sh
if [ "$1" = info ] && [ "$3" = '{{json .SecurityOptions}}' ]; then echo '[]'; exit 0; fi
case "$1" in
  version) echo "28.4.0" ;;
  image) %s ;;
  volume)
    echo "Error: No such volume: agentbox-homes-v1" >&2
    exit 1
    ;;
  run)
    for a in "$@"; do
      [ "$a" = "--aux-protocol" ] && { echo 7; exit 0; }
      [ "$a" = "--home-list" ] && { echo '[]'; exit 0; }
    done
    echo "%s"
    ;;
esac
exit 0
`, imageCase, imageReply)
	if err := os.WriteFile(filepath.Join(binDir, "docker"), []byte(scopedFixture(docker)), 0o755); err != nil {
		t.Fatal(err)
	}
	fixture := filepath.Join(t.TempDir(), "fixture")
	cmd := exec.Command("cc", "-x", "c", "-", "-o", fixture)
	cmd.Stdin = strings.NewReader(fmt.Sprintf("#include <stdio.h>\nint main(void){puts(%q);return 0;}\n", cliVersion))
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("compile native CLI fixture: %v: %s", err, out)
	}
	for _, name := range []string{"claude", "codex", "grok", "agy"} {
		if err := os.Link(fixture, filepath.Join(binDir, name)); err != nil {
			t.Fatal(err)
		}
	}

	t.Setenv("PATH", shimDir+string(os.PathListSeparator)+binDir)
}

func TestDoctorHealthy(t *testing.T) {
	setupDoctor(t, "2.0.5 (Claude Code)", "2.0.5 (Claude Code)", false)
	t.Setenv("ANTHROPIC_AUTH_TOKEN", "sk-test-token")
	t.Setenv("AGENTBOX_CODEX_BASE_URL", "https://gw.example/v1")
	t.Setenv("AGENTBOX_CODEX_API_KEY", "sk-test-codex")
	t.Setenv("XAI_API_KEY", "sk-test-grok")
	t.Setenv("GEMINI_API_KEY", "sk-test-agy")
	aux := filepath.Join(os.Getenv("HOME"), ".config", "ccstatusline", "settings.json")
	if err := os.MkdirAll(filepath.Dir(aux), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(aux, []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}

	var out, errb bytes.Buffer
	if code := Run([]string{"doctor"}, &out, &errb); code != 0 {
		t.Fatalf("doctor exit = %d:\n%s", code, out.String())
	}
	got := out.String()
	// Non-Linux hosts download the matching Linux artifact instead of
	// inspecting the native CLI.
	hostCLI := func(name string) string {
		if runtime.GOOS != "linux" {
			return name + " resolves to "
		}
		return name + " 2.0.5 from"
	}
	for _, want := range []string{
		"Docker\n  [ok]   server version",
		"Image\n  [ok]   ghcr.io/keithcoredumped/agentbox-base:dev present",
		"PATH\n  [ok]   shim dir",
		"Claude\n  [ok]   host " + hostCLI("claude"),

		"[ok]   ANTHROPIC_AUTH_TOKEN set",
		"Codex\n  [ok]   host " + hostCLI("codex"),

		"[ok]   credential source: env",
		"Grok\n  [ok]   host " + hostCLI("grok"),

		"Agy\n  [ok]   host " + hostCLI("agy"),
		"[ok]   credential source: api-key",

		"Files\n",
		"[ok]   image helper compatible",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("doctor output missing %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "[fail]") {
		t.Errorf("unexpected failure:\n%s", got)
	}
	if strings.Contains(got, "sk-test-token") || strings.Contains(got, "sk-test-codex") || strings.Contains(got, "sk-test-grok") || strings.Contains(got, "sk-test-agy") || strings.Contains(got, "gw.example") {
		t.Errorf("doctor leaked a credential value:\n%s", got)
	}
	// Summary is last, after a blank line, and lists counts without the
	// warning/failure clauses when everything passed.
	lines := strings.Split(strings.TrimSuffix(got, "\n"), "\n")
	if last := lines[len(lines)-1]; !strings.HasSuffix(last, " ok") || strings.Contains(last, "warning") || strings.Contains(last, "fail") {
		t.Errorf("want a trailing ok-only summary, got %q\n%s", last, got)
	}
	if i := strings.Index(got, "PATH\n"); i >= 0 {
		block := got[i:]
		if j := strings.Index(block, "\n\n"); j >= 0 {
			block = block[:j]
		}
		if strings.Contains(block, "image claude") || strings.Contains(block, "image codex") || strings.Contains(block, "image grok") {
			t.Errorf("image CLI versions belong under Claude/Codex/Grok, not PATH:\n%s", block)
		}
	}
	if strings.Contains(got, "\x1b[") {
		t.Errorf("piped/buffer output must be uncolored:\n%s", got)
	}
}

func TestDoctorReportsWorkspaceCoveringHostHome(t *testing.T) {
	setupDoctor(t, "2.0.5 (Claude Code)", "2.0.5 (Claude Code)", false)
	home, err := workspace.Canonicalize(os.Getenv("HOME"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := workspace.Manage(home, workspace.DefaultProfile); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if code := Run([]string{"doctor"}, &out, &out); code != 1 {
		t.Fatalf("doctor exit = %d, output = %s", code, out.String())
	}
	if !strings.Contains(out.String(), "covers host HOME") {
		t.Fatalf("doctor output = %s", out.String())
	}
}

func TestStatusTagColor(t *testing.T) {
	if got := statusTag(false, "ok"); got != "[ok]" {
		t.Fatalf("plain ok = %q", got)
	}
	if got := statusTag(false, "warn"); got != "[warn]" {
		t.Fatalf("plain warn = %q", got)
	}
	for _, tc := range []struct{ kind, code string }{
		{"ok", ansiGreen},
		{"warn", ansiYellow},
		{"fail", ansiRed},
	} {
		got := statusTag(true, tc.kind)
		want := tc.code + "[" + tc.kind + "]" + ansiReset
		if got != want {
			t.Errorf("statusTag(true, %q) = %q, want %q", tc.kind, got, want)
		}
	}
}

func TestShouldColor(t *testing.T) {
	var buf bytes.Buffer
	if shouldColor(&buf) {
		t.Fatal("buffer must not use color")
	}
	t.Setenv("NO_COLOR", "1")
	if shouldColor(os.Stdout) {
		t.Fatal("NO_COLOR must disable color")
	}
	t.Setenv("NO_COLOR", "")
	t.Setenv("TERM", "dumb")
	if shouldColor(os.Stdout) {
		t.Fatal("TERM=dumb must disable color")
	}
}

func TestDoctorClaudeCredentials(t *testing.T) {
	const token, key = "sk-auth-SECRET", "sk-api-SECRET"
	for _, tc := range []struct {
		name    string
		env     map[string]string
		want    []string
		notWant []string
	}{
		{name: "neither",
			want: []string{"[warn] no ANTHROPIC_AUTH_TOKEN or ANTHROPIC_API_KEY set; managed Claude sessions need one"}},
		{name: "auth token",
			env:     map[string]string{"ANTHROPIC_AUTH_TOKEN": token},
			want:    []string{"[ok]   ANTHROPIC_AUTH_TOKEN set"},
			notWant: []string{"ANTHROPIC_API_KEY", "no ANTHROPIC_AUTH_TOKEN"}},
		{name: "api key",
			env:     map[string]string{"ANTHROPIC_API_KEY": key},
			want:    []string{"[ok]   ANTHROPIC_API_KEY set"},
			notWant: []string{"ANTHROPIC_AUTH_TOKEN set", "no ANTHROPIC_AUTH_TOKEN"}},
		{name: "both",
			env:  map[string]string{"ANTHROPIC_AUTH_TOKEN": token, "ANTHROPIC_API_KEY": key},
			want: []string{"[ok]   ANTHROPIC_AUTH_TOKEN set", "[ok]   ANTHROPIC_API_KEY set"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setupDoctor(t, "2.0.5", "2.0.5", false)
			for k, v := range tc.env {
				t.Setenv(k, v)
			}
			var out bytes.Buffer
			if code := Run([]string{"doctor"}, &out, &out); code != 0 {
				t.Fatalf("doctor exit = %d:\n%s", code, out.String())
			}
			got := out.String()
			for _, want := range tc.want {
				if !strings.Contains(got, want) {
					t.Errorf("doctor output missing %q:\n%s", want, got)
				}
			}
			for _, not := range tc.notWant {
				if strings.Contains(got, not) {
					t.Errorf("doctor output unexpectedly contains %q:\n%s", not, got)
				}
			}
			if strings.Contains(got, token) || strings.Contains(got, key) {
				t.Errorf("doctor leaked a credential value:\n%s", got)
			}
		})
	}
}

func TestDoctorProbesLoopbackProxy(t *testing.T) {
	setupDoctor(t, "2.0.5 (Claude Code)", "2.0.5 (Claude Code)", false)
	for _, k := range []string{"http_proxy", "https_proxy", "HTTP_PROXY", "HTTPS_PROXY"} {
		t.Setenv(k, "")
	}
	l, e := net.Listen("tcp4", "127.0.0.1:0")
	if e != nil {
		t.Fatal(e)
	}
	defer l.Close()
	t.Setenv("https_proxy", "http://"+l.Addr().String())
	t.Setenv("HTTP_PROXY", "http://10.0.0.2:3128")

	var out bytes.Buffer
	if code := Run([]string{"doctor"}, &out, &out); code != 0 {
		t.Fatalf("doctor exit = %d, want 0 (warning only):\n%s", code, out.String())
	}
	if !strings.Contains(out.String(), "[ok]   https_proxy: host loopback proxy reachable") {
		t.Errorf("want loopback proxy warning:\n%s", out.String())
	}
	if strings.Contains(out.String(), l.Addr().String()) || strings.Contains(out.String(), "HTTP_PROXY point") {
		t.Errorf("doctor leaked a value or flagged a non-loopback proxy:\n%s", out.String())
	}
}

func TestDoctorImageMissingHintsPull(t *testing.T) {
	setupDoctor(t, "2.0.5", "", true)

	// Without workspaces that need it, a missing image is informational.
	var out, errb bytes.Buffer
	code := Run([]string{"doctor"}, &out, &errb)
	if code != 0 {
		t.Fatalf("doctor exit = %d, want 0:\n%s", code, out.String())
	}
	if !regexp.MustCompile(`\[info\] \S+ not present; run `+"`agentbox pull`"+`, or it is pulled when a container is first created`).MatchString(out.String()) || strings.Contains(out.String(), "image pull") {
		t.Fatalf("want auto-pull note:\n%s", out.String())
	}

	// A managed workspace without a container is not blocked: creation
	// pulls the image. doctor and status reach the same conclusion.
	root := t.TempDir()
	if code := Run([]string{"manage", root}, &out, &errb); code != 0 {
		t.Fatalf("manage exit = %d: %s", code, errb.String())
	}
	out.Reset()
	if code := Run([]string{"doctor"}, &out, &errb); code != 0 {
		t.Fatalf("doctor exit = %d, want 0:\n%s", code, out.String())
	}
	want := "the image is pulled when the container is created"
	if !strings.Contains(out.String(), want) {
		t.Fatalf("want %q:\n%s", want, out.String())
	}
	var st bytes.Buffer
	if code := Run([]string{"status", root}, &st, &errb); code != 0 || !strings.Contains(st.String(), want) || !strings.Contains(st.String(), "Container: not created") {
		t.Fatalf("status exit = %d, want 0 with %q:\n%s", code, want, st.String())
	}
}

func TestDoctorShimDirMissing(t *testing.T) {
	setupDoctor(t, "2.0.5", "2.0.5", false)
	// Drop the shim dir from PATH; only the real bin dir remains.
	pathEnv := os.Getenv("PATH")
	dirs := filepath.SplitList(pathEnv)
	t.Setenv("PATH", dirs[len(dirs)-1])

	var out bytes.Buffer
	if code := Run([]string{"doctor"}, &out, &out); code != 1 {
		t.Fatalf("doctor exit = %d, want 1:\n%s", code, out.String())
	}
	if !strings.Contains(out.String(), "not on PATH") {
		t.Fatalf("want shim-dir failure:\n%s", out.String())
	}
}

// A quoted ~ stays literal in PATH and is not expanded by lookups.
func TestDoctorShimDirLiteralTilde(t *testing.T) {
	setupDoctor(t, "2.0.5", "2.0.5", false)
	dirs := filepath.SplitList(os.Getenv("PATH"))
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	rel, err := filepath.Rel(home, paths.ShimDir())
	if err != nil || strings.HasPrefix(rel, "..") {
		t.Fatalf("shim dir %s not under HOME %s", paths.ShimDir(), home)
	}
	literal := "~/" + rel
	t.Setenv("PATH", strings.Join([]string{literal, dirs[len(dirs)-1]}, string(os.PathListSeparator)))

	var out bytes.Buffer
	if code := Run([]string{"doctor"}, &out, &out); code != 1 {
		t.Fatalf("doctor exit = %d, want 1:\n%s", code, out.String())
	}
	got := out.String()
	for _, want := range []string{
		"[fail] PATH contains the literal entry " + literal + ", usually because quotes stopped ~ expansion",
		"`export PATH=\"$HOME/" + rel + ":$PATH\"`",
		"unquoted `PATH=" + literal + ":$PATH`",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
	if strings.Contains(got, "not on PATH") || strings.Contains(got, "on PATH at position") {
		t.Fatalf("literal ~ entry reported as generic or OK:\n%s", got)
	}

	// A ~ entry that is not the shim dir is not ours: only the generic failure.
	t.Setenv("PATH", strings.Join([]string{"~/bin", dirs[len(dirs)-1]}, string(os.PathListSeparator)))
	out.Reset()
	if code := Run([]string{"doctor"}, &out, &out); code != 1 {
		t.Fatalf("doctor exit = %d, want 1:\n%s", code, out.String())
	}
	if got = out.String(); !strings.Contains(got, "not on PATH") || strings.Contains(got, "~/bin") || strings.Contains(got, "literal entry") {
		t.Fatalf("unrelated ~ entry reported:\n%s", got)
	}
}

func TestDoctorImageVersionsDoNotConstrainHost(t *testing.T) {
	setupDoctor(t, "2.0.5 (Claude Code)", "9.9.9 (Claude Code)", false)
	var out bytes.Buffer
	if code := Run([]string{"doctor"}, &out, &out); code != 0 {
		t.Fatalf("doctor code=%d: %s", code, out.String())
	}
	if strings.Contains(out.String(), "newer than host") {
		t.Fatalf("obsolete image version constraint: %s", out.String())
	}
}

func TestDoctorCodexBridge(t *testing.T) {
	const key = "sk-doctor-SECRET"
	const oauth = `{"tokens":{"access_token":"` + key + `"}}`
	for _, tc := range []struct {
		name, auth, config string
		mode               os.FileMode
		env                map[string]string
		want               []string
		code               int
	}{
		{name: "host api key", auth: `{"OPENAI_API_KEY":"` + key + `"}`, mode: 0o600,
			want: []string{"[warn] credential source: host", "[ok]   endpoint resolves", "holds a supported API-key login"}},
		{name: "host loose perms", auth: `{"OPENAI_API_KEY":"` + key + `"}`, mode: 0o644,
			want: []string{"chmod 600"}},
		{name: "host oauth", auth: oauth, mode: 0o600,
			want: []string{"[fail] codex auth:"}, code: 1},
		{name: "host provider without base_url", auth: `{"OPENAI_API_KEY":"` + key + `"}`, mode: 0o600,
			config: "model_provider = \"gw\"\n[model_providers.gw]\nwire_api = \"responses\"\n",
			want:   []string{"[fail] codex endpoint:", "no base_url"}, code: 1},
		{name: "env ignores auth.json", auth: oauth, mode: 0o600,
			env:  map[string]string{"AGENTBOX_CODEX_BASE_URL": "https://gw.example/v1", "AGENTBOX_CODEX_API_KEY": key},
			want: []string{"[ok]   credential source: env", "[ok]   endpoint resolves"}},
		{name: "env bad url", mode: 0o600,
			env:  map[string]string{"AGENTBOX_CODEX_BASE_URL": "gw.example", "AGENTBOX_CODEX_API_KEY": key},
			want: []string{"[fail] codex endpoint: AGENTBOX_CODEX_BASE_URL must be an absolute"}, code: 1},
		{name: "url only", mode: 0o600,
			env:  map[string]string{"AGENTBOX_CODEX_BASE_URL": "https://gw.example/v1"},
			want: []string{"[fail] codex credentials: AGENTBOX_CODEX_BASE_URL is set but AGENTBOX_CODEX_API_KEY is not"}, code: 1},
		{name: "key only", mode: 0o600,
			env:  map[string]string{"AGENTBOX_CODEX_API_KEY": key},
			want: []string{"[fail] codex credentials: AGENTBOX_CODEX_API_KEY is set but AGENTBOX_CODEX_BASE_URL is not"}, code: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setupDoctor(t, "2.0.5", "2.0.5", false)
			codexHome := testutil.CanonicalTempDir(t)
			if tc.auth != "" {
				authPath := filepath.Join(codexHome, "auth.json")
				if err := os.WriteFile(authPath, []byte(tc.auth), tc.mode); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(authPath, tc.mode); err != nil {
					t.Fatal(err)
				}
			}
			if tc.config != "" {
				if err := os.WriteFile(filepath.Join(codexHome, "config.toml"), []byte(tc.config), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			t.Setenv("CODEX_HOME", codexHome)
			for k, v := range tc.env {
				t.Setenv(k, v)
			}

			var out bytes.Buffer
			if code := Run([]string{"doctor"}, &out, &out); code != tc.code {
				t.Fatalf("doctor exit = %d, want %d:\n%s", code, tc.code, out.String())
			}
			for _, want := range tc.want {
				if !strings.Contains(out.String(), want) {
					t.Errorf("doctor output missing %q:\n%s", want, out.String())
				}
			}
			if strings.Contains(out.String(), key) || strings.Contains(out.String(), "gw.example") {
				t.Errorf("doctor printed the key or endpoint:\n%s", out.String())
			}
		})
	}
}

func TestDoctorGrokBridge(t *testing.T) {
	const key = "sk-grok-SECRET"
	for _, tc := range []struct {
		name string
		env  map[string]string
		want []string
	}{
		{name: "no key",
			want: []string{"[warn] no XAI_API_KEY set"}},
		{name: "key",
			env:  map[string]string{"XAI_API_KEY": key},
			want: []string{"[ok]   XAI_API_KEY set"}},
		{name: "overlay",
			env:  map[string]string{"XAI_API_KEY": key, "GROK_CONFIG": "x = 1"},
			want: []string{"[warn] caller Grok config overlay GROK_CONFIG is not supported"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setupDoctor(t, "2.0.5", "2.0.5", false)
			for k, v := range tc.env {
				t.Setenv(k, v)
			}
			var out bytes.Buffer
			if code := Run([]string{"doctor"}, &out, &out); code != 0 {
				t.Fatalf("doctor exit = %d:\n%s", code, out.String())
			}
			for _, want := range tc.want {
				if !strings.Contains(out.String(), want) {
					t.Errorf("doctor output missing %q:\n%s", want, out.String())
				}
			}
			if strings.Contains(out.String(), key) || strings.Contains(out.String(), "x = 1") {
				t.Errorf("doctor printed a value:\n%s", out.String())
			}
		})
	}
}

func TestDoctorGrokConfigParseFails(t *testing.T) {
	setupDoctor(t, "2.0.5", "2.0.5", false)
	t.Setenv("XAI_API_KEY", "sk-x")
	home := testutil.CanonicalTempDir(t)
	t.Setenv("GROK_HOME", home)
	if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte("[models\nsecret-value\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if code := Run([]string{"doctor"}, &out, &out); code != 1 {
		t.Fatalf("doctor exit = %d, want 1:\n%s", code, out.String())
	}
	if !strings.Contains(out.String(), "[fail] grok config:") {
		t.Fatalf("want grok config parse failure:\n%s", out.String())
	}
	if strings.Contains(out.String(), "secret-value") {
		t.Errorf("doctor echoed grok config content:\n%s", out.String())
	}
}

func TestDoctorAgyBridge(t *testing.T) {
	const key = "sk-agy-SECRET"
	for _, tc := range []struct {
		name      string
		env       map[string]string
		mode      string
		probe     oauthbridge.ProbeResult
		published string // container agy version to publish; "" publishes none
		settings  string
		unwanted  []string
		want      []string
		code      int
	}{
		{
			name: "api-key",
			env:  map[string]string{"GEMINI_API_KEY": key},
			want: []string{
				"Agy\n",
				`[ok]   credential source: api-key (GEMINI_API_KEY set; modelProvider = "gemini" injected via --settings)`,
				"absent (empty projection)",
				`[info] approval default: permission = "full" writes toolPermission = "always-proceed" via --settings (verified with agy 1.5.19`,
			},
		},
		{
			name: "oauth keychain present",
			probe: oauthbridge.ProbeResult{
				Found:    true,
				Source:   oauthbridge.SourceKeychain,
				Location: "oauth-keychain (gemini/antigravity)",
			},
			settings: `{"model":"gemini-2.5-pro","other":"secret-setting-value"}`,
			want: []string{
				"[ok]   credential source: oauth-keychain (gemini/antigravity) (entry present)",
				"[ok]   host Agy settings projects model",
			},
		},
		{
			name: "oauth file with loose perms warning",
			probe: oauthbridge.ProbeResult{
				Found:    true,
				Source:   oauthbridge.SourceFile,
				Location: "oauth-file (/home/user/.gemini/antigravity-cli/antigravity-oauth-token)",
				Warnings: []string{"/home/user/.gemini/antigravity-cli/antigravity-oauth-token has mode 0644; restrict it with `chmod 600`"},
			},
			want: []string{
				"[warn] /home/user/.gemini/antigravity-cli/antigravity-oauth-token has mode 0644; restrict it with `chmod 600`",
				"[ok]   credential source: oauth-file (/home/user/.gemini/antigravity-cli/antigravity-oauth-token) (entry present)",
			},
		},
		{
			name: "oauth unified file present",
			mode: "unified",
			probe: oauthbridge.ProbeResult{
				Found:    true,
				Source:   oauthbridge.SourceFile,
				Location: "oauth-file (/home/user/.gemini/antigravity-cli/antigravity-oauth-token-unified)",
			},
			published: "1.5.30",
			want: []string{
				"[info] agy login mode: unified",
				"[ok]   credential source: oauth-file (/home/user/.gemini/antigravity-cli/antigravity-oauth-token-unified) (entry present)",
			},
			unwanted: []string{"predates"},
		},
		{
			name:      "oauth unified with old container agy warns",
			mode:      "unified",
			probe:     oauthbridge.ProbeResult{Found: true, Source: oauthbridge.SourceFile, Location: "oauth-file (x)"},
			published: "1.5.29",
			want: []string{
				"[warn] host agy uses unified login, but the published container agy 1.5.29 predates 1.5.30",
			},
		},
		{
			name:      "oauth legacy with old container agy does not warn",
			mode:      "legacy",
			probe:     oauthbridge.ProbeResult{Found: true, Source: oauthbridge.SourceKeychain, Location: "oauth-keychain (gemini/antigravity)"},
			published: "1.5.29",
			want:      []string{"[info] agy login mode: legacy"},
			unwanted:  []string{"predates"},
		},
		{
			name: "oauth missing warns",
			want: []string{
				"[warn] credential source: oauth (no credential entry found)",
			},
		},
		{
			name: "oauth file error fails",
			probe: oauthbridge.ProbeResult{
				FileError: "oauth-file (/tmp/tok): /tmp/tok is a symlink; refusing to read credentials through it",
			},
			want: []string{
				"[fail] agy auth: oauth-file (/tmp/tok): /tmp/tok is a symlink",
			},
			code: 1,
		},
		{
			name:     "bad settings json fails without leaking",
			env:      map[string]string{"GEMINI_API_KEY": key},
			settings: `{"model": "secret-setting-value"`,
			want: []string{
				"[fail] agy settings: cannot parse",
			},
			code: 1,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setupDoctor(t, "2.0.5", "2.0.5", false)
			mode := tc.mode
			if mode == "" {
				mode = "legacy"
			}
			doctorProbeAgyOAuth = func(string, ...*hostinput.Reader) (string, oauthbridge.ProbeResult) { return mode, tc.probe }
			if tc.published != "" {
				t.Setenv("XDG_DATA_HOME", t.TempDir())
				dir := filepath.Join(paths.ToolsDir(), "agy", tc.published)
				if err := os.MkdirAll(dir, 0o755); err != nil {
					t.Fatal(err)
				}
				meta := fmt.Sprintf(`{"name":"agy","version":%q,"directory":%q}`, tc.published, tc.published)
				if err := os.WriteFile(filepath.Join(dir, ".agentbox-source.json"), []byte(meta), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(tc.published, filepath.Join(paths.ToolsDir(), "agy", "current")); err != nil {
					t.Fatal(err)
				}
			}
			for k, v := range tc.env {
				t.Setenv(k, v)
			}
			if tc.settings != "" {
				dir := filepath.Join(os.Getenv("HOME"), ".gemini", "antigravity-cli")
				if err := os.MkdirAll(dir, 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(dir, "settings.json"), []byte(tc.settings), 0o600); err != nil {
					t.Fatal(err)
				}
			}

			var out bytes.Buffer
			if code := Run([]string{"doctor"}, &out, &out); code != tc.code {
				t.Fatalf("doctor exit = %d, want %d:\n%s", code, tc.code, out.String())
			}
			got := out.String()
			for _, want := range tc.want {
				if !strings.Contains(got, want) {
					t.Errorf("doctor output missing %q:\n%s", want, got)
				}
			}
			for _, bad := range tc.unwanted {
				if strings.Contains(got, bad) {
					t.Errorf("doctor output unexpectedly contains %q:\n%s", bad, got)
				}
			}
			if strings.Contains(got, key) || strings.Contains(got, "secret-setting-value") {
				t.Errorf("doctor leaked a secret value:\n%s", got)
			}
		})
	}
}

func TestDoctorAgyAPIKeyWithGatewayWarns(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("GEMINI_API_KEY", "sk-agy-SECRET")
	cfg := config.Default()
	px := proxy.Default()
	cfg.Proxy = &px
	for _, enable := range []bool{false, true} {
		cfg.Proxy.Gateway.Enable = enable
		var out bytes.Buffer
		d := &doctor{out: &out}
		d.agyBridge(cfg)
		got := out.String()
		warned := strings.Contains(got, "[warn] GEMINI_API_KEY is withheld by the credential gateway")
		if warned != enable {
			t.Errorf("gateway enable = %v: warned = %v:\n%s", enable, warned, got)
		}
		if strings.Contains(got, "sk-agy-SECRET") {
			t.Errorf("doctor leaked GEMINI_API_KEY:\n%s", got)
		}
	}
}

func TestDoctorCodexBridgeAbsentOnlyWarns(t *testing.T) {
	setupDoctor(t, "2.0.5", "2.0.5", false)
	var out bytes.Buffer
	if code := Run([]string{"doctor"}, &out, &out); code != 0 {
		t.Fatalf("doctor exit = %d, want 0:\n%s", code, out.String())
	}
	for _, want := range []string{"[warn] credential source: host", "[warn] ", "auth.json not found"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("doctor output missing %q:\n%s", want, out.String())
		}
	}
}

func TestDoctorClaudeSettingsBadJSONFails(t *testing.T) {
	setupDoctor(t, "2.0.5", "2.0.5", false)
	dir := filepath.Join(os.Getenv("HOME"), ".claude")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "settings.json"), []byte(`{"model":`), 0o600); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if code := Run([]string{"doctor"}, &out, &out); code != 1 {
		t.Fatalf("doctor exit = %d, want 1:\n%s", code, out.String())
	}
	if !strings.Contains(out.String(), "[fail] claude settings:") {
		t.Fatalf("want settings parse failure:\n%s", out.String())
	}
}

func TestDoctorAuxProtocolMismatchFails(t *testing.T) {
	setupDoctor(t, "2.0.5", "2.0.5", false)
	// Replace docker so --aux-protocol is unimplemented (old image).
	binDir := filepath.Dir(mustLookPath(t, "docker"))
	stub := `#!/bin/sh
if [ "$1" = info ] && [ "$3" = '{{json .SecurityOptions}}' ]; then echo '[]'; exit 0; fi
case "$1" in
  version) echo "28.4.0" ;;
  image) echo '{}' ;;
  run)
    echo "agentbox-exec: usage: ..." >&2
    exit 90
    ;;
esac
exit 0
`
	if err := os.WriteFile(filepath.Join(binDir, "docker"), []byte(scopedFixture(stub)), 0o755); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if code := Run([]string{"doctor"}, &out, &out); code != 1 {
		t.Fatalf("doctor exit = %d, want 1:\n%s", code, out.String())
	}
	if !strings.Contains(out.String(), "image helper is incompatible") {
		t.Fatalf("want protocol mismatch:\n%s", out.String())
	}
}

func mustLookPath(t *testing.T, name string) string {
	t.Helper()
	for _, dir := range filepath.SplitList(os.Getenv("PATH")) {
		p := filepath.Join(dir, name)
		if fi, err := os.Stat(p); err == nil && fi.Mode()&0o111 != 0 {
			return p
		}
	}
	t.Fatalf("%s not on PATH", name)
	return ""
}

func TestDoctorCorruptConfigFails(t *testing.T) {
	setupDoctor(t, "2.0.5", "2.0.5", false)
	cfgDir := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "agentbox")
	if err := os.MkdirAll(cfgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfgDir, "config.toml"), []byte("{not toml"), 0o600); err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	code := Run([]string{"doctor"}, &out, &out)
	if code != 1 {
		t.Fatalf("doctor exit = %d, want 1:\n%s", code, out.String())
	}
	if !strings.Contains(out.String(), "cannot read") {
		t.Fatalf("want config failure:\n%s", out.String())
	}
	if strings.Contains(out.String(), "run `agentbox upgrade`") {
		t.Fatalf("invalid config must not recommend upgrading a default image:\n%s", out.String())
	}
}

// TestInspectShowsContainer covers `agentbox status --details`: registry data plus
// the live container discovered via labels.
func TestInspectShowsContainer(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())

	root := t.TempDir()
	canonical, err := workspace.Canonicalize(root)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := workspace.Manage(canonical, workspace.DefaultProfile); err != nil {
		t.Fatal(err)
	}
	id := workspace.ID(canonical, workspace.DefaultProfile)
	name := workspace.ContainerName(canonical, workspace.DefaultProfile)

	dockerDir := t.TempDir()
	inspect := fmt.Sprintf(`[{"Id":"cid123","Name":"/%s","State":{"Status":"running"},"Config":{"Image":"ghcr.io/keithcoredumped/agentbox-base:dev","Labels":{"agentbox.managed":"true","agentbox.schema":"2","io.agentbox.helper-protocol":"10","agentbox.home-layout":"shared-volume-subpath-v1","agentbox.home-volume":"agentbox-homes-v1","agentbox.home-id":"%s","agentbox.generation":"1","agentbox.workspace-id":"%s","agentbox.workspace":%q,"agentbox.profile":"default","agentbox.image":"ghcr.io/keithcoredumped/agentbox-base:dev"}},"HostConfig":{"Mounts":[{"Type":"volume","Source":"agentbox-homes-v1","Target":%q,"VolumeOptions":{"NoCopy":true,"Subpath":%q}}]}}]`,
		name, id, id, canonical, cliHostHome(t), "homes/"+id+"/home")
	stub := fmt.Sprintf(`#!/bin/sh
if [ "$1" = info ] && [ "$3" = '{{json .SecurityOptions}}' ]; then echo '[]'; exit 0; fi
case "$1" in
  ps) printf 'cid123\n' ;;
  inspect) printf '%%s\n' '%s' ;;
esac
`, inspect)
	if err := os.WriteFile(filepath.Join(dockerDir, "docker"), []byte(scopedFixture(stub)), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dockerDir)
	if err := envstate.SeedActive(id, "cid123", name, 1); err != nil {
		t.Fatal(err)
	}

	var out, errb bytes.Buffer
	if code := Run([]string{"status", "--details", root}, &out, &errb); code != 0 {
		t.Fatalf("inspect exit = %d, stderr = %s", code, errb.String())
	}
	for _, want := range []string{canonical, id[:12], name, "running", "grant applied:"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("inspect output missing %q:\n%s", want, out.String())
		}
	}
	// Identifier rules: 12-char IDs only, no profile, no digests.
	for _, line := range strings.Split(out.String(), "\n") {
		if strings.HasPrefix(line, "home subpath:") {
			continue // a path, exempt from the 12-char rule
		}
		for _, bad := range []string{id, "profile", "home id", "digest"} {
			if strings.Contains(line, bad) {
				t.Errorf("inspect line shows %q: %s", bad, line)
			}
		}
	}
}

func TestInspectUnmanaged(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	var out, errb bytes.Buffer
	if code := Run([]string{"status", "--details", t.TempDir()}, &out, &errb); code != 1 {
		t.Fatalf("inspect exit = %d, want 1", code)
	}
	if !strings.Contains(errb.String(), "not inside a managed workspace") {
		t.Fatalf("stderr = %q", errb.String())
	}
}

// TestListMarksStaleContainer covers the dev-order-7 list check: a
// container whose image label differs from the configured tag is stale
// (docs/design/image.md §1).
func TestListMarksStaleContainer(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())

	root := t.TempDir()
	canonical, err := workspace.Canonicalize(root)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := workspace.Manage(canonical, workspace.DefaultProfile); err != nil {
		t.Fatal(err)
	}
	id := workspace.ID(canonical, workspace.DefaultProfile)
	name := workspace.ContainerName(canonical, workspace.DefaultProfile)

	dockerDir := t.TempDir()
	inspect := fmt.Sprintf(`[{"Id":"cid123","Name":"/%s","State":{"Status":"running"},"Config":{"Image":"ghcr.io/keithcoredumped/agentbox-base:old","Labels":{"agentbox.managed":"true","agentbox.workspace-id":"%s","agentbox.workspace":%q,"agentbox.profile":"default","agentbox.image":"ghcr.io/keithcoredumped/agentbox-base:old"}}}]`,
		name, id, canonical)
	stub := fmt.Sprintf(`#!/bin/sh
if [ "$1" = info ] && [ "$3" = '{{json .SecurityOptions}}' ]; then echo '[]'; exit 0; fi
case "$1" in
  ps) printf 'cid123\n' ;;
  inspect) printf '%%s\n' '%s' ;;
esac
`, inspect)
	if err := os.WriteFile(filepath.Join(dockerDir, "docker"), []byte(scopedFixture(stub)), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dockerDir)
	if err := envstate.SeedActive(id, "cid123", name, 1); err != nil {
		t.Fatal(err)
	}

	var out, errb bytes.Buffer
	if code := Run([]string{"list"}, &out, &errb); code != 0 {
		t.Fatalf("list exit = %d, stderr = %s", code, errb.String())
	}
	if !strings.Contains(out.String(), "image changed") {
		t.Fatalf("want stale note for outdated image:\n%s", out.String())
	}
}

// TestListMarksStaleSameTag covers the same-tag update case: the image
// label still matches the configured tag, but the tag now resolves to a
// different local digest than the container was created with
// (docs/design/image.md §1).
func TestListMarksStaleSameTag(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())

	root := t.TempDir()
	canonical, err := workspace.Canonicalize(root)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := workspace.Manage(canonical, workspace.DefaultProfile); err != nil {
		t.Fatal(err)
	}
	id := workspace.ID(canonical, workspace.DefaultProfile)
	name := workspace.ContainerName(canonical, workspace.DefaultProfile)

	dockerDir := t.TempDir()
	// The container label records the OLD digest; the tag now resolves
	// to sha256:newdigest via `docker image inspect --format`.
	inspect := fmt.Sprintf(`[{"Id":"cid123","Name":"/%s","State":{"Status":"running"},"Config":{"Image":"ghcr.io/keithcoredumped/agentbox-base:dev","Labels":{"agentbox.managed":"true","agentbox.workspace-id":"%s","agentbox.workspace":%q,"agentbox.profile":"default","agentbox.image":"ghcr.io/keithcoredumped/agentbox-base:dev","agentbox.image-digest":"sha256:olddigest"}}}]`,
		name, id, canonical)
	stub := fmt.Sprintf(`#!/bin/sh
if [ "$1" = info ] && [ "$3" = '{{json .SecurityOptions}}' ]; then echo '[]'; exit 0; fi
case "$1" in
  ps) printf 'cid123\n' ;;
  image) [ "$3" = "--format" ] && echo "sha256:newdigest" ;;
  inspect) printf '%%s\n' '%s' ;;
esac
`, inspect)
	if err := os.WriteFile(filepath.Join(dockerDir, "docker"), []byte(scopedFixture(stub)), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dockerDir)
	if err := envstate.SeedActive(id, "cid123", name, 1); err != nil {
		t.Fatal(err)
	}

	var out, errb bytes.Buffer
	if code := Run([]string{"list"}, &out, &errb); code != 0 {
		t.Fatalf("list exit = %d, stderr = %s", code, errb.String())
	}
	if !strings.Contains(out.String(), "image changed") {
		t.Fatalf("same-tag digest change must mark stale:\n%s", out.String())
	}
}

func TestDoctorGrantFileError(t *testing.T) {
	setupDoctor(t, "2.0.5 (Claude Code)", "2.0.5 (Claude Code)", false)
	root := t.TempDir()
	canonical, err := workspace.Canonicalize(root)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := workspace.Manage(canonical, workspace.DefaultProfile); err != nil {
		t.Fatal(err)
	}
	path := grants.FilePath(canonical, workspace.DefaultProfile)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("workspace = \"/nope\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	if code := Run([]string{"doctor"}, &out, &out); code != 1 {
		t.Fatalf("doctor exit = %d, want 1:\n%s", code, out.String())
	}
	if !strings.Contains(out.String(), "grant ") || !strings.Contains(out.String(), "[fail]") {
		t.Fatalf("want grant failure:\n%s", out.String())
	}
}

func TestDoctorOrphanGrantFile(t *testing.T) {
	setupDoctor(t, "2.0.5 (Claude Code)", "2.0.5 (Claude Code)", false)
	dir := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "agentbox", "workspaces")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	orphan := filepath.Join(dir, "oldproj-deadbeef.toml")
	if err := os.WriteFile(orphan, []byte("workspace = \"/old\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	if code := Run([]string{"doctor"}, &out, &out); code != 0 {
		t.Fatalf("orphan is informational, exit = %d:\n%s", code, out.String())
	}
	if !strings.Contains(out.String(), "[info] orphan grant file") {
		t.Fatalf("want orphan note:\n%s", out.String())
	}
}

func TestDoctorDuplicateMAC(t *testing.T) {
	setupDoctor(t, "2.0.5 (Claude Code)", "2.0.5 (Claude Code)", false)
	var paths []string
	for _, name := range []string{"a", "b"} {
		canonical, err := workspace.Canonicalize(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		if _, err := workspace.Manage(canonical, workspace.DefaultProfile); err != nil {
			t.Fatal(err)
		}
		path := grants.FilePath(canonical, workspace.DefaultProfile)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		mac := "02:00:00:00:00:01"
		if name == "b" {
			mac = "02-00-00-00-00-01"
		}
		if err := os.WriteFile(path, []byte("workspace = \""+canonical+"\"\nmac_address = \""+mac+"\"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		paths = append(paths, path)
	}
	var out bytes.Buffer
	if code := Run([]string{"doctor"}, &out, &out); code == 0 {
		t.Fatalf("duplicate MAC is a failure:\n%s", out.String())
	}
	if !strings.Contains(out.String(), "mac_address 02:00:00:00:00:01 is declared by several workspace grants") || !strings.Contains(out.String(), filepath.Base(paths[0])) || !strings.Contains(out.String(), filepath.Base(paths[1])) {
		t.Fatalf("want duplicate MAC failure:\n%s", out.String())
	}
}

func TestDoctorGrantParses(t *testing.T) {
	setupDoctor(t, "2.0.5 (Claude Code)", "2.0.5 (Claude Code)", false)
	root := t.TempDir()
	canonical, err := workspace.Canonicalize(root)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := workspace.Manage(canonical, workspace.DefaultProfile); err != nil {
		t.Fatal(err)
	}
	mount := doctorMountFixture(t)
	path := grants.FilePath(canonical, workspace.DefaultProfile)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	doc := "workspace = \"" + canonical + "\"\n\n[[mount]]\npath = \"" + mount + "\"\n"
	if err := os.WriteFile(path, []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	_ = Run([]string{"doctor"}, &out, &out)
	if !strings.Contains(out.String(), "grant "+path+" parses") {
		t.Fatalf("want grant parse ok:\n%s", out.String())
	}
}

func TestDoctorGrantDeviceHostAccess(t *testing.T) {
	old := hostCanAccessDevice
	t.Cleanup(func() { hostCanAccessDevice = old })
	hostCanAccessDevice = func(path string) bool { return path == "/dev/ttyUSB0" }
	g := grants.Grant{Devices: []grants.Device{{Path: "/dev/ttyUSB0", GID: 20}, {Path: "/dev/ttyS0", GID: 18}}}
	var out bytes.Buffer
	d := &doctor{out: &out}
	d.grantWorkspace(config.Config{}, "/ws", "/grant.toml", g, nil, container.Info{}, false, false, nil)
	got := out.String()
	if !strings.Contains(got, "[info] grant device /dev/ttyS0 is not read-write for the host user; rootful containers still get access through its group (gid 18)") {
		t.Fatalf("missing device info:\n%s", got)
	}
	if strings.Contains(got, "/dev/ttyUSB0") || strings.Contains(got, "[warn]") || d.failed {
		t.Fatalf("unexpected report:\n%s", got)
	}
}

func doctorMountFixture(t *testing.T) string {
	t.Helper()
	base := t.TempDir()
	if dirs := platform.DockerShareableDirs(); len(dirs) > 0 {
		base = filepath.Join("/tmp", "agentbox-grant-doctor-test")
		if err := os.MkdirAll(base, 0o755); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(base) })
		dir, err := os.MkdirTemp(base, "m")
		if err != nil {
			t.Fatal(err)
		}
		base = dir
	}
	canon, err := workspace.Canonicalize(base)
	if err != nil {
		t.Fatal(err)
	}
	return canon
}

func TestReplacedMounts(t *testing.T) {
	parent := t.TempDir()
	src := filepath.Join(parent, "toolchain")
	if err := os.Mkdir(src, 0o755); err != nil {
		t.Fatal(err)
	}
	runDir := t.TempDir()
	g := grants.Grant{Mounts: []grants.Mount{{Path: src, Mode: grants.MountModeRO}}}
	if err := grants.WriteSnapshot(runDir, g); err != nil {
		t.Fatal(err)
	}
	if got := replacedMounts(runDir); len(got) != 0 {
		t.Fatalf("unchanged source reported replaced: %v", got)
	}
	// Swap the directory for a new one at the same path, as an unpacked
	// toolchain upgrade would.
	if err := os.Rename(src, src+".old"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(src, 0o755); err != nil {
		t.Fatal(err)
	}
	if got := replacedMounts(runDir); len(got) != 1 || got[0] != src {
		t.Fatalf("replacedMounts = %v, want [%s]", got, src)
	}
	if got := replacedMounts(t.TempDir()); got != nil {
		t.Fatalf("missing snapshot must report none: %v", got)
	}
}

func TestParseGlibc(t *testing.T) {
	for _, tc := range []struct {
		in           string
		major, minor int
		ok           bool
	}{
		{"glibc 2.36", 2, 36, true},
		{"glibc 2.39\n", 2, 39, true},
		{"2.28", 2, 28, true},
		{"glibc 2.35-0ubuntu3", 2, 35, true},
		{"glibc", 0, 0, false},
		{"musl", 0, 0, false},
	} {
		major, minor, ok := parseGlibc(tc.in)
		if ok != tc.ok || (ok && (major != tc.major || minor != tc.minor)) {
			t.Errorf("parseGlibc(%q) = %d, %d, %v", tc.in, major, minor, ok)
		}
	}
}

func TestGlibcNewer(t *testing.T) {
	for _, tc := range []struct {
		host, image string
		want        bool
	}{
		{"glibc 2.39", "glibc 2.36", true},
		{"glibc 2.36", "glibc 2.36", false},
		{"glibc 2.31", "glibc 2.36", false},
		{"glibc 3.0", "glibc 2.36", true},
		{"garbage", "glibc 2.36", false},
	} {
		if got := glibcNewer(tc.host, tc.image); got != tc.want {
			t.Errorf("glibcNewer(%q, %q) = %v, want %v", tc.host, tc.image, got, tc.want)
		}
	}
}

func TestDoctorSanitizesContainerToolRecords(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	dockerDir := t.TempDir()
	stub := `#!/bin/sh
case "$1" in
  ps) printf 'cid123\n' ;;
  inspect) printf '%s\n' '[{"Id":"cid123","Name":"/agentbox-x","State":{"Status":"exited"},"Config":{"Labels":{"agentbox.managed":"true"}}}]' ;;
esac
`
	if err := os.WriteFile(filepath.Join(dockerDir, "docker"), []byte(scopedFixture(stub)), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dockerDir)
	run := paths.RunDir("agentbox-x")
	if err := os.MkdirAll(run, 0o700); err != nil {
		t.Fatal(err)
	}
	// The container controls tools.json in its RunDir.
	records := `{"gh":{"name":"gh","reason":"bad\u001b]52;c;Zm9v\u0007\u009b31m"},"x\u001b[2Jy":{"name":"x","version":"1\u007f","method":"copy","warning":"w\r\n\u001b[1Afake [ok]"}}`
	if err := os.WriteFile(filepath.Join(run, "tools.json"), []byte(records), 0o600); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	d := &doctor{out: &out}
	d.toolLayer(config.Config{})
	got := out.String()
	if strings.ContainsAny(got, "\x1b\x07\x7f\r\u009b") {
		t.Fatalf("control characters reached the terminal: %q", got)
	}
	for _, want := range []string{"gh: bad?]52;c;Zm9v??31m", "x?[2Jy 1? (copy)", "w???[1Afake [ok]"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in %q", want, got)
		}
	}
}

func TestPrintable(t *testing.T) {
	if got := printable("a\x00\tb\x1b[31mc\x7f\u0085dé"); got != "a??b?[31mc??dé" {
		t.Fatalf("%q", got)
	}
}

// doctor summarises every grant as grant check does, including the
// [proxy] configuration that network = "proxy" needs.
func TestDoctorGrantNeedsProxyConfig(t *testing.T) {
	setupDoctor(t, "2.0.5 (Claude Code)", "2.0.5 (Claude Code)", false)
	_, path := managedWithGrant(t, "network = \"proxy\"\n")
	var out bytes.Buffer
	if code := Run([]string{"doctor"}, &out, &out); code != 1 {
		t.Fatalf("doctor exit = %d, want 1:\n%s", code, out.String())
	}
	if !strings.Contains(out.String(), "grant "+path+": network=proxy requires [proxy] configuration") {
		t.Fatalf("want proxy requirement failure:\n%s", out.String())
	}
}

func TestDoctorAgyPowerline(t *testing.T) {
	home := testutil.CanonicalTempDir(t)
	t.Setenv("HOME", home)
	t.Setenv("GEMINI_API_KEY", "test")
	t.Setenv("AGY_POWERLINE_HOME", "/private/unprinted-custom-path")
	powerline := filepath.Join(home, ".agy-powerline")
	settingsDir := filepath.Join(home, ".gemini", "antigravity-cli")
	for _, dir := range []string{powerline, settingsDir} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	script := filepath.Join(powerline, "statusline.js")
	v := `{"statusLine":{"command":"'/private/unprinted-node/node' '` + script + `'"}}`
	if err := os.WriteFile(filepath.Join(settingsDir, "settings.json"), []byte(v), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		size int
		want []string
	}{
		{"missing", -1, []string{"script unavailable for delivery", "statusline.js not found"}},
		{"oversize", auxfiles.MaxFileSize + 1, []string{"script unavailable for delivery", "is larger than"}},
		{"ready", 12, []string{"statusLine will be rewritten for agy-powerline"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.size >= 0 {
				if err := os.WriteFile(script, make([]byte, tc.size), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			var out bytes.Buffer
			d := &doctor{out: &out}
			d.agyBridge(config.Default())
			got := out.String()
			for _, want := range append(tc.want, "AGY_POWERLINE_HOME custom installations are unsupported", "statusline.config.json not found") {
				if !strings.Contains(got, want) {
					t.Errorf("missing %q in %s", want, got)
				}
			}
			if strings.Contains(got, "/private/unprinted") {
				t.Errorf("doctor printed a setting value: %s", got)
			}
		})
	}
}

func TestDoctorReportsSessionListSources(t *testing.T) {
	setupDoctor(t, "2.0.5 (Claude Code)", "2.0.5 (Claude Code)", false)
	writeConfig(t, `session.env = ["HF_*", "!TERM", "!BLOCKED"]`)
	root, _ := managedWithGrant(t, `session.env = ["!HF_*", "LOCAL_TOKEN", "BLOCKED"]`)
	_, badPath := managedWithGrant(t, `routing.host_commands.unknown = ["mcp"]`)
	var out bytes.Buffer
	if code := Run([]string{"doctor"}, &out, &out); code != 1 {
		t.Fatalf("doctor exit = %d: %s", code, &out)
	}
	for _, want := range []string{
		"TERM — built-in, denied (global)", "HF_* — global", "workspace " + root + " session.env",
		"HF_* — global, denied (workspace)", "LOCAL_TOKEN — workspace", "BLOCKED — workspace, denied (global)",
		badPath, "routing.host_commands.unknown: unknown CLI",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("doctor lacks %q:\n%s", want, &out)
		}
	}
}
