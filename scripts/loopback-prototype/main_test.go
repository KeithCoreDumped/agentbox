package main

import (
	"bytes"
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
	host, guest := newMux(a, a), newMux(b, b)
	host.target = l.Addr().String()
	go host.run()
	go guest.run()
	if e := host.send(listen, 0, number(0)); e != nil {
		t.Fatal(e)
	}
	select {
	case <-host.ready:
	case <-time.After(time.Second * 10):
		t.Fatal("listen timeout")
	}
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c, e := net.Dial("tcp4", net.JoinHostPort("127.0.0.1", strconv.Itoa(int(host.port))))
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
