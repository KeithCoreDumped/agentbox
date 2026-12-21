package netrelay

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strconv"
	"sync"
	"syscall"
	"time"
)

// Server is the relay end, run inside the target network namespace.
type Server struct {
	// IdleTimeout ends Serve after this long without streams, listeners or
	// pending dials. Zero means DefaultIdleTimeout; negative disables it.
	IdleTimeout time.Duration
}

// Serve runs a relay with the default idle timeout.
func Serve(ctx context.Context, rw io.ReadWriteCloser) error {
	return Server{}.Serve(ctx, rw)
}

// HostCommand is the hidden host subcommand that serves a relay.
const HostCommand = "__netns-relay"

// GuestFlag is the agentbox-exec flag that serves a relay.
const GuestFlag = "--netns-relay"

// Main serves the relay on stdin/stdout and returns the process exit code;
// it backs `agentbox __netns-relay` and `agentbox-exec --netns-relay`.
func Main() int {
	err := Serve(context.Background(), stdio{})
	if err != nil && !errors.Is(err, ErrIdle) {
		fmt.Fprintf(os.Stderr, "netns-relay: %v\n", err)
		return 1
	}
	return 0
}

type stdio struct{}

func (stdio) Read(b []byte) (int, error)  { return os.Stdin.Read(b) }
func (stdio) Write(b []byte) (int, error) { return os.Stdout.Write(b) }
func (stdio) Close() error {
	os.Stdin.Close()
	return os.Stdout.Close()
}

// Serve relays until the host closes the stream, ctx ends, the stream
// fails or the idle timeout passes. End of input ends the relay at once:
// every stream and listener is closed without waiting for half-closed
// peers, since a relay that outlives its host would keep a helper
// container alive. A clean end of input returns nil; the idle timeout
// returns ErrIdle.
func (sv Server) Serve(ctx context.Context, rw io.ReadWriteCloser) error {
	s := &server{
		f:         &framer{w: rw},
		streams:   map[uint32]*sstream{},
		listeners: map[uint32]net.Listener{},
		dials:     map[uint32]context.CancelFunc{},
		fatal:     make(chan error, 1),
		next:      relayIDBit,
	}
	defer rw.Close()
	defer s.shutdown()
	idle := sv.IdleTimeout
	if idle == 0 {
		idle = DefaultIdleTimeout
	}
	if idle > 0 {
		s.idle = idle
		s.idleTimer = time.AfterFunc(idle, s.idleCheck)
		defer s.idleTimer.Stop()
	}
	if err := s.f.send(fHello, 0, []byte(helloText)); err != nil {
		return err
	}
	go func() { s.fail(s.readLoop(bufio.NewReaderSize(rw, 64<<10))) }()
	select {
	case err := <-s.fatal:
		if hostGone(err) {
			return nil
		}
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// hostGone reports an error that only means the host end went away.
func hostGone(err error) bool {
	return errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.ErrClosedPipe) ||
		errors.Is(err, syscall.EPIPE) || errors.Is(err, os.ErrClosed) || errors.Is(err, net.ErrClosed)
}

type server struct {
	f         *framer
	mu        sync.Mutex
	streams   map[uint32]*sstream
	listeners map[uint32]net.Listener
	dials     map[uint32]context.CancelFunc
	next      uint32
	closed    bool
	fatal     chan error
	idle      time.Duration
	idleTimer *time.Timer
}

type item struct {
	b     []byte
	eof   bool
	close bool
}

// closeLinger bounds how long a stream closed by the host may take to
// flush its queued data to a target that does not read.
const closeLinger = 10 * time.Second

// closeStream is a graceful close from the host: data queued before it is
// still written, as with close(2) on a socket, then the connection closes.
func (s *server) closeStream(id uint32) {
	s.mu.Lock()
	st := s.streams[id]
	s.mu.Unlock()
	if st == nil {
		return
	}
	st.mu.Lock()
	st.q = append(st.q, item{close: true})
	st.cond.Broadcast()
	st.mu.Unlock()
	st.c.SetWriteDeadline(time.Now().Add(closeLinger))
	if cr, ok := st.c.(interface{ CloseRead() error }); ok {
		cr.CloseRead()
	}
}

type sstream struct {
	c                   net.Conn
	mu                  sync.Mutex
	cond                *sync.Cond
	q                   []item
	queued              int
	avail               int
	readDone, writeDone bool
	dead                bool
}

func (s *server) fail(err error) {
	select {
	case s.fatal <- err:
	default:
	}
}

func (s *server) send(kind byte, id uint32, b []byte) error {
	err := s.f.send(kind, id, b)
	if err != nil {
		s.fail(err)
	}
	return err
}

func (s *server) active() int { return len(s.streams) + len(s.listeners) + len(s.dials) }

// touch re-arms the idle timer; callers hold s.mu.
func (s *server) touch() {
	if s.idleTimer == nil {
		return
	}
	if s.active() == 0 {
		s.idleTimer.Reset(s.idle)
	} else {
		s.idleTimer.Stop()
	}
}

func (s *server) idleCheck() {
	s.mu.Lock()
	idle := s.active() == 0 && !s.closed
	s.mu.Unlock()
	if idle {
		s.fail(ErrIdle)
	}
}

func (s *server) shutdown() {
	s.mu.Lock()
	s.closed = true
	streams, listeners, dials := s.streams, s.listeners, s.dials
	s.streams, s.listeners, s.dials = map[uint32]*sstream{}, map[uint32]net.Listener{}, map[uint32]context.CancelFunc{}
	s.mu.Unlock()
	for _, cancel := range dials {
		cancel()
	}
	for _, l := range listeners {
		l.Close()
	}
	for _, st := range streams {
		st.kill()
	}
}

func (st *sstream) kill() {
	st.mu.Lock()
	st.dead = true
	st.cond.Broadcast()
	st.mu.Unlock()
	st.c.Close()
}

func (s *server) readLoop(r *bufio.Reader) error {
	for {
		k, id, b, err := readFrame(r)
		if err != nil {
			return err
		}
		switch k {
		case fDial, fListen:
			if id&relayIDBit != 0 || id == 0 {
				return fmt.Errorf("%w: bad request id", errProtocol)
			}
			host, port, err := parseAddrPayload(b)
			if err != nil {
				return err
			}
			// Requests answer from their own goroutines: a read loop
			// blocked on writing could deadlock against the host's.
			if k == fDial {
				s.dial(id, host, port)
			} else {
				go s.listen(id, host, port)
			}
		case fUnlisten:
			s.mu.Lock()
			l := s.listeners[id]
			delete(s.listeners, id)
			s.touch()
			s.mu.Unlock()
			if l != nil {
				l.Close()
			}
		case fData, fEOF:
			if (k == fData) != (len(b) > 0) {
				return fmt.Errorf("%w: bad stream frame", errProtocol)
			}
			s.mu.Lock()
			st := s.streams[id]
			s.mu.Unlock()
			if st == nil {
				continue
			}
			st.mu.Lock()
			if st.queued+len(b) > window || len(st.q) > window {
				st.mu.Unlock()
				return fmt.Errorf("%w: window overflow", errProtocol)
			}
			st.q = append(st.q, item{b: b, eof: k == fEOF})
			st.queued += len(b)
			st.cond.Broadcast()
			st.mu.Unlock()
		case fCredit:
			if len(b) != 4 {
				return fmt.Errorf("%w: bad credit", errProtocol)
			}
			s.mu.Lock()
			st := s.streams[id]
			s.mu.Unlock()
			if st == nil {
				continue
			}
			v := int(uint32FromBytes(b))
			st.mu.Lock()
			if v <= 0 || v > window-st.avail {
				st.mu.Unlock()
				return fmt.Errorf("%w: credit overflow", errProtocol)
			}
			st.avail += v
			st.cond.Broadcast()
			st.mu.Unlock()
		case fClose:
			s.mu.Lock()
			cancel := s.dials[id]
			delete(s.dials, id)
			s.mu.Unlock()
			if cancel != nil {
				cancel()
			} else {
				s.closeStream(id)
			}
		default:
			return fmt.Errorf("%w: unexpected frame %d", errProtocol, k)
		}
	}
}

func uint32FromBytes(b []byte) uint32 {
	return uint32(b[0])<<24 | uint32(b[1])<<16 | uint32(b[2])<<8 | uint32(b[3])
}

func hostPort(host string, port uint32) string {
	return net.JoinHostPort(host, strconv.FormatUint(uint64(port), 10))
}

func (s *server) dial(id uint32, host string, port uint32) {
	s.mu.Lock()
	if s.streams[id] != nil || s.dials[id] != nil || len(s.streams)+len(s.dials) >= maxStreams {
		s.mu.Unlock()
		go s.send(fDialErr, id, []byte("too many streams"))
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), dialTimeout)
	s.dials[id] = cancel
	s.touch()
	s.mu.Unlock()
	go func() {
		defer cancel()
		c, err := (&net.Dialer{}).DialContext(ctx, "tcp", hostPort(host, port))
		s.mu.Lock()
		_, live := s.dials[id]
		delete(s.dials, id)
		if !live || s.closed {
			s.touch()
			s.mu.Unlock()
			if c != nil {
				c.Close()
			}
			return
		}
		if err != nil {
			s.touch()
			s.mu.Unlock()
			s.send(fDialErr, id, []byte(oneLine(err.Error())))
			return
		}
		st := s.add(id, c)
		s.mu.Unlock()
		if s.send(fDialOK, id, []byte(c.LocalAddr().String()+"\n"+c.RemoteAddr().String())) != nil {
			return
		}
		s.start(id, st)
	}()
}

// add registers a stream; callers hold s.mu.
func (s *server) add(id uint32, c net.Conn) *sstream {
	st := &sstream{c: c, avail: window}
	st.cond = sync.NewCond(&st.mu)
	s.streams[id] = st
	s.touch()
	return st
}

func (s *server) listen(id uint32, host string, port uint32) {
	s.mu.Lock()
	n, dup := len(s.listeners), s.listeners[id] != nil
	s.mu.Unlock()
	if dup || n >= maxListeners {
		s.send(fListenErr, id, []byte("too many listeners"))
		return
	}
	l, err := net.Listen("tcp", hostPort(host, port))
	if err != nil {
		s.send(fListenErr, id, []byte(oneLine(err.Error())))
		return
	}
	s.mu.Lock()
	if s.closed || s.listeners[id] != nil {
		s.mu.Unlock()
		l.Close()
		return
	}
	s.listeners[id] = l
	s.touch()
	s.mu.Unlock()
	if s.send(fListenOK, id, []byte(l.Addr().String())) != nil {
		return
	}
	s.accept(id, l)
}

func (s *server) accept(lid uint32, l net.Listener) {
	for {
		c, err := l.Accept()
		if err != nil {
			s.mu.Lock()
			mine := s.listeners[lid] == l
			if mine {
				delete(s.listeners, lid)
				s.touch()
			}
			s.mu.Unlock()
			if mine {
				l.Close()
				s.send(fUnlisten, lid, nil)
			}
			return
		}
		s.mu.Lock()
		if s.closed || s.listeners[lid] != l || len(s.streams)+len(s.dials) >= maxStreams {
			s.mu.Unlock()
			c.Close()
			continue
		}
		s.next++
		if s.next == 0 {
			s.next = relayIDBit
		}
		id := s.next | relayIDBit
		st := s.add(id, c)
		s.mu.Unlock()
		b := append(u32(lid), c.RemoteAddr().String()+"\n"+c.LocalAddr().String()...)
		if s.send(fAccept, id, b) != nil {
			return
		}
		s.start(id, st)
	}
}

// finish releases a stream once; notify tells the host it is gone.
func (s *server) finish(id uint32, notify bool) {
	s.mu.Lock()
	st := s.streams[id]
	delete(s.streams, id)
	s.touch()
	s.mu.Unlock()
	if st == nil {
		return
	}
	st.kill()
	if notify {
		s.send(fClose, id, nil)
	}
}

// start runs the stream's writer (host → conn) and pump (conn → host).
func (s *server) start(id uint32, st *sstream) {
	go func() {
		for {
			st.mu.Lock()
			for len(st.q) == 0 && !st.dead {
				st.cond.Wait()
			}
			if st.dead {
				st.mu.Unlock()
				return
			}
			it := st.q[0]
			st.q[0] = item{}
			st.q = st.q[1:]
			st.mu.Unlock()
			if it.close {
				s.finish(id, false)
				return
			}
			if it.eof {
				if cw, ok := st.c.(interface{ CloseWrite() error }); ok {
					cw.CloseWrite()
				}
				st.mu.Lock()
				st.writeDone = true
				done := st.readDone
				st.mu.Unlock()
				if done {
					s.finish(id, true)
					return
				}
				continue
			}
			if _, err := st.c.Write(it.b); err != nil {
				s.finish(id, true)
				return
			}
			st.mu.Lock()
			st.queued -= len(it.b)
			st.mu.Unlock()
			if s.send(fCredit, id, u32(uint32(len(it.b)))) != nil {
				return
			}
		}
	}()
	go func() {
		buf := make([]byte, chunk)
		for {
			st.mu.Lock()
			for st.avail == 0 && !st.dead {
				st.cond.Wait()
			}
			if st.dead {
				st.mu.Unlock()
				return
			}
			n := min(st.avail, chunk)
			st.mu.Unlock()
			n, err := st.c.Read(buf[:n])
			if n > 0 {
				st.mu.Lock()
				st.avail -= n
				st.mu.Unlock()
				if s.send(fData, id, buf[:n]) != nil {
					return
				}
			}
			if err == io.EOF {
				if s.send(fEOF, id, nil) != nil {
					return
				}
				st.mu.Lock()
				st.readDone = true
				done := st.writeDone
				st.mu.Unlock()
				if done {
					s.finish(id, true)
				}
				return
			}
			if err != nil {
				s.finish(id, true)
				return
			}
		}
	}()
}
