package netrelay

import (
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"sync"
	"time"
)

// conn is a relayed TCP connection; it implements net.Conn and CloseWrite.
type conn struct {
	s            *Session
	id           uint32
	laddr, raddr net.Addr

	wmu sync.Mutex // serializes Write and CloseWrite

	mu       sync.Mutex
	cond     *sync.Cond
	buf      [][]byte
	buffered int
	credits  int   // consumed bytes not yet returned to the relay
	avail    int   // bytes the relay can still take
	eof      bool  // relay half-closed
	err      error // relay or session dropped the stream
	closed   bool
	wclosed  bool
	rdl, wdl time.Time
	rt, wt   *time.Timer
}

var errWriteClosed = errors.New("netrelay: write after CloseWrite")

func newConn(s *Session, id uint32, la, ra net.Addr) *conn {
	c := &conn{s: s, id: id, laddr: la, raddr: ra, avail: window}
	c.cond = sync.NewCond(&c.mu)
	return c
}

func (c *conn) LocalAddr() net.Addr  { return c.laddr }
func (c *conn) RemoteAddr() net.Addr { return c.raddr }

func expired(t time.Time) bool { return !t.IsZero() && !time.Now().Before(t) }

func (c *conn) Read(p []byte) (int, error) {
	c.mu.Lock()
	for {
		if c.closed {
			c.mu.Unlock()
			return 0, net.ErrClosed
		}
		if c.buffered > 0 {
			break
		}
		if c.eof {
			c.mu.Unlock()
			return 0, io.EOF
		}
		if c.err != nil {
			err := c.err
			c.mu.Unlock()
			return 0, err
		}
		if expired(c.rdl) {
			c.mu.Unlock()
			return 0, os.ErrDeadlineExceeded
		}
		if len(p) == 0 {
			c.mu.Unlock()
			return 0, nil
		}
		c.cond.Wait()
	}
	n := 0
	for n < len(p) && len(c.buf) > 0 {
		k := copy(p[n:], c.buf[0])
		n += k
		if k == len(c.buf[0]) {
			c.buf[0] = nil
			c.buf = c.buf[1:]
		} else {
			c.buf[0] = c.buf[0][k:]
		}
	}
	c.buffered -= n
	c.credits += n
	var grant int
	if c.err == nil && (c.credits >= chunk || c.buffered == 0) {
		grant, c.credits = c.credits, 0
	}
	c.mu.Unlock()
	if grant > 0 {
		c.s.send(fCredit, c.id, u32(uint32(grant)))
	}
	return n, nil
}

func (c *conn) Write(p []byte) (int, error) {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	n := 0
	for len(p) > 0 {
		c.mu.Lock()
		for c.avail == 0 && !c.closed && c.err == nil && !expired(c.wdl) {
			c.cond.Wait()
		}
		var err error
		switch {
		case c.closed:
			err = net.ErrClosed
		case c.wclosed:
			err = errWriteClosed
		case c.err != nil:
			err = c.err
		case expired(c.wdl):
			err = os.ErrDeadlineExceeded
		}
		if err != nil {
			c.mu.Unlock()
			return n, err
		}
		k := min(c.avail, chunk, len(p))
		c.avail -= k
		c.mu.Unlock()
		if err := c.s.send(fData, c.id, p[:k]); err != nil {
			return n, err
		}
		n += k
		p = p[k:]
	}
	return n, nil
}

// CloseWrite half-closes the connection: the relay shuts down writing to
// the target, reads continue.
func (c *conn) CloseWrite() error {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return net.ErrClosed
	}
	if c.err != nil || c.wclosed {
		err := c.err
		c.mu.Unlock()
		return err
	}
	c.wclosed = true
	c.mu.Unlock()
	return c.s.send(fEOF, c.id, nil)
}

func (c *conn) Close() error {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return net.ErrClosed
	}
	c.closed = true
	c.buf, c.buffered = nil, 0
	c.stopTimers()
	c.cond.Broadcast()
	c.mu.Unlock()
	if c.s.release(c.id, false) {
		c.s.send(fClose, c.id, nil)
	}
	return nil
}

func (c *conn) stopTimers() {
	if c.rt != nil {
		c.rt.Stop()
	}
	if c.wt != nil {
		c.wt.Stop()
	}
}

func (c *conn) wake() {
	c.mu.Lock()
	c.cond.Broadcast()
	c.mu.Unlock()
}

func (c *conn) setDeadline(t time.Time, read, write bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	arm := func(old *time.Timer) *time.Timer {
		if old != nil {
			old.Stop()
		}
		if t.IsZero() || c.closed {
			return nil
		}
		return time.AfterFunc(time.Until(t), c.wake)
	}
	if read {
		c.rdl = t
		c.rt = arm(c.rt)
	}
	if write {
		c.wdl = t
		c.wt = arm(c.wt)
	}
	c.cond.Broadcast()
}

func (c *conn) SetDeadline(t time.Time) error      { c.setDeadline(t, true, true); return nil }
func (c *conn) SetReadDeadline(t time.Time) error  { c.setDeadline(t, true, false); return nil }
func (c *conn) SetWriteDeadline(t time.Time) error { c.setDeadline(t, false, true); return nil }

// push queues relay data; more than the window is a protocol violation.
func (c *conn) push(b []byte, eof bool) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if eof {
		c.eof = true
	} else if c.buffered+c.credits+len(b) > window {
		return fmt.Errorf("%w: window overflow", errProtocol)
	} else if !c.closed {
		c.buf = append(c.buf, b)
		c.buffered += len(b)
	}
	c.cond.Broadcast()
	return nil
}

func (c *conn) credit(v int) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if v <= 0 || v > window-c.avail {
		return fmt.Errorf("%w: credit overflow", errProtocol)
	}
	c.avail += v
	c.cond.Broadcast()
	return nil
}

// reset marks the stream dropped by the relay or the session. Buffered
// data stays readable; after a half-close Read still ends with io.EOF.
func (c *conn) reset(err error) {
	c.mu.Lock()
	if c.err == nil {
		c.err = err
	}
	c.cond.Broadcast()
	c.mu.Unlock()
}

// listener is a relay-side listener; it implements net.Listener.
type listener struct {
	s    *Session
	id   uint32
	addr net.Addr

	mu     sync.Mutex
	cond   *sync.Cond
	q      []*conn
	err    error
	closed bool
}

func newListener(s *Session, id uint32, a net.Addr) *listener {
	l := &listener{s: s, id: id, addr: a}
	l.cond = sync.NewCond(&l.mu)
	return l
}

func (l *listener) Addr() net.Addr { return l.addr }

func (l *listener) Accept() (net.Conn, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for len(l.q) == 0 && l.err == nil {
		l.cond.Wait()
	}
	if len(l.q) > 0 && !l.closed {
		c := l.q[0]
		l.q[0] = nil
		l.q = l.q[1:]
		return c, nil
	}
	return nil, l.err
}

func (l *listener) Close() error {
	l.mu.Lock()
	if l.closed {
		l.mu.Unlock()
		return net.ErrClosed
	}
	l.closed = true
	l.err = net.ErrClosed
	q := l.q
	l.q = nil
	l.cond.Broadcast()
	l.mu.Unlock()
	if l.s.release(l.id, true) {
		l.s.send(fUnlisten, l.id, nil)
	}
	for _, c := range q {
		c.Close()
	}
	return nil
}

// push queues an accepted connection; called with the session lock held.
func (l *listener) push(c *conn) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.err != nil || len(l.q) >= backlog {
		return false
	}
	l.q = append(l.q, c)
	l.cond.Broadcast()
	return true
}

// fail ends Accept after the relay or the session dropped the listener.
// Queued connections still drain.
func (l *listener) fail(err error) {
	l.mu.Lock()
	if l.err == nil {
		l.err = err
	}
	l.cond.Broadcast()
	l.mu.Unlock()
}
