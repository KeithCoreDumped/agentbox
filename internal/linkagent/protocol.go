// Package linkagent brokers narrowly scoped cache hardlinks for authorized containers.
package linkagent

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"time"
)

const Protocol = 5
const SocketName = "uv-link.sock"
const GuestSocket = "/run/agentbox/uv-link.sock"
const WarningPrefix = "uv-link-unavailable: "

// Inspect reports these states, which the next managed call repairs by
// starting or replacing the daemon and registering the container.
var (
	ErrNotRunning = errors.New("link agent is not running")
	ErrOutdated   = errors.New("link agent runs another agentbox build or protocol")
	// ErrNotRegistered is also the daemon's status reply, so its text crosses
	// the control protocol; keep it stable.
	ErrNotRegistered = errors.New("container link endpoint is unavailable")
)

type Mapping struct{ Guest, Host string }
type IDRange struct{ Start, Count uint64 }
type Registration struct {
	// RunDir is the host directory the container sees at /run/agentbox
	// (container.Info.RunRW); the endpoint publishes SocketName in it.
	RunDir, Lower, Upper, SourcePrefix string
	ContainerID, ContainerName         string
	Targets                            []Mapping
	Excluded                           []string
	UIDs, GIDs                         []IDRange
	// Python is refreshed by every managed call without replacing the endpoint.
	Python PythonConfig
}

// PythonConfig is everything a host interpreter install may use. The CLI fills
// it on the host at each registration; nothing in it comes from the container.
type PythonConfig struct {
	// Dir is the container's agentbox.uv-python label ("" before the feature).
	Dir string
	// HostDir is the host's `uv python dir` when the CLI registered.
	HostDir string
	// UV is the tool layer's absolute host uv path.
	UV string
	// Env holds whitelisted host variables (PythonEnvKeys) as KEY=VALUE.
	Env []string
	// Problem explains why the CLI could not prepare installs.
	Problem string
}
type Request struct {
	Source, Target string
	Flags          int
	Ping           bool
	// Python, when set, makes this connection one interpreter install request.
	Python *PythonRequest `json:",omitempty"`
}

// PythonRequest is structured: no argv, options, URLs or paths
// (ValidatePythonRequest runs in the launcher and again in the agent).
type PythonRequest struct {
	Op       string
	Versions []string
}

// PythonEvent streams host uv output; the last event has Done set.
type PythonEvent struct {
	Stream int    `json:",omitempty"`
	Data   []byte `json:",omitempty"`
	Done   bool   `json:",omitempty"`
	Exit   int    `json:",omitempty"`
	Error  string `json:",omitempty"`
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

// InstallPython sends one interpreter install request and forwards host uv
// output. Closing the connection (for example on interrupt) ends host uv.
func InstallPython(socket string, q PythonRequest, stdout, stderr io.Writer) (int, error) {
	c, err := Dial(socket)
	if err != nil {
		return 0, err
	}
	defer c.Close()
	if err = c.enc.Encode(Request{Python: &q}); err != nil {
		return 0, err
	}
	for {
		var ev PythonEvent
		if err = c.dec.Decode(&ev); err != nil {
			return 0, fmt.Errorf("link agent connection lost during interpreter install: %w", err)
		}
		if ev.Done {
			if ev.Error != "" {
				fmt.Fprintf(stderr, "agentbox: %s\n", ev.Error)
			}
			return ev.Exit, nil
		}
		w := stdout
		if ev.Stream == 2 {
			w = stderr
		}
		w.Write(ev.Data)
	}
}

func (c *Client) Ping() error {
	c.conn.SetDeadline(time.Now().Add(2 * time.Second))
	if e := c.enc.Encode(Request{Ping: true}); e != nil {
		return e
	}
	var a Response
	return c.dec.Decode(&a)
}
