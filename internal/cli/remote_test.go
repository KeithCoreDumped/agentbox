package cli

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/KeithCoreDumped/agentbox/internal/container"
	"github.com/KeithCoreDumped/agentbox/internal/grants"
	"github.com/KeithCoreDumped/agentbox/internal/netrelay"
	"github.com/KeithCoreDumped/agentbox/internal/paths"
	"github.com/KeithCoreDumped/agentbox/internal/sshbridge"
	"github.com/KeithCoreDumped/agentbox/internal/workspace"
)

func TestRemoteUsageAndArgs(t *testing.T) {
	for _, args := range [][]string{
		{"remote"}, {"remote", "bogus"}, {"remote", "check"}, {"remote", "check", "-x"},
		{"remote", "check", "--all-workspaces", "--path", "/x"}, {"remote", "check", "--all", "gpu"},
		{"remote", "check", "--all-workspaces", "gpu"}, {"remote", "check", "--path"},
		{"remote", "sessions", "extra"}, {"remote", "disconnect"}, {"remote", "disconnect", "--id"}, {"remote", "disconnect", "a", "b"},
		{"remote", "disconnect", "--bogus"},
	} {
		var out, errb bytes.Buffer
		if code := Run(args, &out, &errb); code != 2 || !strings.Contains(errb.String(), "agentbox remote check") {
			t.Errorf("%q: exit %d, stderr %q", args, code, errb.String())
		}
	}
	var out, errb bytes.Buffer
	if code := Run(append([]string{"ssh"}, "check", "gpu"), &out, &errb); code != 2 || !strings.Contains(errb.String(), "renamed to `agentbox remote`") {
		t.Fatalf("old name: %d %q", code, errb.String())
	}
	if code := Run([]string{"help"}, &out, &errb); code != 0 || !strings.Contains(out.String(), "agentbox remote sessions") {
		t.Fatal("help lacks the remote verbs")
	}
	for _, tc := range []struct {
		args []string
		want checkArgs
	}{
		{[]string{"gpu", "cpu"}, checkArgs{names: []string{"gpu", "cpu"}}},
		{[]string{"--all", "--path", "/w", "-v"}, checkArgs{all: true, path: "/w", v: true}},
		{[]string{"--all-workspaces"}, checkArgs{allWS: true}},
		{[]string{"--path", "/w", "gpu"}, checkArgs{names: []string{"gpu"}, path: "/w"}},
	} {
		got, err := parseRemoteCheck(tc.args)
		if err != nil || strings.Join(got.names, ",") != strings.Join(tc.want.names, ",") || got.all != tc.want.all || got.allWS != tc.want.allWS || got.path != tc.want.path || got.v != tc.want.v {
			t.Errorf("%q: %+v %v", tc.args, got, err)
		}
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
	oOther, oTerm, oEnsure, oMaster := sshRemoteInbound, sshTermPID, remoteEnsureMaster, remoteMasterStatus
	t.Cleanup(func() {
		sshListContainers, sshStatus, sshInbound, sshDisconnectLocal, sshKillExec, sshWaitDetached, sshRunner = oList, oStatus, oInbound, oLocal, oKill, oWait, oRunner
		sshRemoteInbound, sshTermPID, remoteEnsureMaster, remoteMasterStatus = oOther, oTerm, oEnsure, oMaster
	})
	remoteMasterStatus = func(context.Context, sshbridge.Dest, sshbridge.Auth) (string, bool, error) {
		return "/sock/m", true, nil
	}
	sshRemoteInbound = func() ([]sshbridge.RemoteInbound, error) { return nil, nil }
	sshTermPID = func(pid int) error {
		*calls = append(*calls, fmt.Sprintf("term %d", pid))
		return nil
	}
	remoteEnsureMaster = func(context.Context, sshbridge.Dest, sshbridge.Auth) (string, error) { return "/sock/m", nil }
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
	root := sshCheckWorkspace(t, "[[remote]]\nname = \"gpu\"\nhost = \"gpu-host\"\ntarget = \"a1b2c3\"\n")
	started := time.Date(2026, 12, 16, 9, 0, 0, 0, time.UTC)
	infos := []container.Info{
		{ID: "id-a", Name: "a", State: "running", Labels: map[string]string{container.LabelWorkspace: root, container.LabelProfile: "default"}},
		{ID: "id-b", Name: "b", State: "running", Labels: map[string]string{container.LabelWorkspace: "/src/b"}},
		{ID: "id-c", Name: "c", State: "exited"},
	}
	status := map[string]container.ControlReply{
		"a": {OK: true, Tunnel: "up", Sessions: []container.BridgeSession{{
			ID: "0a1b2c3d4e5f", Name: "gpu", Route: grants.RouteSSH, Host: "gpu-host", Target: "a1b2c3", RemoteExecID: "remote1", RemoteAgentbox: "/opt/agentbox", Started: started,
		}}},
	}
	inbound := map[string][]container.InboundSession{
		"b": {{ExecID: "ffeeddccbbaa99887766", Container: "b", ID: "id-b", Inbound: sshbridge.Inbound{Peer: "10.0.0.9:4000", Workspace: "/src/b", Started: started.Add(time.Minute)}}},
	}
	calls := sshStubs(t, infos, status, inbound)
	sshRemoteInbound = func() ([]sshbridge.RemoteInbound, error) {
		return []sshbridge.RemoteInbound{{ID: "c0ffee001122", PID: 4321, Kind: "container", Target: "abx-test-db", Peer: "10.0.0.7:5000", Started: started.Add(2 * time.Minute)}}, nil
	}
	return calls
}

func TestSSHSessionsTable(t *testing.T) {
	sessionFixture(t)
	var out, errb bytes.Buffer
	if code := Run([]string{"remote", "sessions"}, &out, &errb); code != 0 {
		t.Fatalf("exit %d: %s", code, errb.String())
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 7 || !strings.HasPrefix(lines[0], "DIRECTION") || !strings.Contains(lines[5], "SSH MASTER") || strings.Join(strings.Fields(lines[6]), " ") != "gpu-host default up" {
		t.Fatalf("table:\n%s", out.String())
	}
	for i, want := range [][]string{{"out", "0a1b2c3d4e5f", "gpu-host:a1b2c3"}, {"in", "ffeeddccbbaa", "10.0.0.9:4000", "/src/b"}, {"in", "c0ffee001122", "container abx-test-db"}} {
		for _, w := range want {
			if !strings.Contains(lines[i+1], w) {
				t.Errorf("row %d %q lacks %q", i+1, lines[i+1], w)
			}
		}
	}
	sshStubs(t, nil, nil, nil)
	out.Reset()
	if code := Run([]string{"remote", "sessions"}, &out, &errb); code != 0 || !strings.Contains(out.String(), "no remote sessions") {
		t.Fatalf("empty: %d %q", code, out.String())
	}
}

func TestSSHDisconnect(t *testing.T) {
	calls := sessionFixture(t)
	var out, errb bytes.Buffer
	if code := Run([]string{"remote", "disconnect", "gpu"}, &out, &errb); code != 0 {
		t.Fatalf("exit %d: %s", code, errb.String())
	}
	want := []string{"ssh gpu-host '/opt/agentbox' 'remote' 'disconnect' '--id' 'remote1'", "local a 0a1b2c3d4e5f"}
	if strings.Join(*calls, "|") != strings.Join(want, "|") {
		t.Fatalf("calls %q", *calls)
	}
	if !strings.Contains(out.String(), "9 nohup train") {
		t.Fatalf("remote report not relayed: %s", out.String())
	}

	calls = sessionFixture(t)
	out.Reset()
	if code := Run([]string{"remote", "disconnect", "--id", "ffeeddcc"}, &out, &errb); code != 0 {
		t.Fatalf("exit %d: %s", code, errb.String())
	}
	if strings.Join(*calls, "|") != "kill id-b ffeeddccbbaa99887766" || !strings.Contains(out.String(), "77 sleep 1000") {
		t.Fatalf("calls %q out %s", *calls, out.String())
	}

	calls = sessionFixture(t)
	out.Reset()
	if code := Run([]string{"remote", "disconnect", "--all"}, &out, &errb); code != 0 || len(*calls) != 4 {
		t.Fatalf("all: %d %q", code, *calls)
	}

	// Inbound container sessions recorded on this host end by SIGTERM
	// to their ssh-proxy.
	calls = sessionFixture(t)
	out.Reset()
	if code := Run([]string{"remote", "disconnect", "c0ffee00"}, &out, &errb); code != 0 || strings.Join(*calls, "|") != "term 4321" {
		t.Fatalf("container inbound: %d %q", code, *calls)
	}

	sessionFixture(t)
	errb.Reset()
	if code := Run([]string{"remote", "disconnect", "nothing"}, &out, &errb); code != 1 || !strings.Contains(errb.String(), "no matching") {
		t.Fatalf("no match: %d %s", code, errb.String())
	}
}

// A bridge to this same host lists both halves; disconnecting the
// outbound session must not kill the inbound half a second time.
func TestSSHDisconnectSameHost(t *testing.T) {
	root := sshCheckWorkspace(t, "[[remote]]\nname = \"self\"\nhost = \"localhost\"\ntarget = \"x1\"\n")
	started := time.Now()
	infos := []container.Info{{ID: "id-a", Name: "a", State: "running", Labels: map[string]string{container.LabelWorkspace: root, container.LabelProfile: "default"}}, {ID: "id-b", Name: "b", State: "running"}}
	status := map[string]container.ControlReply{"a": {OK: true, Sessions: []container.BridgeSession{{ID: "111111111111", Name: "self", Route: grants.RouteSSH, Host: "localhost", Target: "x1", RemoteExecID: "remote1", RemoteAgentbox: "/ab", Started: started}}}}
	inbound := map[string][]container.InboundSession{"b": {{ExecID: "remote1", ID: "id-b", Inbound: sshbridge.Inbound{Started: started}}}}
	calls := sshStubs(t, infos, status, inbound)
	var out, errb bytes.Buffer
	if code := Run([]string{"remote", "disconnect", "--all"}, &out, &errb); code != 0 {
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

// checkStubs replaces the hooks `remote check` uses to reach ssh; it
// returns the argv of every run and the master establishments.
func checkStubs(t *testing.T, reply func(argv []string) sshbridge.Result) (*[][]string, *[]string) {
	t.Helper()
	oRunner, oEnsure, oRenew, oID, oVer, oSelf := sshRunner, remoteEnsureMaster, remoteRenewMaster, remoteCheckID, remoteSSHVersion, remoteSelf
	t.Cleanup(func() {
		sshRunner, remoteEnsureMaster, remoteRenewMaster, remoteCheckID, remoteSSHVersion, remoteSelf = oRunner, oEnsure, oRenew, oID, oVer, oSelf
	})
	var mu sync.Mutex
	seen := &[][]string{}
	masters := &[]string{}
	sshRunner = func(_ context.Context, argv []string, _ []byte) (sshbridge.Result, error) {
		mu.Lock()
		*seen = append(*seen, argv)
		mu.Unlock()
		return reply(argv), nil
	}
	remoteEnsureMaster = func(_ context.Context, d sshbridge.Dest, a sshbridge.Auth) (string, error) {
		mu.Lock()
		defer mu.Unlock()
		*masters = append(*masters, d.String()+"/"+a.Method())
		return "/sock/" + d.Host, nil
	}
	remoteRenewMaster = func(_ context.Context, d sshbridge.Dest, _ sshbridge.Auth, _ time.Time) (string, error) {
		return "/sock/renewed-" + d.Host, nil
	}
	remoteCheckID = func(context.Context, string) error { return nil }
	remoteSSHVersion = func(context.Context) (int, int, error) { return 9, 6, nil }
	remoteSelf = func() (string, error) { return "/self/agentbox", nil }
	return seen, masters
}

const probeOK = "__AGENTBOX_PATH_BEGIN__\npath=/home/u/.local/bin/agentbox\nvia=default\nversion=agentbox 1.2.3\n__AGENTBOX_PATH_END__\n"

func checkReply(check string) func([]string) sshbridge.Result {
	return func(argv []string) sshbridge.Result {
		if argv[len(argv)-1] == "sh -s" {
			return sshbridge.Result{Stdout: []byte(probeOK)}
		}
		return sshbridge.Result{Stdout: []byte(check)}
	}
}

func TestRemoteCheck(t *testing.T) {
	root := sshCheckWorkspace(t, "[[remote]]\nname = \"gpu\"\nhost = \"gpu-host\"\ntarget = \"a1b2c3\"\n")
	seen, _ := checkStubs(t, checkReply("agentbox-ssh-proxy 1 ok check\nkind=workspace\nworkspace=/r/ws\nstate=running\nhelper=9\nshell=yes\nsftp=built-in\nforward=exec\nversion="+version+"\n"))
	var out, errb bytes.Buffer
	if code := Run([]string{"remote", "check", "-v", "--path", root, "gpu"}, &out, &errb); code != 0 {
		t.Fatalf("exit %d: %s%s", code, out.String(), errb.String())
	}
	for _, w := range []string{"WORKSPACE", "gpu-host:a1b2c3", " ok ", "shell, sftp: built-in, forward: exec", "/home/u/.local/bin/agentbox (found via default; agentbox 1.2.3)", "workspace /r/ws (container running, helper protocol 9)", "authentication: default"} {
		if !strings.Contains(out.String(), w) {
			t.Errorf("output lacks %q:\n%s", w, out.String())
		}
	}
	if len(*seen) != 2 || (*seen)[1][len((*seen)[1])-1] != "'/home/u/.local/bin/agentbox' 'ssh-proxy' '--check' '--target' 'a1b2c3'" || !strings.Contains(strings.Join((*seen)[1], " "), "-S /sock/gpu-host") {
		t.Fatalf("argv %q", *seen)
	}

	// Authentication failure: raw ssh error and a repair hint.
	checkStubs(t, func([]string) sshbridge.Result { return sshbridge.Result{} })
	remoteEnsureMaster = func(context.Context, sshbridge.Dest, sshbridge.Auth) (string, error) {
		return "", sshbridge.SSHFailure(255, "alice@gpu-host: Permission denied (publickey).\n")
	}
	out.Reset()
	if code := Run([]string{"remote", "check", "--path", root, "gpu"}, &out, &errb); code != 1 {
		t.Fatalf("exit %d", code)
	}
	for _, w := range []string{"FAIL", "Permission denied (publickey)", "ssh gpu-host true"} {
		if !strings.Contains(out.String(), w) {
			t.Errorf("output lacks %q:\n%s", w, out.String())
		}
	}

	// Remote refusal.
	checkStubs(t, checkReply("agentbox-ssh-proxy 1 err unmanaged /r/ws is not a managed workspace\n"))
	out.Reset()
	if code := Run([]string{"remote", "check", "--path", root, "--all"}, &out, &errb); code != 1 || !strings.Contains(out.String(), "agentbox manage a1b2c3") {
		t.Fatalf("refusal: %d %s", code, out.String())
	}

	// Unknown name.
	out.Reset()
	if code := Run([]string{"remote", "check", "--path", root, "cpu"}, &out, &errb); code != 1 || !strings.Contains(out.String(), "no [[remote]] entry cpu") {
		t.Fatalf("unknown name: %d %s", code, out.String())
	}

	// A lost master (255 on use) is renewed once.
	var n int
	checkStubs(t, func(argv []string) sshbridge.Result {
		if argv[len(argv)-1] == "sh -s" {
			n++
			if n == 1 {
				return sshbridge.Result{ExitCode: 255, Stderr: []byte("Control socket connect: Connection refused")}
			}
			return sshbridge.Result{Stdout: []byte(probeOK)}
		}
		return sshbridge.Result{Stdout: []byte("agentbox-ssh-proxy 1 ok check\nkind=workspace\nversion=" + version + "\n")}
	})
	out.Reset()
	if code := Run([]string{"remote", "check", "--path", root, "gpu"}, &out, &errb); code != 0 || n != 2 {
		t.Fatalf("renew: %d probes %d\n%s", code, n, out.String())
	}
}

// Entries for one (host, authentication) share one master; warnings do
// not fail the check; container targets and the host shell report their
// capabilities and warnings.
func TestRemoteCheckDedupAndWarnings(t *testing.T) {
	root := sshCheckWorkspace(t, `[[remote]]
name = "a"
host = "alice@gpu-host"
target = "/srv/a"

[[remote]]
name = "b"
host = "alice@gpu-host"
target = "db1"

[[remote]]
name = "shell"
host = "alice@gpu-host"

[[remote]]
name = "other"
host = "gpu-host"
target = "db1"

[[remote]]
name = "local"
host = "localhost"
target = "abx-test-1"
`)
	containerCheck := "agentbox-ssh-proxy 1 ok check\nkind=container\ncontainer=db1\nstate=running\nshell=yes\nsftp=/usr/lib/sftp-server\nforward=relay (exec)\nwarning=privileged container\nversion=" + version + "\n"
	seen, masters := checkStubs(t, func(argv []string) sshbridge.Result {
		last := argv[len(argv)-1]
		switch {
		case last == "sh -s":
			return sshbridge.Result{Stdout: []byte(probeOK)}
		case last == "true":
			return sshbridge.Result{}
		case strings.Contains(last, "'/srv/a'"):
			return sshbridge.Result{Stdout: []byte("agentbox-ssh-proxy 1 ok check\nkind=workspace\nversion=" + version + "\n")}
		}
		return sshbridge.Result{Stdout: []byte(containerCheck)}
	})
	var out, errb bytes.Buffer
	if code := Run([]string{"remote", "check", "--path", root, "--all"}, &out, &errb); code != 0 {
		t.Fatalf("exit %d: %s%s", code, out.String(), errb.String())
	}
	sort.Strings(*masters)
	// alice@gpu-host for a, b and shell; gpu-host for other; localhost
	// for local.
	if strings.Join(*masters, ",") != "alice@gpu-host/default,gpu-host/default,localhost/default" {
		t.Fatalf("masters %q", *masters)
	}
	_ = seen
	for _, w := range []string{"privileged container", "sftp: /usr/lib/sftp-server, forward: relay (exec)", "alice@gpu-host (host shell)", "host shell: full access", "warn"} {
		if !strings.Contains(out.String(), w) {
			t.Errorf("output lacks %q:\n%s", w, out.String())
		}
	}

	// A password needs OpenSSH 8.4.
	root = sshCheckWorkspace(t, "[[remote]]\nname = \"p\"\nhost = \"gpu-host\"\ntarget = \"db1\"\npassword = \"s3cret-pw\"\n")
	_, masters = checkStubs(t, checkReply(containerCheck))
	remoteSSHVersion = func(context.Context) (int, int, error) { return 8, 2, nil }
	out.Reset()
	errb.Reset()
	if code := Run([]string{"remote", "check", "-v", "--path", root, "p"}, &out, &errb); code != 1 || !strings.Contains(out.String(), "OpenSSH 8.4") || len(*masters) != 0 {
		t.Fatalf("old ssh: %d %q\n%s", code, *masters, out.String())
	}
	if strings.Contains(out.String()+errb.String(), "s3cret-pw") {
		t.Fatal("password printed")
	}
}

// The local route runs this agentbox's ssh-proxy --check without ssh.
func TestRemoteCheckLocalRoute(t *testing.T) {
	root := sshCheckWorkspace(t, "[[remote]]\nname = \"db\"\ntarget = \"abx-test-db\"\nuser = \"app\"\n")
	seen, masters := checkStubs(t, checkReply("agentbox-ssh-proxy 1 err not-running container abx-test-db is not running\n"))
	var out, errb bytes.Buffer
	if code := Run([]string{"remote", "check", "--path", root, "db"}, &out, &errb); code != 1 {
		t.Fatalf("exit %d\n%s", code, out.String())
	}
	if len(*masters) != 0 || len(*seen) != 1 || strings.Join((*seen)[0], " ") != "/self/agentbox ssh-proxy --check --target abx-test-db --user app" {
		t.Fatalf("argv %q masters %q", *seen, *masters)
	}
	for _, w := range []string{"local:abx-test-db", "not running", "start the container on this host"} {
		if !strings.Contains(out.String(), w) {
			t.Errorf("output lacks %q:\n%s", w, out.String())
		}
	}
}

// A local container whose helper predates the bridge fails the check even
// when the remote side is fine, and the hint is upgrade, not a restart.
func TestSSHCheckLocalHelperTooOld(t *testing.T) {
	root := sshCheckWorkspace(t, "[[remote]]\nname = \"gpu\"\nhost = \"gpu-host\"\ntarget = \"a1b2c3\"\nagentbox = \"/opt/agentbox\"\n")
	checkStubs(t, checkReply("agentbox-ssh-proxy 1 ok check\nkind=workspace\nworkspace=/r/ws\nstate=running\nhelper=9\nversion="+version+"\n"))
	origProto, origStatus := sshAppliedProtocol, sshStatus
	t.Cleanup(func() { sshAppliedProtocol, sshStatus = origProto, origStatus })
	findContainer = func(string, string) (*container.Info, error) {
		return &container.Info{Name: "ws", State: "running", Labels: map[string]string{container.LabelRunLayout: container.RunLayoutSplit}}, nil
	}
	sshStatus = func(container.Info) (container.ControlReply, error) {
		return container.ControlReply{}, container.ErrReaperTooOld
	}
	for _, tc := range []struct {
		proto int
		want  string
	}{
		{8, "helper protocol 8 predates the ssh bridge; run agentbox upgrade"},
		{9, "reaper predates the ssh bridge"},
	} {
		sshAppliedProtocol = func(container.Info) (int, error) { return tc.proto, nil }
		var out, errb bytes.Buffer
		code := Run([]string{"remote", "check", "--path", root, "gpu"}, &out, &errb)
		if code != 1 || !strings.Contains(out.String(), tc.want) || !strings.Contains(out.String(), "FAIL") {
			t.Errorf("proto %d: exit %d\n%s%s", tc.proto, code, out.String(), errb.String())
		}
	}
	sshStatus = func(container.Info) (container.ControlReply, error) {
		return container.ControlReply{OK: true, Tunnel: "up", BridgeReady: true, HelperProtocol: 9}, nil
	}
	var out, errb bytes.Buffer
	if code := Run([]string{"remote", "check", "-v", "--path", root, "gpu"}, &out, &errb); code != 0 || !strings.Contains(out.String(), "local tunnel: up") {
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
	code, h, rest, _ := runProxy(t, "--check", "--target", root)
	if code != 0 || !h.OK || h.ExecID != SSHCheckID || !strings.Contains(rest, "state=missing") || !strings.Contains(rest, "workspace="+root) {
		t.Fatalf("check: %d %#v %q", code, h, rest)
	}
	sshProxyLock = func(string) (func() error, error) { return nil, container.ErrMaintenance }
	if code, h, _, _ = runProxy(t, "--check", "--target", root); code != 92 || h.Code != sshbridge.CodeMaintenance {
		t.Fatalf("maintenance: %d %#v", code, h)
	}
	if code, h, _, _ = runProxy(t, "--check", "--target", "/nonexistent/ws"); h.OK || h.Code != sshbridge.CodeNoWorkspace {
		t.Fatalf("missing ws: %d %#v", code, h)
	}
}

func TestDoctorSSHBridge(t *testing.T) {
	root := sshCheckWorkspace(t, "[[remote]]\nname = \"gpu\"\nhost = \"gpu-host\"\ntarget = \"a1b2c3\"\n")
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
	// No [[remote]]: nothing reported.
	sshCheckWorkspace(t, "")
	var out bytes.Buffer
	d := &doctor{out: &out}
	d.sshBridge(container.Info{Name: "ws", Labels: map[string]string{container.LabelWorkspace: root}}, 9)
	if out.Len() != 0 {
		t.Fatalf("output without [[remote]]: %s", out.String())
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

// A workspace whose root or mount covers the grant directory is warned
// about when some grant holds an ssh password.
func TestDoctorGrantDirExposure(t *testing.T) {
	root := sshCheckWorkspace(t, "[[remote]]\nname = \"gpu\"\nhost = \"gpu-host\"\npassword = \"pw\"\n")
	entries, err := workspace.Entries()
	if err != nil {
		t.Fatal(err)
	}
	cfgDir := filepath.Dir(paths.WorkspacesConfigDir())
	var out bytes.Buffer
	d := &doctor{out: &out}
	d.grantDirExposure(root, grants.Grant{Mounts: []grants.Mount{{Path: cfgDir}}}, entries)
	if !strings.Contains(out.String(), "contains ssh password") || strings.Contains(out.String(), "\"pw\"") {
		t.Fatalf("output: %s", out.String())
	}
	out.Reset()
	d.grantDirExposure(root, grants.Grant{}, entries)
	if out.Len() != 0 {
		t.Fatalf("unexposed: %s", out.String())
	}
}

func TestDoctorRelayHelpers(t *testing.T) {
	orig := doctorSweepRelays
	t.Cleanup(func() { doctorSweepRelays = orig })
	var gotDryRun bool
	doctorSweepRelays = func(_ context.Context, dryRun bool) ([]netrelay.Helper, error) {
		gotDryRun = dryRun
		return []netrelay.Helper{{Name: "agentbox-relay-1"}}, nil
	}
	var out bytes.Buffer
	d := &doctor{out: &out}
	d.relayHelpers()
	if !gotDryRun {
		t.Fatal("doctor must not remove relay helpers")
	}
	if !strings.Contains(out.String(), "1 orphaned relay helper container(s): agentbox-relay-1") {
		t.Fatalf("output: %s", out.String())
	}
}
