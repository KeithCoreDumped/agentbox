//go:build linux

package linkagent

import (
	"encoding/json"
	"errors"
	"github.com/KeithCoreDumped/agentbox/internal/fslock"
	"golang.org/x/sys/unix"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestSocketLongConnectionAndReplacement(t *testing.T) {
	r, root := fixture(t)
	ep, e := newEndpoint(r.reg)
	if e != nil {
		t.Fatal(e)
	}
	defer ep.close()
	p := filepath.Join(r.reg.RunDir, SocketName)
	c, e := Dial(p)
	if e != nil {
		t.Fatal(e)
	}
	defer c.Close()
	for i := 0; i < 1000; i++ {
		if e := c.Ping(); e != nil {
			t.Fatal("long connection", i, e)
		}
	}
	a, e := c.Link(linkRequest("/ws/x"))
	if e != nil || a.Errno != 0 {
		t.Fatal(a, e)
	}
	if !ep.intact() {
		t.Fatal("socket not intact")
	}
	os.Remove(p)
	os.Symlink(root+"/lower/archive-v0/a/file", p)
	if ep.intact() {
		t.Fatal("socket replacement not detected")
	}
	ep2, e := newEndpoint(r.reg)
	if e != nil {
		t.Fatal(e)
	}
	defer ep2.close()
	if !ep2.intact() {
		t.Fatal("socket not rebound")
	}
	b, e := os.ReadFile(root + "/lower/archive-v0/a/file")
	if e != nil || string(b) != "lower" {
		t.Fatal("followed guest symlink")
	}
	// Avoid closing ep after ep2: each cleanup only unlinks its own inode.
}
func TestProtocolMismatch(t *testing.T) {
	r, _ := fixture(t)
	ep, e := newEndpoint(r.reg)
	if e != nil {
		t.Fatal(e)
	}
	defer ep.close()
	c, e := net.Dial("unix", filepath.Join(r.reg.RunDir, SocketName))
	if e != nil {
		t.Fatal(e)
	}
	defer c.Close()
	json.NewEncoder(c).Encode(hello{Version: Protocol - 1})
	var h hello
	if e = json.NewDecoder(c).Decode(&h); e != nil || h.Version != Protocol {
		t.Fatal(h, e)
	}
	if e = json.NewEncoder(c).Encode(linkRequest("/ws/x")); e == nil {
		var a Response
		if json.NewDecoder(c).Decode(&a) == nil {
			t.Fatal("old protocol accepted")
		}
	}
}

func TestPeerUIDMismatchDisconnects(t *testing.T) {
	r, _ := fixture(t)
	old := peerCredentials
	peerCredentials = func(int) (*unix.Ucred, error) { return &unix.Ucred{Uid: uint32(os.Getuid() + 1)}, nil }
	defer func() { peerCredentials = old }()
	ep, e := newEndpoint(r.reg)
	if e != nil {
		t.Fatal(e)
	}
	defer ep.close()
	if c, e := Dial(filepath.Join(r.reg.RunDir, SocketName)); e == nil {
		c.Close()
		t.Fatal("different peer uid accepted")
	}
}

func TestMain(m *testing.M) {
	if len(os.Args) == 2 && os.Args[1] == "__link-agent" {
		os.Exit(RunDaemon())
	}
	os.Exit(m.Run())
}

// daemonState isolates the daemon's control socket, locks and log.
func daemonState(t *testing.T) {
	state, e := os.MkdirTemp("", "abx-agent-state-")
	if e != nil {
		t.Fatal(e)
	}
	t.Setenv("XDG_STATE_HOME", state)
	t.Setenv("XDG_CACHE_HOME", state+"/cache")
	t.Cleanup(func() {
		defer os.RemoveAll(state)
		_ = control(controlRequest{Op: "stop"})
		if !lockReleased() {
			t.Error("daemon did not release lifecycle lock")
		}
	})
}
func lockReleased() bool {
	for i := 0; i < 300; i++ {
		held, _ := fslock.Held(filepath.Join(daemonDir(), "daemon.lock"))
		if !held {
			return true
		}
		time.Sleep(10 * time.Millisecond)
	}
	return false
}
func daemonPID(t *testing.T) int32 {
	t.Helper()
	ctl, e := net.DialUnix("unix", nil, &net.UnixAddr{Name: controlPath(), Net: "unix"})
	if e != nil {
		t.Fatal(e)
	}
	defer ctl.Close()
	raw, _ := ctl.SyscallConn()
	var peer *unix.Ucred
	raw.Control(func(fd uintptr) { peer, _ = unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED) })
	if peer == nil || peer.Pid <= 0 {
		t.Fatal("missing private daemon peer PID")
	}
	return peer.Pid
}
func TestDaemonRegistrationRecoveryAndCleanup(t *testing.T) {
	daemonState(t)
	var e error
	r, _ := fixture(t)
	r.reg.ContainerID = "fixture-id"
	r.reg.ContainerName = "fixture-name"
	if _, e = Inspect(r.reg); !errors.Is(e, ErrNotRunning) {
		t.Fatal("missing daemon", e)
	}
	if e = Ensure(r.reg); e != nil {
		t.Fatal(e)
	}
	if _, e = Inspect(r.reg); e != nil {
		t.Fatal("healthy registration", e)
	}
	stale := r.reg
	stale.Lower = filepath.Join(r.reg.Lower, "changed")
	if _, e = Inspect(stale); !errors.Is(e, ErrNotRegistered) {
		t.Fatal("stale registration", e)
	}
	p := filepath.Join(r.reg.RunDir, SocketName)
	c, e := Dial(p)
	if e != nil {
		t.Fatal(e)
	}
	defer c.Close()
	// An unchanged registration must preserve connections used by live installs.
	if e = Ensure(r.reg); e != nil {
		t.Fatal(e)
	}
	if e = c.Ping(); e != nil {
		t.Fatal("existing connection disrupted", e)
	}
	os.Remove(p)
	if _, e = Inspect(r.reg); e == nil {
		t.Fatal("missing socket passed inspection")
	}
	if _, e = os.Lstat(p); !os.IsNotExist(e) {
		t.Fatal("inspection repaired the socket", e)
	}
	if e = Ensure(r.reg); e != nil {
		t.Fatal(e)
	}
	c2, e := Dial(p)
	if e != nil {
		t.Fatal(e)
	}
	defer c2.Close()
	if e = UnregisterContainer("fixture-id"); e != nil {
		t.Fatal(e)
	}
	if e = c2.Ping(); e == nil {
		t.Fatal("removed container retained connection")
	}
	if e = Ensure(r.reg); e != nil {
		t.Fatal(e)
	}
	c3, e := Dial(p)
	if e != nil {
		t.Fatal(e)
	}
	defer c3.Close()
	// Kill only the daemon behind this test's private control socket, then
	// verify the next Ensure starts a new process and re-registers the socket.
	if e := unix.Kill(int(daemonPID(t)), unix.SIGKILL); e != nil {
		t.Fatal(e)
	}
	lockReleased()
	if e := Ensure(r.reg); e != nil {
		t.Fatal("daemon did not recover", e)
	}
	c4, e := Dial(p)
	if e != nil {
		t.Fatal(e)
	}
	defer c4.Close()
	os.RemoveAll(r.reg.RunDir)
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if c4.Ping() != nil {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("missing RunDir was not unregistered")
}

func TestDaemonReplacedOnBuildMismatch(t *testing.T) {
	daemonState(t)
	r, _ := fixture(t)
	if e := Ensure(r.reg); e != nil {
		t.Fatal(e)
	}
	if _, e := os.Stat(logPath()); e != nil {
		t.Fatal("daemon log", e)
	}
	pid := daemonPID(t)
	old := buildID
	buildID = func() string { return "upgraded" }
	defer func() { buildID = old }()
	if e := Ensure(r.reg); e != nil {
		t.Fatal(e)
	}
	if daemonPID(t) == pid {
		t.Fatal("outdated daemon not replaced")
	}
	c, e := Dial(filepath.Join(r.reg.RunDir, SocketName))
	if e != nil {
		t.Fatal(e)
	}
	c.Close()
}
func TestReplaceOutdatedStopsOnlyAnotherBuild(t *testing.T) {
	daemonState(t)
	r, _ := fixture(t)
	if replaced, e := ReplaceOutdated(); replaced || e != nil {
		t.Fatal("no daemon", replaced, e)
	}
	if e := Ensure(r.reg); e != nil {
		t.Fatal(e)
	}
	if replaced, e := ReplaceOutdated(); replaced || e != nil {
		t.Fatal("current daemon", replaced, e)
	}
	old := buildID
	buildID = func() string { return "upgraded" }
	defer func() { buildID = old }()
	if _, e := Inspect(r.reg); !errors.Is(e, ErrOutdated) {
		t.Fatal("outdated daemon", e)
	}
	if replaced, e := ReplaceOutdated(); !replaced || e != nil {
		t.Fatal("outdated daemon", replaced, e)
	}
	if held, _ := fslock.Held(filepath.Join(daemonDir(), "daemon.lock")); held {
		t.Fatal("outdated daemon still holds its lifecycle lock")
	}
	if _, e := Inspect(r.reg); !errors.Is(e, ErrNotRunning) {
		t.Fatal("stopped daemon", e)
	}
	// The daemon started next is another process reporting the real build.
	buildID = old
	if e := Ensure(r.reg); e != nil {
		t.Fatal(e)
	}
	if _, e := Inspect(r.reg); e != nil {
		t.Fatal("re-registered endpoint", e)
	}
}
func TestDaemonStopAcceptsOtherProtocol(t *testing.T) {
	daemonState(t)
	r, _ := fixture(t)
	if e := Ensure(r.reg); e != nil {
		t.Fatal(e)
	}
	c, e := net.Dial("unix", controlPath())
	if e != nil {
		t.Fatal(e)
	}
	defer c.Close()
	json.NewEncoder(c).Encode(controlRequest{Op: "stop", Version: Protocol - 1})
	if !lockReleased() {
		t.Fatal("daemon refused stop from another protocol")
	}
}
func TestEnsureReplacesOtherProtocolDaemon(t *testing.T) {
	daemonState(t)
	r, _ := fixture(t)
	lock, ok, e := fslock.TryLockFile(filepath.Join(daemonDir(), "daemon.lock"))
	if e != nil || !ok {
		t.Fatal(ok, e)
	}
	l, e := net.Listen("unix", controlPath())
	if e != nil {
		t.Fatal(e)
	}
	go func() {
		for {
			c, e := l.Accept()
			if e != nil {
				return
			}
			var q controlRequest
			json.NewDecoder(c).Decode(&q)
			json.NewEncoder(c).Encode(controlResponse{Version: Protocol + 1})
			c.Close()
			if q.Op == "stop" {
				l.Close()
				lock.Close()
				return
			}
		}
	}()
	if e := Ensure(r.reg); e != nil {
		t.Fatal(e)
	}
	if daemonPID(t) == int32(os.Getpid()) {
		t.Fatal("other-protocol daemon not replaced")
	}
}

func TestInspectReportsFilesystemAndRecentFailures(t *testing.T) {
	daemonState(t)
	r, _ := fixture(t)
	r.reg.ContainerName = "diagnostic-fixture"
	r.reg.Targets = append(r.reg.Targets, Mapping{Guest: "/other-filesystem", Host: "/proc"})
	if err := Ensure(r.reg); err != nil {
		t.Fatal(err)
	}
	c, err := Dial(filepath.Join(r.reg.RunDir, SocketName))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	for i := 0; i < 7; i++ {
		if a, err := c.Link(Request{Source: "archive-v0/a/file", Target: "/outside/target"}); err != nil || a.Errno == 0 {
			t.Fatal(a, err)
		}
	}
	notes, err := Inspect(r.reg)
	if err != nil {
		t.Fatal(err)
	}
	recent, dataset := 0, false
	for _, note := range notes {
		if strings.HasPrefix(note, "recent link failure: ") {
			recent++
		}
		if strings.Contains(note, "/proc and lower are on different filesystems/datasets") {
			dataset = true
		}
	}
	if recent != 5 || !dataset {
		t.Fatalf("recent=%d dataset=%v notes=%v", recent, dataset, notes)
	}
}

func TestInspectLongRunDir(t *testing.T) {
	daemonState(t)
	r, root := fixture(t)
	r.reg.RunDir = filepath.Join(root, strings.Repeat("long-directory-", 9), "run")
	if err := os.MkdirAll(r.reg.RunDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := Ensure(r.reg); err != nil {
		t.Fatal(err)
	}
	if _, err := Inspect(r.reg); err != nil {
		t.Fatal("inspection must not use the full socket pathname", err)
	}
}
