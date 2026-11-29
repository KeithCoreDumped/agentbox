// Package tunnel multiplexes TCP streams over a Docker exec stdio pipe.
package tunnel

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"syscall"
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
	listenError = 10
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
	started             bool
	mu                  sync.Mutex
	cond                *sync.Cond
	available           int
	dead                bool
}
type mux struct {
	in          io.Reader
	out         io.Writer
	writeMu     sync.Mutex
	mu          sync.Mutex
	streams     map[uint32]*stream
	opening     map[uint32]bool
	next        atomic.Uint32
	ready       chan result
	host        bool
	routes      map[uint16]string
	pending     string
	opMu        sync.Mutex
	done        chan struct{}
	closer      io.Closer
	diagnostics io.Writer
}

func newMux(in io.Reader, out io.Writer) *mux {
	return &mux{in: in, out: out, streams: map[uint32]*stream{}, opening: map[uint32]bool{}, ready: make(chan result, 1), routes: map[uint16]string{}, done: make(chan struct{})}
}
func (m *mux) send(k byte, id uint32, b []byte) error {
	m.writeMu.Lock()
	defer m.writeMu.Unlock()
	h := make([]byte, 9)
	h[0] = k
	binary.BigEndian.PutUint32(h[1:], id)
	binary.BigEndian.PutUint32(h[5:], uint32(len(b)))
	if e := writeAll(m.out, h); e != nil {
		return e
	}
	return writeAll(m.out, b)
}
func number(n uint32) []byte { b := make([]byte, 4); binary.BigEndian.PutUint32(b, n); return b }
func (m *mux) add(id uint32, c net.Conn) *stream {
	s := &stream{conn: c, available: window}
	s.cond = sync.NewCond(&s.mu)
	m.mu.Lock()
	select {
	case <-m.done:
		m.mu.Unlock()
		return nil
	default:
	}
	if len(m.streams) >= 1024 || m.streams[id] != nil {
		m.mu.Unlock()
		return nil
	}
	m.streams[id] = s
	m.mu.Unlock()
	go func() {
		defer func() {
			m.drop(id)
			select {
			case <-m.done:
				return
			default:
			}
			_ = m.send(closeStream, id, nil)
		}()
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
		if m.closer != nil {
			m.closer.Close()
		}
	}()
	defer func() {
		close(m.done)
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
		if k < listen || k > listenError {
			return fmt.Errorf("unknown frame type")
		}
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
			if m.host || len(b) != 4 || binary.BigEndian.Uint32(b) > 65535 {
				return fmt.Errorf("invalid listen")
			}
			port := uint16(binary.BigEndian.Uint32(b))
			l, e := net.Listen("tcp4", fmt.Sprintf("127.0.0.1:%d", port))
			if e != nil {
				code := uint32(2)
				if errors.Is(e, syscall.EADDRINUSE) || errors.Is(e, syscall.EACCES) {
					code = 1
				}
				if e = m.send(listenError, 0, number(code)); e != nil {
					return e
				}
				continue
			}
			port = uint16(l.Addr().(*net.TCPAddr).Port)
			defer l.Close()
			if e = m.send(ready, 0, number(uint32(port))); e != nil {
				return e
			}
			accept := func(l net.Listener) {
				for {
					c, e := l.Accept()
					if e != nil {
						return
					}
					id := m.next.Add(1)
					s := m.add(id, c)
					if s == nil {
						c.Close()
						continue
					}
					if m.send(open, id, number(uint32(port))) != nil {
						m.drop(id)
					}
				}
			}
			if m.diagnostics != nil {
				fmt.Fprintf(m.diagnostics, "tunnel: listening port=%d\n", port)
			}
			go accept(l)
			if l6, e := net.Listen("tcp6", fmt.Sprintf("[::1]:%d", port)); e == nil {
				defer l6.Close()
				go accept(l6)
			}
		case ready, listenError:
			if !m.host || len(b) != 4 {
				return fmt.Errorf("invalid listen response")
			}
			v := binary.BigEndian.Uint32(b)
			m.mu.Lock()
			if k == ready && v > 0 && v <= 65535 {
				m.routes[uint16(v)] = m.pending
			}
			m.mu.Unlock()
			r := result{port: uint16(v)}
			if k == listenError {
				r.err = ErrListen
				if v == 1 {
					r.err = ErrPortUnavailable
				}
			} else if v == 0 || v > 65535 {
				return fmt.Errorf("invalid port")
			}
			select {
			case m.ready <- r:
			default:
				return fmt.Errorf("unexpected listen response")
			}
		case open:
			if !m.host || len(b) != 4 || binary.BigEndian.Uint32(b) > 65535 {
				return fmt.Errorf("invalid open")
			}
			m.mu.Lock()
			target, ok := m.routes[uint16(binary.BigEndian.Uint32(b))]
			m.mu.Unlock()
			if !ok || !validTarget(target) {
				return fmt.Errorf("unregistered target")
			}
			m.mu.Lock()
			if m.opening[id] || m.streams[id] != nil || len(m.opening)+len(m.streams) >= 1024 {
				m.mu.Unlock()
				return fmt.Errorf("invalid open stream")
			}
			m.opening[id] = true
			m.mu.Unlock()
			go func() {
				defer func() { m.mu.Lock(); delete(m.opening, id); m.mu.Unlock() }()
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				go func() {
					select {
					case <-m.done:
						cancel()
					case <-ctx.Done():
					}
				}()
				c, e := (&net.Dialer{}).DialContext(ctx, "tcp", target)
				if e != nil {
					m.send(failed, id, nil)
					return
				}
				s := m.add(id, c)
				if s == nil {
					c.Close()
					m.send(failed, id, nil)
					return
				}
				if m.send(opened, id, nil) != nil {
					m.drop(id)
					return
				}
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
				if m.host || len(b) != 0 {
					return fmt.Errorf("invalid open response")
				}
				s.mu.Lock()
				duplicate := s.started
				s.started = true
				s.mu.Unlock()
				if duplicate {
					return fmt.Errorf("duplicate open response")
				}
				go m.pump(id, s)
			case credit:
				if len(b) != 4 {
					return fmt.Errorf("bad credit")
				}
				v := int(binary.BigEndian.Uint32(b))
				s.mu.Lock()
				if v <= 0 || v > window-s.available {
					s.mu.Unlock()
					return fmt.Errorf("credit overflow")
				}
				s.available += v
				s.cond.Broadcast()
				s.mu.Unlock()
			default:
				if k != data && k != half && k != closeStream && k != failed {
					return fmt.Errorf("invalid stream frame")
				}
				if k == data && len(b) == 0 {
					return fmt.Errorf("empty data frame")
				}
				if k != data && len(b) != 0 {
					return fmt.Errorf("invalid control payload")
				}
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

type result struct {
	port uint16
	err  error
}

var ErrPortUnavailable = errors.New("tunnel port unavailable")
var ErrListen = errors.New("tunnel listen failed")

func validTarget(target string) bool {
	h, p, e := net.SplitHostPort(target)
	if e != nil || p == "" {
		return false
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}

// Host owns a running multiplexed stdio connection. Listen calls are serialized.
type Host struct{ m *mux }

func NewHost(in io.Reader, out io.Writer, closer io.Closer) *Host {
	m := newMux(in, out)
	m.host = true
	m.closer = closer
	go m.run()
	return &Host{m}
}
func (h *Host) Done() <-chan struct{} { return h.m.done }
func (h *Host) Close() error {
	if h.m.closer != nil {
		return h.m.closer.Close()
	}
	return nil
}
func (h *Host) Listen(ctx context.Context, port uint16, target string) (uint16, error) {
	m := h.m
	finished := make(chan struct{})
	defer close(finished)
	go func() {
		select {
		case <-ctx.Done():
			h.Close()
		case <-finished:
		case <-m.done:
		}
	}()
	m.opMu.Lock()
	defer m.opMu.Unlock()
	if !validTarget(target) {
		return 0, fmt.Errorf("invalid loopback target")
	}
	m.mu.Lock()
	m.pending = target
	m.mu.Unlock()
	if e := m.send(listen, 0, number(uint32(port))); e != nil {
		return 0, e
	}
	select {
	case r := <-m.ready:
		return r.port, r.err
	case <-ctx.Done():
		h.Close()
		return 0, ctx.Err()
	case <-m.done:
		return 0, io.EOF
	}
}
func ServeGuest(in io.Reader, out io.Writer) error { return newMux(in, out).run() }

func writeAll(w io.Writer, b []byte) error {
	for len(b) > 0 {
		n, e := w.Write(b)
		if e != nil {
			return e
		}
		if n == 0 {
			return io.ErrShortWrite
		}
		b = b[n:]
	}
	return nil
}

func ServeGuestWithDiagnostics(in io.Reader, out, diagnostics io.Writer) error {
	m := newMux(in, out)
	m.diagnostics = diagnostics
	return m.run()
}
