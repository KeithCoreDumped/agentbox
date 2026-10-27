// Package linkagent brokers narrowly scoped cache hardlinks for authorized containers.
package linkagent

import (
	"encoding/json"
	"fmt"
	"net"
	"time"
)

const Protocol = 4
const SocketName = "uv-link.sock"
const GuestSocket = "/run/agentbox/uv-link.sock"
const WarningPrefix = "uv-link-unavailable: "

type Mapping struct{ Guest, Host string }
type IDRange struct{ Start, Count uint64 }
type Registration struct {
	RunDir, Lower, Upper, SourcePrefix string
	ContainerID, ContainerName         string
	Targets                            []Mapping
	Excluded                           []string
	UIDs, GIDs                         []IDRange
}
type Request struct {
	Source, Target string
	Flags          int
	Ping           bool
}
type Response struct {
	Errno    int
	Category string
}
type hello struct{ Version int }

// Client is a single persistent, sequential stream. Parallel workers own separate clients.
type Client struct {
	conn net.Conn
	dec  *json.Decoder
	enc  *json.Encoder
}

func Dial(socket string) (*Client, error) {
	c, e := net.DialTimeout("unix", socket, 2*time.Second)
	if e != nil {
		return nil, e
	}
	c.SetDeadline(time.Now().Add(3 * time.Second))
	cl := &Client{conn: c, dec: json.NewDecoder(c), enc: json.NewEncoder(c)}
	var h hello
	if e = cl.enc.Encode(hello{Protocol}); e == nil {
		e = cl.dec.Decode(&h)
	}
	if e != nil || h.Version != Protocol {
		c.Close()
		return nil, fmt.Errorf("link agent handshake failed (expected protocol %d): %v; run agentbox upgrade", Protocol, e)
	}
	c.SetDeadline(time.Time{})
	return cl, nil
}
func (c *Client) Close() error { return c.conn.Close() }
func (c *Client) Link(r Request) (Response, error) {
	c.conn.SetDeadline(time.Now().Add(30 * time.Second))
	var resp Response
	e := c.enc.Encode(r)
	if e == nil {
		e = c.dec.Decode(&resp)
	}
	return resp, e
}

func (c *Client) Ping() error {
	c.conn.SetDeadline(time.Now().Add(2 * time.Second))
	if e := c.enc.Encode(Request{Ping: true}); e != nil {
		return e
	}
	var a Response
	return c.dec.Decode(&a)
}
