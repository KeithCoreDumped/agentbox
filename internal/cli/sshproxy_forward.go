package cli

import (
	"context"
	"net"
	"strconv"

	"github.com/KeithCoreDumped/agentbox/internal/netrelay"
	"github.com/KeithCoreDumped/agentbox/internal/sshd"
)

// hostForwarder serves a --network host container: its network namespace
// is the host's, so dials and listens run here.
type hostForwarder struct{}

func (hostForwarder) Dial(ctx context.Context, host string, port uint32) (net.Conn, error) {
	var d net.Dialer
	return d.DialContext(ctx, "tcp", net.JoinHostPort(host, strconv.FormatUint(uint64(port), 10)))
}

func (hostForwarder) Listen(_ context.Context, host string, port uint32) (net.Listener, error) {
	return net.Listen("tcp", net.JoinHostPort(host, strconv.FormatUint(uint64(port), 10)))
}

// publishedForwarder dials the container's own loopback through a port
// it publishes on the host when there is one, and everything else
// through the netns relay. A published port reaches only services
// listening on the container's interfaces; one bound to the container's
// 127.0.0.1 alone needs the relay, which a failed shortcut dial falls
// back to.
type publishedForwarder struct {
	container string
	relay     sshd.Forwarder
}

func (f *publishedForwarder) Dial(ctx context.Context, host string, port uint32) (net.Conn, error) {
	if loopbackHost(host) {
		if addr, ok, err := relayPublishedAddr(ctx, f.container, port); err == nil && ok {
			var d net.Dialer
			if c, err := d.DialContext(ctx, "tcp", addr); err == nil {
				return c, nil
			}
		}
	}
	return f.relay.Dial(ctx, host, port)
}

func (f *publishedForwarder) Listen(ctx context.Context, host string, port uint32) (net.Listener, error) {
	return f.relay.Listen(ctx, host, port)
}

// relayPublishedAddr is netrelay.PublishedAddr; tests replace it.
var relayPublishedAddr = netrelay.PublishedAddr

func loopbackHost(h string) bool {
	if h == "localhost" {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}
