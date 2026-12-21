package sshbridge

import (
	"errors"
	"fmt"
	"net/netip"
	"strconv"
	"strings"
	"unicode"
)

// Dest is an ssh destination split the way OpenSSH needs it. OpenSSH does
// not parse user@host:port (the whole host:port becomes the host name) and
// its ssh:// URI form rejects IPv6 literals, so agentbox splits the value
// itself and passes -l user -p port -- host.
type Dest struct {
	// User is the login name (-l); empty leaves it to ssh_config.
	User string
	// Host is an ssh_config alias, a host name or an IP address (IPv6
	// without brackets). It always follows "--".
	Host string
	// Port is the decimal port (-p); empty leaves it to ssh_config.
	Port string
}

// ParseDest parses a grant host value. A value without '@' and ':' is
// used as is (an ssh_config Host alias or a host name). Otherwise the
// forms are user@host, host:port, user@host:port, [v6], [v6]:port,
// user@[v6]:port and a bare IPv6 address (with optional user@). Values
// starting with '-', containing whitespace or control characters, with
// an empty part or an invalid port are rejected.
func ParseDest(s string) (Dest, error) {
	if s == "" {
		return Dest{}, errors.New("empty ssh host")
	}
	for _, r := range s {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return Dest{}, fmt.Errorf("ssh host %q contains whitespace or control characters", s)
		}
	}
	if s[0] == '-' {
		return Dest{}, fmt.Errorf("ssh host %q must not start with '-'", s)
	}
	var d Dest
	hostport := s
	if i := strings.LastIndexByte(s, '@'); i >= 0 {
		d.User, hostport = s[:i], s[i+1:]
		if d.User == "" || d.User[0] == '-' {
			return Dest{}, fmt.Errorf("ssh host %q: invalid user", s)
		}
	}
	switch {
	case strings.HasPrefix(hostport, "["):
		end := strings.IndexByte(hostport, ']')
		if end < 0 {
			return Dest{}, fmt.Errorf("ssh host %q: missing ']'", s)
		}
		d.Host = hostport[1:end]
		if a, err := netip.ParseAddr(d.Host); err != nil || !a.Is6() {
			return Dest{}, fmt.Errorf("ssh host %q: %q is not an IPv6 address", s, d.Host)
		}
		rest := hostport[end+1:]
		if rest != "" {
			port, ok := strings.CutPrefix(rest, ":")
			if !ok {
				return Dest{}, fmt.Errorf("ssh host %q: unexpected text after ']'", s)
			}
			d.Port = port
			if !validPort(port) {
				return Dest{}, fmt.Errorf("ssh host %q: invalid port", s)
			}
		}
	case strings.Count(hostport, ":") > 1:
		// A bare IPv6 address; a port needs the bracket form.
		if a, err := netip.ParseAddr(hostport); err != nil || !a.Is6() {
			return Dest{}, fmt.Errorf("ssh host %q: write an IPv6 address with a port as [addr]:port", s)
		}
		d.Host = hostport
	default:
		host, port, hasPort := strings.Cut(hostport, ":")
		d.Host = host
		if hasPort {
			d.Port = port
			if !validPort(port) {
				return Dest{}, fmt.Errorf("ssh host %q: invalid port", s)
			}
		}
	}
	if d.Host == "" || d.Host[0] == '-' || strings.ContainsAny(d.Host, "@[]") {
		return Dest{}, fmt.Errorf("ssh host %q: invalid host name", s)
	}
	return d, nil
}

func validPort(p string) bool {
	if p == "" || len(p) > 5 {
		return false
	}
	for _, c := range p {
		if c < '0' || c > '9' {
			return false
		}
	}
	n, _ := strconv.Atoi(p)
	return n >= 1 && n <= 65535
}

// Args is the destination part of an ssh argv: [-l user] [-p port] -- host.
// Callers put other options before it and the remote command after it.
func (d Dest) Args() []string {
	return append(d.options(), "--", d.Host)
}

func (d Dest) options() []string {
	var a []string
	if d.User != "" {
		a = append(a, "-l", d.User)
	}
	if d.Port != "" {
		a = append(a, "-p", d.Port)
	}
	return a
}

// String is the canonical spelling: [user@]host[:port], IPv6 in brackets
// when a port follows.
func (d Dest) String() string {
	var b strings.Builder
	if d.User != "" {
		b.WriteString(d.User + "@")
	}
	if d.Port != "" && strings.Contains(d.Host, ":") {
		b.WriteString("[" + d.Host + "]:" + d.Port)
	} else if d.Port != "" {
		b.WriteString(d.Host + ":" + d.Port)
	} else {
		b.WriteString(d.Host)
	}
	return b.String()
}
