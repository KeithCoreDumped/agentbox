package container

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/KeithCoreDumped/agentbox/internal/grants"
	"github.com/KeithCoreDumped/agentbox/internal/paths"
	"github.com/KeithCoreDumped/agentbox/internal/rundir"
	"github.com/KeithCoreDumped/agentbox/internal/sshbridge"
	"github.com/KeithCoreDumped/agentbox/internal/tunnel"
)

// TestFakeSSHProcess is the bridge process stand-in run by bridgeCommand in
// these tests; FAKE_SSH_MODE picks its behaviour.
func TestFakeSSHProcess(t *testing.T) {
	if os.Getenv("AGENTBOX_FAKE_SSH") != "1" {
		return
	}
	switch os.Getenv("FAKE_SSH_MODE") {
	case "ok":
		os.Stdout.WriteString("agentbox-ssh-proxy 1 ok remote42\nearly")
		io.Copy(os.Stdout, os.Stdin)
		os.Exit(0)
	case "err":
		os.Stdout.WriteString("agentbox-ssh-proxy 1 err maintenance agentbox upgrade is running\n")
		os.Exit(92)
	case "255":
		os.Stderr.WriteString("Permission denied (publickey).\n")
		os.Exit(255)
	case "127":
		os.Stderr.WriteString("sh: 1: /old/agentbox: not found\n")
		os.Exit(127)
	case "hang":
		time.Sleep(time.Minute)
	}
	os.Exit(3)
}

type fakeSSH struct {
	mu    sync.Mutex
	modes []string
	argvs [][]string
}

func (f *fakeSSH) calls() [][]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([][]string(nil), f.argvs...)
}

// installFakeSSH routes bridgeCommand to TestFakeSSHProcess; call i uses
// modes[i] (the last mode repeats).
func installFakeSSH(t *testing.T, modes ...string) *fakeSSH {
	t.Helper()
	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeSSH{modes: modes}
	old := bridgeCommand
	bridgeCommand = func(argv []string) *exec.Cmd {
		f.mu.Lock()
		mode := f.modes[min(len(f.argvs), len(f.modes)-1)]
		f.argvs = append(f.argvs, argv)
		f.mu.Unlock()
		cmd := exec.Command(bin, "-test.run=^TestFakeSSHProcess$")
		cmd.Env = append(os.Environ(), "AGENTBOX_FAKE_SSH=1", "FAKE_SSH_MODE="+mode)
		return cmd
	}
	t.Cleanup(func() { bridgeCommand = old })
	return f
}

func probeOutput(path string) []byte {
	return []byte("motd\n__AGENTBOX_PATH_BEGIN__\npath=" + path + "\nvia=path\nversion=agentbox test\n__AGENTBOX_PATH_END__\n")
}

// stubDiscovery makes discovery find path and counts the probes.
func stubDiscovery(t *testing.T, path string) *int {
	t.Helper()
	n := new(int)
	old := sshDiscoverRunner
	sshDiscoverRunner = func(ctx context.Context, argv []string, stdin []byte) (sshbridge.Result, error) {
		*n++
		return sshbridge.Result{Stdout: probeOutput(path)}, nil
	}
	t.Cleanup(func() { sshDiscoverRunner = old })
	return n
}

func setHelperProtocol(t *testing.T, p int) {
	t.Helper()
	old := bridgeHelperProtocol
	bridgeHelperProtocol = func(Info) (int, error) { return p, nil }
	t.Cleanup(func() { bridgeHelperProtocol = old })
}

// writeSSHGrant writes the grant for (root, default) with body.
func writeSSHGrant(t *testing.T, root, body string) string {
	t.Helper()
	path := grants.FilePath(root, "default")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("workspace = \""+root+"\"\n"+body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

const gpuGrant = "[[remote]]\nname = \"gpu\"\nhost = \"gpu-host\"\ntarget = \"a1b2c3\"\n"

// fakeMasters stubs the ssh master: EnsureMaster returns /sock/<n> or
// ensureErr, RenewMaster counts renewals.
type fakeMasters struct {
	mu                sync.Mutex
	ensured, renewed  int
	ensureErr, renErr error
}

func installFakeMasters(t *testing.T) *fakeMasters {
	t.Helper()
	m := &fakeMasters{}
	oldE, oldR := bridgeEnsureMaster, bridgeRenewMaster
	bridgeEnsureMaster = func(ctx context.Context, d sshbridge.Dest, a sshbridge.Auth) (string, error) {
		m.mu.Lock()
		defer m.mu.Unlock()
		m.ensured++
		if m.ensureErr != nil {
			return "", m.ensureErr
		}
		return "/sock/master", nil
	}
	bridgeRenewMaster = func(ctx context.Context, d sshbridge.Dest, a sshbridge.Auth, since time.Time) (string, error) {
		m.mu.Lock()
		defer m.mu.Unlock()
		m.renewed++
		if m.renErr != nil {
			return "", m.renErr
		}
		return "/sock/renewed", nil
	}
	t.Cleanup(func() { bridgeEnsureMaster, bridgeRenewMaster = oldE, oldR })
	return m
}

// bridgeFixture isolates config and state and returns a bridge for a
// workspace whose grant has body.
func bridgeFixture(t *testing.T, body string) (*sshBridge, string) {
	t.Helper()
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	root := t.TempDir()
	writeSSHGrant(t, root, body)
	setHelperProtocol(t, 9)
	installFakeMasters(t)
	oldSelf := bridgeSelf
	bridgeSelf = func() (string, error) { return "/usr/local/bin/agentbox", nil }
	t.Cleanup(func() { bridgeSelf = oldSelf })
	b := newSSHBridge(Info{ID: "cid", Name: "c", Labels: map[string]string{LabelWorkspace: root, LabelProfile: "default"}})
	b.log = &tailBuffer{}
	return b, root
}

func TestBridgeOpenEcho(t *testing.T) {
	b, _ := bridgeFixture(t, gpuGrant+"agentbox = \"/opt/agentbox\"\n")
	f := installFakeSSH(t, "ok")
	ep, err := b.open(context.Background(), "gpu")
	if err != nil {
		t.Fatal(err)
	}
	argv := f.calls()[0]
	if got := argv[len(argv)-3:]; got[0] != "--" || got[1] != "gpu-host" || got[2] != "'/opt/agentbox' 'ssh-proxy' '--target' 'a1b2c3'" {
		t.Fatalf("argv tail %q", got)
	}
	if !strings.Contains(strings.Join(argv, " "), "-S /sock/master -o ControlMaster=no") {
		t.Fatalf("argv does not use the master: %q", argv)
	}
	_, sessions, _, _ := b.snapshot()
	if len(sessions) != 1 || sessions[0].RemoteExecID != "remote42" || sessions[0].Name != "gpu" || sessions[0].RemoteAgentbox != "/opt/agentbox" || sessions[0].PID == 0 {
		t.Fatalf("sessions %+v", sessions)
	}
	if _, err := ep.Write([]byte("hello")); err != nil {
		t.Fatal(err)
	}
	ep.(interface{ CloseWrite() error }).CloseWrite()
	got, err := io.ReadAll(ep)
	if err != nil || string(got) != "earlyhello" {
		t.Fatalf("read %q %v", got, err)
	}
	ep.Close()
	if b.liveSessions() != 0 {
		t.Fatal("session not released on close")
	}
}

func TestBridgeOpenFailures(t *testing.T) {
	cases := []struct {
		name, mode, open string
		proto            int
		want             []string
	}{
		{"unauthorized", "ok", "nope", 9, []string{"agentbox: ssh nope: not authorized", "agentbox grant edit"}},
		{"old helper", "ok", "gpu", 8, []string{"helper is too old", "agentbox upgrade"}},
		{"remote refusal", "err", "gpu", 9, []string{"under maintenance", "agentbox upgrade is running"}},
		{"connect", "255", "gpu", 9, []string{"cannot reach host gpu-host", "ask the user to run: agentbox remote check gpu"}},
		{"not found", "127", "gpu", 9, []string{"agentbox was not found on host gpu-host"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			b, _ := bridgeFixture(t, gpuGrant+"agentbox = \"/opt/agentbox\"\n")
			setHelperProtocol(t, tc.proto)
			f := installFakeSSH(t, tc.mode)
			_, err := b.open(context.Background(), tc.open)
			if err == nil {
				t.Fatal("open succeeded")
			}
			for _, w := range tc.want {
				if !strings.Contains(err.Error(), w) {
					t.Errorf("error %q lacks %q", err, w)
				}
			}
			if strings.Contains(err.Error(), "\n") {
				t.Errorf("multi-line error %q", err)
			}
			if tc.name == "connect" && !strings.Contains(b.log.(*tailBuffer).String(), "Permission denied") {
				t.Errorf("ssh stderr not logged: %q", b.log.(*tailBuffer).String())
			}
			if tc.name == "unauthorized" || tc.name == "old helper" {
				if len(f.calls()) != 0 {
					t.Error("ssh ran for a refused open")
				}
			}
			if b.liveSessions() != 0 {
				t.Error("failed open left a session")
			}
		})
	}
}

func TestBridgeOpenRetriesStaleCachedPath(t *testing.T) {
	b, _ := bridgeFixture(t, gpuGrant)
	// Seed the cache with a path that no longer works.
	if _, err := sshbridge.Discover(context.Background(), "gpu-host", []string{"probe"}, func(context.Context, []string, []byte) (sshbridge.Result, error) {
		return sshbridge.Result{Stdout: probeOutput("/old/agentbox")}, nil
	}); err != nil {
		t.Fatal(err)
	}
	probes := stubDiscovery(t, "/new/agentbox")
	f := installFakeSSH(t, "127", "ok")
	ep, err := b.open(context.Background(), "gpu")
	if err != nil {
		t.Fatal(err)
	}
	defer ep.Close()
	calls := f.calls()
	if len(calls) != 2 || *probes != 1 {
		t.Fatalf("ssh calls %d, probes %d", len(calls), *probes)
	}
	if !strings.Contains(calls[0][len(calls[0])-1], "/old/agentbox") || !strings.Contains(calls[1][len(calls[1])-1], "/new/agentbox") {
		t.Fatalf("paths: %q then %q", calls[0][len(calls[0])-1], calls[1][len(calls[1])-1])
	}
	if r, ok := sshbridge.Cached("gpu-host"); !ok || r.Path != "/new/agentbox" {
		t.Fatalf("cache %+v %v", r, ok)
	}
}

func TestBridgeOpenNoRetryAfterFreshDiscovery(t *testing.T) {
	b, _ := bridgeFixture(t, gpuGrant)
	probes := stubDiscovery(t, "/x/agentbox")
	f := installFakeSSH(t, "127")
	_, err := b.open(context.Background(), "gpu")
	if err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("err %v", err)
	}
	if len(f.calls()) != 1 || *probes != 1 {
		t.Fatalf("ssh calls %d, probes %d", len(f.calls()), *probes)
	}
}

func TestBridgeOpenTimeout(t *testing.T) {
	b, _ := bridgeFixture(t, gpuGrant+"agentbox = \"/opt/agentbox\"\n")
	installFakeSSH(t, "hang")
	old := bridgeOpenTimeout
	bridgeOpenTimeout = 300 * time.Millisecond
	t.Cleanup(func() { bridgeOpenTimeout = old })
	start := time.Now()
	_, err := b.open(context.Background(), "gpu")
	if err == nil || !strings.Contains(err.Error(), "may still be starting") || time.Since(start) > 10*time.Second {
		t.Fatalf("err %v after %v", err, time.Since(start))
	}
}

// The three routes: no host runs this agentbox's ssh-proxy --target
// without ssh or a master; host without target runs ssh-proxy --host
// naming the entry (never its password) after the master is up.
func TestBridgeRoutes(t *testing.T) {
	body := "[[remote]]\nname = \"db\"\ntarget = \"pg-dev\"\nuser = \"postgres\"\n" +
		"[[remote]]\nname = \"box\"\nhost = \"alice@h:2222\"\npassword = \"pw-secret\"\n"
	b, root := bridgeFixture(t, body)
	m := installFakeMasters(t)
	f := installFakeSSH(t, "ok")
	probes := stubDiscovery(t, "/x")
	ep, err := b.open(context.Background(), "db")
	if err != nil {
		t.Fatal(err)
	}
	ep.Close()
	want := []string{"/usr/local/bin/agentbox", "ssh-proxy", "--target", "pg-dev", "--user", "postgres"}
	if got := f.calls()[0]; strings.Join(got, " ") != strings.Join(want, " ") {
		t.Fatalf("local argv %q", got)
	}
	if m.ensured != 0 || *probes != 0 {
		t.Fatalf("local route used ssh: masters %d probes %d", m.ensured, *probes)
	}
	ep, err = b.open(context.Background(), "box")
	if err != nil {
		t.Fatal(err)
	}
	_, sessions, _, _ := b.snapshot()
	if len(sessions) != 1 || sessions[0].Route != grants.RouteHostShell || sessions[0].Host != "alice@h:2222" {
		t.Fatalf("sessions %+v", sessions)
	}
	ep.Close()
	want = []string{"/usr/local/bin/agentbox", "ssh-proxy", "--host", "--workspace", root, "--profile", "default", "--name", "box"}
	if got := f.calls()[1]; strings.Join(got, " ") != strings.Join(want, " ") {
		t.Fatalf("host-shell argv %q", got)
	}
	if m.ensured != 1 {
		t.Fatalf("host shell without a master: %d", m.ensured)
	}
	for _, c := range f.calls() {
		if strings.Contains(strings.Join(c, " "), "pw-secret") {
			t.Fatal("password on argv")
		}
	}
	// A master that cannot be established (host key) fails the open
	// before any process starts.
	m.ensureErr = sshbridge.SSHFailure(255, "@@@ WARNING\nHost key for h has changed and you have requested strict checking.\nHost key verification failed.\n")
	_, err = b.open(context.Background(), "box")
	if err == nil || !strings.Contains(err.Error(), "host key of alice@h:2222 changed") || len(f.calls()) != 2 {
		t.Fatalf("host key: %v (calls %d)", err, len(f.calls()))
	}
}

// An ssh through the master that fails with 255 before the handshake
// renews the master once and retries.
func TestBridgeRenewsLostMaster(t *testing.T) {
	b, _ := bridgeFixture(t, gpuGrant+"agentbox = \"/opt/agentbox\"\n")
	m := installFakeMasters(t)
	f := installFakeSSH(t, "255", "ok")
	ep, err := b.open(context.Background(), "gpu")
	if err != nil {
		t.Fatal(err)
	}
	ep.Close()
	calls := f.calls()
	if m.renewed != 1 || len(calls) != 2 || !strings.Contains(strings.Join(calls[1], " "), "-S /sock/renewed") {
		t.Fatalf("renewed %d, calls %q", m.renewed, calls)
	}
}

// TestSSHGrantKeepsReaperActive covers the idle rule: a usable [[remote]]
// grant keeps the reaper (and its tunnel) alive; no grant or an old
// helper keeps today's behaviour.
func TestSSHGrantKeepsReaperActive(t *testing.T) {
	b, root := bridgeFixture(t, gpuGrant)
	s := &forwardService{dir: t.TempDir(), id: "isolated", ssh: b}
	if s.active() || s.status() != "none" {
		t.Fatal("active before the grant was read")
	}
	b.refresh(false)
	if !s.active() || s.status() != "down" {
		t.Fatalf("ssh grant: active %v status %s", s.active(), s.status())
	}
	// Removing the entries is noticed through the file stamp.
	path := writeSSHGrant(t, root, "")
	future := time.Now().Add(time.Hour)
	os.Chtimes(path, future, future)
	b.refresh(false)
	if s.active() || s.status() != "none" {
		t.Fatal("still active after [[remote]] was removed")
	}
	writeSSHGrant(t, root, gpuGrant)
	b.refresh(true)
	setHelperProtocol(t, 8)
	b.refresh(false)
	if s.active() {
		t.Fatal("old helper kept the reaper active")
	}
	// No ssh state at all: the proxy-only service.
	plain := &forwardService{dir: t.TempDir(), id: "isolated"}
	plain.maintain()
	if plain.active() || plain.status() != "none" {
		t.Fatal("plain service active")
	}
}

// bridgeGuest runs a guest mux over pipes with its socket and config in
// a short temp dir, returning the host and the guest socket path.
func bridgeGuest(t *testing.T) (*tunnel.Host, string) {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "abssh")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	sock, conf := tunnel.BridgeSocket, tunnel.SSHConfigPath
	tunnel.BridgeSocket, tunnel.SSHConfigPath = filepath.Join(dir, "run", "bridge.sock"), filepath.Join(dir, "ssh", "agentbox.conf")
	hr, gw := io.Pipe()
	gr, hw := io.Pipe()
	h := tunnel.NewHost(hr, hw, hw)
	done := make(chan struct{})
	go func() { tunnel.ServeGuestWithDiagnostics(gr, gw, io.Discard); gw.Close(); close(done) }()
	t.Cleanup(func() {
		h.Close()
		<-done
		tunnel.BridgeSocket, tunnel.SSHConfigPath = sock, conf
	})
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if _, err := os.Stat(tunnel.BridgeSocket); err == nil {
			return h, tunnel.BridgeSocket
		}
		if time.Now().After(deadline) {
			t.Fatal("guest bridge socket not created")
		}
	}
}

// TestSSHBridgeThroughTunnel pushes the names to a guest and opens a
// bridge from the guest socket through the opener to the fake ssh.
func TestSSHBridgeThroughTunnel(t *testing.T) {
	b, root := bridgeFixture(t, gpuGrant+"agentbox = \"/opt/agentbox\"\n")
	installFakeSSH(t, "ok")
	h, sock := bridgeGuest(t)
	h.SetBridgeOpener(b.open)
	s := &forwardService{dir: t.TempDir(), id: "isolated", ssh: b, host: h}
	s.reg.Lock()
	s.sshCycle(true)
	s.reg.Unlock()
	waitUntil(t, "names not written", func() bool {
		data, _ := os.ReadFile(tunnel.SSHConfigPath)
		return strings.Contains(string(data), "gpu")
	})
	conn, err := tunnel.DialBridge(sock, "gpu")
	if err != nil {
		t.Fatal(err)
	}
	conn.Write([]byte("ping"))
	conn.(*net.UnixConn).CloseWrite()
	conn.SetDeadline(time.Now().Add(10 * time.Second))
	got, err := io.ReadAll(conn)
	conn.Close()
	if err != nil || string(got) != "earlyping" {
		t.Fatalf("read %q %v", got, err)
	}
	waitUntil(t, "session not released", func() bool { return b.liveSessions() == 0 && h.BridgeStreams() == 0 })
	if _, err := tunnel.DialBridge(sock, "nope"); err == nil || !strings.Contains(err.Error(), "not authorized") {
		t.Fatalf("unauthorized dial: %v", err)
	}
	// An emptied grant empties the guest list on the next cycle.
	path := writeSSHGrant(t, root, "")
	future := time.Now().Add(time.Hour)
	os.Chtimes(path, future, future)
	s.reg.Lock()
	s.sshCycle(false)
	s.reg.Unlock()
	waitUntil(t, "config not removed", func() bool {
		_, err := os.Stat(tunnel.SSHConfigPath)
		return errors.Is(err, os.ErrNotExist)
	})
}

func waitUntil(t *testing.T, what string, f func() bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !f(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal(what)
		}
	}
}

// TestControlProtocolCompat keeps the string protocol, answers object
// requests, ignores unknown ops, and detects a reaper without them.
func TestControlProtocolCompat(t *testing.T) {
	b, _ := bridgeFixture(t, gpuGrant)
	b.refresh(true)
	s := &forwardService{dir: t.TempDir(), id: "isolated", ssh: b}
	ask := func(req any) (json.RawMessage, error) {
		a, c := net.Pipe()
		go s.handle(c)
		defer a.Close()
		a.SetDeadline(time.Now().Add(5 * time.Second))
		if err := json.NewEncoder(a).Encode(req); err != nil {
			return nil, err
		}
		var raw json.RawMessage
		err := json.NewDecoder(a).Decode(&raw)
		return raw, err
	}
	raw, err := ask("")
	var fr forwardReply
	if err != nil || json.Unmarshal(raw, &fr) != nil || fr.Status != "down" {
		t.Fatalf("string status: %s %v", raw, err)
	}
	raw, err = ask(ControlRequest{Op: OpSSHSessions})
	var cr ControlReply
	if err != nil || json.Unmarshal(raw, &cr) != nil || !cr.OK || !cr.BridgeReady || cr.Tunnel != "down" || len(cr.Names) != 1 || cr.Names[0] != "gpu" {
		t.Fatalf("ssh-sessions: %s %v", raw, err)
	}
	raw, err = ask(ControlRequest{Op: OpSSHDisconnect, ID: "none"})
	cr = ControlReply{}
	if err != nil || json.Unmarshal(raw, &cr) != nil || !cr.OK || cr.Closed != 0 {
		t.Fatalf("ssh-disconnect: %s %v", raw, err)
	}
	raw, err = ask(ControlRequest{Op: "future-op"})
	cr = ControlReply{}
	if err != nil || json.Unmarshal(raw, &cr) != nil || cr.OK {
		t.Fatalf("unknown op: %s %v", raw, err)
	}
	if _, err = ask(42); err == nil {
		t.Fatal("a number got a reply")
	}

	// A reaper from before the object requests: it decodes a string and
	// hangs up on anything else.
	dir, err := os.MkdirTemp("/tmp", "abctl")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	runDir := dir
	l, err := net.Listen("unix", filepath.Join(runDir, "reaper.sock"))
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			var target string
			json.NewDecoder(io.LimitReader(conn, 1024)).Decode(&target)
			conn.Close()
		}
	}()
	if _, err := reaperControlAt(runDir, ControlRequest{Op: OpSSHSync}, time.Now().Add(2*time.Second)); !errors.Is(err, ErrReaperTooOld) {
		t.Fatalf("old reaper: %v", err)
	}
	if _, err := reaperControlAt(filepath.Join(dir, "missing"), ControlRequest{Op: OpSSHSync}, time.Now().Add(200*time.Millisecond)); !errors.Is(err, ErrReaperUnavailable) {
		t.Fatalf("no reaper: %v", err)
	}
}

func TestInboundSessionsAndDetached(t *testing.T) {
	state, err := os.MkdirTemp("/tmp", "ab-in-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(state)
	t.Setenv("XDG_STATE_HOME", state)
	c := Info{ID: "cid", Name: "ws", Labels: map[string]string{LabelWorkspaceID: strings.Repeat("c", 64), LabelRunSerial: "1", LabelRunLayout: RunLayoutSplit}}
	if err := prepareRunDir(c.RunDir(), true); err != nil {
		t.Fatal(err)
	}
	d, err := rundir.Open(c.RunRW())
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if err := d.EnsureDir(paths.GuestExecDirName); err != nil {
		t.Fatal(err)
	}
	dir := paths.GuestExecDirName + "/"
	started := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
	write := func(id string) {
		data, _ := json.Marshal(sshbridge.Inbound{Peer: "10.0.0.2:5555", Workspace: "/w", Started: started})
		if err := d.WriteFile(dir+id+sshbridge.InboundSuffix, data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("live")
	write("dead") // lock file present but not held
	write("nolock")
	lock, err := d.Lock(dir + "live.lock")
	if err != nil {
		t.Fatal(err)
	}
	defer rundir.Unlock(lock)
	if f, err := d.Lock(dir + "dead.lock"); err == nil {
		rundir.Unlock(f)
		f.Close()
	}
	got, err := InboundSSHSessions(c)
	if err != nil || len(got) != 1 || got[0].ExecID != "live" || got[0].Peer != "10.0.0.2:5555" || !got[0].Started.Equal(started) || got[0].Container != "ws" {
		t.Fatalf("inbound %+v %v", got, err)
	}

	// The detached report is picked up while it exists and removed.
	go func() {
		time.Sleep(100 * time.Millisecond)
		d.WriteFile(dir+"live"+detachedSuffix, []byte(`[{"pid":42,"cmd":"sleep 100"}]`), 0o644)
	}()
	procs, found, err := WaitDetached(c, "live", 3*time.Second)
	if err != nil || !found || len(procs) != 1 || procs[0].PID != 42 || procs[0].Cmd != "sleep 100" {
		t.Fatalf("detached %+v %v %v", procs, found, err)
	}
	if _, err := d.Lstat(dir + "live" + detachedSuffix); !os.IsNotExist(err) {
		t.Fatal("report not removed")
	}
	if _, found, _ := WaitDetached(c, "live", 100*time.Millisecond); found {
		t.Fatal("found a missing report")
	}
}

func TestSweepDetached(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, paths.GuestExecDirName), 0o700); err != nil {
		t.Fatal(err)
	}
	d, err := rundir.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	execDir := filepath.Join(dir, paths.GuestExecDirName)
	old := time.Now().Add(-2 * detachedTTL)
	for _, name := range []string{"a.detached", "b.detached", "b.lock", "c.detached"} {
		os.WriteFile(filepath.Join(execDir, name), []byte("[]"), 0o600)
	}
	os.Chtimes(filepath.Join(execDir, "a.detached"), old, old) // stale: removed
	os.Chtimes(filepath.Join(execDir, "b.detached"), old, old) // session live: kept
	// c.detached is fresh: kept
	entries, _ := d.ReadDir(paths.GuestExecDirName)
	for _, e := range entries {
		sweepDetached(d, e)
	}
	for name, want := range map[string]bool{"a.detached": false, "b.detached": true, "c.detached": true} {
		_, err := os.Stat(filepath.Join(execDir, name))
		if (err == nil) != want {
			t.Errorf("%s exists=%v, want %v", name, err == nil, want)
		}
	}
}

func TestSyncSSHSkipsWithoutGrantOrReaper(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	state, err := os.MkdirTemp("/tmp", "ab-sync-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(state)
	t.Setenv("XDG_STATE_HOME", state)
	root := t.TempDir()
	c := Info{ID: "cid", Name: "ws", State: "running", Labels: map[string]string{LabelWorkspace: root, LabelProfile: "default", LabelWorkspaceID: strings.Repeat("d", 64), LabelRunSerial: "1", LabelRunLayout: RunLayoutSplit}}
	var out strings.Builder
	SyncSSH(c, &out)
	if out.Len() != 0 {
		t.Fatalf("output %q", out.String())
	}
	if _, err := os.Stat(c.RunDir()); !os.IsNotExist(err) {
		t.Fatal("SyncSSH created the run directory without a grant or reaper")
	}
	// With [[remote]] and an old helper it warns and starts nothing.
	writeSSHGrant(t, root, gpuGrant)
	setHelperProtocol(t, 8)
	SyncSSH(c, &out)
	if !strings.Contains(out.String(), "agentbox upgrade") {
		t.Fatalf("output %q", out.String())
	}
}
