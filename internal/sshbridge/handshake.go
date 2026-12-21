package sshbridge

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
)

// Handshake grammar (one line on ssh-proxy's stdout, before any raw byte):
//
//	agentbox-ssh-proxy SP 1 SP ok SP <exec-id> LF
//	agentbox-ssh-proxy SP 1 SP err SP <code> SP <message> LF
//
// <exec-id> and <code> are non-empty tokens of [A-Za-z0-9._-]; <message>
// is printable text without control characters (it may be empty, in which
// case the separating space may be absent). The line is at most
// MaxHandshakeLine bytes including LF.
const (
	HandshakeMagic   = "agentbox-ssh-proxy"
	HandshakeVersion = 1
	MaxHandshakeLine = 1024
)

// Code is a remote failure class carried in an err handshake.
type Code string

// Handshake error codes.
const (
	// CodeNoWorkspace: the target matches no managed workspace and no
	// container.
	CodeNoWorkspace Code = "no-workspace"
	// CodeNotRunning: the target is a container that is not running;
	// only workspaces are started on demand.
	CodeNotRunning Code = "not-running"
	// CodeUnmanaged: the path exists but is not a managed workspace.
	CodeUnmanaged Code = "unmanaged"
	// CodeUpgrade: the workspace needs `agentbox upgrade`, a migration,
	// `reset` or a finished maintenance operation before sessions run.
	CodeUpgrade Code = "upgrade"
	// CodeMaintenance: maintenance currently holds the workspace.
	CodeMaintenance Code = "maintenance"
	// CodeHelper: the remote container helper predates MinHelperProtocol.
	CodeHelper Code = "helper"
	// CodeConfig: the remote config.toml or workspace grant is invalid.
	CodeConfig Code = "config"
	// CodeInternal: anything else (Docker, provisioning, usage).
	CodeInternal Code = "internal"
)

func knownCode(c Code) bool {
	switch c {
	case CodeNoWorkspace, CodeNotRunning, CodeUnmanaged, CodeUpgrade, CodeMaintenance, CodeHelper, CodeConfig, CodeInternal:
		return true
	}
	return false
}

// Handshake is a parsed handshake line.
type Handshake struct {
	Version int
	OK      bool
	ExecID  string // set when OK
	Code    Code   // set when !OK
	Message string // set when !OK; single line
}

// OK is the success handshake for execID.
func OK(execID string) Handshake {
	return Handshake{Version: HandshakeVersion, OK: true, ExecID: execID}
}

// Fail is a failure handshake.
func Fail(code Code, message string) Handshake {
	return Handshake{Version: HandshakeVersion, Code: code, Message: message}
}

func validToken(s string) bool {
	if s == "" || len(s) > 128 {
		return false
	}
	for _, r := range s {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '.' || r == '_' || r == '-') {
			return false
		}
	}
	return true
}

// SanitizeLine folds s onto one printable line: control characters
// (including CR/LF and ESC) become spaces, runs of spaces collapse, and
// the result is cut to max bytes on a rune boundary (max <= 0: no cut).
func SanitizeLine(s string, max int) string {
	var b strings.Builder
	space := false
	for _, r := range s {
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r < 0xa0) || r == '�' {
			r = ' '
		}
		if r == ' ' {
			if space || b.Len() == 0 {
				continue
			}
			space = true
		} else {
			space = false
		}
		if max > 0 && b.Len()+len(string(r)) > max {
			break
		}
		b.WriteRune(r)
	}
	return strings.TrimRight(b.String(), " ")
}

// Line renders h as its handshake line, including the trailing LF. The
// message is sanitized and shortened so the line fits MaxHandshakeLine.
func (h Handshake) Line() (string, error) {
	if h.OK {
		if !validToken(h.ExecID) {
			return "", fmt.Errorf("handshake: invalid exec ID %q", h.ExecID)
		}
		return fmt.Sprintf("%s %d ok %s\n", HandshakeMagic, HandshakeVersion, h.ExecID), nil
	}
	if !validToken(string(h.Code)) {
		return "", fmt.Errorf("handshake: invalid code %q", h.Code)
	}
	head := fmt.Sprintf("%s %d err %s", HandshakeMagic, HandshakeVersion, h.Code)
	msg := SanitizeLine(h.Message, MaxHandshakeLine-len(head)-2)
	if msg == "" {
		return head + "\n", nil
	}
	return head + " " + msg + "\n", nil
}

// WriteHandshake writes h's line to w in one Write call.
func WriteHandshake(w io.Writer, h Handshake) error {
	line, err := h.Line()
	if err != nil {
		return err
	}
	_, err = io.WriteString(w, line)
	return err
}

// ErrNoHandshake reports that the stream ended before a complete line.
var ErrNoHandshake = errors.New("ssh-proxy closed the stream before its handshake")

// HandshakeError is a malformed or incompatible handshake line. Line is
// the sanitized offending text, for host-side logs only.
type HandshakeError struct {
	Line   string
	Reason string
}

func (e *HandshakeError) Error() string {
	return fmt.Sprintf("invalid ssh-proxy handshake (%s): %q", e.Reason, e.Line)
}

// ReadHandshake reads exactly one handshake line from r, never more than
// MaxHandshakeLine bytes, leaving every following byte in r for the raw
// stream. EOF before LF returns ErrNoHandshake; any other malformed line,
// an unknown version or an unknown code returns *HandshakeError.
func ReadHandshake(r *bufio.Reader) (Handshake, error) {
	var line []byte
	for {
		b, err := r.ReadByte()
		if err != nil {
			if errors.Is(err, io.EOF) {
				return Handshake{}, ErrNoHandshake
			}
			return Handshake{}, err
		}
		if b == '\n' {
			break
		}
		line = append(line, b)
		if len(line) >= MaxHandshakeLine {
			return Handshake{}, &HandshakeError{Line: SanitizeLine(string(line), 120), Reason: "line too long"}
		}
	}
	s := strings.TrimSuffix(string(line), "\r")
	bad := func(reason string) (Handshake, error) {
		return Handshake{}, &HandshakeError{Line: SanitizeLine(s, 120), Reason: reason}
	}
	fields := strings.SplitN(s, " ", 4)
	if len(fields) < 3 || fields[0] != HandshakeMagic {
		return bad("not a handshake")
	}
	v, err := strconv.Atoi(fields[1])
	if err != nil || v < 1 {
		return bad("bad version")
	}
	if v != HandshakeVersion {
		return bad("unsupported version " + fields[1])
	}
	switch fields[2] {
	case "ok":
		if len(fields) != 4 || strings.Contains(fields[3], " ") || !validToken(fields[3]) {
			return bad("bad exec ID")
		}
		return Handshake{Version: v, OK: true, ExecID: fields[3]}, nil
	case "err":
		if len(fields) < 4 {
			return bad("missing code")
		}
		code, msg, _ := strings.Cut(fields[3], " ")
		if !validToken(code) {
			return bad("bad code")
		}
		if !knownCode(Code(code)) {
			// A newer remote may add codes; keep the message, classify
			// as internal so the agent still gets a stable line.
			msg = strings.TrimSpace(code + ": " + msg)
			code = string(CodeInternal)
		}
		return Handshake{Version: v, Code: Code(code), Message: SanitizeLine(msg, 0)}, nil
	}
	return bad("bad status")
}
