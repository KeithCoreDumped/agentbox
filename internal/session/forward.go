package session

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/KeithCoreDumped/agentbox/internal/auxfiles"
	"github.com/KeithCoreDumped/agentbox/internal/config"
	"github.com/KeithCoreDumped/agentbox/internal/container"
	"github.com/KeithCoreDumped/agentbox/internal/logging"
)

var registerProxy = container.ForwardProxy

// ForwardError carries the exit code and the cause of a forwarding failure.
// Causes come from the control plane and never contain proxy targets,
// credentials or values; callers must not add them either.
type ForwardError struct {
	Code  int
	Cause error
}

func (e *ForwardError) Error() string {
	msg, hint := "proxy tunnel unavailable", "run agentbox doctor, then retry"
	if e.Code == 95 {
		msg, hint = "proxy registration limit reached", "run agentbox stop and retry"
	}
	if e.Cause != nil {
		msg += ": " + e.Cause.Error()
	}
	return msg + "; " + hint
}
func (e *ForwardError) Unwrap() error { return e.Cause }
func ForwardExit(err error) int {
	var e *ForwardError
	if errors.As(err, &e) {
		return e.Code
	}
	return 92
}

// ExecErrorCategory is the log category of a failed exec: the registration
// limit is a configuration problem, everything else is provisioning.
func ExecErrorCategory(err error) string {
	if ForwardExit(err) == 95 {
		return "config"
	}
	return "provisioning"
}

type ExecReport struct {
	ProxyForward []logging.ProxyForward
	Notices      []logging.Notice
}

// proxyTarget performs no DNS lookup and returns only a numeric loopback target.
func proxyTarget(value string) (*url.URL, string, uint16, bool) {
	raw := strings.TrimSpace(value)
	if !strings.Contains(raw, "://") {
		raw = "http://" + raw
	}
	u, e := url.Parse(raw)
	if e != nil {
		return nil, "", 0, false
	}
	host := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	ip := net.ParseIP(host)
	switch {
	case host == "localhost" || strings.HasSuffix(host, ".localhost") || ip != nil && ip.IsUnspecified():
		host = "127.0.0.1"
	case ip != nil && ip.IsLoopback():
		host = ip.String()
	default:
		return nil, "", 0, false
	}
	p := u.Port()
	if p == "" {
		switch strings.ToLower(u.Scheme) {
		case "http":
			p = "80"
		case "https":
			p = "443"
		case "socks4", "socks4a", "socks5", "socks5h":
			p = "1080"
		default:
			return nil, "", 0, false
		}
	}
	n, e := strconv.ParseUint(p, 10, 16)
	if e != nil || n == 0 {
		return nil, "", 0, false
	}
	return u, net.JoinHostPort(host, p), uint16(n), true
}
func forwardedProxyEnv(c container.Info, environ []string, wl config.EnvPassthrough, report *ExecReport) ([]string, error) {
	if c.Labels[container.LabelNetwork] == "proxy" {
		for _, kv := range environ {
			k, _, _ := strings.Cut(kv, "=")
			if envAllowed(k, wl) && strings.HasSuffix(strings.ToLower(k), "_proxy") {
				report.Notices = append(report.Notices, logging.Notice{Code: "dropped-proxy", Message: "proxied workspace; proxy variable is not forwarded: " + k})
			}
		}
		return nil, nil
	}
	// Avoid probing helpers when there are no relevant caller variables.
	var candidates []string
	for _, kv := range environ {
		k, _, _ := strings.Cut(kv, "=")
		if envAllowed(k, wl) && loopbackProxy(kv) {
			candidates = append(candidates, kv)
		}
	}
	if len(candidates) == 0 {
		return nil, nil
	}
	proto, e := container.AppliedProtocol(c)
	if e != nil {
		return nil, &ForwardError{92, e}
	}
	if proto < auxfiles.TunnelProtocol {
		for _, kv := range candidates {
			k, _, _ := strings.Cut(kv, "=")
			report.Notices = append(report.Notices, logging.Notice{Code: "dropped-proxy", Message: k + " points to loopback; run agentbox upgrade to enable forwarding"})
		}
		return nil, nil
	}
	cache := map[string]uint16{}
	var out []string
	for _, kv := range candidates {
		k, v, _ := strings.Cut(kv, "=")
		u, target, want, ok := proxyTarget(v)
		if !ok {
			out = append(out, kv)
			continue
		}
		port := cache[target]
		if port == 0 {
			var code int
			var e error
			port, code, e = registerProxy(c, target)
			if e != nil {
				return nil, &ForwardError{code, e}
			}
			cache[target] = port
		}
		// The guest always listens on 127.0.0.1; its ::1 listener is best
		// effort because Docker disables IPv6 by default. IPv6 literals
		// (::1, ::, IPv4-mapped) are therefore always rewritten. Only a port
		// change is worth a notice: the address family is not user-visible.
		if port != want || strings.Contains(u.Hostname(), ":") {
			u.Host = net.JoinHostPort("127.0.0.1", strconv.Itoa(int(port)))
			v = u.String()
		}
		if port != want {
			report.Notices = append(report.Notices, logging.Notice{Code: "proxy-forward-port", Message: fmt.Sprintf("%s uses container port %d", k, port)})
		}
		out = append(out, k+"="+v)
		report.ProxyForward = append(report.ProxyForward, logging.ProxyForward{Name: k, Port: port})
	}
	return out, nil
}

// LoopbackProbe is the reachability of one caller loopback proxy variable.
type LoopbackProbe struct {
	Name      string
	Reachable bool
}

// ProbeLoopbackProxies reports names and reachability only, sorted by name;
// callers must not log targets.
func ProbeLoopbackProxies(environ []string, wl config.EnvPassthrough) []LoopbackProbe {
	var out []LoopbackProbe
	for _, kv := range environ {
		k, v, _ := strings.Cut(kv, "=")
		if !envAllowed(k, wl) || !loopbackProxy(kv) {
			continue
		}
		_, target, _, ok := proxyTarget(v)
		if !ok {
			continue
		}
		c, e := net.DialTimeout("tcp", target, 500*time.Millisecond)
		out = append(out, LoopbackProbe{k, e == nil})
		if c != nil {
			c.Close()
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}
