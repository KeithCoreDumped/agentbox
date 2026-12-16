package session

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"testing"

	"github.com/KeithCoreDumped/agentbox/internal/auxfiles"
	"github.com/KeithCoreDumped/agentbox/internal/config"
	"github.com/KeithCoreDumped/agentbox/internal/container"
)

func TestProxyTarget(t *testing.T) {
	cases := []struct {
		url, target string
		port        uint16
	}{
		{"http://localhost", "127.0.0.1:80", 80}, {"https://a.localhost./p", "127.0.0.1:443", 443},
		{"socks5h://user:secret@[::1]", "[::1]:1080", 1080}, {"http://0.0.0.0:7890", "127.0.0.1:7890", 7890},
		{"http://[::]:7890", "127.0.0.1:7890", 7890}, {"127.0.0.2:123", "127.0.0.2:123", 123},
		{"weird://localhost", "", 0}, {"http://example.com:80", "", 0}, {"http://localhost:0", "", 0}, {"http://localhost:65536", "", 0},
	}
	for _, tc := range cases {
		u, target, port, ok := proxyTarget(tc.url)
		if ok != (tc.port != 0) || target != tc.target || port != tc.port {
			t.Errorf("case %q: %s %d %v", tc.url, target, port, ok)
		}
		if ok && strings.Contains(tc.url, "secret") && (u.User.String() != "user:secret") {
			t.Fatal("userinfo lost")
		}
	}
}

func TestForwardEnvironmentCompatibility(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	c := container.Info{Labels: map[string]string{container.LabelHelperProtocol: strconv.Itoa(auxfiles.TunnelProtocol)}}
	wl := config.EnvRules{Allow: []string{"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY"}}
	old := registerProxy
	defer func() { registerProxy = old }()
	calls := 0
	registerProxy = func(c container.Info, target string) (uint16, int, error) {
		calls++
		if target != "127.0.0.1:7890" {
			t.Fatalf("target: %s", target)
		}
		return 4567, 0, nil
	}
	r := ExecReport{}
	out, e := forwardedProxyEnv(c, []string{"HTTP_PROXY=http://user:secret@localhost:7890/path?q=x", "HTTPS_PROXY=http://127.0.0.1:7890"}, wl, &r)
	if e != nil || calls != 1 || len(r.ProxyForward) != 2 || len(r.Notices) != 2 {
		t.Fatalf("report %+v %v calls=%d", r, e, calls)
	}
	if out[0] != "HTTP_PROXY=http://user:secret@127.0.0.1:4567/path?q=x" {
		t.Fatalf("rewrite %q", out[0])
	}
	b, _ := json.Marshal(r)
	if strings.Contains(string(b), "secret") || strings.Contains(string(b), "http://") {
		t.Fatal("proxy value in report")
	}
	// Protocol 7/8 tunnels would reject the 2 MiB window as overflow.
	for _, old := range []string{"6", "8"} {
		c.Labels[container.LabelHelperProtocol] = old
		r = ExecReport{}
		out, e = forwardedProxyEnv(c, []string{"HTTP_PROXY=http://localhost:7890"}, wl, &r)
		if e != nil || len(out) != 0 || len(r.Notices) != 1 || !strings.Contains(r.Notices[0].Message, "upgrade") {
			t.Fatalf("old protocol %s: %+v %v", old, r, e)
		}
	}
	c.Labels[container.LabelHelperProtocol] = strconv.Itoa(auxfiles.TunnelProtocol)
	c.Labels[container.LabelNetwork] = "proxy"
	r = ExecReport{}
	out, e = forwardedProxyEnv(c, []string{"HTTP_PROXY=http://localhost:7890"}, wl, &r)
	if e != nil || len(out) != 0 {
		t.Fatal("proxy workspace forwarded")
	}
	delete(c.Labels, container.LabelNetwork)
	registerProxy = func(container.Info, string) (uint16, int, error) { return 0, 92, fmt.Errorf("failed") }
	r = ExecReport{}
	_, e = forwardedProxyEnv(c, []string{"HTTP_PROXY=http://localhost:7890"}, wl, &r)
	if ForwardExit(e) != 92 {
		t.Fatal("failure not 92")
	}
	registerProxy = func(container.Info, string) (uint16, int, error) { return 0, 95, fmt.Errorf("limit") }
	_, e = forwardedProxyEnv(c, []string{"HTTP_PROXY=http://localhost:7890"}, wl, &r)
	if ForwardExit(e) != 95 {
		t.Fatal("limit not 95")
	}
}

func TestForwardErrorKeepsCauseWithoutValues(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	c := container.Info{Labels: map[string]string{container.LabelHelperProtocol: strconv.Itoa(auxfiles.TunnelProtocol)}}
	wl := config.EnvRules{Allow: []string{"HTTP_PROXY"}}
	old := registerProxy
	defer func() { registerProxy = old }()
	for _, tc := range []struct {
		code       int
		cause, cat string
	}{
		{92, "proxy reaper unavailable", "provisioning"},
		{95, "at most 8 distinct proxy targets per container", "config"},
	} {
		registerProxy = func(container.Info, string) (uint16, int, error) { return 0, tc.code, errors.New(tc.cause) }
		_, e := forwardedProxyEnv(c, []string{"HTTP_PROXY=http://user:secret@127.0.0.1:7890"}, wl, &ExecReport{})
		msg := e.Error()
		if ForwardExit(e) != tc.code || !strings.Contains(msg, tc.cause) || ExecErrorCategory(e) != tc.cat {
			t.Errorf("code %d: exit %d category %q message %q", tc.code, ForwardExit(e), ExecErrorCategory(e), msg)
		}
		if strings.Contains(msg, "secret") || strings.Contains(msg, "7890") || strings.Contains(msg, "127.0.0.1") {
			t.Errorf("proxy value in message %q", msg)
		}
		if wrapped := fmt.Errorf("exec: %w", e); ForwardExit(wrapped) != tc.code {
			t.Errorf("wrapped exit %d", ForwardExit(wrapped))
		}
	}
	if ExecErrorCategory(errors.New("docker failed")) != "provisioning" {
		t.Fatal("non-forward error category")
	}
}

func TestForwardRewritesIPv6Loopback(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	c := container.Info{Labels: map[string]string{container.LabelHelperProtocol: strconv.Itoa(auxfiles.TunnelProtocol)}}
	wl := config.EnvRules{Allow: []string{"HTTP_PROXY"}}
	old := registerProxy
	defer func() { registerProxy = old }()
	registerProxy = func(container.Info, string) (uint16, int, error) { return 7890, 0, nil }
	for in, want := range map[string]string{
		"http://user:secret@[::1]:7890/p?q=x": "http://user:secret@127.0.0.1:7890/p?q=x",
		"http://[::]:7890":                    "http://127.0.0.1:7890",
		"http://[::ffff:127.0.0.1]:7890":      "http://127.0.0.1:7890",
		"http://127.0.0.1:7890":               "http://127.0.0.1:7890",
		"http://localhost:7890":               "http://localhost:7890",
	} {
		r := ExecReport{}
		out, e := forwardedProxyEnv(c, []string{"HTTP_PROXY=" + in}, wl, &r)
		if e != nil || len(out) != 1 || out[0] != "HTTP_PROXY="+want || len(r.Notices) != 0 || len(r.ProxyForward) != 1 {
			t.Errorf("%s: %v %v %+v", in, out, e, r)
		}
	}
}

func TestProbeLoopbackProxiesSortedByName(t *testing.T) {
	l, e := net.Listen("tcp4", "127.0.0.1:0")
	if e != nil {
		t.Fatal(e)
	}
	defer l.Close()
	addr := l.Addr().String()
	wl := config.EnvRules{Allow: []string{"HTTPS_PROXY", "ALL_PROXY", "HTTP_PROXY"}}
	got := ProbeLoopbackProxies([]string{"HTTPS_PROXY=http://" + addr, "HTTP_PROXY=http://" + addr, "ALL_PROXY=socks5://" + addr}, wl)
	var names []string
	for _, p := range got {
		if !p.Reachable {
			t.Errorf("%s unreachable", p.Name)
		}
		names = append(names, p.Name)
	}
	if strings.Join(names, ",") != "ALL_PROXY,HTTPS_PROXY,HTTP_PROXY" {
		t.Fatalf("order %v", names)
	}
}
