// Package hostexec runs the session channels and port forwarding of a
// remote host shell target (docs/plans/261221-remote.md §3.2): every
// program is a local OpenSSH client that goes through the
// agentbox-managed master for the host (sshbridge.EnsureMaster), so the
// remote needs nothing but sshd.
//
//   - exec: ssh -T -- host '<command>'; shell: ssh -T -- host; a PTY
//     session runs ssh -tt inside a local pty (sshd.StartPTY), which
//     carries window changes and TERM; sftp: ssh -T -s -- host sftp.
//   - ssh -L: ssh -W host:port, one client per connection.
//   - ssh -R: ssh -O forward -R bind:port:<local unix socket>, the socket
//     in a private temporary directory; closing cancels the same spec.
//
// Exit codes pass through unchanged. A remote program killed by a signal
// makes ssh exit 255 like a connection failure: OpenSSH's client reports
// no exit-signal, so neither can this executor. Environment requests from
// the client are not passed to the host. Signals other than the hangup
// are not supported. A hung-up session is closed the way an OpenSSH
// client disconnect closes it: a remote command without a PTY may
// outlive its channel.
//
// Every ssh runs with sshbridge.ExecArgv, which fails at once when the
// master is gone instead of connecting on its own. When the master turns
// out to be gone as a new channel opens (its socket is missing, or ssh
// cannot connect to it and `-O check` fails), the executor renews it once
// (sshbridge.RenewMaster) and opens the channel again. Channels already
// open fail with the master. The master itself is left to its
// ControlPersist; Close never sends -O exit.
package hostexec

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/KeithCoreDumped/agentbox/internal/sshbridge"
	"github.com/KeithCoreDumped/agentbox/internal/sshd"
)

const (
	// renewTimeout bounds re-establishing the master.
	renewTimeout = 60 * time.Second
	// controlTimeout bounds one ssh -O operation.
	controlTimeout = 15 * time.Second
	// clientExitWait is how long an ssh client gets to exit after a
	// hangup signal before it is killed, and how long its output may
	// still be drained afterwards.
	clientExitWait = 3 * time.Second
)

// Exec serves one SSH connection's channels on a remote host through its
// master. Create it with New; Executor and Forwarder go into
// sshd.Options; Close after sshd.Serve returns.
type Exec struct {
	d   sshbridge.Dest
	a   sshbridge.Auth
	log io.Writer

	mu     sync.Mutex
	sock   string
	since  time.Time // when sock was last obtained or renewed
	dir    string    // private directory for -R sockets, created lazily
	seq    int
	procs  map[*proc]struct{}
	conns  map[*stdioConn]struct{}
	lns    map[*listener]struct{}
	closed bool
}

// New establishes (or reuses) the master for d with a and returns an
// executor that runs everything through it. log receives diagnostics;
// nil discards them.
func New(ctx context.Context, d sshbridge.Dest, a sshbridge.Auth, log io.Writer) (*Exec, error) {
	if log == nil {
		log = io.Discard
	}
	since := time.Now()
	sock, err := sshbridge.EnsureMaster(ctx, d, a)
	if err != nil {
		return nil, err
	}
	return &Exec{
		d: d, a: a, log: log,
		sock: sock, since: since,
		procs: map[*proc]struct{}{},
		conns: map[*stdioConn]struct{}{},
		lns:   map[*listener]struct{}{},
	}, nil
}

// Executor returns the session executor for sshd.Options.
func (e *Exec) Executor() sshd.Executor { return executor{e} }

// Forwarder returns the port forwarder for sshd.Options.
func (e *Exec) Forwarder() sshd.Forwarder { return forwarder{e} }

// Close ends every ssh client still running, cancels the remaining
// remote forwardings and removes the temporary sockets. The master stays
// up for later connections until its ControlPersist expires.
func (e *Exec) Close() error {
	e.mu.Lock()
	e.closed = true
	e.mu.Unlock()
	e.endAll(nil)
	e.mu.Lock()
	dir := e.dir
	e.mu.Unlock()
	if dir != "" {
		return os.RemoveAll(dir)
	}
	return nil
}

// endAll hangs up the given processes (all tracked ones when nil) and
// closes every -W connection and -R listener.
func (e *Exec) endAll(running []sshd.Process) {
	e.mu.Lock()
	var ps []*proc
	if running == nil {
		for p := range e.procs {
			ps = append(ps, p)
		}
	} else {
		for _, rp := range running {
			if p, ok := rp.(*proc); ok {
				ps = append(ps, p)
			}
		}
	}
	var cs []*stdioConn
	for c := range e.conns {
		cs = append(cs, c)
	}
	var ls []*listener
	for l := range e.lns {
		ls = append(ls, l)
	}
	e.mu.Unlock()

	var wg sync.WaitGroup
	for _, p := range ps {
		wg.Add(1)
		go func() { defer wg.Done(); p.Hangup() }()
	}
	for _, c := range cs {
		wg.Add(1)
		go func() { defer wg.Done(); _ = c.Close() }()
	}
	for _, l := range ls {
		wg.Add(1)
		go func() { defer wg.Done(); _ = l.Close() }()
	}
	wg.Wait()
}

func (e *Exec) logf(format string, args ...any) {
	fmt.Fprintf(e.log, "hostexec: "+format+"\n", args...)
}

// master returns the socket to open a channel on and when it was
// obtained. A missing socket means the master exited (the remote went
// away or ControlPersist expired): it is renewed here, and renewed
// reports that this channel has used its one renewal.
func (e *Exec) master(ctx context.Context) (sock string, since time.Time, renewed bool, err error) {
	e.mu.Lock()
	sock, since = e.sock, e.since
	e.mu.Unlock()
	if _, err := os.Lstat(sock); err == nil {
		return sock, since, false, nil
	}
	sock, since, err = e.renew(ctx, since)
	return sock, since, true, err
}

// renew replaces the master after a use that started with the socket
// obtained at since failed; concurrent callers share one renewal.
func (e *Exec) renew(ctx context.Context, since time.Time) (string, time.Time, error) {
	ctx, cancel := context.WithTimeout(ctx, renewTimeout)
	defer cancel()
	e.logf("ssh master for %s is gone; re-establishing it", e.d)
	now := time.Now()
	sock, err := sshbridge.RenewMaster(ctx, e.d, e.a, since)
	if err != nil {
		e.logf("re-establishing the ssh master for %s: %v", e.d, err)
		return "", time.Time{}, err
	}
	e.mu.Lock()
	e.sock = sock
	if now.After(e.since) {
		e.since = now
	}
	since = e.since
	e.mu.Unlock()
	return sock, since, nil
}

// masterDown reports whether the master at sock no longer answers
// `-O check`.
func (e *Exec) masterDown(sock string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), controlTimeout)
	defer cancel()
	argv := sshbridge.ExecArgv(e.d, sock, "-O", "check")
	return exec.CommandContext(ctx, argv[0], argv[1:]...).Run() != nil
}

// retryable reports whether a channel that failed with exit code code
// and ssh's own output out never reached the master, so opening it
// again cannot repeat anything on the remote, and whether the master is
// in fact down.
func (e *Exec) retryable(sock string, code int, out []byte) bool {
	return code == 255 && muxConnectFailed(out) && e.masterDown(sock)
}

// muxFailurePrefixes start the lines ssh prints when it cannot talk to
// the master at all: the control socket refuses connections (a master
// killed without removing it) or does not answer the hello. A request
// that reached the master may have opened a remote session, so nothing
// later in the exchange is listed.
var muxFailurePrefixes = []string{
	"Control socket connect(",
	"mux_client_hello_exchange:",
}

// mayBeMuxFailure reports whether out, possibly incomplete, consists of
// nothing but lines of muxFailurePrefixes.
func mayBeMuxFailure(out []byte) bool {
	lines := strings.Split(string(out), "\n")
	for i, l := range lines {
		l = strings.TrimSuffix(l, "\r")
		last := i == len(lines)-1
		if l == "" {
			continue
		}
		ok := false
		for _, p := range muxFailurePrefixes {
			if strings.HasPrefix(l, p) || (last && strings.HasPrefix(p, l)) {
				ok = true
				break
			}
		}
		if !ok {
			return false
		}
	}
	return true
}

// muxConnectFailed reports whether out is a complete mux connection
// failure message.
func muxConnectFailed(out []byte) bool {
	return strings.TrimSpace(string(out)) != "" && mayBeMuxFailure(out) && strings.HasSuffix(string(out), "\n")
}

// muxFilter holds back a new channel's ssh diagnostics while they could
// be a mux connection failure, which is then retried rather than shown.
// Anything else is passed through from the first differing byte on.
type muxFilter struct {
	held    []byte
	passing bool
}

// feed returns what to emit now for b.
func (f *muxFilter) feed(b []byte) []byte {
	if f.passing {
		return b
	}
	f.held = append(f.held, b...)
	if mayBeMuxFailure(f.held) {
		return nil
	}
	return f.flush()
}

// flush ends the filter and returns what it held.
func (f *muxFilter) flush() []byte {
	f.passing = true
	out := f.held
	f.held = nil
	return out
}

// ptyEnv is the environment of an ssh client under a PTY: the host's,
// with TERM set to the client's terminal type (ssh -tt sends it in its
// pty request) or removed when the client sent none.
func ptyEnv(term string) []string {
	var env []string
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "TERM=") {
			env = append(env, kv)
		}
	}
	if term != "" {
		env = append(env, "TERM="+term)
	}
	return env
}

// tempBase is where the private -R socket directory is created: the
// system temporary directory unless its path would leave too little of
// sun_path (104 bytes on macOS) or contains characters an ssh forward
// spec cannot carry.
func tempBase() string {
	d := os.TempDir()
	if len(d) > 60 || strings.ContainsAny(d, " \t:") {
		return "/tmp"
	}
	return d
}

// socketPath returns a new path for a -R socket in the private
// directory, creating the directory (0700) on first use.
func (e *Exec) socketPath() (string, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed {
		return "", errors.New("hostexec: closed")
	}
	if e.dir == "" {
		dir, err := os.MkdirTemp(tempBase(), "abx-hx-")
		if err != nil {
			return "", err
		}
		if err := os.Chmod(dir, 0o700); err != nil {
			os.RemoveAll(dir)
			return "", err
		}
		e.dir = dir
	}
	e.seq++
	return filepath.Join(e.dir, fmt.Sprintf("r%d.sock", e.seq)), nil
}
