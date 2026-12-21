//go:build darwin || linux

package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/KeithCoreDumped/agentbox/internal/buildid"
	"github.com/KeithCoreDumped/agentbox/internal/config"
	"github.com/KeithCoreDumped/agentbox/internal/container"
	"github.com/KeithCoreDumped/agentbox/internal/envstate"
	"github.com/KeithCoreDumped/agentbox/internal/fslock"
	"github.com/KeithCoreDumped/agentbox/internal/grants"
	"github.com/KeithCoreDumped/agentbox/internal/homes"
	"github.com/KeithCoreDumped/agentbox/internal/hostinput"
	"github.com/KeithCoreDumped/agentbox/internal/paths"
	"github.com/KeithCoreDumped/agentbox/internal/pkgcfg"
	"github.com/KeithCoreDumped/agentbox/internal/platform"
	"github.com/KeithCoreDumped/agentbox/internal/testutil"
	"github.com/KeithCoreDumped/agentbox/internal/tools"
	"github.com/KeithCoreDumped/agentbox/internal/workspace"
)

func TestManageUnmanageList(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	// No docker on PATH: `list` must still print the registry.
	t.Setenv("PATH", t.TempDir())

	dir := t.TempDir()
	canonical, err := workspace.Canonicalize(dir)
	if err != nil {
		t.Fatal(err)
	}

	var out, errb bytes.Buffer
	if code := Run([]string{"manage", dir}, &out, &errb); code != 0 {
		t.Fatalf("manage exit = %d, stderr = %s", code, errb.String())
	}
	if !strings.Contains(out.String(), canonical) {
		t.Fatalf("manage output = %q, want canonical path %q", out.String(), canonical)
	}

	out.Reset()
	if code := Run([]string{"manage", dir}, &out, &errb); code != 0 {
		t.Fatalf("re-manage exit = %d", code)
	}
	if !strings.Contains(out.String(), "already managed") {
		t.Fatalf("re-manage output = %q", out.String())
	}

	out.Reset()
	if code := Run([]string{"list"}, &out, &errb); code != 0 {
		t.Fatalf("list exit = %d", code)
	}
	id := workspace.ID(canonical, workspace.DefaultProfile)
	if !strings.Contains(out.String(), canonical) || !strings.Contains(out.String(), id[:12]) || !strings.Contains(out.String(), "not created") ||
		strings.Contains(out.String(), "default") || strings.Contains(out.String(), id) {
		t.Fatalf("list output = %q", out.String())
	}

	out.Reset()
	if code := Run([]string{"unmanage", dir, "--yes"}, &out, &errb); code != 0 {
		t.Fatalf("unmanage exit = %d, stderr = %s", code, errb.String())
	}
	if _, err := os.Stat(grants.FilePath(canonical, workspace.DefaultProfile)); !os.IsNotExist(err) {
		t.Fatalf("unmanage kept the grant file: %v", err)
	}
	errb.Reset()
	if code := Run([]string{"unmanage", dir}, &out, &errb); code != 1 {
		t.Fatalf("re-unmanage exit = %d, want 1", code)
	}
	if !strings.Contains(errb.String(), "not managed") {
		t.Fatalf("re-unmanage stderr = %q", errb.String())
	}
}

func TestManageRejectsHostHomeAndAncestor(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	home := t.TempDir()
	t.Setenv("HOME", home)
	for _, target := range []string{home, filepath.Dir(home)} {
		var out, errb bytes.Buffer
		if code := Run([]string{"manage", target}, &out, &errb); code != 1 {
			t.Errorf("manage %s exit = %d, want 1", target, code)
		}
		if !strings.Contains(errb.String(), "covers host HOME") {
			t.Errorf("manage %s stderr = %q", target, errb.String())
		}
	}
}

func TestManageSymlinkReportsCanonical(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())

	tmp := t.TempDir()
	real := filepath.Join(tmp, "real")
	if err := os.MkdirAll(real, 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(tmp, "link")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	canonical, err := workspace.Canonicalize(real)
	if err != nil {
		t.Fatal(err)
	}

	var out, errb bytes.Buffer
	if code := Run([]string{"manage", link}, &out, &errb); code != 0 {
		t.Fatalf("manage exit = %d, stderr = %s", code, errb.String())
	}
	// The symlinked input differs from the canonical path, so the user
	// must be told which path was recorded (docs/design/workspace.md §2).
	if !strings.Contains(errb.String(), canonical) {
		t.Fatalf("stderr = %q, want canonical %q", errb.String(), canonical)
	}
}

func TestManageRejectsNonDirectory(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	f := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(f, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	var out, errb bytes.Buffer
	if code := Run([]string{"manage", f}, &out, &errb); code != 1 {
		t.Fatalf("manage file exit = %d, want 1", code)
	}
}

func TestExecUsesRequestedSubdirectoryAsWorkingDirectory(t *testing.T) {
	originalRefresh := refreshExecRuntime
	t.Cleanup(func() { refreshExecRuntime = originalRefresh })
	refreshed := false
	refreshExecRuntime = func(c container.Info, _ ...*hostinput.Reader) (map[string]tools.Entry, pkgcfg.Report, error) {
		if c.ID != "cid123" {
			t.Fatalf("refreshed wrong container: %s", c.ID)
		}
		refreshed = true
		return nil, pkgcfg.Report{}, nil
	}

	t.Setenv("XDG_STATE_HOME", t.TempDir())
	subdir, canonicalSubdir, execArgs, _ := execFixture(t)

	var out, errb bytes.Buffer
	if code := Run([]string{"exec", subdir, "--", "/bin/true"}, &out, &errb); code != 0 {
		t.Fatalf("exec exit = %d, stderr = %s", code, errb.String())
	}
	if !refreshed {
		t.Fatal("running exec skipped runtime refresh")
	}
	got, err := os.ReadFile(execArgs)
	if err != nil {
		t.Fatal(err)
	}
	if want := "exec -i -w " + canonicalSubdir; !strings.Contains(string(got), want) {
		t.Fatalf("docker args = %q, want %q", got, want)
	}

	for _, tc := range []struct {
		err  error
		code int
	}{
		{fmt.Errorf("runtime refresh failed"), 92},
		{tools.ErrInterrupted, 130},
	} {
		os.Remove(execArgs)
		refreshExecRuntime = func(container.Info, ...*hostinput.Reader) (map[string]tools.Entry, pkgcfg.Report, error) {
			return nil, pkgcfg.Report{}, tc.err
		}
		if code := Run([]string{"exec", subdir, "--", "/bin/true"}, &out, &errb); code != tc.code {
			t.Fatalf("refresh error exit = %d, want %d", code, tc.code)
		}
		if _, err := os.Stat(execArgs); !os.IsNotExist(err) {
			t.Fatal("command executed after refresh failure")
		}
	}
}

// TestExecForwardFailureReportsCause serves the reaper control socket with
// a failure reply: exec must surface the reaper's reason on stderr and in
// the log, categorize the target limit as config, and never leak the
// proxy value.
func TestExecForwardFailureReportsCause(t *testing.T) {
	originalRefresh := refreshExecRuntime
	t.Cleanup(func() { refreshExecRuntime = originalRefresh })
	refreshExecRuntime = func(container.Info, ...*hostinput.Reader) (map[string]tools.Entry, pkgcfg.Report, error) {
		return nil, pkgcfg.Report{}, nil
	}
	// The fake reaper below answers proxy registrations and the build check only.
	originalSync := syncSSH
	t.Cleanup(func() { syncSSH = originalSync })
	syncSSH = func(container.Info, io.Writer) {}
	// Unix socket paths are limited to about 100 bytes.
	state, err := os.MkdirTemp("/tmp", "abfwd")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(state) })
	t.Setenv("XDG_STATE_HOME", state)
	subdir, _, execArgs, runDir := execFixture(t)
	if err := os.MkdirAll(runDir, 0o700); err != nil {
		t.Fatal(err)
	}
	// A held reaper lock means a live reaper; nothing is spawned.
	unlock, err := fslock.Lock(filepath.Join(runDir, "reaper.lock"))
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	l, err := net.Listen("unix", filepath.Join(runDir, "reaper.sock"))
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	reply := make(chan string, 1)
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			var raw json.RawMessage
			json.NewDecoder(c).Decode(&raw)
			if len(raw) > 0 && raw[0] == '{' {
				// The session-start build check: a reaper of this build.
				json.NewEncoder(c).Encode(container.ControlReply{OK: true, Build: buildid.Running()})
			} else {
				fmt.Fprintln(c, <-reply)
			}
			c.Close()
		}
	}()
	t.Setenv("HTTP_PROXY", "http://user:secret@127.0.0.1:7890")
	for _, tc := range []struct {
		code       int
		cause, cat string
	}{
		{92, "cannot connect proxy tunnel to the container", "provisioning"},
		{95, "at most 8 distinct proxy targets per container", "config"},
	} {
		reply <- fmt.Sprintf(`{"port":0,"code":%d,"error":%q}`, tc.code, tc.cause)
		var out, errb bytes.Buffer
		if code := Run([]string{"exec", subdir, "--", "/bin/true"}, &out, &errb); code != tc.code {
			t.Fatalf("exit = %d, want %d; stderr = %s", code, tc.code, errb.String())
		}
		if _, err := os.Stat(execArgs); !os.IsNotExist(err) {
			t.Fatal("command executed after forward failure")
		}
		if !strings.Contains(errb.String(), tc.cause) {
			t.Fatalf("stderr lacks cause: %s", errb.String())
		}
		lines, err := readLogs()
		if err != nil || len(lines) == 0 {
			t.Fatalf("logs: %v", err)
		}
		e := lines[len(lines)-1].event
		if e.CLI != "exec" || e.ErrorCategory == nil || *e.ErrorCategory != tc.cat || !strings.Contains(e.Error, tc.cause) {
			t.Fatalf("log event %+v", e)
		}
		raw, _ := os.ReadFile(paths.LogFile())
		for _, leak := range []string{"secret", "127.0.0.1:7890", ":7890"} {
			if strings.Contains(errb.String(), leak) || strings.Contains(string(raw), leak) {
				t.Errorf("proxy value %q leaked", leak)
			}
		}
	}
}

// execFixture manages a workspace with a running protocol-7 container
// served by a stub docker. It returns the requested subdirectory, its
// canonical form, the file recording docker exec arguments and the
// container run directory.
func execFixture(t *testing.T) (subdir, canonicalSubdir, execArgs, runDir string) {
	t.Helper()
	root := t.TempDir()
	subdir = filepath.Join(root, "subdir")
	if err := os.Mkdir(subdir, 0o755); err != nil {
		t.Fatal(err)
	}
	canonicalRoot, err := workspace.Canonicalize(root)
	if err != nil {
		t.Fatal(err)
	}
	canonicalSubdir, err = workspace.Canonicalize(subdir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := workspace.Manage(canonicalRoot, workspace.DefaultProfile); err != nil {
		t.Fatal(err)
	}

	dockerDir := t.TempDir()
	execArgs = filepath.Join(dockerDir, "execargs")
	id := workspace.ID(canonicalRoot, workspace.DefaultProfile)
	name := workspace.ContainerName(canonicalRoot, workspace.DefaultProfile)
	inspect := fmt.Sprintf(`[{"Id":"cid123","Name":"/%s","State":{"Status":"running"},"Config":{"Image":"ghcr.io/keithcoredumped/agentbox-base:dev","Labels":{"agentbox.managed":"true","agentbox.schema":"2","io.agentbox.helper-protocol":"10","agentbox.home-layout":"shared-volume-subpath-v1","agentbox.home-volume":"agentbox-homes-v1","agentbox.home-id":"%s","agentbox.generation":"1","agentbox.run-layout":"2","agentbox.workspace-id":"%s","agentbox.workspace":%q,"agentbox.profile":"default"}},"HostConfig":{"Mounts":[{"Type":"volume","Source":"agentbox-homes-v1","Target":%q,"VolumeOptions":{"NoCopy":true,"Subpath":%q}}]}}]`,
		name, id, id, canonicalRoot, cliHostHome(t), "homes/"+id+"/home")
	stub := fmt.Sprintf(`#!/bin/sh
if [ "$1" = info ] && [ "$3" = '{{json .SecurityOptions}}' ]; then echo '[]'; exit 0; fi
case "$1" in
  ps) printf 'cid123\n' ;;
  inspect) printf '%%s\n' '%s' ;;
  exec) printf '%%s\n' "$*" > '%s' ;;
esac
`, inspect, execArgs)
	if err := os.WriteFile(filepath.Join(dockerDir, "docker"), []byte(scopedFixture(stub)), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dockerDir)
	if err := envstate.SeedActive(id, "cid123", name, 1); err != nil {
		t.Fatal(err)
	}
	return subdir, canonicalSubdir, execArgs, paths.RunDir(name)
}

func TestListShowsOneRowPerWorkspace(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	root, err := workspace.Canonicalize(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := workspace.Manage(root, "default"); err != nil {
		t.Fatal(err)
	}
	id := workspace.ID(root, "default")
	n1, n2 := workspace.LegacyContainerName(root, "default")+"-g1", workspace.LegacyContainerName(root, "default")+"-g2"
	st := &envstate.File{ContainerID: "cid2", ActiveGeneration: 2}
	st.PutGeneration(1, envstate.Generation{ContainerID: "cid1", Name: n1})
	st.PutGeneration(2, envstate.Generation{ContainerID: "cid2", Name: n2})
	if err := envstate.Save(id, st); err != nil {
		t.Fatal(err)
	}
	info := func(cid, name, gen string) string {
		return fmt.Sprintf(`{"Id":%q,"Name":%q,"State":{"Status":"exited"},"Config":{"Image":"img","Labels":{"agentbox.managed":"true","agentbox.schema":"2","agentbox.workspace-id":%q,"agentbox.workspace":%q,"agentbox.profile":"default","agentbox.generation":%q}}}`, cid, "/"+name, id, root, gen)
	}
	dir := t.TempDir()
	script := fmt.Sprintf("#!/bin/sh\ncase \"$1\" in\n ps) printf 'cid1\\ncid2\\n' ;;\n inspect) printf '%%s\\n' '[%s,%s]' ;;\n esac\n", info("cid1", n1, "1"), info("cid2", n2, "2"))
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte(scopedFixture(script)), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	var out, errb bytes.Buffer
	if code := Run([]string{"list"}, &out, &errb); code != 0 {
		t.Fatalf("list = %d: %s", code, errb.String())
	}
	// One row per workspace; the retained generation is a pending item.
	rows := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(rows) != 2 || !strings.Contains(rows[1], "stopped") || !strings.Contains(rows[1], "1 old containers") || !strings.Contains(rows[1], id[:12]) {
		t.Fatalf("list rows: %q", rows)
	}
}

func TestListMarksGrantDigestStale(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())

	root := t.TempDir()
	canonical, err := workspace.Canonicalize(root)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := workspace.Manage(canonical, workspace.DefaultProfile); err != nil {
		t.Fatal(err)
	}
	mount := cliMountFixture(t)
	path := grants.FilePath(canonical, workspace.DefaultProfile)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	doc := "workspace = \"" + canonical + "\"\n\n[[mount]]\npath = \"" + mount + "\"\n"
	if err := os.WriteFile(path, []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}

	id := workspace.ID(canonical, workspace.DefaultProfile)
	name := workspace.ContainerName(canonical, workspace.DefaultProfile)
	dockerDir := t.TempDir()
	inspect := fmt.Sprintf(`[{"Id":"cid123","Name":"/%s","State":{"Status":"running"},"Config":{"Image":"img","Labels":{"agentbox.managed":"true","agentbox.workspace-id":"%s","agentbox.workspace":%q,"agentbox.profile":"default","agentbox.image":"ghcr.io/keithcoredumped/agentbox-base:dev"}}}]`,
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
	if !strings.Contains(out.String(), "grant not applied (agentbox grant apply)") || !strings.Contains(out.String(), "running") {
		t.Fatalf("grant digest mismatch must point at grant apply:\n%s", out.String())
	}
}

func TestListMarksGrantFileError(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("PATH", t.TempDir())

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
	if err := os.WriteFile(path, []byte("workspace = \"/other\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	var out, errb bytes.Buffer
	if code := Run([]string{"list"}, &out, &errb); code != 0 {
		t.Fatalf("list exit = %d, stderr = %s", code, errb.String())
	}
	if !strings.Contains(out.String(), "grant-error") {
		t.Fatalf("want grant-error:\n%s", out.String())
	}
}

func TestInspectShowsHomeLayout(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("PATH", t.TempDir())

	root := t.TempDir()
	canonical, err := workspace.Canonicalize(root)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := workspace.Manage(canonical, workspace.DefaultProfile); err != nil {
		t.Fatal(err)
	}
	id := workspace.ID(canonical, workspace.DefaultProfile)
	var out, errb bytes.Buffer
	if code := Run([]string{"status", "--details", root}, &out, &errb); code != 1 {
		t.Fatalf("inspect exit = %d, stderr = %s", code, errb.String())
	}
	for _, want := range []string{
		"container:",
		"home volume:", homes.VolumeName,
		"home subpath:", "homes/" + id + "/home",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("inspect output missing %q:\n%s", want, out.String())
		}
	}
}

func TestArchiveStreamsRefuseTerminal(t *testing.T) {
	old := isTerminal
	isTerminal = func(any) bool { return true }
	t.Cleanup(func() { isTerminal = old })
	for _, args := range [][]string{{"export", "--all"}, {"export"}, {"import"}, {"import", "--replace"}} {
		var out, errb bytes.Buffer
		if code := Run(args, &out, &errb); code != 2 || out.Len() != 0 || !strings.Contains(errb.String(), "refusing to") {
			t.Fatalf("%v: exit=%d stdout=%q stderr=%q", args, code, out.String(), errb.String())
		}
	}
}

func TestInspectShowsGrant(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("PATH", t.TempDir())

	root := t.TempDir()
	canonical, err := workspace.Canonicalize(root)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := workspace.Manage(canonical, workspace.DefaultProfile); err != nil {
		t.Fatal(err)
	}

	var out, errb bytes.Buffer
	if code := Run([]string{"status", "--details", root}, &out, &errb); code != 1 {
		t.Fatalf("inspect exit = %d, stderr = %s", code, errb.String())
	}
	grantPath := grants.FilePath(canonical, workspace.DefaultProfile)
	for _, want := range []string{
		"grant file:", grantPath,
		"grant present:", "no",
		"expected GPU:",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("inspect output missing %q:\n%s", want, out.String())
		}
	}
	if strings.Contains(out.String(), grants.EmptyDigest()) {
		t.Errorf("inspect output shows the grant digest:\n%s", out.String())
	}
}

func TestUpgradeCurrentDoesNotSnapshot(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())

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
	created := filepath.Join(t.TempDir(), "created")
	_, home, err := platform.HostUser()
	if err != nil {
		t.Fatal(err)
	}
	inspect := fmt.Sprintf(`[{"Id":"cid123","Name":"/%s","State":{"Status":"running"},"Config":{"Image":"img","Labels":{"agentbox.managed":"true","agentbox.schema":"2","io.agentbox.helper-protocol":"10","agentbox.home-layout":"shared-volume-subpath-v1","agentbox.home-volume":"agentbox-homes-v1","agentbox.home-id":"%s","agentbox.generation":"1","agentbox.workspace-id":"%s","agentbox.workspace":%q,"agentbox.profile":"default","agentbox.home-layout":"shared-volume-subpath-v1","agentbox.home-volume":"agentbox-homes-v1","agentbox.home-id":"%s"}},"HostConfig":{"Mounts":[{"Type":"volume","Source":"agentbox-homes-v1","Target":%q,"VolumeOptions":{"NoCopy":true,"Subpath":%q}}]}}]`,
		name, id, id, canonical, id, home, "homes/"+id+"/home")
	inspect = addToolMountFixtures(t, inspect, home)
	stub := fmt.Sprintf(`#!/bin/sh
%s
dir=%q
template=%q
"$mkdir" -p "$dir"
if [ "$1" = info ] && [ "$3" = '{{json .SecurityOptions}}' ]; then echo '[]'; exit 0; fi
case "$1" in
  ps) for f in "$dir"/cid*.json; do if [ -f "$f" ]; then n=${f##*/}; echo "${n%%.json}"; fi; done ;;
  inspect)
    shift
    first=1; printf '['
    for target in "$@"; do
      file="$dir/$target.json"
      [ -f "$file" ] || file="$dir/$("$cat" "$dir/name-$target" 2>/dev/null).json"
      [ -f "$file" ] || exit 1
      [ "$first" = 1 ] || printf ','
      first=0
      "$sed" 's/^\[//;s/\]$//' "$file"
    done
    printf ']\n' ;;
  image) if [ "$4" = "{{.Id}}" ]; then echo sha256:x; elif [ "$4" = "{{.Architecture}}" ]; then echo `+runtime.GOARCH+`; else echo '{"io.agentbox.helper-protocol":"10"}'; fi ;;
  version) echo 27.1.0 ;;
  volume) printf '[{"Name":"agentbox-homes-v1","Labels":{"agentbox.managed":"true","agentbox.home-layout":"shared-volume-subpath-v1","agentbox.created-by":"agentbox"}}]\n' ;;
  run) : ;;
  create)
    # Throwaway containers that read the environment manifest.
    if [ "$2" = --platform ]; then echo tmpcid; exit 0; fi
    n=$("$cat" "$dir/seq" 2>/dev/null || echo 0); n=$((n+1)); echo "$n" > "$dir/seq"
    cid="cid$n"
    shift
    "$python3" - "$dir/$cid.json" "$template" "$cid" "$@" <<'PY'
import json,sys
path, template, cid, *args = sys.argv[1:]
c = json.loads(template)[0]
c['Id'] = cid
labels = c['Config']['Labels']
mounts = [m for m in c['HostConfig']['Mounts'] if m['Type'] == 'volume']
for i,arg in enumerate(args):
    if arg == '--name': c['Name'] = '/' + args[i+1]
    if arg == '--label':
        k,v = args[i+1].split('=',1); labels[k] = v
    if arg == '--mount':
        opts=dict(x.split('=',1) if '=' in x else (x,'true') for x in args[i+1].split(','))
        if opts.get('type') == 'bind': mounts.append({'Type':'bind','Source':opts.get('src',opts.get('source')),'Target':opts.get('dst',opts.get('target')),'ReadOnly':'readonly' in opts})
    if arg == '-v':
        p = args[i+1].split(':'); mounts.append({'Type':'bind','Source':p[0],'Target':p[1]})
c['Config']['Image'] = args[-3]
c['HostConfig']['Mounts'] = mounts
with open(path,'w') as f: json.dump([c],f)
PY
    name=""; prev=""
    for arg in "$@"; do [ "$prev" = --name ] && name="$arg"; prev="$arg"; done
    echo "$cid" > "$dir/name-$name"
    echo "$cid" ;;
  commit) echo sha256:snap ;;
  start|stop)
    target="$2"; [ -f "$dir/$target.json" ] || target=$("$cat" "$dir/name-$target" 2>/dev/null)
    [ -n "$target" ] || exit 1
    "$python3" - "$dir/$target.json" "$1" <<'PY'
import json,sys
path, action = sys.argv[1:]
with open(path) as f: doc=json.load(f)
doc[0]['State']['Status'] = 'running' if action == 'start' else 'exited'
with open(path,'w') as f: json.dump(doc,f)
PY
    ;;
  exec) case " $* " in *" test -e "*) exit 1 ;; esac ;;
  rm) : ;;
esac
exit 0
`, testutil.ShellTools(t, "cat", "mkdir", "sed", "python3"), created, inspect)
	if err := os.WriteFile(filepath.Join(dockerDir, "docker"), []byte(scopedFixture(stub)), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dockerDir)

	var out, errb bytes.Buffer
	if _, _, err := container.StartWorkspace(canonical, workspace.DefaultProfile, config.Default().Image.Ref(), &errb); err != nil {
		t.Fatalf("create: %v, stderr = %s", err, errb.String())
	}
	// First creation reports each step on the progress stream.
	for _, want := range []string{"agentbox: creating container " + name + " for " + canonical, "agentbox: applying grant (none): 0 mounts, gpu off", "agentbox: container ready ("} {
		if !strings.Contains(errb.String(), want) {
			t.Fatalf("progress missing %q:\n%s", want, errb.String())
		}
	}
	out.Reset()
	errb.Reset()
	if code := Run([]string{"upgrade", root}, &out, &errb); code != 0 {
		t.Fatalf("recreate exit = %d, stderr = %s", code, errb.String())
	}
	if !strings.Contains(out.String(), "upgraded") {
		t.Fatalf("stdout = %q", out.String())
	}
	if strings.Contains(errb.String(), "snapshot") {
		t.Fatalf("stderr = %q", errb.String())
	}
}

func TestStatusCLI(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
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
	if err := envstate.SeedActive(id, "cid123", name, 1); err != nil {
		t.Fatal(err)
	}
	dockerDir := t.TempDir()
	inspect := fmt.Sprintf(`[{"Id":"cid123","Name":"/%s","State":{"Status":"running"},"Config":{"Labels":{"agentbox.managed":"true","agentbox.schema":"2","io.agentbox.helper-protocol":"10","agentbox.home-layout":"shared-volume-subpath-v1","agentbox.home-volume":"agentbox-homes-v1","agentbox.home-id":"%s","agentbox.generation":"1","agentbox.workspace-id":"%s","agentbox.workspace":%q,"agentbox.profile":"default"}},"HostConfig":{"Mounts":[{"Type":"volume","Source":"agentbox-homes-v1","Target":%q,"VolumeOptions":{"NoCopy":true,"Subpath":%q}}]}}]`,
		name, id, id, canonical, cliHostHome(t), "homes/"+id+"/home")
	stub := fmt.Sprintf("#!/bin/sh\ncase \"$1\" in\n  ps) echo cid123 ;;\n  exec) echo /etc/profile.d/agentbox.sh ;;\n  inspect) printf '%%s\\n' '%s' ;;\nesac\n", inspect)
	if err := os.WriteFile(filepath.Join(dockerDir, "docker"), []byte(scopedFixture(stub)), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dockerDir)
	var out, errb bytes.Buffer
	if code := Run([]string{"status", root}, &out, &errb); code != 0 {
		t.Fatalf("status exit = %d, stderr = %s", code, errb.String())
	}
	if !strings.Contains(out.String(), "Environment:") || !strings.Contains(out.String(), "unversioned") {
		t.Fatalf("status = %q", out.String())
	}
	if !strings.Contains(out.String(), "/etc/profile.d/agentbox.sh is missing") || !strings.Contains(out.String(), "run `agentbox upgrade`") {
		t.Fatalf("missing image repair hint: %s", out.String())
	}
}

func cliMountFixture(t *testing.T) string {
	t.Helper()
	base := t.TempDir()
	if dirs := platform.DockerShareableDirs(); len(dirs) > 0 {
		base = filepath.Join("/tmp", "agentbox-grant-cli-test")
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

func cliHostHome(t *testing.T) string {
	t.Helper()
	_, home, err := platform.HostUser()
	if err != nil {
		t.Fatal(err)
	}
	return home
}

func addToolMountFixtures(t *testing.T, inspect, home string) string {
	t.Helper()
	var docs []map[string]any
	if err := json.Unmarshal([]byte(inspect), &docs); err != nil {
		t.Fatal(err)
	}
	for _, d := range docs {
		host := d["HostConfig"].(map[string]any)
		mounts, _ := host["Mounts"].([]any)
		mounts = append(mounts, map[string]any{"Type": "bind", "Source": paths.ToolsDir(), "Target": tools.GuestRoot, "ReadOnly": true})
		for _, sub := range []string{".local/share/claude", ".codex/packages", ".grok/downloads"} {
			mounts = append(mounts, map[string]any{"Type": "bind", "Source": paths.EmptyDir(), "Target": filepath.Join(home, sub), "ReadOnly": true})
		}
		host["Mounts"] = mounts
	}
	b, _ := json.Marshal(docs)
	return string(b)
}

// An active container removed outside Agentbox has no applied environment
// to show; status says so instead of rendering unversioned -> unversioned.
func TestStatusCLIActiveMissing(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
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
	if err := envstate.SeedActive(id, "cid123", name, 1); err != nil {
		t.Fatal(err)
	}
	dockerDir := t.TempDir()
	stub := "#!/bin/sh\ncase \"$1\" in\n  ps) ;;\n  inspect) echo 'Error: No such object: cid123' >&2; exit 1 ;;\nesac\n"
	if err := os.WriteFile(filepath.Join(dockerDir, "docker"), []byte(scopedFixture(stub)), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dockerDir)
	var out, errb bytes.Buffer
	if code := Run([]string{"status", root}, &out, &errb); code != 1 {
		t.Fatalf("status exit = %d, stdout = %s, stderr = %s", code, out.String(), errb.String())
	}
	if !strings.Contains(out.String(), "Environment: unknown (container is missing)\n") ||
		strings.Contains(out.String(), "->") || !strings.Contains(out.String(), "Run `agentbox reset` to create a new container.") ||
		!strings.Contains(out.String(), "was removed outside Agentbox; its writable-layer changes are lost.") {
		t.Fatalf("status = %q", out.String())
	}
}
