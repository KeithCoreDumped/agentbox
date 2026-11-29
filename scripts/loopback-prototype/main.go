// Stage-0 only: deliberately independent of agentbox's helper and reaper.
package main

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
)

const (
	listen      = 1
	ready       = 2
	open        = 3
	opened      = 4
	data        = 5
	credit      = 6
	half        = 7
	closeStream = 8
	failed      = 9
	window      = 256 * 1024
	chunk       = 32 * 1024
)

type frame struct {
	kind byte
	id   uint32
	b    []byte
}
type stream struct {
	conn                net.Conn
	q                   []frame
	queued              int
	readDone, writeDone bool
	mu                  sync.Mutex
	cond                *sync.Cond
	available           int
	dead                bool
}
type mux struct {
	in      io.Reader
	out     io.Writer
	writeMu sync.Mutex
	mu      sync.Mutex
	streams map[uint32]*stream
	next    atomic.Uint32
	target  string
	port    uint16
	ready   chan uint16
}

func newMux(in io.Reader, out io.Writer) *mux {
	return &mux{in: in, out: out, streams: map[uint32]*stream{}, ready: make(chan uint16, 1)}
}
func (m *mux) send(k byte, id uint32, b []byte) error {
	m.writeMu.Lock()
	defer m.writeMu.Unlock()
	h := make([]byte, 9)
	h[0] = k
	binary.BigEndian.PutUint32(h[1:], id)
	binary.BigEndian.PutUint32(h[5:], uint32(len(b)))
	if _, e := m.out.Write(h); e != nil {
		return e
	}
	_, e := m.out.Write(b)
	return e
}
func number(n uint32) []byte { b := make([]byte, 4); binary.BigEndian.PutUint32(b, n); return b }
func (m *mux) add(id uint32, c net.Conn) *stream {
	s := &stream{conn: c, available: window}
	s.cond = sync.NewCond(&s.mu)
	m.mu.Lock()
	m.streams[id] = s
	m.mu.Unlock()
	go func() {
		defer m.drop(id)
		for {
			s.mu.Lock()
			for len(s.q) == 0 && !s.dead {
				s.cond.Wait()
			}
			if s.dead {
				s.mu.Unlock()
				return
			}
			f := s.q[0]
			s.q[0] = frame{}
			s.q = s.q[1:]
			s.queued -= len(f.b)
			s.mu.Unlock()
			switch f.kind {
			case data:
				if _, e := c.Write(f.b); e != nil {
					return
				}
				if m.send(credit, id, number(uint32(len(f.b)))) != nil {
					return
				}
			case half:
				if t, ok := c.(*net.TCPConn); ok {
					t.CloseWrite()
				}
				s.mu.Lock()
				s.writeDone = true
				finished := s.readDone
				s.mu.Unlock()
				if finished {
					return
				}
			case closeStream, failed:
				return
			}
		}
	}()
	return s
}
func (m *mux) drop(id uint32) {
	m.mu.Lock()
	s := m.streams[id]
	delete(m.streams, id)
	m.mu.Unlock()
	if s != nil {
		s.mu.Lock()
		s.dead = true
		s.cond.Broadcast()
		s.mu.Unlock()
		s.conn.Close()
	}
}
func (m *mux) pump(id uint32, s *stream) {
	b := make([]byte, chunk)
	for {
		s.mu.Lock()
		for s.available == 0 && !s.dead {
			s.cond.Wait()
		}
		if s.dead {
			s.mu.Unlock()
			return
		}
		nmax := min(s.available, len(b))
		s.mu.Unlock()
		n, e := s.conn.Read(b[:nmax])
		if n > 0 {
			s.mu.Lock()
			s.available -= n
			s.mu.Unlock()
			if m.send(data, id, b[:n]) != nil {
				m.drop(id)
				return
			}
		}
		if e != nil {
			if e == io.EOF {
				m.send(half, id, nil)
				s.mu.Lock()
				s.readDone = true
				finished := s.writeDone
				s.mu.Unlock()
				if finished {
					m.drop(id)
				}
			} else {
				m.send(closeStream, id, nil)
				m.drop(id)
			}
			return
		}
	}
}
func (m *mux) run() error {
	defer func() {
		m.mu.Lock()
		ids := make([]uint32, 0, len(m.streams))
		for id := range m.streams {
			ids = append(ids, id)
		}
		m.mu.Unlock()
		for _, id := range ids {
			m.drop(id)
		}
	}()
	for {
		h := make([]byte, 9)
		if _, e := io.ReadFull(m.in, h); e != nil {
			return e
		}
		k := h[0]
		id := binary.BigEndian.Uint32(h[1:])
		n := binary.BigEndian.Uint32(h[5:])
		if n > chunk {
			return fmt.Errorf("oversize frame")
		}
		b := make([]byte, n)
		if _, e := io.ReadFull(m.in, b); e != nil {
			return e
		}
		switch k {
		case listen:
			if len(b) != 4 {
				return fmt.Errorf("bad listen")
			}
			l, e := net.Listen("tcp4", fmt.Sprintf("127.0.0.1:%d", binary.BigEndian.Uint32(b)))
			if e != nil {
				return e
			}
			m.port = uint16(l.Addr().(*net.TCPAddr).Port)
			defer l.Close()
			m.send(ready, 0, number(uint32(m.port)))
			go func() {
				for {
					c, e := l.Accept()
					if e != nil {
						return
					}
					id := m.next.Add(1)
					m.add(id, c)
					m.send(open, id, number(uint32(m.port)))
				}
			}()
		case ready:
			if len(b) != 4 {
				return fmt.Errorf("bad ready")
			}
			m.port = uint16(binary.BigEndian.Uint32(b))
			m.ready <- m.port
		case open:
			if len(b) != 4 || uint16(binary.BigEndian.Uint32(b)) != m.port {
				return fmt.Errorf("unregistered port")
			}
			host, _, e := net.SplitHostPort(m.target)
			if e != nil || !net.ParseIP(host).IsLoopback() {
				return fmt.Errorf("non-loopback target")
			}
			go func() {
				c, e := net.DialTimeout("tcp", m.target, 5*time.Second)
				if e != nil {
					m.send(failed, id, nil)
					return
				}
				s := m.add(id, c)
				m.send(opened, id, nil)
				go m.pump(id, s)
			}()
		default:
			m.mu.Lock()
			s := m.streams[id]
			m.mu.Unlock()
			if s == nil {
				continue
			}
			switch k {
			case opened:
				go m.pump(id, s)
			case credit:
				if len(b) != 4 {
					return fmt.Errorf("bad credit")
				}
				v := int(binary.BigEndian.Uint32(b))
				s.mu.Lock()
				if v > window-s.available {
					s.mu.Unlock()
					return fmt.Errorf("credit overflow")
				}
				s.available += v
				s.cond.Broadcast()
				s.mu.Unlock()
			default:
				s.mu.Lock()
				if s.queued+len(b) > window || len(s.q) > window {
					s.mu.Unlock()
					return fmt.Errorf("stream window overflow")
				}
				s.q = append(s.q, frame{k, id, b})
				s.queued += len(b)
				s.cond.Broadcast()
				s.mu.Unlock()
			}
		}
	}
}

// The fixture accepts HTTP CONNECT, then serves deterministic bulk or SSE bytes.
// This measures the tunnel, not a third-party proxy, TLS implementation or API.
func fixture(c net.Conn) {
	defer c.Close()
	r := bufio.NewReader(c)
	req, e := http.ReadRequest(r)
	if e != nil || req.Method != "CONNECT" {
		return
	}
	io.WriteString(c, "HTTP/1.1 200 Connection Established\r\n\r\n")
	req, e = http.ReadRequest(r)
	if e != nil {
		return
	}
	switch req.URL.Path {
	case "/bulk":
		io.WriteString(c, "HTTP/1.1 200 OK\r\nContent-Length: 104857600\r\n\r\n")
		b := bytes.Repeat([]byte{'x'}, chunk)
		for i := 0; i < 3200; i++ {
			if _, e = c.Write(b); e != nil {
				return
			}
		}
	case "/sse":
		io.WriteString(c, "HTTP/1.1 200 OK\r\nContent-Type: text/event-stream\r\nConnection: close\r\n\r\n")
		for i := 0; ; i++ {
			if _, e = fmt.Fprintf(c, "data: %d\n\n", i); e != nil {
				return
			}
			time.Sleep(time.Second)
		}
	default:
		io.WriteString(c, "HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nok")
	}
}
func connect(addr string) (net.Conn, *bufio.Reader, error) {
	c, e := net.DialTimeout("tcp", addr, 10*time.Second)
	if e != nil {
		return nil, nil, e
	}
	c.SetDeadline(time.Now().Add(40 * time.Minute))
	fmt.Fprint(c, "CONNECT fixture.invalid:443 HTTP/1.1\r\nHost: fixture.invalid:443\r\n\r\n")
	r := bufio.NewReader(c)
	req := &http.Request{Method: "CONNECT"}
	res, e := http.ReadResponse(r, req)
	if e != nil || res.StatusCode != 200 {
		c.Close()
		return nil, nil, fmt.Errorf("CONNECT: %v", e)
	}
	return c, r, nil
}
func get(addr, path string) (int64, error) {
	c, r, e := connect(addr)
	if e != nil {
		return 0, e
	}
	defer c.Close()
	fmt.Fprintf(c, "GET %s HTTP/1.1\r\nHost: fixture.invalid\r\n\r\n", path)
	res, e := http.ReadResponse(r, nil)
	if e != nil {
		return 0, e
	}
	defer res.Body.Close()
	if path != "/bulk" {
		return io.Copy(io.Discard, res.Body)
	}
	var n int64
	b := make([]byte, chunk)
	for {
		k, e := res.Body.Read(b)
		for _, v := range b[:k] {
			if v != 'x' {
				return n, fmt.Errorf("content mismatch")
			}
		}
		n += int64(k)
		if e == io.EOF {
			return n, nil
		}
		if e != nil {
			return n, e
		}
	}
}
func check(e error) {
	if e != nil {
		panic(e)
	}
}
func emit(v any) { check(json.NewEncoder(os.Stdout).Encode(v)) }
func bench(addr string, d time.Duration) {
	start := time.Now()
	n, e := get(addr, "/bulk")
	check(e)
	if n != 104857600 {
		panic("short bulk")
	}
	emit(map[string]any{"bulk_bytes": n, "bulk_seconds": time.Since(start).Seconds()})
	var wg sync.WaitGroup
	errs := make(chan error, 50)
	start = time.Now()
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			n, e := get(addr, "/")
			if e == nil && n != 2 {
				e = fmt.Errorf("short response")
			}
			errs <- e
		}()
	}
	wg.Wait()
	close(errs)
	for e := range errs {
		check(e)
	}
	emit(map[string]any{"concurrent": 50, "seconds": time.Since(start).Seconds()})
	start = time.Now()
	for i := 0; i < 100; i++ {
		c, _, e := connect(addr)
		check(e)
		c.Close()
	}
	emit(map[string]any{"connect_mean_ms": float64(time.Since(start).Microseconds()) / 100000})
	if d == 0 {
		return
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		c, r, e := connect(addr)
		check(e)
		defer c.Close()
		fmt.Fprint(c, "GET /sse HTTP/1.1\r\nHost: fixture.invalid\r\n\r\n")
		res, e := http.ReadResponse(r, nil)
		check(e)
		scan := bufio.NewScanner(res.Body)
		start := time.Now()
		count := 0
		for time.Since(start) < d {
			if !scan.Scan() {
				panic("SSE ended early")
			}
			if len(scan.Text()) > 0 {
				if scan.Text() != fmt.Sprintf("data: %d", count) {
					panic("SSE sequence")
				}
				count++
			}
		}
		emit(map[string]any{"sse_seconds": time.Since(start).Seconds(), "events": count})
	}()
	c, r, e := connect(addr)
	check(e)
	start = time.Now()
	time.Sleep(d)
	fmt.Fprint(c, "GET / HTTP/1.1\r\nHost: fixture.invalid\r\n\r\n")
	res, e := http.ReadResponse(r, nil)
	check(e)
	b, e := io.ReadAll(res.Body)
	check(e)
	check(c.Close())
	if string(b) != "ok" {
		panic("idle response")
	}
	emit(map[string]any{"idle_connect_seconds": time.Since(start).Seconds()})
	wg.Wait()
}
func main() {
	switch os.Args[1] {
	case "guest":
		check(newMux(os.Stdin, os.Stdout).run())
	case "bench":
		d, e := time.ParseDuration(os.Args[3])
		check(e)
		bench(os.Args[2], d)
	case "host":
		ctr := os.Args[2]
		d := os.Args[3]
		l, e := net.Listen("tcp4", "127.0.0.1:0")
		check(e)
		defer l.Close()
		go func() {
			for {
				c, e := l.Accept()
				if e != nil {
					return
				}
				go fixture(c)
			}
		}()
		cmd := exec.Command("docker", "exec", "-i", ctr, "/tmp/prototype", "guest")
		in, e := cmd.StdinPipe()
		check(e)
		out, e := cmd.StdoutPipe()
		check(e)
		cmd.Stderr = os.Stderr
		check(cmd.Start())
		defer func() { in.Close(); cmd.Process.Kill(); cmd.Wait() }()
		m := newMux(out, in)
		m.target = l.Addr().String()
		go func() {
			if e := m.run(); e != nil {
				fmt.Fprintln(os.Stderr, "tunnel:", e)
			}
		}()
		check(m.send(listen, 0, number(0)))
		select {
		case <-m.ready:
		case <-time.After(20 * time.Second):
			panic("listen timeout")
		}
		emit(map[string]any{"container_port": m.port, "baseline": "host direct CONNECT"})
		bench(m.target, 0)
		b := exec.Command("docker", "exec", ctr, "/tmp/prototype", "bench", net.JoinHostPort("127.0.0.1", strconv.Itoa(int(m.port))), d)
		b.Stdout = os.Stdout
		b.Stderr = os.Stderr
		check(b.Run())
	default:
		panic("guest | host CONTAINER DURATION | bench ADDRESS DURATION")
	}
}
