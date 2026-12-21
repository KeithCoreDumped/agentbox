// Package hostexec is a build-only placeholder: replaced by the hostexec
// branch, which implements the OpenSSH master executor for a remote host
// shell (docs/plans/261221-remote.md §3.2).
package hostexec

import (
	"context"
	"errors"
	"io"

	"github.com/KeithCoreDumped/agentbox/internal/sshbridge"
	"github.com/KeithCoreDumped/agentbox/internal/sshd"
)

// Exec runs session channels on a remote host through an ssh master.
type Exec struct{}

// New establishes the master for (d, a) and returns the executor.
func New(ctx context.Context, d sshbridge.Dest, a sshbridge.Auth, log io.Writer) (*Exec, error) {
	return nil, errors.New("hostexec: not implemented")
}

// Executor serves session channels.
func (e *Exec) Executor() sshd.Executor { return nil }

// Forwarder serves port forwarding.
func (e *Exec) Forwarder() sshd.Forwarder { return nil }

// Close releases the executor.
func (e *Exec) Close() error { return nil }
