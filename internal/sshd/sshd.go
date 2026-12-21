// Package sshd is the embedded SSH server run by `agentbox ssh-proxy` on
// the host: one SSH connection carried over the proxy's stdio, reached
// through the tunnel bridge stream or an outer, authenticated ssh
// (docs/plans/261221-remote.md §3).
//
// The server authenticates nothing (only "none"), uses an ephemeral host
// key, and serves concurrent session (exec, shell with PTY, subsystem),
// direct-tcpip and tcpip-forward channels plus keepalives. It does not run
// anything itself: session channels go to an Executor (docker exec into a
// workspace or another container), port forwarding to a Forwarder. The
// server is portable (darwin and linux); in-container process handling
// lives behind the executor.
package sshd

import (
	"context"
	"io"
	"net"
)

// Options configures Serve.
type Options struct {
	// Executor runs session channels. Required.
	Executor Executor
	// Forwarder serves direct-tcpip (ssh -L) and tcpip-forward (ssh -R).
	// Nil refuses both with ForwardingUnavailable as the reason.
	Forwarder Forwarder
	// Log receives diagnostics (never environment values). Nil
	// discards them.
	Log io.Writer
}

// ForwardingUnavailable is the rejection reason sent for forwarding
// requests when Options.Forwarder is nil.
const ForwardingUnavailable = "agentbox: port forwarding is not available for this target"

// PTY is a pty-req: the terminal type and the initial window size.
type PTY struct {
	Term                      string
	Cols, Rows, Width, Height uint32
}

// Request describes one session channel's program.
type Request struct {
	// Command is the exec request's command string. Empty with an empty
	// Subsystem means a shell request.
	Command string
	// Subsystem names a subsystem request ("sftp").
	Subsystem string
	// Env holds the client's env requests in arrival order.
	Env [][2]string
	// PTY is set when the client requested a terminal.
	PTY *PTY
}

// Shell reports whether r is a shell request.
func (r Request) Shell() bool { return r.Command == "" && r.Subsystem == "" }

// ExitStatus is how a session process ended. Signal, when set, is the
// SSH signal name (without "SIG") and is sent as exit-signal; otherwise
// Code is sent as exit-status.
type ExitStatus struct {
	Code   int
	Signal string
}

// Process is a running session program.
//
// Stdout (and Stderr, nil under a PTY where both are merged into Stdout)
// reach EOF once the program has ended; the server drains them before it
// calls Wait. Closing Stdin delivers EOF to the program (a no-op under a
// PTY).
type Process interface {
	Stdin() io.WriteCloser
	Stdout() io.Reader
	Stderr() io.Reader
	// Wait blocks until the program has ended.
	Wait() ExitStatus
	// Resize applies a window-change; an error when there is no PTY.
	Resize(cols, rows, width, height uint32) error
	// Signal delivers an SSH signal request (name without "SIG").
	Signal(name string) error
	// Hangup ends the program because its channel was closed while it
	// still ran. It returns once the executor's hangup sequence is done.
	Hangup()
}

// Executor starts session programs for one connection.
type Executor interface {
	// Start launches req. A returned error is shown to the client on
	// the channel's stderr; an error implementing ExitCode() int sets
	// the exit status (1 otherwise).
	Start(ctx context.Context, req Request) (Process, error)
	// Disconnect ends the programs still running when the connection
	// closes and returns once the executor's disconnect sequence is
	// done. It is called once, possibly with no processes.
	Disconnect(running []Process)
}

// Forwarder carries port forwarding for the target.
type Forwarder interface {
	// Dial connects to host:port as seen from the target (ssh -L).
	Dial(ctx context.Context, host string, port uint32) (net.Conn, error)
	// Listen listens on host:port in the target (ssh -R). Port 0 asks
	// for any free port; the listener's Addr reports the one chosen.
	Listen(ctx context.Context, host string, port uint32) (net.Listener, error)
}
