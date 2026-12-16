//go:build linux

package sshd

import (
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"golang.org/x/crypto/ssh"
)

// direct-tcpip (ssh -L): dial from inside the container.
func (s *server) directTCPIP(nch ssh.NewChannel) {
	var p struct {
		Host     string
		Port     uint32
		OrigHost string
		OrigPort uint32
	}
	if err := ssh.Unmarshal(nch.ExtraData(), &p); err != nil {
		_ = nch.Reject(ssh.ConnectionFailed, "bad direct-tcpip payload")
		return
	}
	c, err := net.DialTimeout("tcp", hostPort(p.Host, p.Port), 10*time.Second)
	if err != nil {
		_ = nch.Reject(ssh.ConnectionFailed, err.Error())
		return
	}
	ch, reqs, err := nch.Accept()
	if err != nil {
		_ = c.Close()
		return
	}
	go ssh.DiscardRequests(reqs)
	proxy(c, ch)
}

type forwardReq struct {
	Addr string
	Port uint32
}

// bindAddr maps a requested -R bind address to what we listen on. Like
// OpenSSH with GatewayPorts=no, wildcard and empty addresses bind
// loopback only.
func bindAddr(a string) string {
	switch a {
	case "", "*", "0.0.0.0", "::", "localhost":
		return "127.0.0.1"
	}
	return a
}

// tcpip-forward (ssh -R): listen inside the container and open a
// forwarded-tcpip channel per accepted connection.
func (s *server) tcpipForward(req *ssh.Request) {
	var p forwardReq
	if err := ssh.Unmarshal(req.Payload, &p); err != nil || p.Port > 65535 {
		_ = req.Reply(false, nil)
		return
	}
	l, err := net.Listen("tcp", hostPort(bindAddr(p.Addr), p.Port))
	if err != nil {
		s.logf("sshd: remote forward listen failed: %v", err)
		_ = req.Reply(false, nil)
		return
	}
	port := uint32(l.Addr().(*net.TCPAddr).Port)
	key := p.Addr + ":" + strconv.FormatUint(uint64(port), 10)
	s.mu.Lock()
	if s.closing || s.conn == nil {
		s.mu.Unlock()
		_ = l.Close()
		_ = req.Reply(false, nil)
		return
	}
	if old, ok := s.forwards[key]; ok {
		_ = old.Close()
	}
	s.forwards[key] = l
	conn := s.conn
	s.mu.Unlock()

	var reply []byte
	if p.Port == 0 {
		reply = ssh.Marshal(struct{ Port uint32 }{port})
	}
	_ = req.Reply(true, reply)

	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				orig := c.RemoteAddr().(*net.TCPAddr)
				payload := ssh.Marshal(struct {
					Addr     string
					Port     uint32
					OrigAddr string
					OrigPort uint32
				}{p.Addr, port, orig.IP.String(), uint32(orig.Port)})
				ch, reqs, err := conn.OpenChannel("forwarded-tcpip", payload)
				if err != nil {
					_ = c.Close()
					return
				}
				go ssh.DiscardRequests(reqs)
				proxy(c, ch)
			}()
		}
	}()
}

func (s *server) cancelTCPIPForward(req *ssh.Request) {
	var p forwardReq
	if err := ssh.Unmarshal(req.Payload, &p); err != nil {
		_ = req.Reply(false, nil)
		return
	}
	key := p.Addr + ":" + strconv.FormatUint(uint64(p.Port), 10)
	s.mu.Lock()
	l, ok := s.forwards[key]
	delete(s.forwards, key)
	s.mu.Unlock()
	if ok {
		_ = l.Close()
	}
	_ = req.Reply(ok, nil)
}

// startAgentListener creates <dir>/agent.sock; each connection opens an
// auth-agent@openssh.com channel back to the client.
func (ss *session) startAgentListener(dir string) (string, error) {
	sock := filepath.Join(dir, "agent.sock")
	l, err := net.Listen("unix", sock)
	if err != nil {
		return "", err
	}
	ss.addCleanup(func() { _ = l.Close() })
	conn := ss.s.conn
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				ch, reqs, err := conn.OpenChannel("auth-agent@openssh.com", nil)
				if err != nil {
					_ = c.Close()
					return
				}
				go ssh.DiscardRequests(reqs)
				proxy(c, ch)
			}()
		}
	}()
	return sock, nil
}

type x11Req struct {
	Single bool
	Proto  string
	Cookie string
	Screen uint32
}

// x11 display numbers tried, like OpenSSH's X11DisplayOffset=10.
const (
	x11First = 10
	x11Last  = 999
)

// startX11 listens on 127.0.0.1:6000+N for the first free N ≥ 10,
// writes an Xauthority file in dir and returns DISPLAY and XAUTHORITY.
func (ss *session) startX11(dir string, req x11Req) (display, xauthPath string, err error) {
	var l net.Listener
	n := x11First
	for ; n <= x11Last; n++ {
		l, err = net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", 6000+n))
		if err == nil {
			break
		}
	}
	if l == nil {
		return "", "", errors.New("no free X11 display")
	}
	host, _ := os.Hostname()
	entries, err := x11AuthEntries(host, strconv.Itoa(n), req.Proto, req.Cookie)
	if err != nil {
		_ = l.Close()
		return "", "", fmt.Errorf("bad x11 cookie: %w", err)
	}
	data, err := encodeXauth(entries)
	if err != nil {
		_ = l.Close()
		return "", "", err
	}
	xauthPath = filepath.Join(dir, "Xauthority")
	if err := os.WriteFile(xauthPath, data, 0o600); err != nil {
		_ = l.Close()
		return "", "", err
	}
	ss.addCleanup(func() { _ = l.Close() })
	conn := ss.s.conn
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			if req.Single {
				_ = l.Close()
			}
			go func() {
				orig := c.RemoteAddr().(*net.TCPAddr)
				payload := ssh.Marshal(struct {
					Addr string
					Port uint32
				}{orig.IP.String(), uint32(orig.Port)})
				ch, reqs, err := conn.OpenChannel("x11", payload)
				if err != nil {
					_ = c.Close()
					return
				}
				go ssh.DiscardRequests(reqs)
				proxy(c, ch)
			}()
		}
	}()
	return fmt.Sprintf("localhost:%d.%d", n, req.Screen), xauthPath, nil
}
