package sshbridge

import (
	"errors"
	"fmt"
	"strings"
)

// Kind classifies a failure to open a bridge, as seen on the local host.
type Kind int

const (
	// KindConnect: the outer ssh failed (authentication, host key,
	// network) before any handshake: ssh exit 255 without a handshake.
	KindConnect Kind = iota + 1
	// KindNotFound: the remote shell could not run agentbox (exit 126/127
	// without a handshake, or discovery found nothing).
	KindNotFound
	// KindIncompatible: the remote answered with something that is not a
	// supported handshake, or exited before writing one.
	KindIncompatible
	// KindRemote: ssh-proxy sent an err handshake; Code tells which.
	KindRemote
	// KindUnauthorized: the name is not granted by the local workspace
	// grant (or the grant cannot be read).
	KindUnauthorized
	// KindLocalHelper: the local container helper predates the bridge.
	KindLocalHelper
)

// Failure is a classified bridge-open failure. Error() is the host-side
// description (logs, `ssh check`); AgentMessage is the line the
// container's ssh client prints.
type Failure struct {
	Kind Kind
	// Code is the remote code for KindRemote.
	Code Code
	// Detail is the remote handshake message or a short local reason.
	// It is shown sanitized to a single line.
	Detail string
	// ExitCode is the outer ssh exit status when known (-1 otherwise).
	ExitCode int
	// Stderr is the tail of the outer ssh stderr, for host logs only.
	Stderr string
}

func (f *Failure) Error() string {
	var b strings.Builder
	switch f.Kind {
	case KindConnect:
		b.WriteString("ssh authentication or connection failed")
	case KindNotFound:
		b.WriteString("remote agentbox not found")
	case KindIncompatible:
		b.WriteString("remote agentbox gave no usable handshake")
	case KindRemote:
		b.WriteString("remote ssh-proxy refused: " + string(f.Code))
	case KindUnauthorized:
		b.WriteString("bridge name not authorized")
	case KindLocalHelper:
		b.WriteString("local container helper too old for the ssh bridge")
	default:
		b.WriteString("ssh bridge failed")
	}
	if f.Detail != "" {
		b.WriteString(": " + SanitizeLine(f.Detail, 300))
	}
	if f.ExitCode >= 0 && (f.Kind == KindConnect || f.Kind == KindNotFound || f.Kind == KindIncompatible) {
		fmt.Fprintf(&b, " (ssh exit %d)", f.ExitCode)
	}
	if s := SanitizeLine(f.Stderr, 300); s != "" {
		b.WriteString("; ssh stderr: " + s)
	}
	return b.String()
}

// RemoteFailure is the Failure for an err handshake.
func RemoteFailure(h Handshake) *Failure {
	return &Failure{Kind: KindRemote, Code: h.Code, Detail: h.Message, ExitCode: -1}
}

// ExitFailure classifies an outer ssh that exited with exitCode before a
// handshake was read. 255 is ssh's own failure; 126/127 are the remote
// shell failing to run agentbox (not executable / command not found).
// Anything else means the remote ran something that is not a working
// ssh-proxy. stderrTail is kept for host logs.
func ExitFailure(exitCode int, stderrTail string) *Failure {
	f := &Failure{ExitCode: exitCode, Stderr: stderrTail}
	switch {
	case exitCode == 255:
		f.Kind = KindConnect
	case exitCode == 126 || exitCode == 127:
		f.Kind = KindNotFound
	default:
		f.Kind = KindIncompatible
	}
	return f
}

// AsFailure returns err as a *Failure, wrapping anything else as
// KindIncompatible (a malformed handshake, an I/O error).
func AsFailure(err error) *Failure {
	var f *Failure
	if errors.As(err, &f) {
		return f
	}
	return &Failure{Kind: KindIncompatible, Detail: err.Error(), ExitCode: -1}
}

// AgentMessage is the single stable line shown to the agent inside the
// local container for a bridge named name to host. Every line names who
// must act; when the user must act it tells the agent to stop retrying
// and ask the user, giving the exact command.
func (f *Failure) AgentMessage(name, host string) string {
	pre := "agentbox: ssh " + name + ": "
	check := "agentbox ssh check " + name
	detail := ""
	if d := SanitizeLine(f.Detail, 300); d != "" {
		detail = " (" + d + ")"
	}
	switch f.Kind {
	case KindConnect:
		return pre + "cannot reach host " + host + " (ssh authentication or connection failed); stop and ask the user to run: " + check
	case KindNotFound:
		return pre + "agentbox was not found on host " + host + "; stop and ask the user to install agentbox there or set agentbox in the [[ssh]] grant, then run: " + check
	case KindIncompatible:
		return pre + "agentbox on host " + host + " did not answer the bridge handshake (not installed, too old, or failed)" + detail + "; stop and ask the user to run: " + check
	case KindUnauthorized:
		return pre + "not authorized for this workspace (no [[ssh]] entry named " + name + " in the workspace grant)" + detail + "; stop and ask the user to add it with: agentbox grant edit"
	case KindLocalHelper:
		return pre + "this container's helper is too old for the ssh bridge; stop and ask the user to run on this machine: agentbox upgrade"
	case KindRemote:
		switch f.Code {
		case CodeNoWorkspace:
			return pre + "the workspace on host " + host + " was not found" + detail + "; stop and ask the user to fix workspace in the [[ssh]] grant, then run: " + check
		case CodeUnmanaged:
			return pre + "the workspace on host " + host + " is not managed by agentbox" + detail + "; stop and ask the user to run agentbox manage on " + host + ", then run: " + check
		case CodeUpgrade:
			return pre + "the workspace on host " + host + " needs maintenance before use" + detail + "; stop and ask the user to run the named command on " + host + ", then run: " + check
		case CodeMaintenance:
			return pre + "the workspace on host " + host + " is under maintenance" + detail + "; retry in a few minutes; if it persists, stop and ask the user (agentbox ssh disconnect on " + host + " ends bridge sessions that keep maintenance waiting)"
		case CodeHelper:
			return pre + "the workspace container on host " + host + " is too old for the ssh bridge" + detail + "; stop and ask the user to run on " + host + ": agentbox upgrade"
		case CodeConfig:
			return pre + "the agentbox configuration on host " + host + " is invalid" + detail + "; stop and ask the user to fix it on " + host + " (agentbox config check / agentbox grant check), then run: " + check
		}
		return pre + "agentbox on host " + host + " failed" + detail + "; stop and ask the user to run: " + check
	}
	return pre + "the ssh bridge failed" + detail + "; stop and ask the user to run: " + check
}
