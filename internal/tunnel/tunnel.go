// Package tunnel multiplexes TCP and ssh bridge streams over a Docker exec
// stdio pipe.
package tunnel

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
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
	// Guest-initiated ssh bridge streams and the host's name list
	// (docs/plans/261216-ssh-bridge.md §5.1).
	bridgeOpen   = 11
	bridgeFailed = 12
	names        = 13
	// 2 MiB keeps host→guest throughput off the credit round trip
	// (docs/validation/261216-tunnel-window-throughput.md); maxStreams
	// bounds the worst-case buffer at 256 MiB per direction.
	window     = 2 * 1024 * 1024
	chunk      = 32 * 1024
	maxStreams = 128
)

// Endpoint is one end of a stream. An optional CloseWrite() error carries
// half-close, as on *net.TCPConn and *net.UnixConn.
type Endpoint interface {
	io.Reader
	io.Writer
	io.Closer
}

// BridgeOpener opens the host end of a bridge for an authorized name. A non-nil
// error's message (single line) is sent to the guest verbatim.
type BridgeOpener func(ctx context.Context, name string) (Endpoint, error)

// BridgeSocket and SSHConfigPath are the guest's bridge socket and managed
// ssh config; vars so tests can redirect them.
var (
	BridgeSocket  = "/run/agentbox-ssh/bridge.sock"
	SSHConfigPath = "/etc/ssh/ssh_config.d/agentbox.conf"
)

type frame struct {
	kind byte
	id   uint32
	b    []byte
}
type stream struct {
	conn                Endpoint
	bridge              bool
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
	bridging    int
	opener      BridgeOpener
	ctx         context.Context
	cancel      context.CancelFunc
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
	ctx, cancel := context.WithCancel(context.Background())
	return &mux{in: in, out: out, streams: map[uint32]*stream{}, opening: map[uint32]bool{}, ready: make(chan result, 1), routes: map[uint16]string{}, done: make(chan struct{}), ctx: ctx, cancel: cancel}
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
func (m *mux) add(id uint32, c Endpoint, bridge bool) *stream {
	s := &stream{conn: c, bridge: bridge, available: window}
	s.cond = sync.NewCond(&s.mu)
	m.mu.Lock()
	select {
	case <-m.done:
		m.mu.Unlock()
		return nil
	default:
	}
	if len(m.streams) >= maxStreams || m.streams[id] != nil {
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
			case opened:
				// Guest bridge: the client reads this line before raw bytes.
				if writeAll(c, []byte("ok\n")) != nil {
					return
				}
			case bridgeFailed:
				writeAll(c, []byte("err "+oneLine(string(f.b))+"\n"))
				return
			case half:
				if t, ok := c.(interface{ CloseWrite() error }); ok {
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
		m.cancel()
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
		if k < listen || k > names {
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
					s := m.add(id, c, false)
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
			if m.opening[id] || m.streams[id] != nil {
				m.mu.Unlock()
				return fmt.Errorf("invalid open stream")
			}
			// Host drops lag the guest's, so the cap refuses one stream
			// rather than ending the tunnel.
			if len(m.opening)+len(m.streams) >= maxStreams {
				m.mu.Unlock()
				if e := m.send(failed, id, nil); e != nil {
					return e
				}
				continue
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
				s := m.add(id, c, false)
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
		case bridgeOpen:
			if !m.host {
				return fmt.Errorf("invalid bridge open")
			}
			m.mu.Lock()
			if m.opening[id] || m.streams[id] != nil {
				m.mu.Unlock()
				return fmt.Errorf("invalid open stream")
			}
			msg, name := "", string(b)
			if !validName(name) {
				msg = "invalid ssh name"
			} else if len(m.opening)+len(m.streams) >= maxStreams {
				msg = "ssh bridge unavailable: too many streams"
			}
			if msg != "" {
				m.mu.Unlock()
				if e := m.send(bridgeFailed, id, []byte(msg)); e != nil {
					return e
				}
				continue
			}
			m.opening[id] = true
			m.bridging++
			opener := m.opener
			m.mu.Unlock()
			go m.openBridge(id, name, opener)
		case names:
			if m.host || id != 0 {
				return fmt.Errorf("invalid names")
			}
			m.writeSSHConfig(b)
		default:
			m.mu.Lock()
			s := m.streams[id]
			m.mu.Unlock()
			if s == nil {
				if k == opened && !m.host {
					// The guest end is gone; release the host end.
					if e := m.send(closeStream, id, nil); e != nil {
						return e
					}
				}
				continue
			}
			switch k {
			case opened, bridgeFailed:
				if m.host || (k == opened && len(b) != 0) || (k == bridgeFailed && !s.bridge) {
					return fmt.Errorf("invalid open response")
				}
				s.mu.Lock()
				duplicate := s.started
				s.started = true
				if !duplicate && s.bridge {
					s.q = append(s.q, frame{k, id, b})
					s.cond.Broadcast()
				}
				s.mu.Unlock()
				if duplicate {
					return fmt.Errorf("duplicate open response")
				}
				if k == opened {
					go m.pump(id, s)
				}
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

// ServeGuestWithDiagnostics also serves ssh bridge clients on BridgeSocket;
// a socket failure is logged and TCP forwarding keeps working.
func ServeGuestWithDiagnostics(in io.Reader, out, diagnostics io.Writer) error {
	m := newMux(in, out)
	m.diagnostics = diagnostics
	if l, e := listenBridge(BridgeSocket); e != nil {
		fmt.Fprintf(diagnostics, "tunnel: ssh bridge unavailable: %v\n", e)
	} else {
		defer l.close()
		go m.acceptBridges(l.l)
	}
	return m.run()
}

// SetBridgeOpener installs the host end for guest bridge opens; nil refuses
// all with "ssh bridge unavailable".
func (h *Host) SetBridgeOpener(f BridgeOpener) {
	h.m.mu.Lock()
	h.m.opener = f
	h.m.mu.Unlock()
}

// PushNames sends the granted ssh names; the guest rewrites SSHConfigPath.
func (h *Host) PushNames(list []string) error {
	for _, n := range list {
		if !validName(n) {
			return fmt.Errorf("invalid ssh name %q", n)
		}
	}
	b := []byte(strings.Join(list, "\n"))
	if len(b) > chunk {
		return fmt.Errorf("too many ssh names")
	}
	select {
	case <-h.m.done:
		return io.EOF
	default:
	}
	return h.m.send(names, 0, b)
}

// BridgeStreams counts live and opening bridge streams.
func (h *Host) BridgeStreams() int {
	m := h.m
	m.mu.Lock()
	defer m.mu.Unlock()
	n := m.bridging
	for _, s := range m.streams {
		if s.bridge {
			n++
		}
	}
	return n
}

// openBridge runs the opener off the read loop; ctx ends with the mux.
func (m *mux) openBridge(id uint32, name string, opener BridgeOpener) {
	var c Endpoint
	e := errors.New("ssh bridge unavailable")
	if opener != nil {
		c, e = opener(m.ctx, name)
	}
	m.mu.Lock()
	delete(m.opening, id)
	m.bridging--
	m.mu.Unlock()
	if e != nil {
		m.send(bridgeFailed, id, []byte(oneLine(e.Error())))
		return
	}
	s := m.add(id, c, true)
	if s == nil {
		c.Close()
		m.send(bridgeFailed, id, []byte("ssh bridge unavailable: too many streams"))
		return
	}
	if m.send(opened, id, nil) != nil {
		m.drop(id)
		return
	}
	go m.pump(id, s)
}

// validName is the [[remote]] name rule: lowercase letters, digits, '-', '.'.
func validName(n string) bool {
	if len(n) == 0 || len(n) > 63 {
		return false
	}
	for _, r := range n {
		if !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-' || r == '.') {
			return false
		}
	}
	return true
}

// oneLine keeps an error message to one bounded UTF-8 line.
func oneLine(s string) string {
	s = strings.Join(strings.Fields(strings.ToValidUTF8(s, "?")), " ")
	if len(s) > 1024 {
		s = strings.ToValidUTF8(s[:1024], "")
	}
	if s == "" {
		s = "ssh bridge failed"
	}
	return s
}

const sshConfigHeader = `# Managed by agentbox: lists the ssh names granted to this workspace.
# Rewritten on every session; local edits are overwritten.
# Settings in ~/.ssh/config take precedence over this file.
`

// writeSSHConfig atomically rewrites SSHConfigPath; an empty list removes it.
func (m *mux) writeSSHConfig(b []byte) {
	var list []string
	for _, n := range strings.Split(string(b), "\n") {
		if validName(n) {
			list = append(list, n)
		} else if n != "" && m.diagnostics != nil {
			fmt.Fprintf(m.diagnostics, "tunnel: ignoring invalid ssh name\n")
		}
	}
	e := func() error {
		if len(list) == 0 {
			if e := os.Remove(SSHConfigPath); e != nil && !errors.Is(e, os.ErrNotExist) {
				return e
			}
			return nil
		}
		dir := filepath.Dir(SSHConfigPath)
		if e := os.MkdirAll(dir, 0o755); e != nil {
			return e
		}
		f, e := os.CreateTemp(dir, ".agentbox.conf.*")
		if e != nil {
			return e
		}
		defer os.Remove(f.Name())
		_, e = f.WriteString(sshConfigHeader + "Host " + strings.Join(list, " ") + `
  ProxyCommand /usr/local/bin/agentbox-exec --ssh-bridge %n
  StrictHostKeyChecking no
  UserKnownHostsFile /dev/null
  LogLevel ERROR
  BatchMode yes
`)
		if e == nil {
			e = f.Chmod(0o644)
		}
		if e2 := f.Close(); e == nil {
			e = e2
		}
		if e != nil {
			return e
		}
		return os.Rename(f.Name(), SSHConfigPath)
	}()
	if e != nil && m.diagnostics != nil {
		fmt.Fprintf(m.diagnostics, "tunnel: cannot write ssh config: %v\n", e)
	}
}

type bridgeListener struct {
	l    *net.UnixListener
	path string
	fi   os.FileInfo
}

// listenBridge replaces a stale socket; any container user may connect.
func listenBridge(path string) (*bridgeListener, error) {
	if e := os.MkdirAll(filepath.Dir(path), 0o755); e != nil {
		return nil, e
	}
	if e := os.Remove(path); e != nil && !errors.Is(e, os.ErrNotExist) {
		return nil, e
	}
	l, e := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if e != nil {
		return nil, e
	}
	// A newer tunnel may already own the path when this one exits.
	l.SetUnlinkOnClose(false)
	fi, e := os.Stat(path)
	if e == nil {
		e = os.Chmod(path, 0o666)
	}
	if e != nil {
		l.Close()
		return nil, e
	}
	return &bridgeListener{l, path, fi}, nil
}
func (b *bridgeListener) close() {
	b.l.Close()
	if fi, e := os.Stat(b.path); e == nil && os.SameFile(fi, b.fi) {
		os.Remove(b.path)
	}
}

func (m *mux) acceptBridges(l *net.UnixListener) {
	for {
		c, e := l.AcceptUnix()
		if e != nil {
			return
		}
		go m.bridgeClient(c)
	}
}

// bridgeClient reads "name\n"; the reply line comes from the stream writer.
func (m *mux) bridgeClient(c *net.UnixConn) {
	c.SetReadDeadline(time.Now().Add(10 * time.Second))
	name, e := readLine(c, 256)
	c.SetReadDeadline(time.Time{})
	if e != nil {
		if !errors.Is(e, io.EOF) && !errors.Is(e, io.ErrUnexpectedEOF) {
			writeAll(c, []byte("err invalid ssh name\n"))
		}
		c.Close()
		return
	}
	id := m.next.Add(1)
	if m.add(id, c, true) == nil {
		writeAll(c, []byte("err ssh bridge unavailable: too many streams\n"))
		c.Close()
		return
	}
	if m.send(bridgeOpen, id, []byte(name)) != nil {
		m.drop(id)
	}
}

// readLine reads one '\n'-terminated line byte by byte so no stream bytes
// are consumed past it.
func readLine(r io.Reader, max int) (string, error) {
	var b []byte
	var c [1]byte
	for len(b) <= max {
		if _, e := io.ReadFull(r, c[:]); e != nil {
			return "", e
		}
		if c[0] == '\n' {
			return string(b), nil
		}
		b = append(b, c[0])
	}
	return "", fmt.Errorf("line too long")
}

// BridgeError is the guest's refusal message for a bridge open.
type BridgeError string

func (e BridgeError) Error() string { return string(e) }

// DialBridge connects to the guest bridge socket and requests name. The
// returned conn carries raw bytes; a refusal is a BridgeError.
func DialBridge(socketPath, name string) (net.Conn, error) {
	c, e := net.Dial("unix", socketPath)
	if e != nil {
		return nil, e
	}
	if e = writeAll(c, []byte(name+"\n")); e == nil {
		var line string
		if line, e = readLine(c, 4096); e == nil {
			if line == "ok" {
				return c, nil
			}
			msg, ok := strings.CutPrefix(line, "err ")
			if !ok {
				msg = "ssh bridge: unexpected reply"
			}
			e = BridgeError(msg)
		}
	}
	c.Close()
	return nil, e
}
