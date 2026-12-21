// Package sshbridge holds the host-side pieces of the SSH bridge shared
// by the local opener and the remote `agentbox ssh-proxy` endpoint
// (docs/plans/261216-ssh-bridge.md): the outer ssh argv, the remote
// command string, remote agentbox discovery and its cache, and the
// one-line handshake with its agent-facing error messages.
//
// Nothing here talks to Docker. Inputs that reach a remote shell come
// from validated [[ssh]] grants (grants.SSHGrant); the quoting below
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

// RemoteCommand is the command string the outer ssh hands to the remote
// login shell: '<agentbox>' ssh-proxy '<workspace>'. agentboxPath is an
// absolute path or starts with "~/"; workspace is a canonical path or
// list ID and is always passed literally (ssh-proxy expands a leading
// "~/" itself).
func RemoteCommand(agentboxPath, workspace string) string {
	return quotePath(agentboxPath) + " " + ProxyVerb + " " + shellQuote(workspace)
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

// OuterArgv is the host ssh argv (argv[0] = "ssh") running remoteCmd on
// host: ssh -o BatchMode=yes ... -T -- <host> <remoteCmd>. host comes
// after "--" so it can never be read as an option; grants additionally
// reject a leading '-'.
func OuterArgv(host, remoteCmd string) []string {
	argv := append([]string{sshBin}, baseOptions...)
	return append(argv, "--", host, remoteCmd)
}

// RemoteArgsCommand is the remote command string '<agentbox>' 'arg'...
// for the management verbs the local host runs over a separate outer
// ssh (`ssh-proxy --check`, `ssh disconnect --id`). Each arg is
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
