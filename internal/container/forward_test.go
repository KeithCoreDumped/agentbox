package container

import (
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/KeithCoreDumped/agentbox/internal/auxfiles"
	"github.com/KeithCoreDumped/agentbox/internal/envstate"
	"github.com/KeithCoreDumped/agentbox/internal/homes"
	"github.com/KeithCoreDumped/agentbox/internal/paths"
	"github.com/KeithCoreDumped/agentbox/internal/tunnel"
)

func TestForwardGuestProcess(t *testing.T) {
	if os.Getenv("AGENTBOX_TEST_FORWARD_GUEST") == "1" {
		tunnel.ServeGuest(os.Stdin, os.Stdout)
		os.Exit(0)
	}
}
func TestForwardRegistryAndRecovery(t *testing.T) {
	dir := t.TempDir()
	bin, e := os.Executable()
	if e != nil {
		t.Fatal(e)
	}
	script := filepath.Join(dir, "docker")
	if e = os.WriteFile(script, []byte("#!/bin/sh\nexec \""+bin+"\" -test.run=^TestForwardGuestProcess$\n"), 0700); e != nil {
		t.Fatal(e)
	}
	old := dockerBin
	dockerBin = script
	defer func() { dockerBin = old }()
	t.Setenv("AGENTBOX_TEST_FORWARD_GUEST", "1")
	l, e := net.Listen("tcp4", "127.0.0.1:0")
	if e != nil {
		t.Fatal(e)
	}
	defer l.Close()
	go func() {
		for {
			c, e := l.Accept()
			if e != nil {
				return
			}
			go func() { defer c.Close(); io.Copy(c, c) }()
		}
	}()
	s := &forwardService{dir: dir, id: "isolated"}
	defer func() {
		if s.host != nil {
			s.host.Close()
		}
	}()
	request := func(target string) forwardReply {
		t.Helper()
		a, b := net.Pipe()
		go s.handle(b)
		defer a.Close()
		a.SetDeadline(time.Now().Add(15 * time.Second))
		if e := json.NewEncoder(a).Encode(target); e != nil {
			t.Fatal(e)
		}
		var r forwardReply
		if e := json.NewDecoder(a).Decode(&r); e != nil {
			t.Fatal(e)
		}
		return r
	}
	r := request(l.Addr().String())
	if r.Code != 0 || r.Port == 0 {
		t.Fatalf("register: %+v", r)
	}
	// Same namespace fixture deliberately occupies the preferred port.
	if int(r.Port) == l.Addr().(*net.TCPAddr).Port {
		t.Fatal("conflict did not remap")
	}
	if again := request(l.Addr().String()); again.Port != r.Port {
		t.Fatal("target was not deduplicated")
	}
	entries, e := ProxyForwards(dir)
	if e != nil || len(entries) != 1 {
		t.Fatalf("registry %v %v", entries, e)
	}
	st, _ := os.Stat(forwardPath(dir))
	if st.Mode().Perm() != 0600 {
		t.Fatal("registry permissions")
	}
	s.host.Close()
	<-s.host.Done()
	s.host = nil
	if e = s.connect(); e != nil {
		t.Fatal(e)
	}
	c, e := net.Dial("tcp4", fmt.Sprintf("127.0.0.1:%d", r.Port))
	if e != nil {
		t.Fatal(e)
	}
	c.SetDeadline(time.Now().Add(5 * time.Second))
	c.Write([]byte("hello"))
	b := make([]byte, 5)
	_, e = io.ReadFull(c, b)
	c.Close()
	if e != nil || string(b) != "hello" {
		t.Fatalf("rebuild: %q %v", b, e)
	}
	s.entries = make([]ProxyForward, 8)
	for i := range s.entries {
		s.entries[i] = ProxyForward{Port: uint16(i + 1000), Target: fmt.Sprintf("127.0.0.1:%d", i+2000)}
	}
	saveForwards(dir, s.entries)
	if r := request("127.0.0.1:9000"); r.Code != 95 {
		t.Fatalf("limit: %+v", r)
	}
	os.Remove(forwardPath(dir))
	s.reg.Lock()
	s.resetIfCleared()
	n := len(s.entries)
	s.reg.Unlock()
	if n != 0 {
		t.Fatal("cleared registry retained")
	}
}

func TestRunMountsExcludeHostControl(t *testing.T) {
	mounts := runMounts("/host/run")
	want := []homes.Mount{
		{Type: "bind", Source: "/host/run/rw", Target: "/run/agentbox"},
		{Type: "bind", Source: "/host/run/ro", Target: "/run/agentbox/ro", ReadOnly: true},
	}
	if len(mounts) != len(want) {
		t.Fatalf("run mounts = %+v", mounts)
	}
	for i := range want {
		if mounts[i] != want[i] {
			t.Fatalf("run mount %d = %+v, want %+v", i, mounts[i], want[i])
		}
		if mounts[i].Source == "/host/run" {
			t.Fatal("host control directory exposed")
		}
	}
}
func TestRegistryRejectsUnregisteredAddresses(t *testing.T) {
	for _, target := range []string{"192.0.2.1:80", "localhost:80", "127.0.0.1:0", "127.0.0.1:65536"} {
		dir := t.TempDir()
		if e := saveForwards(dir, []ProxyForward{{Port: 80, Target: target}}); e != nil {
			t.Fatal(e)
		}
		if _, e := ProxyForwards(dir); e == nil {
			t.Fatal("invalid target accepted")
		}
	}
}

func TestReaperClearsOnlyStoppedOrDeletedRegistration(t *testing.T) {
	for _, daemonFailure := range []bool{false, true} {
		t.Run(fmt.Sprint(daemonFailure), func(t *testing.T) {
			state, e := os.MkdirTemp("/tmp", "ab-r-clear-")
			if e != nil {
				t.Fatal(e)
			}
			defer os.RemoveAll(state)
			t.Setenv("XDG_STATE_HOME", state)
			dir := t.TempDir()
			bin := filepath.Join(dir, "docker")
			next := "echo '[]'"
			if daemonFailure {
				next = "echo 'daemon unavailable' >&2; exit 1"
			}
			script := "#!/bin/sh\nif [ ! -f '" + filepath.Join(dir, "seen") + "' ]; then touch '" + filepath.Join(dir, "seen") + "'; echo '[{\"Id\":\"cid\",\"Name\":\"/c\",\"State\":{\"Status\":\"running\"},\"Config\":{\"Labels\":{}}}]'; else " + next + "; fi\n"
			if e = os.WriteFile(bin, []byte(script), 0700); e != nil {
				t.Fatal(e)
			}
			old := dockerBin
			dockerBin = bin
			defer func() { dockerBin = old }()
			run := paths.RunDir("c")
			if e = os.MkdirAll(paths.RunExecDir(run), 0700); e != nil {
				t.Fatal(e)
			}
			if e = saveForwards(run, []ProxyForward{{Port: 12345, Target: "127.0.0.1:54321"}}); e != nil {
				t.Fatal(e)
			}
			if code := RunReaper("cid"); code != 0 {
				t.Fatal(code)
			}
			_, e = os.Stat(forwardPath(run))
			if daemonFailure && e != nil {
				t.Fatal("daemon failure cleared registry")
			}
			if !daemonFailure && !os.IsNotExist(e) {
				t.Fatal("deleted container retained registry")
			}
		})
	}
}

func TestLegacyRunMountCannotExposeControlSocket(t *testing.T) {
	state, e := os.MkdirTemp("/tmp", "ab-legacy-")
	if e != nil {
		t.Fatal(e)
	}
	defer os.RemoveAll(state)
	t.Setenv("XDG_STATE_HOME", state)
	id := strings.Repeat("a", 64)
	// Whole-run-directory mount: no run-layout label.
	c := Info{ID: "cid", Name: "legacy", Labels: map[string]string{LabelWorkspaceID: id, LabelRunSerial: "1"},
		HostMounts: []homes.Mount{{Type: "bind", Source: paths.WorkspaceRunDir(id[:12], 1), Target: "/run/agentbox"}}}
	if e = os.MkdirAll(c.RunDir(), 0700); e != nil {
		t.Fatal(e)
	}
	s, e := newForwardService(c)
	if e != nil {
		t.Fatal(e)
	}
	defer s.close()
	if s.listener != nil || s.active() {
		t.Fatal("legacy run mount exposed forwarding control")
	}
	if _, e = os.Lstat(filepath.Join(c.RunDir(), "reaper.sock")); !os.IsNotExist(e) {
		t.Fatal("legacy run directory received reaper.sock")
	}
	if _, code, e := ForwardProxy(c, "127.0.0.1:8080"); code != 92 || e == nil || !strings.Contains(e.Error(), "upgrade") {
		t.Fatalf("legacy ForwardProxy = %d, %v", code, e)
	}
}

func TestSplitRunControlSocketStaysHostOnly(t *testing.T) {
	state, e := os.MkdirTemp("/tmp", "ab-split-")
	if e != nil {
		t.Fatal(e)
	}
	defer os.RemoveAll(state)
	t.Setenv("XDG_STATE_HOME", state)
	id := strings.Repeat("b", 64)
	c := Info{ID: "cid", Name: "split", Labels: map[string]string{LabelWorkspaceID: id, LabelRunSerial: "1", LabelRunLayout: RunLayoutSplit}}
	if e = prepareRunDir(c.RunDir(), true); e != nil {
		t.Fatal(e)
	}
	s, e := newForwardService(c)
	if e != nil {
		t.Fatal(e)
	}
	defer s.close()
	if s.listener == nil {
		t.Fatal("split run directory has no control socket")
	}
	if _, e = os.Stat(filepath.Join(c.RunDir(), "reaper.sock")); e != nil {
		t.Fatal("control socket not in the host-only root", e)
	}
	for _, guest := range []string{c.RunRW(), c.RunRO()} {
		if _, e = os.Lstat(filepath.Join(guest, "reaper.sock")); !os.IsNotExist(e) {
			t.Fatal("control socket visible to the container in", guest)
		}
	}
}

type closeFunc func() error

func (f closeFunc) Close() error { return f() }

// TestForwardStatusDoesNotWaitForRegistration holds a registration inside
// a guest Listen that never answers: the status query must still answer
// "up" immediately, and close must end the registration.
func TestForwardStatusDoesNotWaitForRegistration(t *testing.T) {
	dir := t.TempDir()
	entries := []ProxyForward{{Port: 4000, Target: "127.0.0.1:4001"}}
	if e := saveForwards(dir, entries); e != nil {
		t.Fatal(e)
	}
	guestIn, hostOut := io.Pipe()
	hostIn, guestOut := io.Pipe()
	go io.Copy(io.Discard, guestIn) // the guest reads requests and never replies
	h := tunnel.NewHost(hostIn, hostOut, closeFunc(func() error {
		guestOut.Close()
		hostOut.Close()
		return nil
	}))
	s := &forwardService{dir: dir, id: "isolated", entries: entries, host: h}
	request := func(target string, timeout time.Duration) (forwardReply, error) {
		a, b := net.Pipe()
		go s.handle(b)
		defer a.Close()
		a.SetDeadline(time.Now().Add(timeout))
		if e := json.NewEncoder(a).Encode(target); e != nil {
			return forwardReply{}, e
		}
		var r forwardReply
		return r, json.NewDecoder(a).Decode(&r)
	}
	registered := make(chan forwardReply, 1)
	go func() {
		r, _ := request("127.0.0.1:5000", 15*time.Second)
		registered <- r
	}()
	// Wait until the registration holds reg.
	for deadline := time.Now().Add(5 * time.Second); s.reg.TryLock(); {
		s.reg.Unlock()
		if time.Now().After(deadline) {
			t.Fatal("registration did not start")
		}
		time.Sleep(10 * time.Millisecond)
	}
	start := time.Now()
	r, e := request("", 500*time.Millisecond)
	if e != nil || r.Status != "up" || time.Since(start) > 400*time.Millisecond {
		t.Fatalf("status during registration: %+v %v after %v", r, e, time.Since(start))
	}
	s.close()
	select {
	case r := <-registered:
		if r.Code != 92 || r.Error == "" {
			t.Fatalf("registration after close: %+v", r)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("close did not end the registration")
	}
	if r, e := request("", time.Second); e != nil || r.Status != "down" {
		t.Fatalf("status after close: %+v %v", r, e)
	}
}

// TestHelperProtocolBelowTunnelStillRuns keeps protocol MinRunnableProtocol
// containers usable (they only lack loopback proxy forwarding) while older
// helpers block until upgrade.
func TestHelperProtocolBelowTunnelStillRuns(t *testing.T) {
	if auxfiles.MinRunnableProtocol >= auxfiles.TunnelProtocol || auxfiles.TunnelProtocol > auxfiles.ProtocolVersion {
		t.Fatal("protocol constants out of order")
	}
	root, id, c := unifiedFixture(t)
	for _, tc := range []struct {
		proto   int
		blocked bool
	}{{auxfiles.MinRunnableProtocol, false}, {auxfiles.MinRunnableProtocol - 1, true}} {
		st, _ := envstate.Load(id)
		st.HelperProtocol = tc.proto
		if e := envstate.Save(id, st); e != nil {
			t.Fatal(e)
		}
		a := EvaluateExisting(root, "default", "img:tag", c, st)
		found := false
		for _, f := range a.Findings {
			if strings.Contains(f.Message, "container helper is incompatible") {
				found = true
				if f.Blocked != tc.blocked {
					t.Errorf("protocol %d: blocked %v", tc.proto, f.Blocked)
				}
			}
		}
		if !found || !a.Upgrade {
			t.Errorf("protocol %d: %+v", tc.proto, a.Findings)
		}
	}
}
