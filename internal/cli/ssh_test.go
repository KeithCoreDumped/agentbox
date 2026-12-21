package cli

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/KeithCoreDumped/agentbox/internal/container"
	"github.com/KeithCoreDumped/agentbox/internal/grants"
	"github.com/KeithCoreDumped/agentbox/internal/sshbridge"
	"github.com/KeithCoreDumped/agentbox/internal/workspace"
)

func TestSSHUsageAndArgs(t *testing.T) {
	for _, args := range [][]string{
		{"ssh"}, {"ssh", "bogus"}, {"ssh", "check"}, {"ssh", "check", "-x"}, {"ssh", "check", "a", "b", "c"},
		{"ssh", "sessions", "extra"}, {"ssh", "disconnect"}, {"ssh", "disconnect", "--id"}, {"ssh", "disconnect", "a", "b"},
		{"ssh", "disconnect", "--bogus"},
	} {
		var out, errb bytes.Buffer
		if code := Run(args, &out, &errb); code != 2 || !strings.Contains(errb.String(), "agentbox ssh check NAME") {
			t.Errorf("%q: exit %d, stderr %q", args, code, errb.String())
		}
	}
	var out, errb bytes.Buffer
	if code := Run([]string{"help"}, &out, &errb); code != 0 || !strings.Contains(out.String(), "agentbox ssh sessions") {
		t.Fatal("help lacks the ssh verbs")
	}
	for _, tc := range []struct {
		args []string
		want sshDisconnectArgs
	}{
		{[]string{"--all"}, sshDisconnectArgs{all: true}},
		{[]string{"--id", "abcd"}, sshDisconnectArgs{exact: true, key: "abcd"}},
		{[]string{"gpu"}, sshDisconnectArgs{key: "gpu"}},
	} {
		got, err := parseSSHDisconnect(tc.args)
		if err != nil || got != tc.want {
			t.Errorf("%q: %+v %v", tc.args, got, err)
		}
	}
	sel := sshDisconnectArgs{exact: true, key: "gpu"}
	if sel.outbound(container.BridgeSession{ID: "x1y2z3", Name: "gpu"}) {
		t.Error("--id matched a name")
	}
	sel = sshDisconnectArgs{key: "gpu"}
	if !sel.outbound(container.BridgeSession{ID: "x1y2z3", Name: "gpu"}) {
		t.Error("name did not match")
	}
	// "gpu" is shorter than the 4-character prefix minimum: only an
	// exact inbound ID matches.
	if sel.inbound(container.InboundSession{ExecID: "gpu0"}) || !sel.inbound(container.InboundSession{ExecID: "gpu"}) {
		t.Error("short key matched by prefix, or exact id did not match")
	}
	if (sshDisconnectArgs{key: "abc"}).inbound(container.InboundSession{ExecID: "abcdef"}) {
		t.Error("3-character prefix matched")
	}
	if !(sshDisconnectArgs{key: "abcd"}).inbound(container.InboundSession{ExecID: "abcdef"}) {
		t.Error("4-character prefix did not match")
	}
}

// sshStubs replaces the Docker- and reaper-facing hooks.
func sshStubs(t *testing.T, infos []container.Info, status map[string]container.ControlReply, inbound map[string][]container.InboundSession) *[]string {
	t.Helper()
	calls := &[]string{}
	oList, oStatus, oInbound, oLocal, oKill, oWait, oRunner := sshListContainers, sshStatus, sshInbound, sshDisconnectLocal, sshKillExec, sshWaitDetached, sshRunner
	t.Cleanup(func() {
		sshListContainers, sshStatus, sshInbound, sshDisconnectLocal, sshKillExec, sshWaitDetached, sshRunner = oList, oStatus, oInbound, oLocal, oKill, oWait, oRunner
	})
	sshListContainers = func() ([]container.Info, error) { return infos, nil }
	sshStatus = func(c container.Info) (container.ControlReply, error) {
		if r, ok := status[c.Name]; ok {
			return r, nil
		}
		return container.ControlReply{}, container.ErrReaperUnavailable
	}
	sshInbound = func(c container.Info) ([]container.InboundSession, error) { return inbound[c.Name], nil }
	sshDisconnectLocal = func(c container.Info, id string) (int, error) {
		*calls = append(*calls, "local "+c.Name+" "+id)
		return 1, nil
	}
	sshKillExec = func(id, execID string) error {
		*calls = append(*calls, "kill "+id+" "+execID)
		return nil
	}
	sshWaitDetached = func(c container.Info, execID string, _ time.Duration) ([]container.DetachedProcess, bool, error) {
		return []container.DetachedProcess{{PID: 77, Cmd: "sleep 1000"}}, true, nil
	}
	sshRunner = func(_ context.Context, argv []string, _ []byte) (sshbridge.Result, error) {
		*calls = append(*calls, "ssh "+strings.Join(argv[len(argv)-2:], " "))
		return sshbridge.Result{Stdout: []byte("in remote1: /r/ws (peer 10.0.0.1:2222)\n  detached processes left running:\n    9 nohup train\n")}, nil
	}
	return calls
}

func sessionFixture(t *testing.T) *[]string {
	started := time.Date(2026, 12, 16, 9, 0, 0, 0, time.UTC)
	infos := []container.Info{
		{ID: "id-a", Name: "a", State: "running", Labels: map[string]string{container.LabelWorkspace: "/src/a"}},
		{ID: "id-b", Name: "b", State: "running", Labels: map[string]string{container.LabelWorkspace: "/src/b"}},
		{ID: "id-c", Name: "c", State: "exited"},
	}
	status := map[string]container.ControlReply{
		"a": {OK: true, Tunnel: "up", Sessions: []container.BridgeSession{{
			ID: "0a1b2c3d4e5f", Name: "gpu", Host: "gpu-host", RemoteWorkspace: "a1b2c3", RemoteExecID: "remote1", RemoteAgentbox: "/opt/agentbox", Started: started,
		}}},
	}
	inbound := map[string][]container.InboundSession{
		"b": {{ExecID: "ffeeddccbbaa99887766", Container: "b", ID: "id-b", Inbound: sshbridge.Inbound{Peer: "10.0.0.9:4000", Workspace: "/src/b", Started: started.Add(time.Minute)}}},
	}
	return sshStubs(t, infos, status, inbound)
}

func TestSSHSessionsTable(t *testing.T) {
	sessionFixture(t)
	var out, errb bytes.Buffer
	if code := Run([]string{"ssh", "sessions"}, &out, &errb); code != 0 {
		t.Fatalf("exit %d: %s", code, errb.String())
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 3 || !strings.HasPrefix(lines[0], "DIRECTION") {
		t.Fatalf("table:\n%s", out.String())
	}
	for i, want := range [][]string{{"out", "0a1b2c3d4e5f", "gpu -> gpu-host:a1b2c3", "/src/a"}, {"in", "ffeeddccbbaa", "10.0.0.9:4000", "/src/b"}} {
		for _, w := range want {
			if !strings.Contains(lines[i+1], w) {
				t.Errorf("row %d %q lacks %q", i+1, lines[i+1], w)
			}
		}
	}
	sshStubs(t, nil, nil, nil)
	out.Reset()
	if code := Run([]string{"ssh", "sessions"}, &out, &errb); code != 0 || !strings.Contains(out.String(), "no ssh bridge sessions") {
		t.Fatalf("empty: %d %q", code, out.String())
	}
}

func TestSSHDisconnect(t *testing.T) {
	calls := sessionFixture(t)
	var out, errb bytes.Buffer
	if code := Run([]string{"ssh", "disconnect", "gpu"}, &out, &errb); code != 0 {
		t.Fatalf("exit %d: %s", code, errb.String())
	}
	want := []string{"ssh gpu-host '/opt/agentbox' 'ssh' 'disconnect' '--id' 'remote1'", "local a 0a1b2c3d4e5f"}
	if strings.Join(*calls, "|") != strings.Join(want, "|") {
		t.Fatalf("calls %q", *calls)
	}
	if !strings.Contains(out.String(), "9 nohup train") {
		t.Fatalf("remote report not relayed: %s", out.String())
	}

	calls = sessionFixture(t)
	out.Reset()
	if code := Run([]string{"ssh", "disconnect", "--id", "ffeeddcc"}, &out, &errb); code != 0 {
		t.Fatalf("exit %d: %s", code, errb.String())
	}
	if strings.Join(*calls, "|") != "kill id-b ffeeddccbbaa99887766" || !strings.Contains(out.String(), "77 sleep 1000") {
		t.Fatalf("calls %q out %s", *calls, out.String())
	}

	calls = sessionFixture(t)
	out.Reset()
	if code := Run([]string{"ssh", "disconnect", "--all"}, &out, &errb); code != 0 || len(*calls) != 3 {
		t.Fatalf("all: %d %q", code, *calls)
	}

	sessionFixture(t)
	errb.Reset()
	if code := Run([]string{"ssh", "disconnect", "nothing"}, &out, &errb); code != 1 || !strings.Contains(errb.String(), "no matching") {
		t.Fatalf("no match: %d %s", code, errb.String())
	}
}

// A bridge to this same host lists both halves; disconnecting the
// outbound session must not kill the inbound half a second time.
func TestSSHDisconnectSameHost(t *testing.T) {
	started := time.Now()
	infos := []container.Info{{ID: "id-a", Name: "a", State: "running"}, {ID: "id-b", Name: "b", State: "running"}}
	status := map[string]container.ControlReply{"a": {OK: true, Sessions: []container.BridgeSession{{ID: "111111111111", Name: "self", Host: "localhost", RemoteExecID: "remote1", RemoteAgentbox: "/ab", Started: started}}}}
	inbound := map[string][]container.InboundSession{"b": {{ExecID: "remote1", ID: "id-b", Inbound: sshbridge.Inbound{Started: started}}}}
	calls := sshStubs(t, infos, status, inbound)
	var out, errb bytes.Buffer
	if code := Run([]string{"ssh", "disconnect", "--all"}, &out, &errb); code != 0 {
		t.Fatalf("exit %d: %s", code, errb.String())
	}
	for _, c := range *calls {
		if strings.HasPrefix(c, "kill") {
			t.Fatalf("inbound half killed again: %q", *calls)
		}
	}
}

func sshCheckWorkspace(t *testing.T, body string) string {
	t.Helper()
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	root, err := workspace.Canonicalize(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := workspace.Manage(root, workspace.DefaultProfile); err != nil {
		t.Fatal(err)
	}
	path := grants.FilePath(root, workspace.DefaultProfile)
	os.MkdirAll(filepath.Dir(path), 0o700)
	if err := os.WriteFile(path, []byte("workspace = \""+root+"\"\n"+body), 0o600); err != nil {
		t.Fatal(err)
	}
	orig := findContainer
	t.Cleanup(func() { findContainer = orig })
	findContainer = func(string, string) (*container.Info, error) { return nil, nil }
	return root
}

func TestSSHCheck(t *testing.T) {
	root := sshCheckWorkspace(t, "[[ssh]]\nname = \"gpu\"\nhost = \"gpu-host\"\nworkspace = \"a1b2c3\"\n")
	var seen [][]string
	stub := func(reply func(argv []string) sshbridge.Result) {
		orig := sshRunner
		t.Cleanup(func() { sshRunner = orig })
		seen = nil
		sshRunner = func(_ context.Context, argv []string, _ []byte) (sshbridge.Result, error) {
			seen = append(seen, argv)
			return reply(argv), nil
		}
	}
	probe := sshbridge.Result{Stdout: []byte("__AGENTBOX_PATH_BEGIN__\npath=/home/u/.local/bin/agentbox\nvia=default\nversion=agentbox 1.2.3\n__AGENTBOX_PATH_END__\n")}

	stub(func(argv []string) sshbridge.Result {
		if argv[len(argv)-1] == "sh -s" {
			return probe
		}
		return sshbridge.Result{Stdout: []byte("agentbox-ssh-proxy 1 ok check\nworkspace=/r/ws\ncontainer=running\nhelper=9\nversion=1.2.3\n")}
	})
	var out, errb bytes.Buffer
	if code := Run([]string{"ssh", "check", "gpu", root}, &out, &errb); code != 0 {
		t.Fatalf("exit %d: %s%s", code, out.String(), errb.String())
	}
	for _, w := range []string{"host gpu-host, workspace a1b2c3", "/home/u/.local/bin/agentbox (found via default; agentbox 1.2.3)", "remote workspace: /r/ws (container running, helper protocol 9)", "ok:"} {
		if !strings.Contains(out.String(), w) {
			t.Errorf("output lacks %q:\n%s", w, out.String())
		}
	}
	if len(seen) != 2 || seen[1][len(seen[1])-1] != "'/home/u/.local/bin/agentbox' 'ssh-proxy' '--check' 'a1b2c3'" {
		t.Fatalf("argv %q", seen)
	}

	// Authentication failure: raw ssh error and a repair hint.
	stub(func([]string) sshbridge.Result {
		return sshbridge.Result{ExitCode: 255, Stderr: []byte("alice@gpu-host: Permission denied (publickey).\n")}
	})
	out.Reset()
	errb.Reset()
	if code := Run([]string{"ssh", "check", "gpu", root}, &out, &errb); code != 1 {
		t.Fatalf("exit %d", code)
	}
	for _, w := range []string{"ssh authentication or connection failed", "Permission denied (publickey)", "ssh gpu-host true"} {
		if !strings.Contains(errb.String(), w) {
			t.Errorf("stderr lacks %q:\n%s", w, errb.String())
		}
	}

	// Remote refusal.
	stub(func(argv []string) sshbridge.Result {
		if argv[len(argv)-1] == "sh -s" {
			return probe
		}
		return sshbridge.Result{ExitCode: 1, Stdout: []byte("agentbox-ssh-proxy 1 err unmanaged /r/ws is not a managed workspace\n")}
	})
	errb.Reset()
	if code := Run([]string{"ssh", "check", "gpu", root}, &out, &errb); code != 1 || !strings.Contains(errb.String(), "agentbox manage a1b2c3") {
		t.Fatalf("refusal: %d %s", code, errb.String())
	}

	// Unknown name lists the granted ones.
	errb.Reset()
	if code := Run([]string{"ssh", "check", "cpu", root}, &out, &errb); code != 1 || !strings.Contains(errb.String(), "granted: gpu") {
		t.Fatalf("unknown name: %d %s", code, errb.String())
	}
}

// A local container whose helper predates the bridge fails the check even
// when the remote side is fine, and the hint is upgrade, not a restart.
func TestSSHCheckLocalHelperTooOld(t *testing.T) {
	root := sshCheckWorkspace(t, "[[ssh]]\nname = \"gpu\"\nhost = \"gpu-host\"\nworkspace = \"a1b2c3\"\nagentbox = \"/opt/agentbox\"\n")
	origRunner, origProto, origStatus := sshRunner, sshAppliedProtocol, sshStatus
	t.Cleanup(func() { sshRunner, sshAppliedProtocol, sshStatus = origRunner, origProto, origStatus })
	sshRunner = func(context.Context, []string, []byte) (sshbridge.Result, error) {
		return sshbridge.Result{Stdout: []byte("agentbox-ssh-proxy 1 ok check\nworkspace=/r/ws\ncontainer=running\nhelper=9\n")}, nil
	}
	findContainer = func(string, string) (*container.Info, error) {
		return &container.Info{Name: "ws", State: "running", Labels: map[string]string{container.LabelRunLayout: container.RunLayoutSplit}}, nil
	}
	sshStatus = func(container.Info) (container.ControlReply, error) { return container.ControlReply{}, container.ErrReaperTooOld }
	for _, tc := range []struct {
		proto int
		code  int
		want  string
	}{
		{8, 1, "helper protocol 8 predates the ssh bridge; run `agentbox upgrade`"},
		{9, 1, "reaper predates the ssh bridge"},
	} {
		sshAppliedProtocol = func(container.Info) (int, error) { return tc.proto, nil }
		var out, errb bytes.Buffer
		code := Run([]string{"ssh", "check", "gpu", root}, &out, &errb)
		if code != tc.code || !strings.Contains(out.String(), tc.want) || strings.Contains(out.String(), "ok:") || !strings.Contains(errb.String(), "remote side is ready") {
			t.Errorf("proto %d: exit %d\n%s%s", tc.proto, code, out.String(), errb.String())
		}
	}
	sshStatus = func(container.Info) (container.ControlReply, error) {
		return container.ControlReply{OK: true, Tunnel: "up", BridgeReady: true, HelperProtocol: 9}, nil
	}
	var out, errb bytes.Buffer
	if code := Run([]string{"ssh", "check", "gpu", root}, &out, &errb); code != 0 || !strings.Contains(out.String(), "local tunnel: up") {
		t.Fatalf("ready: exit %d\n%s%s", code, out.String(), errb.String())
	}
}

func TestSSHProxyCheckMode(t *testing.T) {
	sshProxyEnv(t)
	root := manageDir(t)
	origFind, origLock := sshProxyFind, sshProxyLock
	t.Cleanup(func() { sshProxyFind, sshProxyLock = origFind, origLock })
	sshProxyLock = func(string) (func() error, error) { return func() error { return nil }, nil }
	sshProxyFind = func(string) (*container.Info, error) { return nil, nil }
	code, h, rest, _ := runProxy(t, "--check", root)
	if code != 0 || !h.OK || h.ExecID != SSHCheckID || !strings.Contains(rest, "container=missing") || !strings.Contains(rest, "workspace="+root) {
		t.Fatalf("check: %d %#v %q", code, h, rest)
	}
	sshProxyLock = func(string) (func() error, error) { return nil, container.ErrMaintenance }
	if code, h, _, _ = runProxy(t, "--check", root); code != 92 || h.Code != sshbridge.CodeMaintenance {
		t.Fatalf("maintenance: %d %#v", code, h)
	}
	if code, h, _, _ = runProxy(t, "--check", "/nonexistent/ws"); h.OK || h.Code != sshbridge.CodeNoWorkspace {
		t.Fatalf("missing ws: %d %#v", code, h)
	}
}

func TestDoctorSSHBridge(t *testing.T) {
	root := sshCheckWorkspace(t, "[[ssh]]\nname = \"gpu\"\nhost = \"gpu-host\"\nworkspace = \"a1b2c3\"\n")
	split := map[string]string{container.LabelWorkspace: root, container.LabelProfile: "default", container.LabelRunLayout: container.RunLayoutSplit, container.LabelNetwork: "proxy"}
	c := container.Info{Name: "ws", State: "running", Labels: split}
	orig := doctorSSHStatus
	t.Cleanup(func() { doctorSSHStatus = orig })
	for _, tc := range []struct {
		proto int
		reply container.ControlReply
		err   error
		want  []string
	}{
		{9, container.ControlReply{OK: true, Tunnel: "up"}, nil, []string{"bypasses network = \"proxy\"", "ssh bridge up"}},
		{9, container.ControlReply{OK: true, Tunnel: "down"}, nil, []string{"[info] ws: ssh bridge tunnel down; start a session or agentbox exec to recover"}},
		{9, container.ControlReply{}, container.ErrReaperUnavailable, []string{"tunnel down"}},
		{9, container.ControlReply{}, container.ErrReaperTooOld, []string{"reaper predates the ssh bridge"}},
		{8, container.ControlReply{}, nil, []string{"helper protocol 8 predates the ssh bridge; run agentbox upgrade"}},
	} {
		doctorSSHStatus = func(container.Info) (container.ControlReply, error) { return tc.reply, tc.err }
		var out bytes.Buffer
		d := &doctor{out: &out}
		d.sshBridge(c, tc.proto)
		for _, w := range tc.want {
			if !strings.Contains(out.String(), w) {
				t.Errorf("proto %d %v: output lacks %q:\n%s", tc.proto, tc.err, w, out.String())
			}
		}
	}
	// No [[ssh]]: nothing reported.
	sshCheckWorkspace(t, "")
	var out bytes.Buffer
	d := &doctor{out: &out}
	d.sshBridge(container.Info{Name: "ws", Labels: map[string]string{container.LabelWorkspace: root}}, 9)
	if out.Len() != 0 {
		t.Fatalf("output without [[ssh]]: %s", out.String())
	}
}

// An inbound session with a recorded ssh-proxy pid is ended by SIGTERM to
// that process; the in-container kill is only the fallback.
func TestSSHEndInboundPrefersProxyPID(t *testing.T) {
	calls := sshStubs(t, nil, nil, nil)
	oTerm := sshTermPID
	t.Cleanup(func() { sshTermPID = oTerm })
	var termed []int
	sshTermPID = func(pid int) error {
		termed = append(termed, pid)
		if pid == 4242 {
			return nil
		}
		return syscall.ESRCH
	}
	if err := sshEndInbound(container.InboundSession{ExecID: "e1", ID: "cid", Inbound: sshbridge.Inbound{PID: 4242}}); err != nil {
		t.Fatal(err)
	}
	if len(*calls) != 0 || len(termed) != 1 {
		t.Fatalf("calls %v termed %v", *calls, termed)
	}
	if err := sshEndInbound(container.InboundSession{ExecID: "e2", ID: "cid", Inbound: sshbridge.Inbound{PID: 999}}); err != nil {
		t.Fatal(err)
	}
	if len(*calls) != 1 || (*calls)[0] != "kill cid e2" {
		t.Fatalf("fallback calls %v", *calls)
	}
}
