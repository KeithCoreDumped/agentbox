package cli

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/KeithCoreDumped/agentbox/internal/container"
	"github.com/KeithCoreDumped/agentbox/internal/grants"
	"github.com/KeithCoreDumped/agentbox/internal/hostinput"
	"github.com/KeithCoreDumped/agentbox/internal/paths"
	"github.com/KeithCoreDumped/agentbox/internal/pkgcfg"
	"github.com/KeithCoreDumped/agentbox/internal/sshbridge"
	"github.com/KeithCoreDumped/agentbox/internal/tools"
	"github.com/KeithCoreDumped/agentbox/internal/workspace"
)

func sshProxyEnv(t *testing.T) {
	t.Helper()
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
}

// runProxy runs ssh-proxy and returns the exit code, the parsed
// handshake, and whatever followed it on stdout.
func runProxy(t *testing.T, args ...string) (int, sshbridge.Handshake, string, string) {
	t.Helper()
	var out, errb bytes.Buffer
	code := Run(append([]string{"ssh-proxy"}, args...), &out, &errb)
	r := bufio.NewReader(&out)
	h, err := sshbridge.ReadHandshake(r)
	if err != nil {
		t.Fatalf("handshake: %v (stdout %q, stderr %q)", err, out.String(), errb.String())
	}
	rest, _ := io.ReadAll(r)
	return code, h, string(rest), errb.String()
}

func manageDir(t *testing.T) string {
	t.Helper()
	dir, err := workspace.Canonicalize(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := workspace.Manage(dir, workspace.DefaultProfile); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestSSHProxyArgumentAndResolutionErrors(t *testing.T) {
	sshProxyEnv(t)
	root := manageDir(t)
	sub := filepath.Join(root, "sub")
	if err := os.Mkdir(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	unmanaged, _ := workspace.Canonicalize(t.TempDir())
	inspectStub(t)
	cases := []struct {
		args []string
		code sshbridge.Code
		exit int
		msg  string
	}{
		{nil, sshbridge.CodeInternal, 2, "usage"},
		{[]string{"a", "b"}, sshbridge.CodeInternal, 2, "usage"},
		{[]string{"--help"}, sshbridge.CodeInternal, 2, "usage"},
		{[]string{"ffff0000"}, sshbridge.CodeInternal, 2, "usage"},
		{[]string{"--target", "ffff0000"}, sshbridge.CodeNoWorkspace, 1, "no workspace or container ffff0000"},
		{[]string{"--target", "my-proj"}, sshbridge.CodeNoWorkspace, 1, "no workspace or container my-proj"},
		{[]string{"--target", "/nonexistent/agentbox-ssh"}, sshbridge.CodeNoWorkspace, 1, "no directory"},
		{[]string{"--target", sub}, sshbridge.CodeNoWorkspace, 1, "is inside managed workspace " + root},
		{[]string{"--target", unmanaged}, sshbridge.CodeUnmanaged, 1, "is not a managed workspace"},
	}
	for _, c := range cases {
		code, h, rest, stderr := runProxy(t, c.args...)
		if code != c.exit || h.OK || h.Code != c.code || !strings.Contains(h.Message, c.msg) || rest != "" {
			t.Errorf("%q: exit %d handshake %#v rest %q", c.args, code, h, rest)
		}
		if !strings.Contains(stderr, c.msg) {
			t.Errorf("%q: stderr %q", c.args, stderr)
		}
	}
}

func TestResolveSSHWorkspace(t *testing.T) {
	sshProxyEnv(t)
	root := manageDir(t)
	id := workspace.ID(root, workspace.DefaultProfile)
	for _, arg := range []string{root, root + "/"} {
		got, _, ref := resolveSSHWorkspace(arg)
		if ref != nil || got != root {
			t.Errorf("%q: %q %v", arg, got, ref)
		}
	}
	// IDs are resolved by resolveProxyTarget, exactly as listed or in full.
	inspectStub(t)
	for _, arg := range []string{id, id[:12], strings.ToUpper(id[:12])} {
		got, ref := resolveProxyTarget(arg)
		if ref != nil || !got.ws || got.root != root {
			t.Errorf("%q: %+v %v", arg, got, ref)
		}
	}
	if _, ref := resolveProxyTarget(id[:6]); ref == nil {
		t.Error("6-digit ID prefix accepted")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	ws := filepath.Join(home, "proj")
	if err := os.Mkdir(ws, 0o755); err != nil {
		t.Fatal(err)
	}
	canon, _ := workspace.Canonicalize(ws)
	if _, err := workspace.Manage(canon, workspace.DefaultProfile); err != nil {
		t.Fatal(err)
	}
	if got, _, ref := resolveSSHWorkspace("~/proj"); ref != nil || got != canon {
		t.Errorf("~/proj: %q %v", got, ref)
	}
}

func TestSSHProxyRefusesMaintenanceAndConfig(t *testing.T) {
	sshProxyEnv(t)
	root := manageDir(t)
	orig := sshProxyLock
	t.Cleanup(func() { sshProxyLock = orig })
	sshProxyLock = func(string) (func() error, error) { return nil, container.ErrMaintenance }
	code, h, _, _ := runProxy(t, "--target", root)
	if code != 92 || h.Code != sshbridge.CodeMaintenance {
		t.Fatalf("maintenance: %d %#v", code, h)
	}
	path := grants.FilePath(root, workspace.DefaultProfile)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("workspace = \"/elsewhere\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	code, h, _, _ = runProxy(t, "--target", root)
	if code != 95 || h.Code != sshbridge.CodeConfig || !strings.Contains(h.Message, "grant check") {
		t.Fatalf("grant error: %d %#v", code, h)
	}
}

func TestSSHProxyEnsureErrorMapping(t *testing.T) {
	cases := []struct {
		err  error
		code sshbridge.Code
	}{
		{&errHelperTooOld{have: 8}, sshbridge.CodeHelper},
		{errMigrate, sshbridge.CodeUpgrade},
		{container.ErrMaintenance, sshbridge.CodeMaintenance},
		{fmt.Errorf("workspace grant: %w", &grants.FileError{Path: "/g.toml", Err: errors.New("bad")}), sshbridge.CodeConfig},
		{&container.ProxyConfigError{Err: errors.New("proxy")}, sshbridge.CodeConfig},
		{&container.BlockedError{Message: "invalid HOME layout; run `agentbox doctor`"}, sshbridge.CodeUpgrade},
		{&container.OldFormatError{}, sshbridge.CodeUpgrade},
		{&container.ActiveMissingError{Name: "x"}, sshbridge.CodeUpgrade},
		{errors.New("docker: daemon down"), sshbridge.CodeInternal},
	}
	for _, c := range cases {
		r := sshProxyEnsureError(c.err)
		if r.code != c.code || strings.ContainsAny(r.msg, "\n") {
			t.Errorf("%v: %s %q", c.err, r.code, r.msg)
		}
	}
}

func TestSSHProxyCheckContainer(t *testing.T) {
	orig := sshProxyProtocol
	t.Cleanup(func() { sshProxyProtocol = orig })
	proto := 8
	sshProxyProtocol = func(container.Info) (int, error) { return proto, nil }
	split := container.Info{Labels: map[string]string{container.LabelRunSerial: "1", container.LabelRunLayout: container.RunLayoutSplit}}
	var helper *errHelperTooOld
	if err := sshProxyCheckContainer(split); !errors.As(err, &helper) {
		t.Fatalf("protocol 8: %v", err)
	}
	proto = sshbridge.MinHelperProtocol
	if err := sshProxyCheckContainer(split); err != nil {
		t.Fatalf("protocol %d: %v", proto, err)
	}
	legacy := container.Info{Labels: map[string]string{container.LabelRunSerial: "1"}}
	if err := sshProxyCheckContainer(legacy); !errors.Is(err, errMigrate) {
		t.Fatalf("unsplit: %v", err)
	}
}

// TestSSHProxySuccess drives the success path with Docker stubbed out:
// one ok line, then only the exec's bytes; the exec lock names "ssh" and
// the inbound sidecar exists during the session and is removed after.
func TestSSHProxySuccess(t *testing.T) {
	sshProxyEnv(t)
	t.Setenv("SSH_CONNECTION", "192.0.2.7 50123 192.0.2.1 22")
	root := manageDir(t)
	id := workspace.ID(root, workspace.DefaultProfile)
	c := container.Info{ID: "cid", Name: "ws-c", Labels: map[string]string{
		container.LabelWorkspaceID: id, container.LabelRunSerial: "1", container.LabelRunLayout: container.RunLayoutSplit}}

	origLock, origEnsure, origProto, origExec, origRefresh := sshProxyLock, sshProxyEnsure, sshProxyProtocol, sshProxyExec, refreshExecRuntime
	t.Cleanup(func() {
		sshProxyLock, sshProxyEnsure, sshProxyProtocol, sshProxyExec, refreshExecRuntime = origLock, origEnsure, origProto, origExec, origRefresh
	})
	sshProxyLock = func(string) (func() error, error) { return func() error { return nil }, nil }
	sshProxyProtocol = func(container.Info) (int, error) { return sshbridge.MinHelperProtocol, nil }
	sshProxyEnsure = func(r, _, _ string, progress io.Writer, register func(*container.Info) error, _ ...*hostinput.Reader) (*container.Info, bool, error) {
		if r != root {
			t.Errorf("ensure root %q", r)
		}
		fmt.Fprintln(progress, "agentbox: starting container ws-c")
		cc := c
		return &cc, false, register(&cc)
	}
	refreshExecRuntime = func(container.Info, ...*hostinput.Reader) (map[string]tools.Entry, pkgcfg.Report, error) {
		return nil, pkgcfg.Report{}, nil
	}
	var execID string
	sshProxyExec = func(got container.Info, wsRoot, eid string, _ io.Reader, stdout, _ io.Writer) (int, error) {
		execID = eid
		if wsRoot != root || got.ID != "cid" {
			t.Errorf("exec %q %q", wsRoot, got.ID)
		}
		dir := paths.RunExecDir(got.RunRW())
		lock, err := os.ReadFile(filepath.Join(dir, eid+".lock"))
		if err != nil || string(lock) != "ssh\n" {
			t.Errorf("exec lock: %q %v", lock, err)
		}
		data, err := os.ReadFile(filepath.Join(dir, eid+sshbridge.InboundSuffix))
		var in sshbridge.Inbound
		if err != nil || json.Unmarshal(data, &in) != nil || in.Peer != "192.0.2.7:50123" || in.Workspace != root || in.Started.IsZero() {
			t.Errorf("sidecar: %s %v", data, err)
		}
		io.WriteString(stdout, "SSH-2.0-raw\r\n")
		return 0, nil
	}
	code, h, rest, stderr := runProxy(t, "--target", root)
	if code != 0 || !h.OK || h.ExecID != execID || rest != "SSH-2.0-raw\r\n" {
		t.Fatalf("exit %d handshake %#v rest %q stderr %q", code, h, rest, stderr)
	}
	if !strings.Contains(stderr, "starting container") {
		t.Errorf("progress not on stderr: %q", stderr)
	}
	dir := paths.RunExecDir(c.RunRW())
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Errorf("exec dir not cleaned: %v", entries)
	}

	// A container whose helper is too old is refused before the exec lock.
	sshProxyProtocol = func(container.Info) (int, error) { return 8, nil }
	sshProxyExec = func(container.Info, string, string, io.Reader, io.Writer, io.Writer) (int, error) {
		t.Error("exec ran for an old helper")
		return 0, nil
	}
	code, h, rest, _ = runProxy(t, "--target", root)
	if code != 92 || h.Code != sshbridge.CodeHelper || rest != "" {
		t.Fatalf("old helper: %d %#v %q", code, h, rest)
	}
}

// writeTestGrant writes the workspace grant file of root.
func writeTestGrant(t *testing.T, root, body string) {
	t.Helper()
	path := grants.FilePath(root, workspace.DefaultProfile)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

// The check runs the full grant validation a connection runs, so a host
// prerequisite (uv = true without a host uv) fails there, not only when
// the agent connects.
func TestSSHProxyCheckValidatesHostPrerequisites(t *testing.T) {
	sshProxyEnv(t)
	root := manageDir(t)
	t.Cleanup(grants.SetHostOSForTest("linux"))
	restoreUV := grants.SetHostUVForTest("")
	t.Cleanup(func() { restoreUV() })
	origFind, origLock := sshProxyFind, sshProxyLock
	t.Cleanup(func() { sshProxyFind, sshProxyLock = origFind, origLock })
	sshProxyLock = func(string) (func() error, error) { return func() error { return nil }, nil }
	sshProxyFind = func(string) (*container.Info, error) { return nil, nil }
	writeTestGrant(t, root, fmt.Sprintf("workspace = %q\nuv = true\n", root))
	code, h, _, _ := runProxy(t, "--check", "--target", root)
	if code != 95 || h.OK || h.Code != sshbridge.CodeConfig || !strings.Contains(h.Message, "requires uv on the host PATH") || !strings.Contains(h.Message, "grant check") {
		t.Fatalf("missing uv: %d %#v", code, h)
	}
	restoreUV()
	restoreUV = grants.SetHostUVForTest("/opt/uv/bin/uv")
	if code, h, _, _ := runProxy(t, "--check", "--target", root); code != 0 || !h.OK {
		t.Fatalf("host uv present: %d %#v", code, h)
	}
}

// sshd gives ssh-proxy a non-login PATH; host tools that only the login
// shell's PATH reaches (uv in ~/.local/bin) must still be found.
func TestSSHProxyAdoptsLoginPATH(t *testing.T) {
	sshProxyEnv(t)
	root := manageDir(t)
	t.Cleanup(grants.SetHostOSForTest("linux"))
	loginBin := t.TempDir()
	if err := os.WriteFile(filepath.Join(loginBin, "uv"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", "/usr/bin:/bin")
	origLogin, origFind, origLock := sshProxyLoginPATH, sshProxyFind, sshProxyLock
	t.Cleanup(func() { sshProxyLoginPATH, sshProxyFind, sshProxyLock = origLogin, origFind, origLock })
	sshProxyLock = func(string) (func() error, error) { return func() error { return nil }, nil }
	sshProxyFind = func(string) (*container.Info, error) { return nil, nil }
	writeTestGrant(t, root, fmt.Sprintf("workspace = %q\nuv = true\n", root))
	sshProxyLoginPATH = func() string { return "" }
	if code, h, _, _ := runProxy(t, "--check", "--target", root); code != 95 || !strings.Contains(h.Message, "requires uv on the host PATH") {
		t.Fatalf("non-login PATH only: %d %#v", code, h)
	}
	sshProxyLoginPATH = func() string { return loginBin + ":/usr/bin" }
	if code, h, _, _ := runProxy(t, "--check", "--target", root); code != 0 || !h.OK {
		t.Fatalf("login PATH: %d %#v", code, h)
	}
	if got, want := os.Getenv("PATH"), loginBin+":/usr/bin:/bin"; got != want {
		t.Fatalf("PATH = %q, want %q", got, want)
	}
	// The connecting path adopts it before waking the workspace too.
	t.Setenv("PATH", "/usr/bin:/bin")
	sshProxyLock = func(string) (func() error, error) { return nil, container.ErrMaintenance }
	if code, h, _, _ := runProxy(t, "--target", root); code != 92 || h.Code != sshbridge.CodeMaintenance {
		t.Fatalf("connect: %d %#v", code, h)
	}
	if got := os.Getenv("PATH"); !strings.HasPrefix(got, loginBin+":") {
		t.Fatalf("connect PATH = %q", got)
	}
}
