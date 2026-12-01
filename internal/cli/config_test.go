package cli

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/KeithCoreDumped/agentbox/internal/container"
	"github.com/KeithCoreDumped/agentbox/internal/grants"
	"github.com/KeithCoreDumped/agentbox/internal/prompt"
	"github.com/KeithCoreDumped/agentbox/internal/workspace"
)

func verbEnv(t *testing.T) {
	t.Helper()
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("PATH", t.TempDir())
}

func writeConfig(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "agentbox", "config.toml")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// managedWithGrant registers a temporary workspace and writes its grant body
// after the workspace line (no file when body is empty).
func managedWithGrant(t *testing.T, body string) (string, string) {
	t.Helper()
	root, err := workspace.Canonicalize(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := workspace.Manage(root, workspace.DefaultProfile); err != nil {
		t.Fatal(err)
	}
	path := grants.FilePath(root, workspace.DefaultProfile)
	if body != "" {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("workspace = \""+root+"\"\n"+body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return root, path
}

// fakeProxy replaces every proxy runtime call; restarts counts config apply.
type fakeProxy struct {
	support, platform, check, restart error
	restarts, checks                  int
}

func installFakeProxy(t *testing.T, f *fakeProxy) {
	t.Helper()
	oldS, oldP, oldC, oldR, oldA := proxySupport, proxyPlatform, proxyCheck, proxyRestart, proxyApplied
	t.Cleanup(func() {
		proxySupport, proxyPlatform, proxyCheck, proxyRestart, proxyApplied = oldS, oldP, oldC, oldR, oldA
	})
	proxySupport = func() error { return f.support }
	proxyPlatform = func() error { return f.platform }
	proxyCheck = func() error { f.checks++; return f.check }
	proxyRestart = func() error { f.restarts++; return f.restart }
	proxyApplied = func() (bool, error) { return f.restarts > 0, nil }
}

// fakeTerminal makes edit interactive, answers prompts with answer, and runs
// edit on the file instead of an editor.
func fakeTerminal(t *testing.T, answer string, edit func(path string)) {
	t.Helper()
	oldI, oldE := verbInteractive, runEditor
	t.Cleanup(func() { verbInteractive, runEditor = oldI, oldE })
	verbInteractive = func() bool { return true }
	t.Cleanup(prompt.SetAnswersForTest(answer))
	runEditor = func(path string) error { edit(path); return nil }
}

func appendText(s string) func(string) {
	return func(path string) {
		b, _ := os.ReadFile(path)
		_ = os.WriteFile(path, append(b, s...), 0o600)
	}
}

const hostProxy = "[proxy]\nmode = \"host\"\n[proxy.host]\nupstream = \"http://127.0.0.1:7890\"\n"

func TestConfigShowArraySourceAndRequiredFile(t *testing.T) {
	verbEnv(t)
	writeConfig(t, "[[session.files]]\nhost = \"/tmp/absent-agentbox-test\"\nguest = \"required.json\"\n")
	var out, errb bytes.Buffer
	if code := cmdConfig([]string{"show"}, &out, &errb); code != 0 {
		t.Fatalf("show: %d %s", code, errb.String())
	}
	if !strings.Contains(out.String(), "host = \"/tmp/absent-agentbox-test\" # file") || !strings.Contains(out.String(), "optional = false # default") {
		t.Fatalf("array sources: %s", out.String())
	}
	if !strings.Contains(out.String(), "# file: "+configPath()+" (location from XDG_CONFIG_HOME)") {
		t.Fatalf("header: %s", out.String())
	}
	out.Reset()
	errb.Reset()
	if code := cmdConfig([]string{"check"}, &out, &errb); code != 95 || !strings.Contains(errb.String(), "required auxiliary file") {
		t.Fatalf("required file: %d %s", code, errb.String())
	}
}

func TestConfigShowProxyApplied(t *testing.T) {
	verbEnv(t)
	writeConfig(t, hostProxy)
	f := &fakeProxy{}
	installFakeProxy(t, f)
	var out, errb bytes.Buffer
	if code := cmdConfig([]string{"show"}, &out, &errb); code != 0 || !strings.Contains(out.String(), "[proxy] # applied: no\n") {
		t.Fatalf("show = %d %s %s", code, out.String(), errb.String())
	}
	f.restarts = 1
	out.Reset()
	if code := cmdConfig([]string{"show"}, &out, &errb); code != 0 || !strings.Contains(out.String(), "[proxy] # applied: yes\n") {
		t.Fatalf("show = %d %s %s", code, out.String(), errb.String())
	}
}

// config check covers only the global config; broken grants are reported by
// grant check and doctor.
func TestConfigCheckIgnoresGrants(t *testing.T) {
	verbEnv(t)
	managedWithGrant(t, "[[mount]]\npath = \"/\"\n")
	var out, errb bytes.Buffer
	if code := cmdConfig([]string{"check"}, &out, &errb); code != 0 || !strings.Contains(out.String(), "config valid") || errb.Len() != 0 {
		t.Fatalf("check = %d stdout=%q stderr=%q", code, out.String(), errb.String())
	}
}

// config check takes over proxy check: it runs the sidecar render and
// mihomo -t, fails on what they reject, and skips them with a warning where
// the platform has no proxy support.
func TestConfigCheckRunsProxyCheck(t *testing.T) {
	verbEnv(t)
	writeConfig(t, hostProxy)
	for _, tc := range []struct {
		name   string
		f      fakeProxy
		code   int
		want   string
		checks int
	}{
		{"valid", fakeProxy{}, 0, "", 1},
		{"mihomo rejects", fakeProxy{check: &container.ProxyConfigError{Err: errors.New("mihomo rejected generated configuration")}}, 95, "mihomo rejected", 1},
		{"upstream unreachable", fakeProxy{check: errors.New("host loopback upstream is unreachable")}, 92, "unreachable", 1},
		{"unsupported platform", fakeProxy{platform: &container.ProxyConfigError{Err: errors.New("Docker Desktop/OrbStack proxy networking is not yet supported")}}, 0, "skipped", 0},
		{"rootless", fakeProxy{support: &container.ProxyConfigError{Err: errors.New("rootless Docker does not support proxy networking")}}, 0, "skipped", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := tc.f
			installFakeProxy(t, &f)
			var out, errb bytes.Buffer
			code := cmdConfig([]string{"check"}, &out, &errb)
			if code != tc.code || !strings.Contains(errb.String(), tc.want) || f.checks != tc.checks {
				t.Fatalf("check = %d (checks %d) stdout=%q stderr=%q", code, f.checks, out.String(), errb.String())
			}
		})
	}
}

func TestConfigApply(t *testing.T) {
	verbEnv(t)
	f := &fakeProxy{}
	installFakeProxy(t, f)
	var out, errb bytes.Buffer
	if code := cmdConfig([]string{"apply"}, &out, &errb); code != 0 || f.restarts != 0 || !strings.Contains(out.String(), "no [proxy]") {
		t.Fatalf("apply without proxy = %d %q %q", code, out.String(), errb.String())
	}
	writeConfig(t, hostProxy)
	out.Reset()
	if code := cmdConfig([]string{"apply"}, &out, &errb); code != 0 || f.restarts != 1 || !strings.Contains(out.String(), "proxy configuration applied") {
		t.Fatalf("apply = %d %q %q", code, out.String(), errb.String())
	}
	f.restart = &container.ProxyConfigError{Err: errors.New("mihomo rejected generated configuration")}
	if code := cmdConfig([]string{"apply"}, &out, &errb); code != 95 {
		t.Fatalf("apply config error = %d", code)
	}
	f.restart = errors.New("docker down")
	if code := cmdConfig([]string{"apply"}, &out, &errb); code != 92 {
		t.Fatalf("apply runtime error = %d", code)
	}
	f.support = &container.ProxyConfigError{Err: errors.New("rootless Docker does not support proxy networking")}
	restarts := f.restarts
	if code := cmdConfig([]string{"apply"}, &out, &errb); code != 95 || f.restarts != restarts {
		t.Fatalf("apply rootless = %d", code)
	}
}

func TestConfigEditNonInteractive(t *testing.T) {
	verbEnv(t)
	old := verbInteractive
	t.Cleanup(func() { verbInteractive = old })
	verbInteractive = func() bool { return false }
	var out, errb bytes.Buffer
	if code := cmdConfig([]string{"edit"}, &out, &errb); code != 2 || !strings.Contains(errb.String(), "agentbox config path") {
		t.Fatalf("edit = %d %q", code, errb.String())
	}
	if _, err := os.Stat(configPath()); !os.IsNotExist(err) {
		t.Fatalf("non-interactive edit must not write the template: %v", err)
	}
}

func TestConfigEdit(t *testing.T) {
	t.Run("template then no changes", func(t *testing.T) {
		verbEnv(t)
		fakeTerminal(t, "", func(string) {})
		var out, errb bytes.Buffer
		if code := cmdConfig([]string{"edit"}, &out, &errb); code != 0 || !strings.Contains(out.String(), "no changes") {
			t.Fatalf("edit = %d %q %q", code, out.String(), errb.String())
		}
		if b, err := os.ReadFile(configPath()); err != nil || !strings.Contains(string(b), "# Agentbox configuration") {
			t.Fatalf("template: %q %v", b, err)
		}
	})
	t.Run("invalid content is reported without apply prompt", func(t *testing.T) {
		verbEnv(t)
		f := &fakeProxy{}
		installFakeProxy(t, f)
		fakeTerminal(t, "y\n", appendText("[image]\ntagg = \"x\"\n"))
		var out, errb bytes.Buffer
		if code := cmdConfig([]string{"edit"}, &out, &errb); code != 95 || strings.Contains(errb.String(), "Apply now?") || f.restarts != 0 {
			t.Fatalf("edit = %d %q %q", code, out.String(), errb.String())
		}
	})
	for _, tc := range []struct {
		answer   string
		restarts int
	}{{"y\n", 1}, {"\n", 0}} {
		t.Run("proxy change answer "+strings.TrimSpace(tc.answer), func(t *testing.T) {
			verbEnv(t)
			writeConfig(t, "")
			f := &fakeProxy{}
			installFakeProxy(t, f)
			fakeTerminal(t, tc.answer, appendText(hostProxy))
			var out, errb bytes.Buffer
			code := cmdConfig([]string{"edit"}, &out, &errb)
			if code != 0 || !strings.Contains(errb.String(), "[proxy] changed. Apply now? [y/N]") || f.restarts != tc.restarts {
				t.Fatalf("edit = %d restarts %d %q %q", code, f.restarts, out.String(), errb.String())
			}
		})
	}
	t.Run("image change points at upgrade", func(t *testing.T) {
		verbEnv(t)
		writeConfig(t, "")
		fakeTerminal(t, "", appendText("[image]\ntag = \"example.com/other:1\"\n"))
		var out, errb bytes.Buffer
		if code := cmdConfig([]string{"edit"}, &out, &errb); code != 0 || !strings.Contains(errb.String(), "agentbox upgrade --all") || strings.Contains(errb.String(), "Apply now?") {
			t.Fatalf("edit = %d %q %q", code, out.String(), errb.String())
		}
	})
}

func TestEditorFallback(t *testing.T) {
	t.Setenv("EDITOR", "")
	t.Setenv("VISUAL", "nano -w")
	if e, err := editorCommand(); err != nil || e != "nano -w" {
		t.Fatalf("VISUAL: %q %v", e, err)
	}
	t.Setenv("EDITOR", "ed")
	if e, _ := editorCommand(); e != "ed" {
		t.Fatalf("EDITOR first: %q", e)
	}
	t.Setenv("EDITOR", "")
	t.Setenv("VISUAL", "")
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	if _, err := editorCommand(); err == nil {
		t.Fatal("no vi on PATH must fail")
	}
	if err := os.WriteFile(filepath.Join(dir, "vi"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if e, err := editorCommand(); err != nil || e != "vi" {
		t.Fatalf("vi fallback: %q %v", e, err)
	}
}

// runEditor passes the path as one argument even when $EDITOR has options.
func TestRunEditorArguments(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "ed.sh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\nprintf '%s|' \"$@\" > \"$(dirname \"$0\")/args\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("EDITOR", script+" -w")
	target := filepath.Join(dir, "a b.toml")
	if err := runEditor(target); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(filepath.Join(dir, "args"))
	if string(b) != "-w|"+target+"|" {
		t.Fatalf("args = %q", b)
	}
}

func TestRemovedVerbs(t *testing.T) {
	verbEnv(t)
	for _, args := range [][]string{
		{"config", "init"}, {"grant", "init"},
		{"proxy", "check"}, {"proxy", "restart"}, {"proxy", "logs"},
	} {
		var out, errb bytes.Buffer
		if code := Run(args, &out, &errb); code != 2 {
			t.Errorf("%v = %d, want 2", args, code)
		}
	}
}

func TestHelpListsVerbsAlike(t *testing.T) {
	var out bytes.Buffer
	Run([]string{"help"}, &out, io.Discard)
	for _, want := range []string{
		"  agentbox config path|show|edit|check|apply ",
		"  agentbox grant path|show|edit|check|apply [PATH|--all] ",
		"  agentbox proxy status|stop ",
		"--proxy",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("help lacks %q:\n%s", want, out.String())
		}
	}
	for _, gone := range []string{"config init", "grant init", "check|restart"} {
		if strings.Contains(out.String(), gone) {
			t.Errorf("help still lists %q", gone)
		}
	}
}

func TestLogsProxy(t *testing.T) {
	verbEnv(t)
	installFakeProxy(t, &fakeProxy{})
	old := proxyLogs
	t.Cleanup(func() { proxyLogs = old })
	var gotFollow bool
	proxyLogs = func(follow bool, out, _ io.Writer) error {
		gotFollow = follow
		_, err := io.WriteString(out, "sidecar log line\n")
		return err
	}
	var out, errb bytes.Buffer
	if code := cmdLogs([]string{"--proxy", "-f"}, &out, &errb); code != 0 || !gotFollow || out.String() != "sidecar log line\n" {
		t.Fatalf("logs --proxy = %d %q %q", code, out.String(), errb.String())
	}
	if code := cmdLogs([]string{"--proxy", "--last"}, &out, &errb); code != 2 {
		t.Fatalf("logs --proxy --last = %d", code)
	}
	if code := cmdLogs([]string{"--proxy", "abc"}, &out, &errb); code != 2 {
		t.Fatalf("logs --proxy ID = %d", code)
	}
}

func TestConfigCheckBuiltinAuxFiles(t *testing.T) {
	verbEnv(t)
	home := t.TempDir()
	t.Setenv("HOME", home)

	for _, tc := range []struct {
		name, host, guest string
		optional          bool
		code              int
		want              string
	}{
		{"legacy missing required", "~/.config/ccstatusline/settings.json", "./.config/ccstatusline/settings.json", false, 0, "repeats a built-in delivery; ignored\n"},
		{"same absolute source", filepath.Join(home, ".config/ccstatusline/settings.json"), "./.config/ccstatusline/settings.json", false, 0, "repeats a built-in delivery; ignored\n"},
		{"conflicting source", "~/alternate.json", "./.config/ccstatusline/settings.json", false, 95, "conflicts with built-in ccstatusline"},
		{"agy-only repeat", "~/.agy-powerline/statusline.js", ".agy-powerline/statusline.js", true, 0, "ignored in agy sessions"},
		// Other sessions still deliver it, so a required entry must exist.
		{"agy-only required repeat", "~/.agy-powerline/statusline.js", ".agy-powerline/statusline.js", false, 95, "statusline.js"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			writeConfig(t, "[[session.files]]\nhost = \""+tc.host+"\"\nguest = \""+tc.guest+"\"\noptional = "+strconv.FormatBool(tc.optional)+"\n")
			var out bytes.Buffer
			if code := configCheck(&out, &out); code != tc.code || !strings.Contains(out.String(), tc.want) {
				t.Fatalf("exit = %d, output = %s", code, out.String())
			}
		})
	}
}

func TestSessionListConfigFailuresAndInfo(t *testing.T) {
	verbEnv(t)
	for _, tc := range []struct{ body, want string }{
		{`[session.env_passthrough]`, "use [session] env"},
		{`session.env = ["PATH"]`, "reserved"},
		{`session.env = ["HF_*_TOKEN"]`, "invalid list entry"},
		{`routing.host_commands.example = []`, "unknown CLI"},
	} {
		writeConfig(t, tc.body)
		var out bytes.Buffer
		if code := Run([]string{"config", "check"}, &out, &out); code != 95 || !strings.Contains(out.String(), tc.want) {
			t.Errorf("config check for %s = %d: %s", tc.body, code, &out)
		}
	}

	writeConfig(t, `session.env = ["TERM", "!TERM", "!PATH", "!TYPO"]`)
	var out bytes.Buffer
	if code := Run([]string{"config", "check"}, &out, &out); code != 0 {
		t.Fatalf("config check = %d: %s", code, &out)
	}
	for _, note := range []string{"repeats a built-in", "both added and denied", "already blocked", "matches no built-in"} {
		if !strings.Contains(out.String(), note) {
			t.Errorf("config check lacks %q: %s", note, &out)
		}
	}

	for _, body := range []string{`session.env = ["PATH"]`, `session.env = "PATH"`, `routing.other = []`} {
		root, _ := managedWithGrant(t, body)
		out.Reset()
		if code := Run([]string{"exec", root, "--", "true"}, &out, &out); code != 95 ||
			!strings.Contains(out.String(), "agentbox doctor") {
			t.Errorf("exec with invalid workspace config %s = %d: %s", body, code, &out)
		}
	}
}
