package cli

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/KeithCoreDumped/agentbox/internal/config"
	"github.com/KeithCoreDumped/agentbox/internal/fslock"
	"github.com/KeithCoreDumped/agentbox/internal/hostinput"
	"github.com/KeithCoreDumped/agentbox/internal/linkagent"
	"github.com/KeithCoreDumped/agentbox/internal/paths"
	"github.com/KeithCoreDumped/agentbox/internal/tools"
	"github.com/KeithCoreDumped/agentbox/internal/uvcache"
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
"grok":{"name":"grok","reason":"not a native Linux ELF: /x","problem":"unavailable"},
"uv":{"name":"uv","version":"0.9.0","directory":"0.9.0-x","method":"copy","executables":{"uv":"bin/uv"}},
"agy":{"name":"agy","version":"1.0.0","directory":"1.0.0-x","method":"download","executables":{"agy":"bin/agy"}}}`
	// agy's recorded executable exists but is not ELF; uv's version directory
	// was removed by a later publication.
	agy := filepath.Join(paths.ToolsDir(), "agy", "1.0.0-x", "bin", "agy")
	if err := os.MkdirAll(filepath.Dir(agy), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(agy, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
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
		"[info] agentbox-x uv copied locally because hardlinking was unavailable",
		"[info] agentbox-x uv: recorded version 0.9.0 was replaced in the tool layer; refreshed at the next managed session",
		"[warn] agentbox-x agy: cannot read GLIBC requirement: ",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
	if strings.Contains(got, "[warn] agentbox-x gh") {
		t.Fatalf("missing host tool reported as a warning:\n%s", got)
	}
	if d.failed {
		t.Fatalf("no record blocks a session:\n%s", got)
	}
}

func TestDoctorUVLinkLevels(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want string
	}{
		{linkagent.ErrNotRunning, "[info] x uv links: link agent is not running; the next managed session starts or replaces the link agent"},
		{linkagent.ErrOutdated, "[info] x uv links: link agent runs another agentbox build or protocol; the next managed session"},
		{linkagent.ErrNotRegistered, "[info] x uv links: container link endpoint is unavailable; the next managed session"},
		{errors.New("container listener check: exit status 1 (seccomp unsupported)"), "[fail] x uv links: container listener check: exit status 1 (seccomp unsupported); run agentbox upgrade if helper is outdated"},
		{nil, "[ok]   x uv: link agent and container listener available"},
	} {
		var out bytes.Buffer
		d := &doctor{out: &out}
		d.uvLinks("x", tc.err)
		if !strings.Contains(out.String(), tc.want) || d.failed != strings.HasPrefix(tc.want, "[fail]") || strings.Contains(out.String(), "agentbox upgrade") != d.failed {
			t.Errorf("%v:\n%s", tc.err, out.String())
		}
	}
}

// A missing or stale view is info for a stopped container and a warning for a
// running one until the next managed call remounts it; missing dependencies
// or host cache leave uv unusable.
func TestDoctorUVCacheInactiveLevels(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	noHostTools(t)
	dockerDir := t.TempDir()
	stub := `#!/bin/sh
case "$1" in
  ps) printf 'cid123\n' ;;
  inspect) printf '%s\n' '[{"Id":"cid123","Name":"/agentbox-x","State":{"Status":"'"$AGENTBOX_FIXTURE_STATE"'"},"Config":{"Labels":{"agentbox.managed":"true","agentbox.uv":"true"}}}]' ;;
  *) exit 1 ;;
esac
`
	if err := os.WriteFile(filepath.Join(dockerDir, "docker"), []byte(scopedFixture(stub)), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dockerDir)
	old := doctorUVStatus
	t.Cleanup(func() { doctorUVStatus = old })
	remount := uvcache.State{Remount: true, Reason: "mount inactive or host cache changed; run a managed session to remount"}
	for _, tc := range []struct {
		container string
		state     uvcache.State
		want      string
	}{
		{"exited", remount, "[info] agentbox-x uv: mount inactive or host cache changed; run a managed session to remount; container stopped, its next start remounts the view\n"},
		{"running", remount, "[warn] agentbox-x uv: mount inactive or host cache changed; run a managed session to remount; uv in already-open sessions fails on its cache until a new session or agentbox exec remounts the view\n"},
		{"exited", uvcache.State{Reason: "fuse-overlayfs unavailable: install the host FUSE packages"}, "[fail] agentbox-x uv: fuse-overlayfs unavailable: install the host FUSE packages; restore FUSE dependencies"},
	} {
		t.Setenv("AGENTBOX_FIXTURE_STATE", tc.container)
		doctorUVStatus = func(...*hostinput.Reader) uvcache.State { return tc.state }
		var out bytes.Buffer
		d := &doctor{out: &out}
		d.toolLayer(config.Config{})
		got := out.String()
		if !strings.Contains(got, tc.want) || d.failed != strings.HasPrefix(tc.want, "[fail]") {
			t.Fatalf("%s %+v:\n%s", tc.container, tc.state, got)
		}
	}
}
