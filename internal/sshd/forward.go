package sshd

import (
	"context"
	"strconv"
	"time"

	"golang.org/x/crypto/ssh"
)

// dialTimeout bounds one direct-tcpip dial through the Forwarder.
const dialTimeout = 10 * time.Second

// direct-tcpip (ssh -L): dial through the Forwarder.
func (s *server) directTCPIP(nch ssh.NewChannel) {
	if s.opts.Forwarder == nil {
		_ = nch.Reject(ssh.Prohibited, ForwardingUnavailable)
		return
	}
	var p struct {
		Host     string
		Port     uint32
		OrigHost string
		OrigPort uint32
	}
	if err := ssh.Unmarshal(nch.ExtraData(), &p); err != nil || p.Port > 65535 {
		_ = nch.Reject(ssh.ConnectionFailed, "bad direct-tcpip payload")
		return
	}
	ctx, cancel := context.WithTimeout(s.ctx, dialTimeout)
	c, err := s.opts.Forwarder.Dial(ctx, p.Host, p.Port)
	cancel()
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

func forwardKey(addr string, port uint32) string {
	return addr + ":" + strconv.FormatUint(uint64(port), 10)
}

// tcpip-forward (ssh -R): listen through the Forwarder and open a
// forwarded-tcpip channel per accepted connection.
func (s *server) tcpipForward(req *ssh.Request) {
	var p forwardReq
	if err := ssh.Unmarshal(req.Payload, &p); err != nil || p.Port > 65535 {
		_ = req.Reply(false, nil)
		return
	}
	if s.opts.Forwarder == nil {
		// A global request failure carries no reason: log it.
		s.logf("sshd: remote forward of port %d refused: %s", p.Port, ForwardingUnavailable)
		_ = req.Reply(false, nil)
		return
	}
	l, err := s.opts.Forwarder.Listen(s.ctx, bindAddr(p.Addr), p.Port)
	if err != nil {
		s.logf("sshd: remote forward listen failed: %v", err)
		_ = req.Reply(false, nil)
		return
	}
	_, port := addrHostPort(l.Addr())
	if p.Port != 0 {
		port = p.Port
	}
	key := forwardKey(p.Addr, port)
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
				origHost, origPort := addrHostPort(c.RemoteAddr())
				payload := ssh.Marshal(struct {
					Addr     string
					Port     uint32
					OrigAddr string
					OrigPort uint32
				}{p.Addr, port, origHost, origPort})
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
	key := forwardKey(p.Addr, p.Port)
	s.mu.Lock()
	l, ok := s.forwards[key]
	delete(s.forwards, key)
	s.mu.Unlock()
	if ok {
		_ = l.Close()
	}
	_ = req.Reply(ok, nil)
}
