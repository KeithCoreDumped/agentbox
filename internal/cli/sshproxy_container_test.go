package cli

import (
	"context"
	"errors"
	"io"
	"net"
	"strings"
	"testing"

	"github.com/KeithCoreDumped/agentbox/internal/sshbridge"
	"github.com/KeithCoreDumped/agentbox/internal/sshd"
	"github.com/KeithCoreDumped/agentbox/internal/workspace"
)

func TestParseProxyArgs(t *testing.T) {
	for _, c := range []struct {
		args []string
		want proxyArgs
		ok   bool
	}{
		{[]string{"--target", "pg-dev"}, proxyArgs{target: "pg-dev"}, true},
		{[]string{"--target", "pg", "--user", "postgres"}, proxyArgs{target: "pg", user: "postgres"}, true},
		{[]string{"--check", "--target", "~/src/p", "--user", "1000:1000"}, proxyArgs{check: true, target: "~/src/p", user: "1000:1000"}, true},
		{[]string{"--host", "--workspace", "/w", "--name", "gpu"}, proxyArgs{host: true, workspace: "/w", name: "gpu"}, true},
		{[]string{"--host", "--workspace", "/w", "--profile", "p", "--name", "gpu"}, proxyArgs{host: true, workspace: "/w", profile: "p", name: "gpu"}, true},
		{nil, proxyArgs{}, false},
		{[]string{"pg"}, proxyArgs{}, false},
		{[]string{"--target"}, proxyArgs{}, false},
		{[]string{"--target", "a b"}, proxyArgs{}, false},
		{[]string{"--target", "-x"}, proxyArgs{}, false},
		{[]string{"--target", "pg", "--target", "pg"}, proxyArgs{}, false},
		{[]string{"--target", "pg", "--user", "-u"}, proxyArgs{}, false},
		{[]string{"--target", "pg", "--name", "gpu"}, proxyArgs{}, false},
		{[]string{"--host", "--workspace", "rel", "--name", "gpu"}, proxyArgs{}, false},
		{[]string{"--host", "--check", "--workspace", "/w", "--name", "gpu"}, proxyArgs{}, false},
		{[]string{"--host", "--target", "pg", "--workspace", "/w", "--name", "gpu"}, proxyArgs{}, false},
		// The password is never an argument.
		{[]string{"--host", "--workspace", "/w", "--name", "gpu", "--password", "x"}, proxyArgs{}, false},
	} {
		got, ok := parseProxyArgs(c.args)
		if ok != c.ok || (ok && got != c.want) {
			t.Errorf("%q: %+v %v", c.args, got, ok)
		}
	}
}

func TestParseSSHTargetInspect(t *testing.T) {
	data := `[{"Id":"abc123","Name":"/pg-dev","State":{"Running":true},
	"Config":{"Labels":{"agentbox.workspace":"/w","agentbox.workspace-id":"ffff"}},
	"HostConfig":{"NetworkMode":"host","PidMode":"host","Privileged":true},
	"Mounts":[{"Type":"bind","Source":"/var/run/docker.sock","Destination":"/var/run/docker.sock"},{"Type":"bind","Source":"/etc","Destination":"/h"}]}]`
	got, err := parseSSHTargetInspect([]byte(data))
	if err != nil || got.ID != "abc123" || got.Name != "pg-dev" || !got.Running || got.Workspace != "/w" || got.WorkspaceID != "ffff" || got.NetworkMode != "host" || !got.Privileged || len(got.Mounts) != 2 {
		t.Fatalf("%+v %v", got, err)
	}
	w := strings.Join(targetWarnings(got), "|")
	for _, want := range []string{"--privileged", "host PID", "host network", "Docker socket", "host paths /etc"} {
		if !strings.Contains(w, want) {
			t.Errorf("warnings %q lack %q", w, want)
		}
	}
	if len(targetWarnings(sshTarget{ID: "x"})) != 0 {
		t.Fatal("warnings for a plain container")
	}
	for _, bad := range []string{"garbage", "[]", `[{"Id":""}]`} {
		if _, err := parseSSHTargetInspect([]byte(bad)); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

// inspectStub serves docker inspect from a table keyed by name and full
// ID; like docker, an ID prefix of any length matches.
func inspectStub(t *testing.T, targets ...sshTarget) {
	t.Helper()
	orig := sshProxyInspect
	t.Cleanup(func() { sshProxyInspect = orig })
	sshProxyInspect = func(arg string) (sshTarget, error) {
		for _, tg := range targets {
			if tg.Name == arg || strings.HasPrefix(tg.ID, arg) {
				return tg, nil
			}
		}
		return sshTarget{}, errNoSuchContainer
	}
}

func TestResolveProxyTarget(t *testing.T) {
	sshProxyEnv(t)
	root := manageDir(t)
	other := manageDir(t)
	id := workspace.ID(root, workspace.DefaultProfile)
	short := id[:12]
	plainID := "4f2a9c3b1d0e5a6b7c8d9e0f1a2b3c4d5e6f7a8b9c0d1e2f3a4b5c6d7e8f9a0b"
	inspectStub(t,
		sshTarget{ID: plainID, Name: "pg", Running: true},
		sshTarget{ID: strings.Repeat("e", 64), Name: "proj-" + short, Running: true, Workspace: root, WorkspaceID: id},
		sshTarget{ID: strings.Repeat("d", 64), Name: "foreign", Running: true, Workspace: other, WorkspaceID: strings.Repeat("0", 64)},
		// A container named like a workspace ID: the workspace wins.
		sshTarget{ID: strings.Repeat("c", 64), Name: short, Running: true},
	)
	for _, c := range []struct {
		arg  string
		ws   string // expected workspace root, or
		ctr  string // expected container name, or
		fail string // expected refusal text
	}{
		{arg: root, ws: root},
		{arg: short, ws: root},
		{arg: id, ws: root},
		{arg: "pg", ctr: "pg"},
		{arg: plainID[:12], ctr: "pg"},
		{arg: plainID, ctr: "pg"},
		{arg: plainID[:8], fail: "short container ID prefix"},
		{arg: "proj-" + short, ws: root},
		{arg: "foreign", fail: "another profile"},
		{arg: "/nonexistent/ws", fail: "no directory"},
		{arg: "proj-" + workspace.ShortID(other, workspace.DefaultProfile), fail: "set target = \"" + other + "\""},
		{arg: "x-0123456789ab", fail: "looks like an agentbox workspace container name"},
		{arg: "nope", fail: "no workspace or container nope"},
	} {
		got, ref := resolveProxyTarget(c.arg)
		switch {
		case c.fail != "":
			if ref == nil || !strings.Contains(ref.msg, c.fail) {
				t.Errorf("%s: %+v %v, want refusal %q", c.arg, got, ref, c.fail)
			}
		case ref != nil:
			t.Errorf("%s: refused: %s", c.arg, ref.msg)
		case c.ws != "" && (!got.ws || got.root != c.ws):
			t.Errorf("%s: %+v, want workspace %s", c.arg, got, c.ws)
		case c.ctr != "" && (got.ws || got.c.Name != c.ctr):
			t.Errorf("%s: %+v, want container %s", c.arg, got, c.ctr)
		}
	}
}

func TestSSHProxyContainer(t *testing.T) {
	sshProxyEnv(t)
	oServe := sshProxyServeContainer
	t.Cleanup(func() { sshProxyServeContainer = oServe })
	inspectStub(t,
		sshTarget{ID: "cid-pg-0123456789", Name: "pg", Running: true},
		sshTarget{ID: "cid-s-0123456789", Name: "stopped"},
	)
	var served sshTarget
	var servedUser, servedID string
	sshProxyServeContainer = func(tg sshTarget, user, execID string, _ io.Reader, stdout, _ io.Writer) (int, error) {
		served, servedUser, servedID = tg, user, execID
		list, err := sshbridge.RemoteInboundSessions()
		if err != nil || len(list) != 1 || list[0].Target != "pg" || list[0].Kind != "container" || list[0].ID != execID {
			t.Errorf("inbound record: %+v %v", list, err)
		}
		io.WriteString(stdout, "SSH-2.0-raw\r\n")
		return 0, nil
	}
	code, h, rest, stderr := runProxy(t, "--target", "pg", "--user", "postgres")
	if code != 0 || !h.OK || rest != "SSH-2.0-raw\r\n" || served.Name != "pg" || servedUser != "postgres" || h.ExecID != servedID {
		t.Fatalf("exit %d handshake %#v rest %q stderr %q", code, h, rest, stderr)
	}
	if list, _ := sshbridge.RemoteInboundSessions(); len(list) != 0 {
		t.Fatalf("record left: %+v", list)
	}
	for name, want := range map[string]sshbridge.Code{"stopped": sshbridge.CodeNotRunning, "nope": sshbridge.CodeNoWorkspace} {
		code, h, rest, _ := runProxy(t, "--target", name)
		if code != 1 || h.OK || h.Code != want || rest != "" {
			t.Fatalf("%s: %d %#v %q", name, code, h, rest)
		}
	}
	sshProxyInspect = func(string) (sshTarget, error) { return sshTarget{}, errors.New("daemon down") }
	if code, h, _, _ := runProxy(t, "--target", "pg"); code != 1 || !strings.Contains(h.Message, "daemon down") {
		t.Fatalf("inspect error: %d %#v", code, h)
	}
	if code, h, _, _ := runProxy(t, "--target"); code != 2 || h.Code != sshbridge.CodeInternal {
		t.Fatalf("usage: %d %#v", code, h)
	}
	// A user on a workspace target is a configuration error.
	root := manageDir(t)
	if code, h, _, _ := runProxy(t, "--target", root, "--user", "app"); code != 95 || h.Code != sshbridge.CodeConfig {
		t.Fatalf("workspace user: %d %#v", code, h)
	}
}

type fakeFwd struct{ dials []string }

func (f *fakeFwd) Dial(_ context.Context, host string, _ uint32) (net.Conn, error) {
	f.dials = append(f.dials, host)
	return nil, errors.New("relay")
}

func (f *fakeFwd) Listen(context.Context, string, uint32) (net.Listener, error) {
	return nil, errors.New("relay")
}

var _ sshd.Forwarder = (*fakeFwd)(nil)

func TestContainerForwarders(t *testing.T) {
	if f, _ := containerForwarder(sshTarget{ID: "x", NetworkMode: "host"}, "id", io.Discard); f != (hostForwarder{}) {
		t.Fatalf("host network: %T", f)
	}
	// Loopback dials try the published port first, then the relay.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	orig := relayPublishedAddr
	t.Cleanup(func() { relayPublishedAddr = orig })
	published := map[uint32]string{80: ln.Addr().String(), 81: "127.0.0.1:1"}
	relayPublishedAddr = func(_ context.Context, _ string, port uint32) (string, bool, error) {
		a, ok := published[port]
		return a, ok, nil
	}
	relay := &fakeFwd{}
	f := &publishedForwarder{container: "x", relay: relay}
	c, err := f.Dial(context.Background(), "127.0.0.1", 80)
	if err != nil {
		t.Fatal(err)
	}
	c.Close()
	for _, tc := range []struct {
		host string
		port uint32
	}{{"localhost", 81}, {"127.0.0.1", 82}, {"10.0.0.5", 80}} {
		relay.dials = nil
		if _, err := f.Dial(context.Background(), tc.host, tc.port); err == nil || len(relay.dials) != 1 {
			t.Errorf("%s:%d did not reach the relay: %v", tc.host, tc.port, relay.dials)
		}
	}
}

type fakeHost struct{ closed bool }

func (h *fakeHost) Executor() sshd.Executor   { return nil }
func (h *fakeHost) Forwarder() sshd.Forwarder { return nil }
func (h *fakeHost) Close() error              { h.closed = true; return nil }

// The host-shell child re-reads its entry from the grant: the password
// reaches hostexec without passing through argv.
func TestSSHProxyHost(t *testing.T) {
	sshProxyEnv(t)
	root := manageDir(t)
	writeTestGrant(t, root, "workspace = \""+root+"\"\n[[remote]]\nname = \"box\"\nhost = \"alice@gpu-host\"\npassword = \"pw-secret\"\n\n[[remote]]\nname = \"ctr\"\nhost = \"gpu-host\"\ntarget = \"db\"\n")
	oExec, oServe := sshProxyHostExec, sshProxyServeHost
	t.Cleanup(func() { sshProxyHostExec, sshProxyServeHost = oExec, oServe })
	fake := &fakeHost{}
	var gotDest sshbridge.Dest
	var gotAuth sshbridge.Auth
	sshProxyHostExec = func(_ context.Context, d sshbridge.Dest, a sshbridge.Auth, _ io.Writer) (hostSession, error) {
		gotDest, gotAuth = d, a
		return fake, nil
	}
	sshProxyServeHost = func(h hostSession, _ io.Reader, stdout, _ io.Writer) (int, error) {
		list, _ := sshbridge.RemoteInboundSessions()
		if len(list) != 1 || list[0].Kind != "host" || list[0].Target != "alice@gpu-host" {
			t.Errorf("inbound record: %+v", list)
		}
		io.WriteString(stdout, "SSH-2.0-raw\r\n")
		return 0, nil
	}
	code, h, rest, stderr := runProxy(t, "--host", "--workspace", root, "--name", "box")
	if code != 0 || !h.OK || rest != "SSH-2.0-raw\r\n" || gotDest.String() != "alice@gpu-host" || gotAuth.Password != "pw-secret" || !fake.closed {
		t.Fatalf("exit %d %#v %q %q dest %v", code, h, rest, stderr, gotDest)
	}
	if strings.Contains(stderr, "pw-secret") {
		t.Fatal("password logged")
	}
	for _, name := range []string{"ctr", "missing"} {
		if code, h, _, _ := runProxy(t, "--host", "--workspace", root, "--name", name); code == 0 || h.OK {
			t.Errorf("%s accepted: %d %#v", name, code, h)
		}
	}
	sshProxyHostExec = func(context.Context, sshbridge.Dest, sshbridge.Auth, io.Writer) (hostSession, error) {
		return nil, &sshbridge.Failure{Kind: sshbridge.KindHostKey, ExitCode: 255}
	}
	if code, h, _, _ := runProxy(t, "--host", "--workspace", root, "--name", "box"); code == 0 || h.OK {
		t.Fatalf("host key failure: %d %#v", code, h)
	}
}
