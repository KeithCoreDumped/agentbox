// Package sshbridge holds the host-side pieces of the SSH bridge shared
// by the local opener and the remote `agentbox ssh-proxy` endpoint
// (docs/plans/261216-ssh-bridge.md): the outer ssh argv, the remote
// command string, remote agentbox discovery and its cache, and the
// one-line handshake with its agent-facing error messages.
//
// Nothing here talks to Docker. Inputs that reach a remote shell come
// from validated [[remote]] grants (grants.RemoteGrant); the quoting below
// relies on that validation and is not a general-purpose shell quoter
// for arbitrary bytes, although it is correct for any byte string a
// POSIX shell accepts in single quotes.
package sshbridge

import (
	"strings"

	"github.com/KeithCoreDumped/agentbox/internal/auxfiles"
)

// MinHelperProtocol is the oldest helper protocol of a target workspace
// container that ssh-proxy serves: its agentbox-exec must have the
// session entries the host-side server runs (auxfiles.RemoteProtocol).
// Older containers are refused with a hint to run `agentbox upgrade`.
const MinHelperProtocol = auxfiles.RemoteProtocol

// ProxyVerb is the remote management verb the outer ssh runs.
const ProxyVerb = "ssh-proxy"

// shellQuote single-quotes s for a POSIX shell (and csh/fish, given the
// grant charset): each single quote becomes the sequence quote,
// backslash, quote, quote.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// quotePath quotes a path for the remote login shell. A leading "~/" is
// emitted as "$HOME"/'rest' so the remote shell expands the home
// directory while the rest stays literal.
func quotePath(p string) string {
	if rest, ok := strings.CutPrefix(p, "~/"); ok {
		if rest == "" {
			return `"$HOME"/`
		}
		return `"$HOME"/` + shellQuote(rest)
	}
	return shellQuote(p)
}

// ProxyArgs are the ssh-proxy arguments for target (and the container
// user, if any): ssh-proxy --target T [--user U]. The target is passed
// literally; ssh-proxy expands a leading "~/" itself.
func ProxyArgs(target, user string) []string {
	args := []string{ProxyVerb, "--target", target}
	if user != "" {
		args = append(args, "--user", user)
	}
	return args
}

// ProxyCommand is the command string the outer ssh hands to the remote
// login shell: '<agentbox>' 'ssh-proxy' '--target' '<target>' ['--user'
// '<user>']. agentboxPath is absolute or starts with "~/".
func ProxyCommand(agentboxPath, target, user string) string {
	return RemoteArgsCommand(agentboxPath, ProxyArgs(target, user)...)
}

// sshBin names the ssh client; tests may point it elsewhere.
var sshBin = "ssh"

// baseOptions keep the outer connection non-interactive and free of any
// forwarding: the bridge carries only the remote command's stdio.
var baseOptions = []string{
	"-o", "BatchMode=yes",
	"-o", "ClearAllForwardings=yes",
	"-o", "ForwardAgent=no",
	"-o", "ForwardX11=no",
	"-o", "PermitLocalCommand=no",
	"-o", "ServerAliveInterval=30",
	"-T",
}

// RemoteArgsCommand is the remote command string '<agentbox>' 'arg'...
// for the remote agentbox commands the local host runs through the
// master (ssh-proxy, `remote disconnect --id`). Each arg is
// single-quoted; callers pass fixed verbs and validated grant values or
// exec IDs.
func RemoteArgsCommand(agentboxPath string, args ...string) string {
	var b strings.Builder
	b.WriteString(quotePath(agentboxPath))
	for _, a := range args {
		b.WriteString(" " + shellQuote(a))
	}
	return b.String()
}
