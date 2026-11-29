package tunnel

import (
	"bytes"
	"context"
	"io"
	"net"
	"strconv"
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
	for _, wire := range [][]byte{{99, 0, 0, 0, 0, 0, 0, 0, 0}, {data, 0, 0, 0, 1, 0, 1, 0, 0}, {listen, 0, 0, 0, 0, 0, 0, 0, 4, 0}} {
		if e := ServeGuest(bytes.NewReader(wire), io.Discard); e == nil {
			t.Fatal("invalid frame accepted")
		}
	}
}
