package tunnel

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// An EOF on the request must still allow the response in the other direction.
// The payload exceeds the window; the upstream deliberately reads small chunks.
func TestHalfCloseAndWindow(t *testing.T) {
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
			go func() {
				defer c.Close()
				b := make([]byte, 1024)
				var n int
				for {
					k, e := c.Read(b)
					n += k
					if e != nil {
						break
					}
				}
				if n == window*2 {
					c.Write([]byte("complete"))
				}
			}()
		}
	}()
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()
	host := NewHost(a, a, a)
	go ServeGuest(b, b)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	port, e := host.Listen(ctx, 0, l.Addr().String())
	if e != nil {
		t.Fatal(e)
	}
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c, e := net.Dial("tcp4", net.JoinHostPort("127.0.0.1", strconv.Itoa(int(port))))
			if e != nil {
				t.Error(e)
				return
			}
			defer c.Close()
			c.SetDeadline(time.Now().Add(20 * time.Second))
			if _, e = c.Write(bytes.Repeat([]byte{'x'}, window*2)); e != nil {
				t.Error(e)
				return
			}
			c.(*net.TCPConn).CloseWrite()
			got, e := io.ReadAll(c)
			if e != nil || string(got) != "complete" {
				t.Errorf("response %q: %v", got, e)
			}
		}()
	}
	wg.Wait()
}

func TestListenConflictAndOpenError(t *testing.T) {
	occupied, e := net.Listen("tcp4", "127.0.0.1:0")
	if e != nil {
		t.Fatal(e)
	}
	defer occupied.Close()
	target := occupied.Addr().String()
	port := uint16(occupied.Addr().(*net.TCPAddr).Port)
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()
	host := NewHost(a, a, a)
	go ServeGuest(b, b)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, e = host.Listen(ctx, port, target); e != ErrPortUnavailable {
		t.Fatalf("conflict: %v", e)
	}
	if _, e = host.Listen(ctx, 0, "192.0.2.1:80"); e == nil {
		t.Fatal("non-loopback accepted")
	}
	occupied.Close()
	port, e = host.Listen(ctx, 0, target)
	if e != nil {
		t.Fatal(e)
	}
	c, e := net.Dial("tcp4", net.JoinHostPort("127.0.0.1", strconv.Itoa(int(port))))
	if e != nil {
		t.Fatal(e)
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(5 * time.Second))
	var buf [1]byte
	if _, e = c.Read(buf[:]); e == nil {
		t.Fatal("OPEN_ERR did not close stream")
	}
	host.Close()
	select {
	case <-host.Done():
	case <-ctx.Done():
		t.Fatal("disconnect did not stop transport")
	}
}
func TestFrameRejection(t *testing.T) {
	for _, wire := range [][]byte{{99, 0, 0, 0, 0, 0, 0, 0, 0}, {0, 0, 0, 0, 0, 0, 0, 0, 0}, {names + 1, 0, 0, 0, 0, 0, 0, 0, 0}, {bridgeOpen, 0, 0, 0, 1, 0, 0, 0, 1, 'a'}, {data, 0, 0, 0, 1, 0, 1, 0, 0}, {listen, 0, 0, 0, 0, 0, 0, 0, 4, 0}} {
		if e := ServeGuest(bytes.NewReader(wire), io.Discard); e == nil {
			t.Fatal("invalid frame accepted")
		}
	}
}

// pipeEnd is a host bridge endpoint: guest bytes go to w, r feeds the guest.
type pipeEnd struct {
	r *io.PipeReader
	w *io.PipeWriter
}

func (p *pipeEnd) Read(b []byte) (int, error)  { return p.r.Read(b) }
func (p *pipeEnd) Write(b []byte) (int, error) { return p.w.Write(b) }
func (p *pipeEnd) CloseWrite() error           { return p.w.Close() }
func (p *pipeEnd) Close() error                { p.r.Close(); return p.w.Close() }

// bridgePair runs a host and a socket-serving guest over io.Pipe pairs.
func bridgePair(t *testing.T) (*Host, string) {
	dir, e := os.MkdirTemp("/tmp", "abxt")
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	sock, conf := BridgeSocket, SSHConfigPath
	BridgeSocket, SSHConfigPath = filepath.Join(dir, "run", "bridge.sock"), filepath.Join(dir, "ssh", "agentbox.conf")
	t.Cleanup(func() { BridgeSocket, SSHConfigPath = sock, conf })
	hr, gw := io.Pipe()
	gr, hw := io.Pipe()
	host := NewHost(hr, hw, hw)
	guestDone := make(chan struct{})
	go func() { ServeGuestWithDiagnostics(gr, gw, io.Discard); gw.Close(); close(guestDone) }()
	t.Cleanup(func() {
		host.Close()
		<-guestDone
		if _, e := os.Stat(BridgeSocket); !errors.Is(e, os.ErrNotExist) {
			t.Errorf("socket not removed: %v", e)
		}
	})
	deadline := time.Now().Add(5 * time.Second)
	for {
		fi, e := os.Stat(BridgeSocket)
		if e == nil {
			if fi.Mode().Perm() != 0o666 {
				t.Fatalf("socket mode %v", fi.Mode())
			}
			return host, BridgeSocket
		}
		if time.Now().After(deadline) {
			t.Fatal("bridge socket not created")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func waitFor(t *testing.T, what string, f func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); !f(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal(what)
		}
	}
}

// Both half-closes propagate, and a multi-window host→guest transfer flows.
func TestBridgeOpenHalfCloseAndWindow(t *testing.T) {
	host, sock := bridgePair(t)
	fromGuest, toHost := io.Pipe()
	fromHost, toGuest := io.Pipe()
	var got string
	host.SetBridgeOpener(func(ctx context.Context, name string) (Endpoint, error) {
		got = name
		return &pipeEnd{fromHost, toHost}, nil
	})
	c, e := DialBridge(sock, "gpu")
	if e != nil {
		t.Fatal(e)
	}
	defer c.Close()
	if got != "gpu" || host.BridgeStreams() != 1 {
		t.Fatalf("name %q streams %d", got, host.BridgeStreams())
	}
	if _, e = c.Write([]byte("hello")); e != nil {
		t.Fatal(e)
	}
	c.(*net.UnixConn).CloseWrite()
	if b, e := io.ReadAll(fromGuest); e != nil || string(b) != "hello" {
		t.Fatalf("host read %q: %v", b, e)
	}
	payload := bytes.Repeat([]byte{'y'}, 2*window+chunk/2)
	go func() { toGuest.Write(payload); toGuest.Close() }()
	c.SetDeadline(time.Now().Add(20 * time.Second))
	if b, e := io.ReadAll(c); e != nil || !bytes.Equal(b, payload) {
		t.Fatalf("guest read %d bytes: %v", len(b), e)
	}
	waitFor(t, "bridge stream not released", func() bool { return host.BridgeStreams() == 0 })
}

func TestBridgeRefusals(t *testing.T) {
	host, sock := bridgePair(t)
	refuse := func(name, want string) {
		t.Helper()
		c, e := DialBridge(sock, name)
		var be BridgeError
		if !errors.As(e, &be) || string(be) != want {
			if c != nil {
				c.Close()
			}
			t.Fatalf("%s: %v, want %q", name, e, want)
		}
	}
	refuse("gpu", "ssh bridge unavailable")
	refuse("GPU", "invalid ssh name")
	refuse("", "invalid ssh name")
	refuse(strings.Repeat("a", 64), "invalid ssh name")
	refuse(strings.Repeat("a", 300), "invalid ssh name")
	host.SetBridgeOpener(func(ctx context.Context, name string) (Endpoint, error) {
		return nil, errors.New("not authorized:\n ask the user to run: agentbox remote check " + name)
	})
	refuse("gpu", "not authorized: ask the user to run: agentbox remote check gpu")
	if n := host.BridgeStreams(); n != 0 {
		t.Fatalf("streams after refusals: %d", n)
	}
}

// A slow opener blocks neither other opens nor shutdown.
func TestBridgeSlowOpener(t *testing.T) {
	host, sock := bridgePair(t)
	cancelled := make(chan struct{})
	host.SetBridgeOpener(func(ctx context.Context, name string) (Endpoint, error) {
		if name == "slow" {
			<-ctx.Done()
			close(cancelled)
			return nil, ctx.Err()
		}
		a, b := net.Pipe()
		go func() { b.Write([]byte("hi")); b.Close() }()
		return a, nil
	})
	slow := make(chan error, 1)
	go func() { _, e := DialBridge(sock, "slow"); slow <- e }()
	waitFor(t, "slow open not pending", func() bool { return host.BridgeStreams() == 1 })
	c, e := DialBridge(sock, "fast")
	if e != nil {
		t.Fatal(e)
	}
	c.SetDeadline(time.Now().Add(5 * time.Second))
	if b, _ := io.ReadAll(c); string(b) != "hi" {
		t.Fatalf("fast read %q", b)
	}
	c.Close()
	host.Close()
	select {
	case <-cancelled:
	case <-time.After(5 * time.Second):
		t.Fatal("opener ctx not cancelled")
	}
	if e := <-slow; e == nil {
		t.Fatal("slow open succeeded")
	}
}

func TestPushNames(t *testing.T) {
	host, _ := bridgePair(t)
	if e := host.PushNames([]string{"gpu", "Bad"}); e == nil {
		t.Fatal("invalid name pushed")
	}
	if e := host.PushNames([]string{"gpu", "cpu2"}); e != nil {
		t.Fatal(e)
	}
	want := `# Managed by agentbox: lists the ssh names granted to this workspace.
# Rewritten on every session; local edits are overwritten.
# Settings in ~/.ssh/config take precedence over this file.
Host gpu cpu2
  ProxyCommand /usr/local/bin/agentbox-exec --ssh-bridge %n
  StrictHostKeyChecking no
  UserKnownHostsFile /dev/null
  LogLevel ERROR
  BatchMode yes
`
	waitFor(t, "config not written", func() bool { b, _ := os.ReadFile(SSHConfigPath); return string(b) == want })
	if fi, e := os.Stat(SSHConfigPath); e != nil || fi.Mode().Perm() != 0o644 {
		t.Fatalf("mode: %v %v", fi, e)
	}
	if e := host.PushNames(nil); e != nil {
		t.Fatal(e)
	}
	waitFor(t, "config not removed", func() bool { _, e := os.Stat(SSHConfigPath); return errors.Is(e, os.ErrNotExist) })
	if ents, _ := os.ReadDir(filepath.Dir(SSHConfigPath)); len(ents) != 0 {
		t.Fatalf("leftover files: %v", ents)
	}
}

func TestDialBridgeMissingSocket(t *testing.T) {
	if _, e := DialBridge(filepath.Join(t.TempDir(), "none.sock"), "gpu"); !errors.Is(e, os.ErrNotExist) {
		t.Fatalf("missing socket: %v", e)
	}
}

func TestMaxStreams(t *testing.T) {
	m := newMux(strings.NewReader(""), io.Discard)
	for i := uint32(1); i <= maxStreams; i++ {
		a, _ := net.Pipe()
		if m.add(i, a, false) == nil {
			t.Fatalf("stream %d refused", i)
		}
	}
	a, _ := net.Pipe()
	if m.add(maxStreams+1, a, true) != nil {
		t.Fatal("stream over cap accepted")
	}
	m.run()
}

// blockEnd never accepts writes until closed.
type blockEnd struct{ closed chan struct{} }

func (b blockEnd) Read([]byte) (int, error)  { <-b.closed; return 0, io.EOF }
func (b blockEnd) Write([]byte) (int, error) { <-b.closed; return 0, io.EOF }
func (b blockEnd) Close() error {
	select {
	case <-b.closed:
	default:
		close(b.closed)
	}
	return nil
}

func wire(k byte, id uint32, b []byte) []byte {
	h := []byte{k, 0, 0, 0, 0, 0, 0, 0, 0}
	copy(h[1:], number(id))
	copy(h[5:], number(uint32(len(b))))
	return append(h, b...)
}

func TestWindowAndCreditOverflow(t *testing.T) {
	var in bytes.Buffer
	for i := 0; i < window/chunk+2; i++ {
		in.Write(wire(data, 1, make([]byte, chunk)))
	}
	m := newMux(&in, io.Discard)
	m.add(1, blockEnd{make(chan struct{})}, false)
	if e := m.run(); e == nil || e.Error() != "stream window overflow" {
		t.Fatalf("window: %v", e)
	}
	m = newMux(bytes.NewReader(wire(credit, 1, number(1))), io.Discard)
	m.add(1, blockEnd{make(chan struct{})}, false)
	if e := m.run(); e == nil || e.Error() != "credit overflow" {
		t.Fatalf("credit: %v", e)
	}
}

// The host refuses a stream over the cap without ending the tunnel.
func TestHostStreamCap(t *testing.T) {
	var in bytes.Buffer
	for i := uint32(1); i <= maxStreams+1; i++ {
		in.Write(wire(bridgeOpen, i, []byte("gpu")))
	}
	in.Write(wire(open, maxStreams+2, number(1)))
	var out bytes.Buffer
	m := newMux(&in, &out)
	m.host = true
	m.routes[1] = "127.0.0.1:1"
	release := make(chan struct{})
	m.opener = func(context.Context, string) (Endpoint, error) { <-release; return nil, errors.New("x") }
	if e := m.run(); e != io.EOF {
		t.Fatalf("run: %v", e)
	}
	m.writeMu.Lock()
	got := append([]byte(nil), out.Bytes()...)
	m.writeMu.Unlock()
	close(release)
	msg := []byte("ssh bridge unavailable: too many streams")
	want := append(wire(bridgeFailed, maxStreams+1, msg), wire(failed, maxStreams+2, nil)...)
	if !bytes.Equal(got, want) {
		t.Fatalf("got %q", got)
	}
}
