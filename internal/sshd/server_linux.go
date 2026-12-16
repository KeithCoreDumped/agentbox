//go:build linux

package sshd

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/crypto/ssh"
)

const defaultGrace = 2 * time.Second

type server struct {
	opts   Options
	conn   *ssh.ServerConn
	reaper *reaper

	mu       sync.Mutex
	sessions map[*session]struct{}
	forwards map[string]net.Listener
	closing  bool
}

// Serve runs one SSH connection over rw until the peer disconnects or
// ctx is cancelled, then performs the disconnect sequence: SIGHUP every
// running session's process group, wait up to Options.Grace, and report
// survivors as detached (log line plus the .detached file). It returns
// after that; survivors are left running.
func Serve(ctx context.Context, rw io.ReadWriteCloser, opts Options) error {
	if opts.Env == nil {
		opts.Env = os.Environ()
	}
	if opts.Log == nil {
		opts.Log = io.Discard
	}
	if opts.Grace <= 0 {
		opts.Grace = defaultGrace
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

	s := &server{
		opts:     opts,
		sessions: map[*session]struct{}{},
		forwards: map[string]net.Listener{},
	}
	if opts.Reap {
		s.reaper = startReaper()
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
		s.dispatch(chans, reqs)
		connDone <- nil
	}()

	var result error
	select {
	case result = <-connDone:
	case <-ctx.Done():
		s.logf("sshd: terminating on signal, disconnecting")
	}
	_ = nc.Close()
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

func (s *server) addSession(ss *session) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closing {
		return false
	}
	s.sessions[ss] = struct{}{}
	return true
}

func (s *server) removeSession(ss *session) {
	s.mu.Lock()
	delete(s.sessions, ss)
	s.mu.Unlock()
}

// disconnect implements plan §6.3: SIGHUP each session group, wait for
// the grace period, list what survived as detached, leave it running.
func (s *server) disconnect() {
	s.mu.Lock()
	s.closing = true
	var running []*session
	for ss := range s.sessions {
		running = append(running, ss)
	}
	for k, l := range s.forwards {
		_ = l.Close()
		delete(s.forwards, k)
	}
	s.mu.Unlock()

	hung := map[int]bool{}
	helpers := map[int]bool{}
	for _, ss := range running {
		if pg := ss.hangup(); pg > 0 {
			hung[pg] = true
		}
		if pid := ss.helperPID(); pid > 0 {
			helpers[pid] = true
		}
	}
	self := os.Getpid()
	if len(running) > 0 {
		deadline := time.Now().Add(s.opts.Grace)
		for time.Now().Before(deadline) && !s.settled(running, hung, helpers) {
			time.Sleep(50 * time.Millisecond)
		}
	}
	alive := map[int]bool{}
	for pid := range helpers {
		if st, ok := readStat(pid); ok && st.state != 'Z' {
			alive[pid] = true
		}
	}
	var detached []DetachedProcess
	for _, p := range liveDescendants(self, alive) {
		cmd := cmdline(p.pid)
		detached = append(detached, DetachedProcess{PID: p.pid, Cmd: cmd})
		s.logf("agentbox: detached process left running after disconnect: pid %d %s", p.pid, cmd)
	}
	s.writeDetached(detached)
}

// settled reports whether every session helper has exited and no
// process of a hung-up group remains.
func (s *server) settled(running []*session, hung, helpers map[int]bool) bool {
	for _, ss := range running {
		if !ss.helperExited() {
			return false
		}
	}
	for _, st := range allStats() {
		if hung[st.pgid] && st.state != 'Z' && !helpers[st.pid] {
			return false
		}
	}
	return true
}

func (s *server) writeDetached(list []DetachedProcess) {
	if s.opts.ExecID == "" || s.opts.DetachedDir == "" || !validExecID(s.opts.ExecID) {
		return
	}
	if list == nil {
		list = []DetachedProcess{}
	}
	b, _ := json.Marshal(list)
	path := filepath.Join(s.opts.DetachedDir, s.opts.ExecID+".detached")
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, append(b, '\n'), 0o600); err != nil {
		s.logf("sshd: cannot write detached list: %v", err)
		return
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		s.logf("sshd: cannot write detached list: %v", err)
	}
}

// validExecID mirrors agentbox-exec's guard: the id must never escape
// the exec dir.
func validExecID(id string) bool {
	if id == "" || len(id) > 128 || strings.Contains(id, "..") {
		return false
	}
	for _, r := range id {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_', r == '.':
		default:
			return false
		}
	}
	return true
}

// startHelper starts a session helper process, through the reaper when
// the server owns all waits.
func (s *server) startHelper(argv []string, attr *os.ProcAttr) (*os.Process, <-chan syscall.WaitStatus, error) {
	startFn := func() (*os.Process, error) { return os.StartProcess(argv[0], argv, attr) }
	if s.reaper != nil {
		return s.reaper.start(startFn)
	}
	p, err := startFn()
	if err != nil {
		return nil, nil, err
	}
	ch := make(chan syscall.WaitStatus, 1)
	go func() {
		st, err := p.Wait()
		if err != nil {
			ch <- syscall.WaitStatus(0xff << 8) // exit 255
			return
		}
		ch <- st.Sys().(syscall.WaitStatus)
	}()
	return p, ch, nil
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

func hostPort(host string, port uint32) string {
	return net.JoinHostPort(host, strconv.FormatUint(uint64(port), 10))
}
