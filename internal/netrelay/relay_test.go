package netrelay

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

// pair runs a relay on one end of an in-memory pipe and a session on the
// other.
func pair(t *testing.T, serverIdle, sessionIdle time.Duration) (*Session, net.Conn, <-chan error) {
	t.Helper()
	a, b := net.Pipe()
	errc := make(chan error, 1)
	go func() { errc <- Server{IdleTimeout: serverIdle}.Serve(context.Background(), a) }()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	s, err := NewSession(ctx, b, sessionIdle)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s, b, errc
}

func tcpListen(t *testing.T) net.Listener {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	return l
}

func port(a net.Addr) uint32 { return uint32(a.(*net.TCPAddr).Port) }

func echo(l net.Listener) {
	for {
		c, err := l.Accept()
		if err != nil {
			return
		}
		go func() {
			io.Copy(c, c)
			c.(*net.TCPConn).CloseWrite()
			c.Close()
		}()
	}
}

func waitErr(t *testing.T, errc <-chan error, d time.Duration) error {
	t.Helper()
	select {
	case err := <-errc:
		return err
	case <-time.After(d):
		t.Fatalf("relay still running after %v", d)
		return nil
	}
}

func TestConcurrentStreams(t *testing.T) {
	s, _, _ := pair(t, -1, 0)
	l := tcpListen(t)
	go echo(l)
	var wg sync.WaitGroup
	errs := make(chan error, 16)
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c, err := s.Dial(context.Background(), "127.0.0.1", port(l.Addr()))
			if err != nil {
				errs <- err
				return
			}
			defer c.Close()
			want := make([]byte, 3<<20+i)
			rand.Read(want)
			go func() {
				c.Write(want)
				c.(interface{ CloseWrite() error }).CloseWrite()
			}()
			got, err := io.ReadAll(c)
			if err != nil || !bytes.Equal(got, want) {
				errs <- fmt.Errorf("stream %d: %d bytes, err %v", i, len(got), err)
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	waitIdle(t, s)
}

func waitIdle(t *testing.T, s *Session) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for s.Active() != 0 {
		if time.Now().After(deadline) {
			t.Fatalf("session still has %d active entries", s.Active())
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestDialAddrsAndErrors(t *testing.T) {
	s, _, _ := pair(t, -1, 0)
	l := tcpListen(t)
	accepted := make(chan net.Conn, 1)
	go func() { c, _ := l.Accept(); accepted <- c }()
	c, err := s.Dial(context.Background(), "127.0.0.1", port(l.Addr()))
	if err != nil {
		t.Fatal(err)
	}
	peer := <-accepted
	defer peer.Close()
	if c.RemoteAddr().String() != l.Addr().String() || c.LocalAddr().String() != peer.RemoteAddr().String() {
		t.Errorf("addrs %v→%v, peer %v→%v", c.LocalAddr(), c.RemoteAddr(), peer.RemoteAddr(), peer.LocalAddr())
	}
	if _, ok := c.RemoteAddr().(*net.TCPAddr); !ok {
		t.Errorf("RemoteAddr type %T", c.RemoteAddr())
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	if err := c.Close(); !errors.Is(err, net.ErrClosed) {
		t.Errorf("second Close: %v", err)
	}
	if _, err := c.Read(make([]byte, 1)); !errors.Is(err, net.ErrClosed) {
		t.Errorf("Read after Close: %v", err)
	}
	// The relay closes its end of the TCP connection.
	peer.SetReadDeadline(time.Now().Add(5 * time.Second))
	if n, err := peer.Read(make([]byte, 1)); n != 0 || err != io.EOF {
		t.Errorf("peer read after Close: %d %v", n, err)
	}

	closed := tcpListen(t)
	p := port(closed.Addr())
	closed.Close()
	if _, err := s.Dial(context.Background(), "127.0.0.1", p); err == nil || !strings.Contains(err.Error(), "refused") {
		t.Errorf("dial closed port: %v", err)
	}
	if _, err := s.Dial(context.Background(), "127.0.0.1", 70000); err == nil {
		t.Error("dial port 70000 succeeded")
	}
	waitIdle(t, s)
}

func TestHalfClose(t *testing.T) {
	s, _, _ := pair(t, -1, 0)
	l := tcpListen(t)
	// Target reads to EOF, then answers and closes.
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				n, _ := io.Copy(io.Discard, c)
				fmt.Fprintf(c, "got %d", n)
				c.Close()
			}()
		}
	}()
	c, err := s.Dial(context.Background(), "127.0.0.1", port(l.Addr()))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.Write(make([]byte, 100000))
	if err := c.(interface{ CloseWrite() error }).CloseWrite(); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Write([]byte("x")); err == nil {
		t.Error("Write after CloseWrite succeeded")
	}
	got, err := io.ReadAll(c)
	if err != nil || string(got) != "got 100000" {
		t.Fatalf("got %q, %v", got, err)
	}

	// Target half-closes first; the client can still write.
	l2 := tcpListen(t)
	go func() {
		c, err := l2.Accept()
		if err != nil {
			return
		}
		c.Write([]byte("hello"))
		c.(*net.TCPConn).CloseWrite()
		io.ReadAll(c)
		c.Close()
	}()
	c2, err := s.Dial(context.Background(), "127.0.0.1", port(l2.Addr()))
	if err != nil {
		t.Fatal(err)
	}
	defer c2.Close()
	got, err = io.ReadAll(c2)
	if err != nil || string(got) != "hello" {
		t.Fatalf("got %q, %v", got, err)
	}
	if _, err := c2.Write([]byte("after eof")); err != nil {
		t.Fatalf("write after peer EOF: %v", err)
	}
}

func TestListen(t *testing.T) {
	s, _, _ := pair(t, -1, 0)
	ln, err := s.Listen(context.Background(), "127.0.0.1", 0)
	if err != nil {
		t.Fatal(err)
	}
	p := port(ln.Addr())
	if p == 0 {
		t.Fatalf("listener addr %v", ln.Addr())
	}
	for i := 0; i < 3; i++ {
		d, err := net.Dial("tcp", ln.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		c, err := ln.Accept()
		if err != nil {
			t.Fatal(err)
		}
		if c.RemoteAddr().String() != d.LocalAddr().String() || c.LocalAddr().String() != d.RemoteAddr().String() {
			t.Errorf("accepted %v←%v, dialer %v→%v", c.LocalAddr(), c.RemoteAddr(), d.LocalAddr(), d.RemoteAddr())
		}
		fmt.Fprintf(d, "ping %d", i)
		d.(*net.TCPConn).CloseWrite()
		b, _ := io.ReadAll(c)
		if string(b) != fmt.Sprintf("ping %d", i) {
			t.Errorf("accepted read %q", b)
		}
		c.Write([]byte("pong"))
		c.Close()
		b, _ = io.ReadAll(d)
		if string(b) != "pong" {
			t.Errorf("dialer read %q", b)
		}
		d.Close()
	}
	if _, err := s.Listen(context.Background(), "127.0.0.1", p); err == nil {
		t.Error("second listen on a busy port succeeded")
	}
	done := make(chan error, 1)
	go func() { _, err := ln.Accept(); done <- err }()
	ln.Close()
	if err := <-done; !errors.Is(err, net.ErrClosed) {
		t.Errorf("Accept after Close: %v", err)
	}
	waitIdle(t, s)
	if c, err := net.DialTimeout("tcp", ln.Addr().String(), time.Second); err == nil {
		c.Close()
		t.Error("relay listener still accepts after Close")
	}
}

// TestEOFEndsRelay: end of input closes every stream and listener at once,
// even with a half-closed stream whose target never finishes.
func TestEOFEndsRelay(t *testing.T) {
	s, _, errc := pair(t, -1, 0)
	l := tcpListen(t)
	closing := make(chan struct{})
	targetClosed := make(chan struct{})
	go func() {
		c, err := l.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		io.Copy(io.Discard, c) // the host half-closed: EOF here
		// Never close: a relay waiting for this would hang. Probe with
		// writes until the relay has closed its end.
		<-closing
		for i := 0; i < 500; i++ {
			if _, err := c.Write([]byte("x")); err != nil {
				close(targetClosed)
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	}()
	c, err := s.Dial(context.Background(), "127.0.0.1", port(l.Addr()))
	if err != nil {
		t.Fatal(err)
	}
	c.(interface{ CloseWrite() error }).CloseWrite()
	ln, err := s.Listen(context.Background(), "127.0.0.1", 0)
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	s.Close()
	close(closing)
	if err := waitErr(t, errc, 2*time.Second); err != nil {
		t.Fatalf("Serve: %v", err)
	}
	if d := time.Since(start); d > time.Second {
		t.Errorf("relay took %v to end", d)
	}
	select {
	case <-targetClosed:
	case <-time.After(5 * time.Second):
		t.Fatal("target connection not closed")
	}
	if c, err := net.DialTimeout("tcp", ln.Addr().String(), time.Second); err == nil {
		c.Close()
		t.Error("relay listener survived end of input")
	}
	if _, err := c.Read(make([]byte, 1)); !errors.Is(err, ErrSessionClosed) {
		t.Errorf("Read after session end: %v", err)
	}
	if _, err := ln.Accept(); !errors.Is(err, ErrSessionClosed) {
		t.Errorf("Accept after session end: %v", err)
	}
}

func TestServerIdle(t *testing.T) {
	_, _, errc := pair(t, 150*time.Millisecond, 0)
	if err := waitErr(t, errc, 2*time.Second); !errors.Is(err, ErrIdle) {
		t.Fatalf("Serve: %v", err)
	}

	s, _, errc := pair(t, 150*time.Millisecond, 0)
	ln, err := s.Listen(context.Background(), "127.0.0.1", 0)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-errc:
		t.Fatalf("relay ended with a listener: %v", err)
	case <-time.After(400 * time.Millisecond):
	}
	ln.Close()
	if err := waitErr(t, errc, 2*time.Second); !errors.Is(err, ErrIdle) {
		t.Fatalf("Serve: %v", err)
	}
}

func TestSessionIdle(t *testing.T) {
	s, _, errc := pair(t, -1, 150*time.Millisecond)
	l := tcpListen(t)
	go echo(l)
	c, err := s.Dial(context.Background(), "127.0.0.1", port(l.Addr()))
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(300 * time.Millisecond)
	select {
	case <-s.Done():
		t.Fatal("session idled with an open stream")
	default:
	}
	c.Close()
	select {
	case <-s.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("session did not idle out")
	}
	if !errors.Is(s.Err(), ErrIdle) {
		t.Errorf("Err %v", s.Err())
	}
	if err := waitErr(t, errc, 2*time.Second); err != nil {
		t.Errorf("Serve after session idle: %v", err)
	}
	if _, err := s.Dial(context.Background(), "127.0.0.1", port(l.Addr())); !errors.Is(err, ErrSessionClosed) {
		t.Errorf("Dial on ended session: %v", err)
	}
}

// TestFlowControl moves more than the window each way while one side
// stalls; the window checks end the session if either side overruns.
func TestFlowControl(t *testing.T) {
	s, _, _ := pair(t, -1, 0)
	l := tcpListen(t)
	const size = 5 * window
	want := make([]byte, size)
	rand.Read(want)
	got := make(chan []byte, 1)
	go func() {
		c, err := l.Accept()
		if err != nil {
			return
		}
		c.Write(want)
		time.Sleep(300 * time.Millisecond) // stall the upload
		b, _ := io.ReadAll(c)
		got <- b
		c.Close()
	}()
	c, err := s.Dial(context.Background(), "127.0.0.1", port(l.Addr()))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	time.Sleep(300 * time.Millisecond) // stall the download
	rc := c.(*conn)
	rc.mu.Lock()
	buffered := rc.buffered
	rc.mu.Unlock()
	if buffered > window {
		t.Fatalf("buffered %d beyond window", buffered)
	}
	go func() {
		c.Write(want)
		c.(interface{ CloseWrite() error }).CloseWrite()
	}()
	b := make([]byte, size)
	if _, err := io.ReadFull(c, b); err != nil || !bytes.Equal(b, want) {
		t.Fatalf("download: %v", err)
	}
	if up := <-got; !bytes.Equal(up, want) {
		t.Fatalf("upload: %d bytes", len(up))
	}
	select {
	case <-s.Done():
		t.Fatalf("session ended: %v", s.Err())
	default:
	}
}

// fakeRelay drives the host end with hand-written frames.
func fakeRelay(t *testing.T) (*Session, *framer, *bufio.Reader) {
	t.Helper()
	a, b := net.Pipe()
	f := &framer{w: a}
	go f.send(fHello, 0, []byte(helloText))
	s, err := NewSession(context.Background(), b, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close(); a.Close() })
	return s, f, bufio.NewReader(a)
}

func TestWindowOverrunEndsSession(t *testing.T) {
	s, f, r := fakeRelay(t)
	go func() {
		k, id, _, _ := readFrame(r)
		if k != fDial {
			return
		}
		f.send(fDialOK, id, []byte("127.0.0.1:1\n127.0.0.1:2"))
		chunkData := make([]byte, chunk)
		for i := 0; i <= window/chunk; i++ {
			if f.send(fData, id, chunkData) != nil {
				return
			}
		}
		io.Copy(io.Discard, r)
	}()
	c, err := s.Dial(context.Background(), "x", 1)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	select {
	case <-s.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("overrun accepted")
	}
	if !errors.Is(s.Err(), errProtocol) {
		t.Errorf("Err %v", s.Err())
	}
}

func TestDialCancel(t *testing.T) {
	s, f, r := fakeRelay(t)
	frames := make(chan byte, 4)
	go func() {
		for {
			k, id, _, err := readFrame(r)
			if err != nil {
				return
			}
			frames <- k
			if k == fClose {
				// A late answer must be released, not leaked.
				f.send(fDialOK, id, []byte("a\nb"))
			}
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if _, err := s.Dial(ctx, "10.0.0.1", 9); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Dial: %v", err)
	}
	for _, want := range []byte{fDial, fClose, fClose} {
		select {
		case k := <-frames:
			if k != want {
				t.Fatalf("frame %d, want %d", k, want)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("no frame %d", want)
		}
	}
	waitIdle(t, s)
}

func TestDeadlines(t *testing.T) {
	s, _, _ := pair(t, -1, 0)
	l := tcpListen(t)
	go func() {
		c, err := l.Accept()
		if err == nil {
			defer c.Close()
			time.Sleep(time.Second)
		}
	}()
	c, err := s.Dial(context.Background(), "127.0.0.1", port(l.Addr()))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.SetReadDeadline(time.Now().Add(50 * time.Millisecond))
	start := time.Now()
	if _, err := c.Read(make([]byte, 1)); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("Read: %v", err)
	}
	if d := time.Since(start); d > time.Second {
		t.Errorf("deadline fired after %v", d)
	}
	c.SetReadDeadline(time.Time{})
	c.SetWriteDeadline(time.Now().Add(-time.Second))
	if _, err := c.Write([]byte("x")); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Errorf("Write past deadline: %v", err)
	}
}

func TestBadGreeting(t *testing.T) {
	a, b := net.Pipe()
	go func() {
		(&framer{w: a}).send(fHello, 0, []byte(helloPrefix+"99"))
		a.Close()
	}()
	if _, err := NewSession(context.Background(), b, 0); err == nil || !strings.Contains(err.Error(), "99") {
		t.Fatalf("NewSession: %v", err)
	}
	c, d := net.Pipe()
	go func() { c.Write([]byte("agentbox-exec: usage\n")); c.Close() }()
	if _, err := NewSession(context.Background(), d, 0); err == nil {
		t.Fatal("garbage greeting accepted")
	}
}

// TestCloseFlushes: data written before Close reaches the target, as with
// close(2) on a socket.
func TestCloseFlushes(t *testing.T) {
	s, _, _ := pair(t, -1, 0)
	l := tcpListen(t)
	got := make(chan int, 1)
	go func() {
		c, err := l.Accept()
		if err != nil {
			return
		}
		time.Sleep(100 * time.Millisecond)
		n, _ := io.Copy(io.Discard, c)
		got <- int(n)
		c.Close()
	}()
	c, err := s.Dial(context.Background(), "127.0.0.1", port(l.Addr()))
	if err != nil {
		t.Fatal(err)
	}
	c.Write(make([]byte, window))
	c.Close()
	select {
	case n := <-got:
		if n != window {
			t.Fatalf("target read %d bytes, want %d", n, window)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("target not closed")
	}
	waitIdle(t, s)
}
