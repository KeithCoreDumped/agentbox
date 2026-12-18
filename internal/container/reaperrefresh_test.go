package container

import (
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"

	"github.com/KeithCoreDumped/agentbox/internal/fslock"
	"github.com/KeithCoreDumped/agentbox/internal/paths"
	"github.com/KeithCoreDumped/agentbox/internal/rundir"
)

// splitFixture isolates state under a short /tmp path (unix socket
// length) and returns a running split-layout container.
func splitFixture(t *testing.T) Info {
	t.Helper()
	state, err := os.MkdirTemp("/tmp", "ab-rr-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(state) })
	t.Setenv("XDG_STATE_HOME", state)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	c := Info{ID: "cid", Name: "ws", State: "running", Labels: map[string]string{LabelWorkspaceID: strings.Repeat("e", 64), LabelRunSerial: "1", LabelRunLayout: RunLayoutSplit}}
	if err := os.MkdirAll(c.RunRW(), 0o700); err != nil {
		t.Fatal(err)
	}
	old := currentBuild
	currentBuild = func() string { return "new" }
	t.Cleanup(func() { currentBuild = old })
	return c
}

// fakeReaperServer holds reaper.lock and answers control requests with
// answer; a nil reply hangs up like a reaper that predates object
// requests. An accepted shutdown releases the lock.
type fakeReaperServer struct {
	mu   sync.Mutex
	ops  []string
	stop func() error
}

func (f *fakeReaperServer) seen() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.ops...)
}

func startFakeReaper(t *testing.T, c Info, answer func(op string) *ControlReply) *fakeReaperServer {
	t.Helper()
	unlock, err := fslock.Lock(filepath.Join(c.RunDir(), reaperLockName))
	if err != nil {
		t.Fatal(err)
	}
	var once sync.Once
	f := &fakeReaperServer{stop: func() error { var e error; once.Do(func() { e = unlock() }); return e }}
	t.Cleanup(func() { f.stop() })
	l, err := net.Listen("unix", filepath.Join(c.RunDir(), "reaper.sock"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			var raw json.RawMessage
			json.NewDecoder(io.LimitReader(conn, 1024)).Decode(&raw)
			var req ControlRequest
			json.Unmarshal(raw, &req)
			f.mu.Lock()
			f.ops = append(f.ops, req.Op)
			f.mu.Unlock()
			if r := answer(req.Op); r != nil {
				json.NewEncoder(conn).Encode(r)
				if req.Op == OpShutdown && !r.Busy {
					f.stop()
				}
			}
			conn.Close()
		}
	}()
	return f
}

func stubLegacyStop(t *testing.T) *[]string {
	t.Helper()
	var calls []string
	old := stopLegacyReaper
	stopLegacyReaper = func(c Info, lock string) error {
		calls = append(calls, c.Name)
		return nil
	}
	t.Cleanup(func() { stopLegacyReaper = old })
	return &calls
}

// current answers like a reaper of this change with the given build.
func current(build string, streams int) func(string) *ControlReply {
	return func(op string) *ControlReply {
		switch op {
		case OpPing:
			return &ControlReply{OK: true, Build: build, Streams: streams}
		case OpShutdown:
			return &ControlReply{OK: true}
		}
		return &ControlReply{OK: true}
	}
}

func TestReplaceOutdatedReaperLeavesCurrentBuild(t *testing.T) {
	c := splitFixture(t)
	f := startFakeReaper(t, c, current("new", 0))
	replaced, err := replaceOutdatedReaper(c)
	if replaced || err != nil {
		t.Fatal(replaced, err)
	}
	if got := strings.Join(f.seen(), ","); got != OpPing {
		t.Fatalf("ops %q", got)
	}
}

func TestReplaceOutdatedReaperStopsIdleOldBuild(t *testing.T) {
	c := splitFixture(t)
	f := startFakeReaper(t, c, current("old", 0))
	replaced, err := replaceOutdatedReaper(c)
	if !replaced || err != nil {
		t.Fatal(replaced, err)
	}
	if got := strings.Join(f.seen(), ","); got != OpPing+","+OpShutdown {
		t.Fatalf("ops %q", got)
	}
	if reaperRunning(c) {
		t.Fatal("lock still held")
	}
}

func TestReplaceOutdatedReaperKeepsBusyReaper(t *testing.T) {
	t.Run("exec session", func(t *testing.T) {
		c := splitFixture(t)
		f := startFakeReaper(t, c, current("old", 0))
		rw, err := rundir.Open(c.RunRW())
		if err != nil {
			t.Fatal(err)
		}
		defer rw.Close()
		if err := rw.EnsureDir(paths.GuestExecDirName); err != nil {
			t.Fatal(err)
		}
		lock, err := rw.Lock(paths.GuestExecDirName + "/live.lock")
		if err != nil {
			t.Fatal(err)
		}
		defer lock.Close()
		if _, err := replaceOutdatedReaper(c); !errors.Is(err, ErrReaperBusy) {
			t.Fatal(err)
		}
		if got := strings.Join(f.seen(), ","); got != OpPing {
			t.Fatalf("ops %q", got)
		}
	})
	t.Run("bridge stream", func(t *testing.T) {
		c := splitFixture(t)
		startFakeReaper(t, c, current("old", 1))
		if _, err := replaceOutdatedReaper(c); !errors.Is(err, ErrReaperBusy) {
			t.Fatal(err)
		}
	})
	t.Run("stream opened before shutdown", func(t *testing.T) {
		c := splitFixture(t)
		startFakeReaper(t, c, func(op string) *ControlReply {
			if op == OpShutdown {
				return &ControlReply{OK: true, Busy: true, Streams: 1}
			}
			return current("old", 0)(op)
		})
		if _, err := replaceOutdatedReaper(c); !errors.Is(err, ErrReaperBusy) {
			t.Fatal(err)
		}
		if !reaperRunning(c) {
			t.Fatal("busy reaper stopped")
		}
	})
}

func TestReplaceOutdatedReaperLegacy(t *testing.T) {
	t.Run("before the bridge", func(t *testing.T) {
		c := splitFixture(t)
		startFakeReaper(t, c, func(string) *ControlReply { return nil })
		calls := stubLegacyStop(t)
		replaced, err := replaceOutdatedReaper(c)
		if !replaced || err != nil || len(*calls) != 1 {
			t.Fatal(replaced, err, *calls)
		}
	})
	t.Run("bridge without ping, idle", func(t *testing.T) {
		c := splitFixture(t)
		f := startFakeReaper(t, c, func(op string) *ControlReply {
			if op == OpSSHSessions {
				return &ControlReply{OK: true}
			}
			return &ControlReply{Error: "unknown control request"}
		})
		calls := stubLegacyStop(t)
		replaced, err := replaceOutdatedReaper(c)
		if !replaced || err != nil || len(*calls) != 1 {
			t.Fatal(replaced, err, *calls)
		}
		if got := strings.Join(f.seen(), ","); got != OpPing+","+OpSSHSessions {
			t.Fatalf("ops %q", got)
		}
	})
	t.Run("bridge without ping, live session", func(t *testing.T) {
		c := splitFixture(t)
		startFakeReaper(t, c, func(op string) *ControlReply {
			if op == OpSSHSessions {
				return &ControlReply{OK: true, Sessions: []BridgeSession{{ID: "s1"}}}
			}
			return &ControlReply{Error: "unknown control request"}
		})
		calls := stubLegacyStop(t)
		if _, err := replaceOutdatedReaper(c); !errors.Is(err, ErrReaperBusy) || len(*calls) != 0 {
			t.Fatal(err, *calls)
		}
	})
}

func TestReplaceOutdatedReaperSkipsWithoutSocket(t *testing.T) {
	c := splitFixture(t)
	calls := stubLegacyStop(t)
	// No reaper at all.
	if replaced, err := replaceOutdatedReaper(c); replaced || err != nil {
		t.Fatal(replaced, err)
	}
	// A container without the split layout has no control socket.
	c.Labels[LabelRunLayout] = ""
	if replaced, err := replaceOutdatedReaper(c); replaced || err != nil || len(*calls) != 0 {
		t.Fatal(replaced, err, *calls)
	}
}

func TestRefreshReaperWarnsWhenBusy(t *testing.T) {
	c := splitFixture(t)
	startFakeReaper(t, c, current("old", 2))
	var out strings.Builder
	refreshReaper(c, &out)
	if !strings.Contains(out.String(), "ws: the reaper runs an earlier agentbox build") || strings.Count(out.String(), "\n") != 1 {
		t.Fatalf("output %q", out.String())
	}
}

func TestRefreshReapersSkipsDockerWithoutReaper(t *testing.T) {
	splitFixture(t)
	old := listManaged
	listManaged = func() ([]Info, error) { t.Fatal("listed containers without a running reaper"); return nil, nil }
	t.Cleanup(func() { listManaged = old })
	var out strings.Builder
	RefreshReapers(&out)
	if out.Len() != 0 {
		t.Fatalf("output %q", out.String())
	}
}

func TestRefreshReapersReplacesIdleAndRestarts(t *testing.T) {
	c := splitFixture(t)
	startFakeReaper(t, c, current("old", 0))
	spawned := fakeReaper(t)
	old := listManaged
	listManaged = func() ([]Info, error) { return []Info{c, {ID: "other", Name: "stopped", State: "exited"}}, nil }
	t.Cleanup(func() { listManaged = old })
	var out strings.Builder
	RefreshReapers(&out)
	if out.Len() != 0 || len(*spawned) != 1 || (*spawned)[0] != "cid" {
		t.Fatalf("output %q, spawned %v", out.String(), *spawned)
	}
}

func TestRefreshReapersSkipsWhileProvisioning(t *testing.T) {
	c := splitFixture(t)
	f := startFakeReaper(t, c, current("old", 0))
	old := listManaged
	listManaged = func() ([]Info, error) { return []Info{c}, nil }
	t.Cleanup(func() { listManaged = old })
	if err := os.MkdirAll(filepath.Dir(paths.ProvisionLock(c.WorkspaceID())), 0o700); err != nil {
		t.Fatal(err)
	}
	unlock, err := fslock.Lock(paths.ProvisionLock(c.WorkspaceID()))
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	RefreshReapers(io.Discard)
	if len(f.seen()) != 0 {
		t.Fatalf("ops %v", f.seen())
	}
}

func TestControlPingAndShutdown(t *testing.T) {
	b, _ := bridgeFixture(t, gpuGrant)
	s := &forwardService{dir: t.TempDir(), id: "isolated", ssh: b, build: "b1", quit: make(chan struct{})}
	if r := s.control(ControlRequest{Op: OpPing}); !r.OK || r.Build != "b1" || r.Streams != 0 {
		t.Fatalf("ping %+v", r)
	}
	b.mu.Lock()
	b.sessions["s1"] = &bridgeConn{}
	b.mu.Unlock()
	if r := s.control(ControlRequest{Op: OpShutdown}); !r.OK || !r.Busy || r.Streams != 1 {
		t.Fatalf("busy shutdown %+v", r)
	}
	select {
	case <-s.quitChan():
		t.Fatal("quit with a live stream")
	default:
	}
	b.mu.Lock()
	delete(b.sessions, "s1")
	b.mu.Unlock()
	for range 2 { // a repeated request must not close twice
		if r := s.control(ControlRequest{Op: OpShutdown}); !r.OK || r.Busy {
			t.Fatalf("shutdown %+v", r)
		}
	}
	select {
	case <-s.quitChan():
	default:
		t.Fatal("quit not closed")
	}
}

func TestFindReaperProcess(t *testing.T) {
	uid := os.Getuid()
	out := []byte(strings.Join([]string{
		"  10   10 " + strconv.Itoa(uid) + " /usr/bin/agentbox __reaper-spawn cid",
		"  11   10 " + strconv.Itoa(uid+1) + " /usr/bin/agentbox __reaper cid",
		"  12   12 " + strconv.Itoa(uid) + " /home/u/.local/bin/agentbox __reaper other",
		"  13   13 " + strconv.Itoa(uid) + " /home/u/.local/bin/agentbox __reaper cid",
		"garbage",
	}, "\n"))
	p, ok := findReaper(parseProcs(out), Info{ID: "cid", Name: "ws"})
	if !ok || p.pid != 13 || p.pgid != 13 {
		t.Fatal(p, ok)
	}
	if _, ok := findReaper(parseProcs(out), Info{ID: "nope", Name: "ws"}); ok {
		t.Fatal("matched another container")
	}
}

func TestSignalLegacyReaperTermsGroup(t *testing.T) {
	c := splitFixture(t)
	f := startFakeReaper(t, c, func(string) *ControlReply { return nil })
	oldList, oldSig := listProcs, signalGroup
	t.Cleanup(func() { listProcs, signalGroup = oldList, oldSig })
	listProcs = func() ([]reaperProc, error) {
		return []reaperProc{{pid: 4242, pgid: 4240, uid: os.Getuid(), args: []string{"agentbox", "__reaper", "cid"}}}, nil
	}
	var sigs []string
	signalGroup = func(pgid, pid int, sig syscall.Signal) error {
		sigs = append(sigs, strconv.Itoa(pgid)+"/"+strconv.Itoa(pid)+"/"+sig.String())
		f.stop()
		return nil
	}
	if err := signalLegacyReaper(c, filepath.Join(c.RunDir(), reaperLockName)); err != nil {
		t.Fatal(err)
	}
	if len(sigs) != 1 || sigs[0] != "4240/4242/terminated" {
		t.Fatalf("signals %v", sigs)
	}
}
