// Package netrelay forwards TCP dials and listeners into another network
// namespace over one stdio byte stream.
//
// The relay end (Serve) runs inside the target netns: as the host command
// `agentbox __netns-relay` entered with nsenter, as `agentbox-exec
// --netns-relay` in a helper container sharing the target's network, or
// inside a workspace via docker exec. The host end (Session, Client) turns
// the stream into net.Conn and net.Listener values for the SSH server's
// direct-tcpip and tcpip-forward handling.
//
// The framing and credit window follow internal/tunnel, but the frame set
// differs: tunnel is a fixed host/guest protocol (loopback-only listens, one
// listen in flight, ssh bridge frames) versioned with the image helper,
// while the relay needs arbitrary dial targets, many listeners and accepted
// connections carrying their addresses.
package netrelay

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"strings"
	"sync"
	"time"
)

// Frame kinds. Stream ids chosen by the host have the high bit clear; ids
// for connections accepted by the relay have it set.
const (
	fHello     = 1  // relay → host: helloText
	fDial      = 2  // host → relay: port u32, host
	fDialOK    = 3  // relay → host: "local\nremote"
	fDialErr   = 4  // relay → host: message
	fListen    = 5  // host → relay: port u32, host
	fListenOK  = 6  // relay → host: bound address
	fListenErr = 7  // relay → host: message
	fUnlisten  = 8  // host → relay: close listener; relay → host: listener failed
	fAccept    = 9  // relay → host: listener id u32, "remote\nlocal"
	fData      = 10 // both: bytes, at most chunk
	fCredit    = 11 // both: u32 bytes consumed
	fEOF       = 12 // both: half-close
	fClose     = 13 // both: stream released; from the host, after queued data
	fMax       = fClose
)

const (
	helloPrefix = "agentbox-netrelay "
	helloText   = helloPrefix + "1"

	// window and chunk match internal/tunnel: 2 MiB keeps throughput off the
	// credit round trip; maxStreams bounds buffering per direction.
	window       = 2 << 20
	chunk        = 32 << 10
	maxStreams   = 128
	maxListeners = 64
	backlog      = 64
	maxHost      = 255

	relayIDBit = 1 << 31

	dialTimeout = 10 * time.Second

	// DefaultIdleTimeout ends a relay with no streams, listeners or pending
	// requests; DefaultClientIdle closes the host end first so a request
	// rarely races the relay's own exit.
	DefaultIdleTimeout = 30 * time.Second
	DefaultClientIdle  = 20 * time.Second
)

var (
	// ErrIdle reports that a relay or session ended after its idle timeout.
	ErrIdle = errors.New("netrelay: idle timeout")
	// ErrSessionClosed reports a request or stream cut off by the end of the
	// relay session.
	ErrSessionClosed = errors.New("netrelay: relay session closed")
	errReset         = errors.New("netrelay: connection reset by relay")
	errProtocol      = errors.New("netrelay: protocol error")
)

type framer struct {
	mu sync.Mutex
	w  io.Writer
}

func (f *framer) send(kind byte, id uint32, b []byte) error {
	buf := make([]byte, 9+len(b))
	buf[0] = kind
	binary.BigEndian.PutUint32(buf[1:], id)
	binary.BigEndian.PutUint32(buf[5:], uint32(len(b)))
	copy(buf[9:], b)
	f.mu.Lock()
	defer f.mu.Unlock()
	for len(buf) > 0 {
		n, err := f.w.Write(buf)
		if err != nil {
			return err
		}
		if n == 0 {
			return io.ErrShortWrite
		}
		buf = buf[n:]
	}
	return nil
}

func readFrame(r *bufio.Reader) (byte, uint32, []byte, error) {
	var h [9]byte
	if _, err := io.ReadFull(r, h[:]); err != nil {
		return 0, 0, nil, err
	}
	n := binary.BigEndian.Uint32(h[5:])
	if h[0] < fHello || h[0] > fMax {
		return 0, 0, nil, fmt.Errorf("%w: unknown frame %d", errProtocol, h[0])
	}
	if n > chunk {
		return 0, 0, nil, fmt.Errorf("%w: oversize frame", errProtocol)
	}
	b := make([]byte, n)
	if _, err := io.ReadFull(r, b); err != nil {
		if err == io.EOF {
			err = io.ErrUnexpectedEOF
		}
		return 0, 0, nil, err
	}
	return h[0], binary.BigEndian.Uint32(h[1:]), b, nil
}

func u32(v uint32) []byte {
	b := make([]byte, 4)
	binary.BigEndian.PutUint32(b, v)
	return b
}

func addrPayload(host string, port uint32) []byte {
	return append(u32(port), host...)
}

func parseAddrPayload(b []byte) (string, uint32, error) {
	if len(b) < 4 || len(b)-4 > maxHost {
		return "", 0, fmt.Errorf("%w: bad address", errProtocol)
	}
	port := binary.BigEndian.Uint32(b)
	if port > 65535 {
		return "", 0, fmt.Errorf("%w: bad port", errProtocol)
	}
	return string(b[4:]), port, nil
}

func checkTarget(host string, port uint32) error {
	if port > 65535 {
		return fmt.Errorf("netrelay: invalid port %d", port)
	}
	if len(host) > maxHost || strings.ContainsAny(host, "\x00\n") {
		return fmt.Errorf("netrelay: invalid host")
	}
	return nil
}

// oneLine bounds an error message sent over the wire.
func oneLine(s string) string {
	s = strings.Join(strings.Fields(strings.ToValidUTF8(s, "?")), " ")
	if len(s) > 1024 {
		s = strings.ToValidUTF8(s[:1024], "")
	}
	return s
}

// addr is a TCP address reported by the relay.
type addr string

func (a addr) Network() string { return "tcp" }
func (a addr) String() string  { return string(a) }

func parseAddr(s string) net.Addr {
	if ap, err := netip.ParseAddrPort(s); err == nil {
		return net.TCPAddrFromAddrPort(ap)
	}
	return addr(s)
}

func splitAddrs(b []byte) (net.Addr, net.Addr) {
	a, c, _ := strings.Cut(string(b), "\n")
	return parseAddr(a), parseAddr(c)
}
