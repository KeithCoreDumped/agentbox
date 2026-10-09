package proxy

import (
	"fmt"
	"gopkg.in/yaml.v3"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func hostConfig() Config {
	c := Default()
	c.Host.Upstream = "socks5://user:private@127.0.0.1:50937"
	return c
}
func TestPolicyAndHostRender(t *testing.T) {
	c := hostConfig()
	c.Reject = []string{"bad.example"}
	c.Direct = []string{"full:good.example", "1.2.3.4", "1.2.4.7/24"}
	c.Proxy = []string{"keyword:cdn"}
	c.Gateway.Enable = true
	data, e := Render(c)
	if e != nil {
		t.Fatal(e)
	}
	var m map[string]any
	if e = yaml.Unmarshal(data, &m); e != nil {
		t.Fatal(e)
	}
	rules, _ := NativeRules(m)
	want := []string{"IP-CIDR,198.51.100.0/24,REJECT,no-resolve", "IP-CIDR,203.0.113.0/24,REJECT,no-resolve", "DOMAIN-SUFFIX,bad.example,REJECT", "DOMAIN,good.example,DIRECT", "IP-CIDR,1.2.3.4/32,DIRECT,no-resolve", "IP-CIDR,1.2.4.0/24,DIRECT,no-resolve", "DOMAIN-KEYWORD,cdn,agentbox-upstream", "MATCH,agentbox-upstream"}
	if fmt.Sprint(rules) != fmt.Sprint(want) {
		t.Fatalf("rules=%v", rules)
	}
	if strings.Contains(c.Redacted().Host.Upstream, "private") || strings.Contains(c.Redacted().Host.Upstream, "user:") {
		t.Fatal("upstream credential leaked")
	}
	boot := string(Bootstrap(c))
	if strings.Index(boot, "iptables -I OUTPUT") > strings.Index(boot, "exec /mihomo") {
		t.Fatal("listeners start before boundary")
	}
	if !strings.Contains(boot, "--mark 17890") || !strings.Contains(boot, "--mark 18080") {
		t.Fatal("missing scoped marks")
	}
}
func TestRuleErrors(t *testing.T) {
	for _, item := range []string{"", "*.example.com", "full:", "http://example.com", "::1", "1.2.3.999", "1.2.3.0/99", "example.com,DIRECT", " leading.example", "keyword:foo\nbar"} {
		t.Run(item, func(t *testing.T) {
			if _, e := Rule(item, "DIRECT"); e == nil {
				t.Fatalf("accepted %q", item)
			}
		})
	}
	c := hostConfig()
	c.Direct = []string{"Example.com"}
	c.Proxy = []string{"example.com"}
	if _, e := PolicyRules(c); e == nil {
		t.Fatal("duplicate accepted")
	}
}
func TestProxyConfigurationErrors(t *testing.T) {
	for _, mutate := range []func(*Config){func(c *Config) { c.Subnet = "10.1.0.0/24" }, func(c *Config) { c.Subnet = "198.51.100.0/25" }, func(c *Config) { c.EgressSubnet = c.Subnet }, func(c *Config) { c.Host.Upstream = "https://user:private@localhost:9" }, func(c *Config) { c.Host.Upstream = "socks5://localhost" }, func(c *Config) { c.Final = "allow" }, func(c *Config) { c.Gateway.Enable = true; c.Gateway.Port = c.Host.RelayPort }} {
		c := hostConfig()
		mutate(&c)
		if e := Validate(c); e == nil {
			t.Fatalf("accepted %#v", c)
		}
	}
	if DynamicRange("198.51.0.0/16") != "198.51.128.0/17" {
		t.Fatal("incorrect allocation range")
	}
}
func standalone(t *testing.T, text string) Config {
	t.Helper()
	c := Default()
	c.Mode = "standalone"
	c.Standalone.Target = "node"
	c.Standalone.Config = filepath.Join(t.TempDir(), "config.yaml")
	if e := os.WriteFile(c.Standalone.Config, []byte(text), 0600); e != nil {
		t.Fatal(e)
	}
	return c
}
func TestStandaloneReservedAndMatch(t *testing.T) {
	c := standalone(t, "mode: global\ndns:\n  enable: true\nhosts:\n  gw.agentbox: 1.2.3.4\nproxies:\n  - {name: node, type: direct, routing-mark: 18080}\n")
	_, e := Render(c)
	for _, key := range []string{"mode", "dns.enable", "hosts.gw.agentbox", "routing-mark"} {
		if e == nil || !strings.Contains(e.Error(), key) {
			t.Fatalf("missing conflict %s: %v", key, e)
		}
	}
	c = standalone(t, "proxies:\n  - {name: node, type: direct}\nrules:\n  - MATCH,node\ndns:\n  nameserver: [1.1.1.1]\n")
	b, e := Render(c)
	if e != nil {
		t.Fatal(e)
	}
	if strings.Count(string(b), "MATCH,") != 1 {
		t.Fatal("native match duplicated")
	}
	c.FinalExplicit = true
	if _, e = Render(c); e == nil {
		t.Fatal("explicit final conflict accepted")
	}
	c = standalone(t, "proxies:\n  - {name: node, type: direct}\n")
	b, e = Render(c)
	if e != nil || !strings.Contains(string(b), "MATCH,node") {
		t.Fatalf("match not appended: %v", e)
	}
}

// Mark exceptions exist only for enabled keeper listeners, and both
// protected subnets are rejected for ordinary sockets.
func TestBootstrapBoundary(t *testing.T) {
	c := Default()
	c.Host.Upstream = "socks5://proxy.example:1080"
	boot := string(Bootstrap(c))
	if strings.Contains(boot, "--mark") {
		t.Fatalf("mark exception without relay or gateway:\n%s", boot)
	}
	for _, want := range []string{
		"iptables -A AGENTBOX_OUT -d 198.51.100.0/24 -j REJECT",
		"iptables -A AGENTBOX_OUT -d 203.0.113.0/24 -j REJECT",
		`iptables -I INPUT 1 -i "$internal_if" -d 203.0.113.0/24 -j REJECT`,
		`iptables -I FORWARD 1 -i "$internal_if" -o "$egress_if" -j REJECT`,
		"iptables -I OUTPUT 1 -j AGENTBOX_OUT",
	} {
		if !strings.Contains(boot, want) {
			t.Errorf("bootstrap missing %q", want)
		}
	}
	c = hostConfig()
	c.Gateway.Enable = true
	boot = string(Bootstrap(c))
	for _, want := range []string{
		"--mark 17890 -d 203.0.113.1 -p tcp --dport 17890 -j RETURN",
		"--mark 18080 -d 203.0.113.1 -p tcp --dport 18080 -j RETURN",
	} {
		if !strings.Contains(boot, want) {
			t.Errorf("bootstrap missing %q", want)
		}
	}
	if strings.Index(boot, "--mark 18080") > strings.Index(boot, "-d 203.0.113.0/24 -j REJECT") {
		t.Fatal("mark exception follows the reject")
	}
}
