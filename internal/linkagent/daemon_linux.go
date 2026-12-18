//go:build linux

package linkagent

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"time"

	"github.com/KeithCoreDumped/agentbox/internal/fslock"
	"github.com/KeithCoreDumped/agentbox/internal/paths"
	"github.com/KeithCoreDumped/agentbox/internal/platform"
	"golang.org/x/sys/unix"
)

type controlRequest struct {
	Container    string
	Version      int
	Op           string
	Registration Registration
	RunDir       string
}
type controlResponse struct {
	Version int
	Build   string
	Error   string
}

func daemonDir() string   { return filepath.Join(paths.StateDir(), "linkagent") }
func controlPath() string { return filepath.Join(daemonDir(), "control.sock") }
func logPath() string     { return filepath.Join(paths.UVCacheDir(), "link-agent.log") }

// buildID identifies the running executable, so an upgraded agentbox replaces a
// daemon still running old code even when the protocol is unchanged.
var buildID = func() string {
	var s unix.Stat_t
	if e := unix.Stat("/proc/self/exe", &s); e != nil {
		return ""
	}
	return fmt.Sprintf("%d:%d:%d:%d.%d", s.Dev, s.Ino, s.Size, s.Mtim.Sec, s.Mtim.Nsec)
}

func call(q controlRequest) (controlResponse, error) {
	var a controlResponse
	c, e := net.DialTimeout("unix", controlPath(), time.Second)
	if e != nil {
		return a, e
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(5 * time.Second))
	q.Version = Protocol
	if e = json.NewEncoder(c).Encode(q); e != nil {
		return a, e
	}
	return a, json.NewDecoder(c).Decode(&a)
}
func control(q controlRequest) error {
	a, e := call(q)
	if e != nil {
		return e
	}
	if a.Version != Protocol {
		return errors.New("link agent protocol mismatch; restart agentbox link agent")
	}
	if a.Error != "" {
		return errors.New(a.Error)
	}
	return nil
}

// stopDaemon asks any daemon version to exit and waits for its lifecycle lock.
// Its endpoints close; in-flight links fail and the next managed call re-registers.
func stopDaemon() error {
	if _, e := call(controlRequest{Op: "stop"}); e != nil {
		return fmt.Errorf("cannot stop outdated link agent: %w", e)
	}
	for i := 0; i < 100; i++ {
		held, e := fslock.Held(filepath.Join(daemonDir(), "daemon.lock"))
		if e != nil || !held {
			return e
		}
		time.Sleep(50 * time.Millisecond)
	}
	return errors.New("outdated link agent did not stop")
}

// outdated reports whether a daemon's reply comes from another protocol or build.
func outdated(a controlResponse) bool { return a.Version != Protocol || a.Build != buildID() }

// ReplaceOutdated stops a running daemon that runs another protocol or build,
// so the next Ensure starts this executable. It reports whether one was
// stopped; no daemon or a current one is left alone. The stopped daemon's
// endpoints close, and callers must register each container again.
func ReplaceOutdated() (bool, error) {
	// Most calls find no daemon or a current one; skip the lock for them.
	if a, e := call(controlRequest{Op: "ping"}); e != nil || !outdated(a) {
		return false, nil
	}
	unlock, e := fslock.Lock(filepath.Join(daemonDir(), "start.lock"))
	if e != nil {
		return false, e
	}
	defer unlock()
	if a, e := call(controlRequest{Op: "ping"}); e != nil || !outdated(a) {
		return false, nil
	}
	return true, stopDaemon()
}

func Ensure(r Registration) error {
	unlock, e := fslock.Lock(filepath.Join(daemonDir(), "start.lock"))
	if e != nil {
		return e
	}
	defer unlock()
	a, e := call(controlRequest{Op: "ping"})
	if e == nil && outdated(a) {
		if e = stopDaemon(); e != nil {
			return e
		}
		e = errors.New("replaced")
	}
	if e != nil {
		f, ok, err := fslock.TryLockFile(filepath.Join(daemonDir(), "daemon.lock"))
		if err != nil {
			return err
		}
		if ok {
			self, err := os.Executable()
			if err != nil {
				f.Close()
				return err
			}
			if err = os.MkdirAll(filepath.Dir(logPath()), 0700); err != nil {
				f.Close()
				return err
			}
			out, err := os.OpenFile(logPath(), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
			if err != nil {
				f.Close()
				return err
			}
			cmd := exec.Command(self, "__link-agent")
			cmd.ExtraFiles = []*os.File{f}
			cmd.Env = append(os.Environ(), "AGENTBOX_LINK_AGENT_FD=3")
			cmd.SysProcAttr = platform.DetachAttr()
			cmd.Stdout = out
			cmd.Stderr = out
			err = cmd.Start()
			out.Close()
			f.Close()
			if err != nil {
				return err
			}
			cmd.Process.Release()
		}
		for i := 0; i < 100; i++ {
			if e = control(controlRequest{Op: "ping"}); e == nil {
				break
			}
			time.Sleep(50 * time.Millisecond)
		}
		if e != nil {
			return fmt.Errorf("link agent readiness: %w", e)
		}
	}
	return control(controlRequest{Op: "register", Registration: r})
}
func UnregisterContainer(container string) error {
	return control(controlRequest{Op: "unregister", Container: container})
}

func Unregister(runDir string) error {
	return control(controlRequest{Op: "unregister", RunDir: runDir})
}

var peerCredentials = func(fd int) (*unix.Ucred, error) { return unix.GetsockoptUcred(fd, unix.SOL_SOCKET, unix.SO_PEERCRED) }

func peerAllowed(c *net.UnixConn) bool {
	raw, e := c.SyscallConn()
	if e != nil {
		return false
	}
	var cred *unix.Ucred
	e = raw.Control(func(fd uintptr) { cred, _ = peerCredentials(int(fd)) })
	return e == nil && cred != nil && cred.Uid == uint32(os.Getuid())
}

type endpoint struct {
	reg      Registration
	listener *net.UnixListener
	dirfd    int
	ino      uint64
	mu       sync.Mutex
	conns    map[*net.UnixConn]bool
	closed   bool
	// python changes with each managed call's host environment; updating it
	// must not close the endpoint and its in-flight link streams.
	python PythonConfig
}

func (ep *endpoint) pythonConfig() PythonConfig {
	ep.mu.Lock()
	defer ep.mu.Unlock()
	return ep.python
}
func (ep *endpoint) setPython(p PythonConfig) {
	ep.mu.Lock()
	ep.python = p
	ep.mu.Unlock()
}

// sameEndpoint compares the link scope only; Python is updated in place.
func sameEndpoint(a, b Registration) bool {
	a.Python, b.Python = PythonConfig{}, PythonConfig{}
	return reflect.DeepEqual(a, b)
}

func (ep *endpoint) close() {
	ep.mu.Lock()
	defer ep.mu.Unlock()
	if ep.closed {
		return
	}
	ep.closed = true
	ep.listener.Close()
	for c := range ep.conns {
		c.Close()
	}
	var st unix.Stat_t
	if unix.Fstatat(ep.dirfd, SocketName, &st, unix.AT_SYMLINK_NOFOLLOW) == nil && st.Ino == ep.ino {
		unix.Unlinkat(ep.dirfd, SocketName, 0)
	}
	unix.Close(ep.dirfd)
}
func (ep *endpoint) intact() bool {
	var a, b unix.Stat_t
	return unix.Fstat(ep.dirfd, &a) == nil && unix.Stat(ep.reg.RunDir, &b) == nil && a.Dev == b.Dev && a.Ino == b.Ino && unix.Fstatat(ep.dirfd, SocketName, &b, unix.AT_SYMLINK_NOFOLLOW) == nil && b.Ino == ep.ino && b.Mode&unix.S_IFMT == unix.S_IFSOCK
}
func newEndpoint(r Registration) (*endpoint, error) {
	if !canonical(r.RunDir) || !canonical(r.Lower) || !canonical(r.Upper) || r.SourcePrefix == "" || !relative(r.SourcePrefix) {
		return nil, unix.EINVAL
	}
	for _, m := range r.Targets {
		if !canonical(m.Guest) || !canonical(m.Host) {
			return nil, unix.EINVAL
		}
	}
	fd, e := unix.Open(r.RunDir, unix.O_DIRECTORY|unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if e != nil {
		return nil, e
	}
	// Unlink and bind relative to the pinned directory, never follow a guest socket symlink.
	unix.Unlinkat(fd, SocketName, 0)
	l, e := net.ListenUnix("unix", &net.UnixAddr{Name: fmt.Sprintf("/proc/self/fd/%d/%s", fd, SocketName), Net: "unix"})
	if e != nil {
		unix.Close(fd)
		return nil, e
	}
	l.SetUnlinkOnClose(false)
	if e = unix.Fchmodat(fd, SocketName, 0600, unix.AT_SYMLINK_NOFOLLOW); e != nil {
		l.Close()
		unix.Close(fd)
		return nil, e
	}
	var st unix.Stat_t
	unix.Fstatat(fd, SocketName, &st, unix.AT_SYMLINK_NOFOLLOW)
	ep := &endpoint{reg: r, listener: l, dirfd: fd, ino: st.Ino, conns: map[*net.UnixConn]bool{}, python: r.Python}
	resolver := NewResolver(r)
	go func() {
		for {
			c, e := l.AcceptUnix()
			if e != nil {
				return
			}
			if !peerAllowed(c) {
				c.Close()
				continue
			}
			ep.mu.Lock()
			if ep.closed || len(ep.conns) >= 128 {
				ep.mu.Unlock()
				c.Close()
				continue
			}
			ep.conns[c] = true
			ep.mu.Unlock()
			go func() {
				defer func() { c.Close(); ep.mu.Lock(); delete(ep.conns, c); ep.mu.Unlock() }()
				serveLinks(c, resolver, ep.pythonConfig)
			}()
		}
	}()
	return ep, nil
}
func serveLinks(c net.Conn, r *Resolver, python func() PythonConfig) {
	// A bounded reader per message permits persistent streams without an unbounded frame.
	scan := bufio.NewScanner(c)
	scan.Buffer(make([]byte, 4096), 64<<10)
	enc := json.NewEncoder(c)
	c.SetDeadline(time.Now().Add(3 * time.Second))
	var h hello
	if !scan.Scan() || json.Unmarshal(scan.Bytes(), &h) != nil {
		return
	}
	if enc.Encode(hello{Protocol}) != nil || h.Version != Protocol {
		return
	}
	c.SetDeadline(time.Time{})
	for scan.Scan() {
		var q Request
		if json.Unmarshal(scan.Bytes(), &q) != nil {
			return
		}
		if len(q.Source) > 4096 || len(q.Target) > 4096 {
			return
		}
		if q.Python != nil {
			// A dedicated connection: end of input means the requester is gone.
			servePython(scan, enc, r.reg.ContainerName, *q.Python, python())
			return
		}
		var a Response
		if !q.Ping {
			a = r.Link(q)
		}
		if a.Errno != 0 {
			log.Printf("container=%q target=%q category=%s errno=%d", r.reg.ContainerName, q.Target, a.Category, a.Errno)
		}
		if enc.Encode(a) != nil {
			return
		}
	}

}
func RunDaemon() int {
	log.SetOutput(rotatingLog{logPath()})
	if os.Getenv("AGENTBOX_LINK_AGENT_FD") != "3" {
		return 1
	}
	lock := os.NewFile(3, "linkagent.lock")
	defer lock.Close()
	unix.CloseOnExec(3)
	build := buildID()
	os.Remove(controlPath())
	l, e := net.ListenUnix("unix", &net.UnixAddr{Name: controlPath(), Net: "unix"})
	if e != nil {
		return 1
	}
	defer l.Close()
	if os.Chmod(controlPath(), 0600) != nil {
		return 1
	}
	endpoints := map[string]*endpoint{}
	var mu sync.Mutex
	done := make(chan struct{})
	var sweeper sync.WaitGroup
	defer func() {
		close(done)
		killPythonInstalls()
		sweeper.Wait()
		mu.Lock()
		defer mu.Unlock()
		for _, ep := range endpoints {
			ep.close()
		}
	}()
	sweeper.Add(1)
	go func() {
		defer sweeper.Done()
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-done:
				return
			case <-ticker.C:
			}
			mu.Lock()
			for k, ep := range endpoints {
				if !ep.intact() {
					ep.close()
					delete(endpoints, k)
				}
			}
			mu.Unlock()
		}
	}()
	stopping := false
	for {
		c, e := l.AcceptUnix()
		if e != nil {
			if stopping {
				return 0
			}
			return 1
		}
		if !peerAllowed(c) {
			c.Close()
			continue
		}
		func() {
			defer c.Close()
			c.SetDeadline(time.Now().Add(5 * time.Second))
			var q controlRequest
			if json.NewDecoder(io.LimitReader(c, 1<<20)).Decode(&q) != nil {
				return
			}
			a := controlResponse{Version: Protocol, Build: build}
			mu.Lock()
			defer mu.Unlock()
			// Stop is accepted from any version so a newer agentbox can replace this daemon.
			if q.Op == "stop" {
				stopping = true
				l.Close()
			} else if q.Version != Protocol {
				a.Error = "protocol mismatch; run agentbox upgrade"
			} else {
				switch q.Op {
				case "ping":
				case "status":
					ep := endpoints[q.RunDir]
					if ep == nil || !ep.intact() || !sameEndpoint(ep.reg, q.Registration) {
						a.Error = ErrNotRegistered.Error()
					}
				case "register":
					r := q.Registration
					old := endpoints[r.RunDir]
					if old != nil && sameEndpoint(old.reg, r) && old.intact() {
						old.setPython(r.Python)
					} else {
						if old != nil {
							old.close()
							delete(endpoints, r.RunDir)
						}
						ep, err := newEndpoint(r)
						if err != nil {
							a.Error = err.Error()
						} else {
							endpoints[r.RunDir] = ep
						}
					}
				case "unregister":
					for k, ep := range endpoints {
						if k == q.RunDir || q.Container != "" && (ep.reg.ContainerID == q.Container || ep.reg.ContainerName == q.Container || len(q.Container) >= 12 && strings.HasPrefix(ep.reg.ContainerID, q.Container)) {
							ep.close()
							delete(endpoints, k)
						}
					}
				default:
					a.Error = "unknown operation"
				}
			}
			json.NewEncoder(c).Encode(a)
		}()
	}
}

// servePython runs one interpreter install for this endpoint's container and
// records it in the agent log for doctor.
func servePython(scan *bufio.Scanner, enc *json.Encoder, container string, q PythonRequest, p PythonConfig) {
	gone := make(chan struct{})
	go func() { scan.Scan(); close(gone) }()
	start := time.Now()
	exit, err := runPythonInstall(p, q, gone, func(ev PythonEvent) error { return enc.Encode(ev) })
	msg := ""
	if err != nil {
		msg = err.Error()
	}
	log.Printf("container=%q python-install op=%q versions=%q exit=%d duration=%s error=%q", container, q.Op, q.Versions, exit, time.Since(start).Round(time.Millisecond), msg)
	enc.Encode(PythonEvent{Done: true, Exit: exit, Error: msg})
}

type rotatingLog struct{ path string }

func (w rotatingLog) Write(p []byte) (int, error) {
	if s, e := os.Stat(w.path); e == nil && s.Size() > 4<<20 {
		_ = os.Remove(w.path + ".1")
		_ = os.Rename(w.path, w.path+".1")
	}
	f, e := os.OpenFile(w.path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if e != nil {
		return 0, e
	}
	defer f.Close()
	return f.Write(p)
}
