package sshd

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"
)

type server struct {
	opts Options
	ctx  context.Context
	conn *ssh.ServerConn

	mu       sync.Mutex
	sessions map[*session]struct{}
	forwards map[string]net.Listener
	closing  bool
	wg       sync.WaitGroup // session goroutines
	connGone chan struct{}  // closed when the transport has ended
}

// Serve runs one SSH connection over rw until the peer disconnects or ctx
// is cancelled, then hands the programs still running to
// Executor.Disconnect and returns once that is done.
func Serve(ctx context.Context, rw io.ReadWriteCloser, opts Options) error {
	if opts.Executor == nil {
		return errors.New("sshd: no executor")
	}
	if opts.Log == nil {
		opts.Log = io.Discard
	}
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return err
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		return err
	}
	cfg := &ssh.ServerConfig{NoClientAuth: true, ServerVersion: "SSH-2.0-agentbox"}
	cfg.AddHostKey(signer)

	sctx, cancel := context.WithCancel(ctx)
	defer cancel()
	s := &server{
		opts:     opts,
		ctx:      sctx,
		sessions: map[*session]struct{}{},
		forwards: map[string]net.Listener{},
		connGone: make(chan struct{}),
	}

	nc, ok := rw.(net.Conn)
	if !ok {
		nc = &rwConn{rw}
	}
	connDone := make(chan error, 1)
	go func() {
		sconn, chans, reqs, err := ssh.NewServerConn(nc, cfg)
		if err != nil {
			connDone <- fmt.Errorf("ssh handshake: %w", err)
			return
		}
		s.mu.Lock()
		s.conn = sconn
		s.mu.Unlock()
		go func() { _ = sconn.Wait(); close(s.connGone) }()
		s.dispatch(chans, reqs)
		connDone <- nil
	}()

	var result error
	select {
	case result = <-connDone:
	case <-ctx.Done():
		s.logf("sshd: terminating on request, disconnecting")
	}
	_ = nc.Close()
	cancel()
	s.disconnect()
	return result
}

func (s *server) logf(format string, args ...any) {
	fmt.Fprintf(s.opts.Log, format+"\n", args...)
}

func (s *server) channel(nch ssh.NewChannel) {
	switch nch.ChannelType() {
	case "session":
		ch, reqs, err := nch.Accept()
		if err != nil {
			return
		}
		ss := &session{s: s, ch: ch}
		ss.serve(reqs)
	case "direct-tcpip":
		s.directTCPIP(nch)
	default:
		_ = nch.Reject(ssh.UnknownChannelType, "unsupported channel type")
	}
}

// dispatch handles global requests in order and starts channels. Like
// sshd, a global request sent before a channel open (ssh -R before the
// session) is handled first: the mux queues messages in arrival order,
// so pending requests are drained before each new channel is started.
func (s *server) dispatch(chans <-chan ssh.NewChannel, reqs <-chan *ssh.Request) {
	drain := func() {
		for {
			select {
			case req, ok := <-reqs:
				if !ok {
					reqs = nil
					return
				}
				s.handleGlobal(req)
			default:
				return
			}
		}
	}
	for chans != nil || reqs != nil {
		select {
		case req, ok := <-reqs:
			if !ok {
				reqs = nil
				continue
			}
			s.handleGlobal(req)
		case nch, ok := <-chans:
			if !ok {
				chans = nil
				continue
			}
			if reqs != nil {
				drain()
			}
			go s.channel(nch)
		}
	}
}

func (s *server) handleGlobal(req *ssh.Request) {
	switch req.Type {
	case "tcpip-forward":
		s.tcpipForward(req)
	case "cancel-tcpip-forward":
		s.cancelTCPIPForward(req)
	default:
		// keepalive@openssh.com, no-more-sessions@openssh.com, ...:
		// failure is what OpenSSH answers for unknown requests.
		if req.WantReply {
			_ = req.Reply(false, nil)
		}
	}
}

// addSession registers a starting session; false once the connection is
// being torn down.
func (s *server) addSession(ss *session) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closing {
		return false
	}
	s.sessions[ss] = struct{}{}
	s.wg.Add(1)
	return true
}

func (s *server) removeSession(ss *session) {
	s.mu.Lock()
	if _, ok := s.sessions[ss]; ok {
		delete(s.sessions, ss)
		s.wg.Done()
	}
	s.mu.Unlock()
}

// disconnect closes the forwards, hands the running programs to the
// executor, and waits (bounded) for the session goroutines to finish
// sending their exit status into the now-closed connection.
func (s *server) disconnect() {
	s.mu.Lock()
	s.closing = true
	var running []Process
	for ss := range s.sessions {
		if p := ss.process(); p != nil {
			running = append(running, p)
		}
	}
	for k, l := range s.forwards {
		_ = l.Close()
		delete(s.forwards, k)
	}
	s.mu.Unlock()

	s.opts.Executor.Disconnect(running)

	done := make(chan struct{})
	go func() { s.wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		s.logf("sshd: sessions still draining after disconnect")
	}
}

// proxy copies both directions with half-close, then closes both ends.
func proxy(c net.Conn, ch ssh.Channel) {
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, _ = io.Copy(ch, c)
		_ = ch.CloseWrite()
	}()
	go func() {
		defer wg.Done()
		_, _ = io.Copy(c, ch)
		if cw, ok := c.(interface{ CloseWrite() error }); ok {
			_ = cw.CloseWrite()
		} else {
			_ = c.Close()
		}
	}()
	wg.Wait()
	_ = c.Close()
	_ = ch.Close()
}

// rwConn adapts an io.ReadWriteCloser (stdio) to net.Conn.
type rwConn struct{ io.ReadWriteCloser }

type stdioAddr struct{}

func (stdioAddr) Network() string { return "stdio" }
func (stdioAddr) String() string  { return "stdio" }

func (rwConn) LocalAddr() net.Addr              { return stdioAddr{} }
func (rwConn) RemoteAddr() net.Addr             { return stdioAddr{} }
func (rwConn) SetDeadline(time.Time) error      { return nil }
func (rwConn) SetReadDeadline(time.Time) error  { return nil }
func (rwConn) SetWriteDeadline(time.Time) error { return nil }

// addrHostPort splits a listener or connection address into host and
// port; non-TCP addresses yield ("127.0.0.1", 0) unless their string
// form is host:port.
func addrHostPort(a net.Addr) (string, uint32) {
	if a == nil {
		return "127.0.0.1", 0
	}
	if t, ok := a.(*net.TCPAddr); ok {
		return t.IP.String(), uint32(t.Port)
	}
	h, p, err := net.SplitHostPort(a.String())
	if err != nil {
		return "127.0.0.1", 0
	}
	n, err := strconv.ParseUint(p, 10, 16)
	if err != nil {
		return h, 0
	}
	return h, uint32(n)
}

// transportGone reports whether the connection is being torn down. A
// channel's request stream also ends when the transport does; give the
// transport a moment to report its end so a dying connection is left to
// Disconnect instead of hanging up each session on its own.
func (s *server) transportGone() bool {
	s.mu.Lock()
	closing := s.closing
	s.mu.Unlock()
	if closing {
		return true
	}
	select {
	case <-s.connGone:
		return true
	case <-s.ctx.Done():
		return true
	case <-time.After(100 * time.Millisecond):
		return false
	}
}
