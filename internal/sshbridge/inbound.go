package sshbridge

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/KeithCoreDumped/agentbox/internal/paths"
)

// InboundSuffix names the sidecar ssh-proxy writes next to its exec lock:
// <run rw>/exec/<exec-id>.ssh.json. The reaper removes it with every other
// <exec-id>.* file when the session dies; ssh-proxy removes it on a clean
// exit.
const InboundSuffix = ".ssh.json"

// Inbound is the sidecar content, read by `agentbox remote sessions` on the
// remote host to list inbound bridge sessions.
type Inbound struct {
	// Peer is the outer SSH client's "ip:port" from $SSH_CONNECTION, ""
	// when ssh-proxy was not started by sshd.
	Peer      string    `json:"peer,omitempty"`
	Workspace string    `json:"workspace"`
	Started   time.Time `json:"started"`
	// PID is the ssh-proxy process serving the connection on this host;
	// a SIGTERM to it disconnects gracefully.
	PID int `json:"pid,omitempty"`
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

// RemoteInbound records an ssh-proxy connection to a target that has no
// workspace run directory (a plain container), in the host state
// directory: <state>/remote/inbound/<id>.json, flock-held by the
// ssh-proxy for as long as it runs (docs/plans/261221-remote.md §3.5).
type RemoteInbound struct {
	ID      string    `json:"id"`
	PID     int       `json:"pid"`
	Kind    string    `json:"kind"` // "container" or "host"
	Target  string    `json:"target"`
	Peer    string    `json:"peer,omitempty"`
	Started time.Time `json:"started"`
}

// RemoteInboundDir is <state>/remote/inbound.
func RemoteInboundDir() string { return filepath.Join(paths.StateDir(), "remote", "inbound") }

// RegisterRemoteInbound writes and locks in's record; the returned func
// removes it.
func RegisterRemoteInbound(in RemoteInbound) (func(), error) {
	if !validToken(in.ID) {
		return nil, errors.New("invalid session id")
	}
	dir := RemoteInboundDir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	data, err := json.Marshal(in)
	if err != nil {
		return nil, err
	}
	// Lock before the record becomes visible under its final name, so
	// a concurrent listing never takes it for a dead one.
	path := filepath.Join(dir, in.ID+".json")
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, err
	}
	fail := func(err error) (func(), error) {
		_ = f.Close()
		_ = os.Remove(tmp)
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return fail(err)
	}
	if _, err := f.Write(append(data, '\n')); err != nil {
		return fail(err)
	}
	if err := os.Rename(tmp, path); err != nil {
		return fail(err)
	}
	return func() { _ = os.Remove(path); _ = f.Close() }, nil
}

// RemoteInboundSessions lists the live records, oldest first. A record
// whose lock is free belongs to a dead ssh-proxy and is removed.
func RemoteInboundSessions() ([]RemoteInbound, error) {
	dir := RemoteInboundDir()
	ents, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var out []RemoteInbound
	for _, e := range ents {
		name := e.Name()
		if !strings.HasSuffix(name, ".json") || !e.Type().IsRegular() {
			continue
		}
		path := filepath.Join(dir, name)
		f, err := os.Open(path)
		if err != nil {
			continue
		}
		if syscall.Flock(int(f.Fd()), syscall.LOCK_SH|syscall.LOCK_NB) == nil {
			_ = os.Remove(path)
			_ = f.Close()
			continue
		}
		var in RemoteInbound
		err = json.NewDecoder(f).Decode(&in)
		_ = f.Close()
		if err == nil {
			out = append(out, in)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Started.Before(out[j].Started) })
	return out, nil
}

// RelayOwner is the netrelay helper owner label for ssh-proxy session id:
// the id plus a tag of this user's state directory, so a reaper only ever
// removes helpers of its own state (another user, or a test with its own
// state directory, may share the Docker daemon).
func RelayOwner(id string) string { return id + "." + stateTag() }

// ParseRelayOwner returns the session ID of a RelayOwner label of this
// state directory; ok is false for any other owner.
func ParseRelayOwner(owner string) (id string, ok bool) {
	id, tag, found := strings.Cut(owner, ".")
	if !found || tag != stateTag() || !validToken(id) {
		return "", false
	}
	return id, true
}

func stateTag() string {
	sum := sha256.Sum256([]byte(paths.StateDir()))
	return hex.EncodeToString(sum[:4])
}
