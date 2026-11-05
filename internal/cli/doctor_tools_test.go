package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/KeithCoreDumped/agentbox/internal/config"
	"github.com/KeithCoreDumped/agentbox/internal/fslock"
	"github.com/KeithCoreDumped/agentbox/internal/paths"
	"github.com/KeithCoreDumped/agentbox/internal/tools"
)

func noHostTools(t *testing.T) {
	t.Helper()
	old := doctorHostTool
	doctorHostTool = func(string) string { return "" }
	t.Cleanup(func() { doctorHostTool = old })
}

func TestDoctorHostToolsReportsMissingPublishedAndBusyTools(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	noHostTools(t)
	src := filepath.Join(t.TempDir(), "gh")
	if err := os.WriteFile(src, []byte("gh"), 0o755); err != nil {
		t.Fatal(err)
	}
	gh, err := tools.Ensure(paths.ToolsDir(), tools.Source{Name: "gh", Version: "2.0.0", Root: src, Identity: "fixture", Executables: map[string]string{"gh": "gh"}})
	if err != nil {
		t.Fatal(err)
	}
	unlock, err := fslock.Lock(filepath.Join(paths.ToolsDir(), "codex", ".lock"))
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()

	var out bytes.Buffer
	d := &doctor{out: &out}
	d.hostTools(nil)
	got := out.String()
	for _, want := range []string{
		"[info] host gh not installed (optional): unavailable in managed sessions and not downloaded; agents may install it in the container (published " + gh.Version + ")",
		"[info] host uv not installed (optional)",
		"(none published)",
		"[info] codex is being prepared or downloaded by another agentbox process",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
	if d.failed || d.warnN != 0 {
		t.Fatalf("optional host tools must not warn or fail:\n%s", got)
	}

	out.Reset()
	d = &doctor{out: &out}
	d.hostTools([]string{"agentbox-x"})
	if got = out.String(); !d.failed || !strings.Contains(got, "[fail] host uv not found but agentbox-x use grant uv = true") {
		t.Fatalf("uv = true without host uv:\n%s", got)
	}
}

func TestDoctorClassifiesContainerToolRecords(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	noHostTools(t)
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
	records := `{
"gh":{"name":"gh","reason":"host tool not found","problem":"host-missing"},
"claude":{"name":"claude","reason":"cannot prepare claude: tool download request to downloads.claude.ai failed","problem":"unavailable","network":true},
"codex":{"name":"codex","version":"0.1.0","directory":"0.1.0-x","method":"download","warning":"cannot prepare codex (offline); using currently published version 0.1.0-x","problem":"fallback","network":true},
"grok":{"name":"grok","reason":"not a native Linux ELF: /x","problem":"unavailable"}}`
	if err := os.WriteFile(filepath.Join(run, "tools.json"), []byte(records), 0o600); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	d := &doctor{out: &out}
	d.toolLayer(config.Config{})
	got := out.String()
	for _, want := range []string{
		"[info] agentbox-x gh: host tool not installed at the last refresh",
		"[warn] agentbox-x claude: cannot prepare claude: tool download request to downloads.claude.ai failed; " + tools.MirrorHint,
		"[warn] agentbox-x codex: cannot prepare codex (offline); using currently published version 0.1.0-x; " + tools.MirrorHint,
		"[warn] agentbox-x grok: not a native Linux ELF: /x\n",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
	if strings.Contains(got, "[warn] agentbox-x gh") {
		t.Fatalf("missing host tool reported as a warning:\n%s", got)
	}
}
