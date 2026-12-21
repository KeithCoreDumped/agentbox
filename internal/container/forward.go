package container

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	"github.com/KeithCoreDumped/agentbox/internal/buildid"
	"github.com/KeithCoreDumped/agentbox/internal/rundir"
	"github.com/KeithCoreDumped/agentbox/internal/tunnel"
)

type ProxyForward struct {
	Port       uint16    `json:"port"`
	Target     string    `json:"target"`
	Registered time.Time `json:"registered"`
}
type forwardReply struct {
	Status string `json:"status,omitempty"`
	Port   uint16 `json:"port"`
	Code   int    `json:"code,omitempty"`
	// Error is a fixed reason without proxy targets or values.
	Error string `json:"error,omitempty"`
}

func forwardPath(dir string) string { return filepath.Join(dir, "proxy-forward.json") }
func ProxyForwards(dir string) ([]ProxyForward, error) {
	b, e := rundir.ReadRegularFile(dir, filepath.Base(forwardPath(dir)), 1<<16)
	if errors.Is(e, fs.ErrNotExist) {
		return nil, nil
	}
	if e != nil {
		return nil, e
	}
	var entries []ProxyForward
	e = json.Unmarshal(b, &entries)
	if e == nil && len(entries) > 8 {
		e = fmt.Errorf("invalid proxy registration count")
	}
	if e == nil {
		ports := map[uint16]bool{}
		targets := map[string]bool{}
		for _, entry := range entries {
			if entry.Port == 0 || !loopbackTarget(entry.Target) || ports[entry.Port] || targets[entry.Target] {
				return nil, fmt.Errorf("invalid proxy registry")
			}
			ports[entry.Port] = true
			targets[entry.Target] = true
		}
	}
	return entries, e
}
func saveForwards(dir string, entries []ProxyForward) error {
	b, e := json.Marshal(entries)
	if e != nil {
		return e
	}
	f, e := os.CreateTemp(dir, ".proxy-forward-")
	if e != nil {
		return e
	}
	defer os.Remove(f.Name())
	if _, e = f.Write(b); e != nil {
		f.Close()
		return e
	}
	if e = f.Close(); e != nil {
		return e
	}
	return os.Rename(f.Name(), forwardPath(dir))
}
func loopbackTarget(target string) bool {
	h, p, e := net.SplitHostPort(target)
	n, pe := strconv.Atoi(p)
	if e != nil || pe != nil || n < 1 || n > 65535 {
		return false
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}

// ForwardProxy registers a TCP target. Values and credentials never enter argv.
func ForwardProxy(c Info, target string) (uint16, int, error) {
	if !c.SplitRun() {
		return 0, 92, fmt.Errorf("proxy forwarding requires container replacement; run agentbox upgrade")
	}
	if !loopbackTarget(target) {
		return 0, 92, fmt.Errorf("invalid proxy target")
	}
	if e := ensureReaper(c); e != nil {
		return 0, 92, fmt.Errorf("cannot start proxy reaper")
	}
	deadline := time.Now().Add(15 * time.Second)
	for {
		conn, e := net.DialTimeout("unix", filepath.Join(c.RunDir(), "reaper.sock"), time.Second)
		if e != nil {
			if time.Now().After(deadline) {
				return 0, 92, fmt.Errorf("proxy reaper unavailable")
			}
			time.Sleep(50 * time.Millisecond)
			continue
		}
		conn.SetDeadline(deadline)
		e = json.NewEncoder(conn).Encode(target)
		var r forwardReply
		if e == nil {
			e = json.NewDecoder(conn).Decode(&r)
		}
		conn.Close()
		if e != nil {
			return 0, 92, fmt.Errorf("proxy control failed")
		}
		if r.Code != 0 {
			if r.Error != "" {
				return 0, r.Code, errors.New(r.Error)
			}
			return 0, r.Code, fmt.Errorf("proxy forwarding failed (code %d)", r.Code)
		}
		return r.Port, 0, nil
	}
}

// forwardService locking: reg serializes registration, reconnect and reset,
// which may each wait on Docker and the guest for seconds. mu guards only
// entries, host and closing, and is never held across I/O, so status
// queries and close answer without waiting for an in-flight registration.
// Writers of entries and host hold both; readers hold either.
type forwardService struct {
	reg       sync.Mutex
	mu        sync.Mutex
	dir, id   string
	entries   []ProxyForward
	host      *tunnel.Host
	listener  net.Listener
	nextRetry time.Time
	backoff   time.Duration
	closing   bool
	// ssh is the SSH bridge state (sshbridge.go); nil disables it.
	ssh *sshBridge
	// build identifies the executable serving this reaper (OpPing).
	build string
	// quit closes on an accepted OpShutdown; the reaper loop then exits.
	quit     chan struct{}
	quitOnce sync.Once
}

func newForwardService(c Info) (*forwardService, error) {
	// Containers without the split run layout can see the run root. Never
	// expose a host control endpoint there, even when their old helper drops
	// all loopback variables.
	if !c.SplitRun() {
		return &forwardService{dir: c.RunDir(), id: c.ID}, nil
	}
	entries, e := ProxyForwards(c.RunDir())
	if e != nil {
		return nil, e
	}
	s := &forwardService{dir: c.RunDir(), id: c.ID, entries: entries, ssh: newSSHBridge(c), build: buildid.Running(), quit: make(chan struct{})}
	path := filepath.Join(s.dir, "reaper.sock")
	if e = os.Remove(path); e != nil && !os.IsNotExist(e) {
		return nil, e
	}
	l, e := net.Listen("unix", path)
	if e != nil {
		return nil, e
	}
	if e = os.Chmod(path, 0600); e != nil {
		l.Close()
		return nil, e
	}
	s.listener = l
	go func() {
		for {
			c, e := l.Accept()
			if e != nil {
				return
			}
			go s.handle(c)
		}
	}()
	return s, nil
}

// close stops serving; later calls do nothing. Closing the listener
// unlinks reaper.sock, so a successor must only listen after this.
func (s *forwardService) close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closing {
		return
	}
	s.closing = true
	if s.listener != nil {
		s.listener.Close()
	}
	if s.host != nil {
		s.host.Close()
	}
}

// bridgeStreams counts live ssh bridge streams, opened or opening.
func (s *forwardService) bridgeStreams() int {
	s.mu.Lock()
	h := s.host
	s.mu.Unlock()
	n := s.ssh.liveSessions()
	if h != nil {
		n += h.BridgeStreams()
	}
	return n
}

// active keeps the reaper alive: proxy registrations, a grant with usable
// [[remote]] entries, or live bridge streams.
func (s *forwardService) active() bool {
	s.mu.Lock()
	n, h := len(s.entries), s.host
	s.mu.Unlock()
	if n > 0 || s.ssh.wanted() || s.ssh.liveSessions() > 0 {
		return true
	}
	return h != nil && h.BridgeStreams() > 0
}

// quitChan is nil (never ready) for a service without a control socket.
func (s *forwardService) quitChan() <-chan struct{} { return s.quit }

// status reports the tunnel state from memory only; it never waits on reg.
func (s *forwardService) status() string {
	wanted := s.ssh.wanted()
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.entries) == 0 && !wanted {
		return "none"
	}
	if s.host != nil {
		select {
		case <-s.host.Done():
		default:
			return "up"
		}
	}
	return "down"
}

// setHost installs h unless the service is closing; the caller holds reg.
func (s *forwardService) setHost(h *tunnel.Host) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closing {
		return false
	}
	s.host = h
	return true
}

// dropHost closes and forgets the current host; the caller holds reg.
func (s *forwardService) dropHost() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.host != nil {
		s.host.Close()
		s.host = nil
	}
}
func (s *forwardService) maintain() {
	s.reg.Lock()
	defer s.reg.Unlock()
	s.resetIfCleared()
	if len(s.entries) > 0 && time.Now().After(s.nextRetry) {
		s.connectWithBackoff()
	}
	s.sshCycle(false)
}

// connectWithBackoff connects and schedules the next retry on failure;
// the caller holds reg.
func (s *forwardService) connectWithBackoff() {
	if s.connect() != nil {
		if s.backoff == 0 {
			s.backoff = time.Second
		} else {
			s.backoff = min(s.backoff*2, 30*time.Second)
		}
		s.nextRetry = time.Now().Add(s.backoff)
	} else {
		s.backoff = 0
	}
}

// processPipe closes all ends and reaps the Docker client exactly once.
type processPipe struct {
	cmd  *exec.Cmd
	in   io.WriteCloser
	once sync.Once
}

func (p *processPipe) Close() error {
	p.once.Do(func() { p.in.Close(); p.cmd.Process.Kill() })
	return nil
}

// tunnelLog only accepts helper diagnostics; the helper never logs targets.
type tunnelLog struct {
	mu   sync.Mutex
	path string
}

func (l *tunnelLog) Write(b []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if st, e := os.Stat(l.path); e == nil && st.Size()+int64(len(b)) > 1<<20 {
		if e = os.Rename(l.path, l.path+".1"); e != nil {
			return 0, e
		}
	}
	f, e := os.OpenFile(l.path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if e != nil {
		return 0, e
	}
	defer f.Close()
	return f.Write(b)
}

// connect ensures a live tunnel with every registered listener; the
// caller holds reg.
func (s *forwardService) connect() error {
	if s.host != nil {
		select {
		case <-s.host.Done():
			s.dropHost()
		default:
			return nil
		}
	}
	cmd := exec.Command(dockerBin, "exec", "-u", "0", "-i", s.id, GuestExecBin, "--tunnel")
	in, e := cmd.StdinPipe()
	if e != nil {
		return e
	}
	out, e := cmd.StdoutPipe()
	if e != nil {
		in.Close()
		return e
	}
	cmd.Stderr = &tunnelLog{path: filepath.Join(s.dir, "tunnel.log")}
	if e = cmd.Start(); e != nil {
		in.Close()
		out.Close()
		return e
	}
	p := &processPipe{cmd: cmd, in: in}
	go func() { cmd.Wait(); p.Close() }()
	h := tunnel.NewHost(out, in, p)
	// The opener re-checks the helper protocol itself; older helpers
	// never request a bridge.
	if s.ssh != nil {
		h.SetBridgeOpener(s.ssh.open)
	}
	for _, entry := range s.entries {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		port, e := h.Listen(ctx, entry.Port, entry.Target)
		cancel()
		if e != nil || port != entry.Port {
			h.Close()
			return fmt.Errorf("proxy listener rebuild failed")
		}
	}
	if !s.setHost(h) {
		h.Close()
		return fmt.Errorf("proxy reaper is stopping")
	}
	// Names go out on every (re)connect; push skips helpers that predate
	// the names frame.
	if e := s.ssh.push(h); e != nil {
		s.ssh.logf("cannot push ssh names: %v", e)
	}
	return nil
}

// resetIfCleared forgets registrations whose registry was removed; the
// caller holds reg.
func (s *forwardService) resetIfCleared() {
	if len(s.entries) > 0 {
		if _, e := os.Stat(forwardPath(s.dir)); os.IsNotExist(e) {
			s.mu.Lock()
			defer s.mu.Unlock()
			if s.host != nil {
				s.host.Close()
				s.host = nil
			}
			s.entries = nil
		}
	}
}
func (s *forwardService) handle(c net.Conn) {
	defer c.Close()
	c.SetDeadline(time.Now().Add(20 * time.Second))
	var raw json.RawMessage
	if json.NewDecoder(io.LimitReader(c, 1024)).Decode(&raw) != nil {
		return
	}
	var target string
	if json.Unmarshal(raw, &target) != nil {
		// Object requests (ssh bridge); anything else is ignored as
		// before.
		var req ControlRequest
		if json.Unmarshal(raw, &req) != nil || req.Op == "" {
			return
		}
		json.NewEncoder(c).Encode(s.control(req))
		return
	}
	r := forwardReply{}
	if target == "" {
		// The client already reports "none" for a removed registry, so the
		// status query need not reset and never waits for reg.
		r.Status = s.status()
		json.NewEncoder(c).Encode(r)
		return
	}
	s.reg.Lock()
	defer s.reg.Unlock()
	s.resetIfCleared()
	s.mu.Lock()
	closing := s.closing
	s.mu.Unlock()
	if closing {
		r.Code, r.Error = 92, "proxy reaper is stopping"
	} else if !loopbackTarget(target) {
		r.Code, r.Error = 92, "invalid proxy target"
	} else if len(s.entries) >= 8 && !s.known(target) {
		r.Code, r.Error = 95, "at most 8 distinct proxy targets per container"
	} else if e := s.connect(); e != nil {
		r.Code, r.Error = 92, "cannot connect proxy tunnel to the container"
	} else {
		for _, entry := range s.entries {
			if entry.Target == target {
				r.Port = entry.Port
				break
			}
		}
		if r.Port == 0 {
			if len(s.entries) >= 8 {
				r.Code, r.Error = 95, "at most 8 distinct proxy targets per container"
			} else {
				_, p, _ := net.SplitHostPort(target)
				var requested uint16
				fmt.Sscan(p, &requested)
				for _, entry := range s.entries {
					if entry.Port == requested {
						requested = 0
					}
				}
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				port, e := s.host.Listen(ctx, requested, target)
				if errors.Is(e, tunnel.ErrPortUnavailable) {
					port, e = s.host.Listen(ctx, 0, target)
				}
				cancel()
				if e != nil {
					r.Code, r.Error = 92, "cannot open proxy listener in the container"
				} else {
					entries := append(append([]ProxyForward{}, s.entries...), ProxyForward{port, target, time.Now().UTC()})
					if saveForwards(s.dir, entries) != nil {
						s.dropHost()
						r.Code, r.Error = 92, "cannot save proxy registry"
					} else {
						s.mu.Lock()
						s.entries = entries
						s.mu.Unlock()
						r.Port = port
					}
				}
			}
		}
	}
	json.NewEncoder(c).Encode(r)
}

// ProxyTunnelStatus is a local control-plane health probe without proxy values.
func ProxyTunnelStatus(dir string) (string, []uint16) {
	entries, e := ProxyForwards(dir)
	if e != nil {
		return "down", nil
	}
	if len(entries) == 0 {
		return "none", nil
	}
	var ports []uint16
	for _, entry := range entries {
		ports = append(ports, entry.Port)
	}
	c, e := net.DialTimeout("unix", filepath.Join(dir, "reaper.sock"), 200*time.Millisecond)
	if e != nil {
		return "down", ports
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(500 * time.Millisecond))
	if json.NewEncoder(c).Encode("") != nil {
		return "down", ports
	}
	var r forwardReply
	if json.NewDecoder(c).Decode(&r) != nil || r.Status != "up" {
		return "down", ports
	}
	return "up", ports
}

func (s *forwardService) known(target string) bool {
	for _, e := range s.entries {
		if e.Target == target {
			return true
		}
	}
	return false
}
