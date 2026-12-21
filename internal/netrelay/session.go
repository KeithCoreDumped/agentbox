package netrelay

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"sync"
	"time"
)

// Session is the host end of one running relay.
type Session struct {
	f         *framer
	rw        io.Closer
	mu        sync.Mutex
	conns     map[uint32]*conn
	listeners map[uint32]*listener
	waits     map[uint32]chan reply
	next      uint32
	done      chan struct{}
	err       error
	idle      time.Duration
	idleTimer *time.Timer
}

type reply struct {
	kind byte
	b    []byte
	c    *conn
	l    *listener
}

// NewSession waits for the relay's greeting on rw and starts serving it.
// With idle > 0 the session closes itself (and rw) after that long without
// streams, listeners or pending requests.
func NewSession(ctx context.Context, rw io.ReadWriteCloser, idle time.Duration) (*Session, error) {
	r := bufio.NewReaderSize(rw, 64<<10)
	hello := make(chan error, 1)
	go func() {
		k, _, b, err := readFrame(r)
		if err == nil && (k != fHello || !strings.HasPrefix(string(b), helloPrefix)) {
			err = fmt.Errorf("%w: no relay greeting", errProtocol)
		} else if err == nil && string(b) != helloText {
			err = fmt.Errorf("netrelay: relay speaks %q, want %q", b, helloText)
		}
		hello <- err
	}()
	select {
	case err := <-hello:
		if err != nil {
			rw.Close()
			return nil, err
		}
	case <-ctx.Done():
		rw.Close()
		<-hello
		return nil, ctx.Err()
	}
	s := &Session{
		f:         &framer{w: rw},
		rw:        rw,
		conns:     map[uint32]*conn{},
		listeners: map[uint32]*listener{},
		waits:     map[uint32]chan reply{},
		done:      make(chan struct{}),
		idle:      idle,
	}
	if idle > 0 {
		s.idleTimer = time.AfterFunc(idle, s.idleCheck)
	}
	go func() { s.shutdown(s.readLoop(r)) }()
	return s, nil
}

// Done is closed when the session has ended.
func (s *Session) Done() <-chan struct{} { return s.done }

// Err reports why the session ended; nil while it runs.
func (s *Session) Err() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.err
}

// Close ends the session: the relay sees end of input and exits, and all
// streams and listeners of this session fail.
func (s *Session) Close() error {
	s.shutdown(ErrSessionClosed)
	return nil
}

// Active counts streams, listeners and pending requests.
func (s *Session) Active() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.active()
}

func (s *Session) active() int { return len(s.conns) + len(s.listeners) + len(s.waits) }

func (s *Session) touch() {
	if s.idleTimer == nil || s.err != nil {
		return
	}
	if s.active() == 0 {
		s.idleTimer.Reset(s.idle)
	} else {
		s.idleTimer.Stop()
	}
}

func (s *Session) idleCheck() {
	s.mu.Lock()
	idle := s.active() == 0
	s.mu.Unlock()
	if idle {
		s.shutdown(ErrIdle)
	}
}

func (s *Session) shutdown(err error) {
	if err == nil || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, os.ErrClosed) || errors.Is(err, net.ErrClosed) {
		err = ErrSessionClosed
	}
	s.mu.Lock()
	if s.err != nil {
		s.mu.Unlock()
		return
	}
	s.err = err
	if s.idleTimer != nil {
		s.idleTimer.Stop()
	}
	conns, listeners := s.conns, s.listeners
	s.conns, s.listeners, s.waits = map[uint32]*conn{}, map[uint32]*listener{}, map[uint32]chan reply{}
	close(s.done)
	s.mu.Unlock()
	s.rw.Close()
	for _, c := range conns {
		c.reset(ErrSessionClosed)
	}
	for _, l := range listeners {
		l.fail(ErrSessionClosed)
	}
}

func (s *Session) send(kind byte, id uint32, b []byte) error {
	err := s.f.send(kind, id, b)
	if err != nil {
		go s.shutdown(err)
		return ErrSessionClosed
	}
	return nil
}

// request sends a dial or listen and waits for the relay's answer.
func (s *Session) request(ctx context.Context, kind byte, host string, port uint32) (reply, error) {
	if err := checkTarget(host, port); err != nil {
		return reply{}, err
	}
	ch := make(chan reply, 1)
	s.mu.Lock()
	if s.err != nil {
		s.mu.Unlock()
		return reply{}, ErrSessionClosed
	}
	s.next = (s.next + 1) &^ relayIDBit
	if s.next == 0 {
		s.next = 1
	}
	id := s.next
	s.waits[id] = ch
	s.touch()
	s.mu.Unlock()
	if err := s.send(kind, id, addrPayload(host, port)); err != nil {
		return reply{}, err
	}
	select {
	case r := <-ch:
		return r, nil
	case <-s.done:
		select {
		case r := <-ch:
			return r, nil
		default:
		}
		return reply{}, ErrSessionClosed
	case <-ctx.Done():
	}
	s.mu.Lock()
	_, pending := s.waits[id]
	delete(s.waits, id)
	s.touch()
	s.mu.Unlock()
	if pending {
		// A late answer for an unknown id is released by readLoop; this
		// also cancels a dial still in progress.
		if kind == fDial {
			s.send(fClose, id, nil)
		}
		return reply{}, ctx.Err()
	}
	select {
	case r := <-ch:
		if r.c != nil {
			r.c.Close()
		}
		if r.l != nil {
			r.l.Close()
		}
	case <-s.done:
	}
	return reply{}, ctx.Err()
}

// Dial connects to host:port from inside the target network namespace.
func (s *Session) Dial(ctx context.Context, host string, port uint32) (net.Conn, error) {
	r, err := s.request(ctx, fDial, host, port)
	if err != nil {
		return nil, err
	}
	if r.c == nil {
		return nil, &net.OpError{Op: "dial", Net: "tcp", Err: errors.New(string(r.b))}
	}
	return r.c, nil
}

// Listen listens on host:port inside the target network namespace; host ""
// listens on all addresses and port 0 picks a free port.
func (s *Session) Listen(ctx context.Context, host string, port uint32) (net.Listener, error) {
	r, err := s.request(ctx, fListen, host, port)
	if err != nil {
		return nil, err
	}
	if r.l == nil {
		return nil, &net.OpError{Op: "listen", Net: "tcp", Err: errors.New(string(r.b))}
	}
	return r.l, nil
}

// answer hands a reply to its waiter; false means nobody waits for it.
func (s *Session) answer(id uint32, r reply) bool {
	s.mu.Lock()
	ch, ok := s.waits[id]
	delete(s.waits, id)
	if ok {
		if r.c != nil {
			s.conns[id] = r.c
		}
		if r.l != nil {
			s.listeners[id] = r.l
		}
	}
	s.touch()
	s.mu.Unlock()
	if ok {
		ch <- r
	}
	return ok
}

func (s *Session) stream(id uint32) *conn {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.conns[id]
}

// readLoop never writes itself: a read loop blocked on writing could
// deadlock against the relay's.
func (s *Session) readLoop(r *bufio.Reader) error {
	for {
		k, id, b, err := readFrame(r)
		if err != nil {
			return err
		}
		switch k {
		case fDialOK:
			la, ra := splitAddrs(b)
			c := newConn(s, id, la, ra)
			if !s.answer(id, reply{kind: k, c: c}) {
				go s.send(fClose, id, nil)
			}
		case fListenOK:
			l := newListener(s, id, parseAddr(string(b)))
			if !s.answer(id, reply{kind: k, l: l}) {
				go s.send(fUnlisten, id, nil)
			}
		case fDialErr, fListenErr:
			s.answer(id, reply{kind: k, b: b})
		case fAccept:
			if len(b) < 4 || id&relayIDBit == 0 {
				return fmt.Errorf("%w: bad accept", errProtocol)
			}
			lid := uint32FromBytes(b)
			ra, la := splitAddrs(b[4:])
			c := newConn(s, id, la, ra)
			s.mu.Lock()
			l := s.listeners[lid]
			ok := l != nil && s.conns[id] == nil && len(s.conns) < maxStreams && l.push(c)
			if ok {
				s.conns[id] = c
				s.touch()
			}
			s.mu.Unlock()
			if !ok {
				go s.send(fClose, id, nil)
			}
		case fUnlisten:
			s.mu.Lock()
			l := s.listeners[id]
			delete(s.listeners, id)
			s.touch()
			s.mu.Unlock()
			if l != nil {
				l.fail(errors.New("netrelay: listener closed by relay"))
			}
		case fData, fEOF:
			if (k == fData) != (len(b) > 0) {
				return fmt.Errorf("%w: bad stream frame", errProtocol)
			}
			if c := s.stream(id); c != nil {
				if err := c.push(b, k == fEOF); err != nil {
					return err
				}
			}
		case fCredit:
			if len(b) != 4 {
				return fmt.Errorf("%w: bad credit", errProtocol)
			}
			if c := s.stream(id); c != nil {
				if err := c.credit(int(uint32FromBytes(b))); err != nil {
					return err
				}
			}
		case fClose:
			s.mu.Lock()
			c := s.conns[id]
			delete(s.conns, id)
			s.touch()
			s.mu.Unlock()
			if c != nil {
				c.reset(errReset)
			}
		default:
			return fmt.Errorf("%w: unexpected frame %d", errProtocol, k)
		}
	}
}

// release forgets a stream or listener the caller closed; false means the
// relay or the session already dropped it.
func (s *Session) release(id uint32, isListener bool) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	var ok bool
	if isListener {
		_, ok = s.listeners[id]
		delete(s.listeners, id)
	} else {
		_, ok = s.conns[id]
		delete(s.conns, id)
	}
	s.touch()
	return ok
}
