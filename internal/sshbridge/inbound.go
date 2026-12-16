package sshbridge

import (
	"net"
	"strings"
	"time"
)

// InboundSuffix names the sidecar ssh-proxy writes next to its exec lock:
// <run rw>/exec/<exec-id>.ssh.json. The reaper removes it with every other
// <exec-id>.* file when the session dies; ssh-proxy removes it on a clean
// exit.
const InboundSuffix = ".ssh.json"

// Inbound is the sidecar content, read by `agentbox ssh sessions` on the
// remote host to list inbound bridge sessions.
type Inbound struct {
	// Peer is the outer SSH client's "ip:port" from $SSH_CONNECTION, ""
	// when ssh-proxy was not started by sshd.
	Peer      string    `json:"peer,omitempty"`
	Workspace string    `json:"workspace"`
	Started   time.Time `json:"started"`
}

// PeerFromSSHConnection extracts "ip:port" of the client from an
// SSH_CONNECTION value ("client_ip client_port server_ip server_port").
func PeerFromSSHConnection(v string) string {
	f := strings.Fields(v)
	if len(f) < 2 || net.ParseIP(f[0]) == nil {
		return ""
	}
	for _, r := range f[1] {
		if r < '0' || r > '9' {
			return ""
		}
	}
	return net.JoinHostPort(f[0], f[1])
}
