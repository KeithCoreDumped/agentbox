package proxy

import (
	"fmt"
	"gopkg.in/yaml.v3"
	"net/netip"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

var domain = regexp.MustCompile(`(?i)^[a-z0-9](?:[a-z0-9-]*[a-z0-9])?(?:\.[a-z0-9](?:[a-z0-9-]*[a-z0-9])?)*$`)

func Rule(item, target string) (string, error) {
	s := strings.ToLower(strings.TrimSpace(item))
	if s == "" || s != strings.ToLower(item) || strings.ContainsAny(s, ",\r\n") {
		return "", fmt.Errorf("invalid proxy list item")
	}
	if p, e := netip.ParsePrefix(s); e == nil {
		if !p.Addr().Is4() {
			return "", fmt.Errorf("IPv6 proxy rules are unsupported")
		}
		return "IP-CIDR," + p.Masked().String() + "," + target + ",no-resolve", nil
	}
	if ip, e := netip.ParseAddr(s); e == nil {
		if !ip.Is4() {
			return "", fmt.Errorf("IPv6 proxy rules are unsupported")
		}
		return "IP-CIDR," + ip.String() + "/32," + target + ",no-resolve", nil
	}
	kind := "DOMAIN-SUFFIX"
	value := s
	if strings.HasPrefix(s, "full:") {
		kind = "DOMAIN"
		value = strings.TrimPrefix(s, "full:")
	}
	if strings.HasPrefix(s, "keyword:") {
		kind = "DOMAIN-KEYWORD"
		value = strings.TrimPrefix(s, "keyword:")
	}
	if !domain.MatchString(value) || len(value) > 253 {
		return "", fmt.Errorf("invalid proxy domain rule")
	}
	// A malformed address must not silently become a domain suffix.
	if regexp.MustCompile(`^[0-9.]+$`).MatchString(value) {
		return "", fmt.Errorf("invalid IPv4 proxy rule")
	}
	return kind + "," + value + "," + target, nil
}
func Target(c Config) string {
	if c.Mode == "standalone" {
		return c.Standalone.Target
	}
	return "agentbox-upstream"
}
func PolicyRules(c Config) ([]string, error) {
	out := []string{"IP-CIDR," + c.Subnet + ",REJECT,no-resolve", "IP-CIDR," + c.EgressSubnet + ",REJECT,no-resolve"}
	seen := map[string]bool{}
	for _, l := range []struct {
		items  []string
		target string
	}{{c.Reject, "REJECT"}, {c.Direct, "DIRECT"}, {c.Proxy, Target(c)}} {
		for _, s := range l.items {
			r, e := Rule(s, l.target)
			if e != nil {
				return nil, e
			}
			parts := strings.Split(r, ",")
			key := parts[0] + "," + parts[1]
			if seen[key] {
				return nil, fmt.Errorf("duplicate proxy policy item")
			}
			seen[key] = true
			out = append(out, r)
		}
	}
	return out, nil
}

var reserved = []string{"mode", "port", "socks-port", "mixed-port", "redir-port", "tproxy-port", "listeners", "allow-lan", "bind-address", "external-controller", "external-controller-tls", "external-controller-unix", "external-ui", "external-ui-url", "external-ui-name", "secret", "tun", "interface-name", "routing-mark", "ipv6", "iptables", "dns.enable", "dns.listen", "dns.ipv6", "profile.store-fake-ip", "hosts.gw.agentbox"}
var names = map[string]bool{"agentbox-upstream": true, "agentbox-gateway-direct": true, "agentbox-gw": true, "agentbox-mix": true}

func at(m map[string]any, key string) (any, bool) {
	for {
		if v, ok := m[key]; ok {
			return v, true
		}
		a, b, more := strings.Cut(key, ".")
		v, ok := m[a]
		if !ok {
			return nil, false
		}
		if !more {
			return v, true
		}
		next, ok := v.(map[string]any)
		if !ok {
			return nil, false
		}
		m = next
		key = b
	}
}
func StandaloneConfig(c Config) (map[string]any, error) {
	path, e := Expand(c.Standalone.Config)
	if e != nil {
		return nil, e
	}
	data, e := os.ReadFile(path)
	if e != nil {
		return nil, fmt.Errorf("proxy.standalone.config is unreadable")
	}
	if len(data) > 8<<20 {
		return nil, fmt.Errorf("standalone config is too large")
	}
	var m map[string]any
	if e = yaml.Unmarshal(data, &m); e != nil || m == nil {
		return nil, fmt.Errorf("invalid standalone YAML")
	}
	var conflicts []string
	for _, k := range reserved {
		if _, ok := at(m, k); ok {
			conflicts = append(conflicts, k)
		}
	}
	found := false
	for _, kind := range []string{"proxies", "proxy-groups"} {
		if list, ok := m[kind].([]any); ok {
			for _, entry := range list {
				p, ok := entry.(map[string]any)
				if !ok {
					return nil, fmt.Errorf("invalid standalone proxy entry")
				}
				name, _ := p["name"].(string)
				if names[name] {
					conflicts = append(conflicts, kind+"."+name)
				}
				if _, ok := p["routing-mark"]; ok {
					conflicts = append(conflicts, kind+"."+name+".routing-mark")
				}
				if name == c.Standalone.Target && name != "" {
					found = true
				}
			}
		}
	}
	if len(conflicts) > 0 {
		sort.Strings(conflicts)
		return nil, fmt.Errorf("reserved standalone keys: %s", strings.Join(conflicts, ", "))
	}
	if !found {
		return nil, fmt.Errorf("proxy.standalone.target must name a proxy or proxy-group")
	}
	rules, e := NativeRules(m)
	if e != nil {
		return nil, e
	}
	for _, r := range rules {
		if strings.HasPrefix(strings.ToUpper(strings.TrimSpace(r)), "MATCH,") && c.FinalExplicit {
			return nil, fmt.Errorf("standalone MATCH conflicts with explicit proxy.final")
		}
	}
	return m, nil
}
func NativeRules(m map[string]any) ([]string, error) {
	v, ok := m["rules"]
	if !ok {
		return nil, nil
	}
	list, ok := v.([]any)
	if !ok {
		return nil, fmt.Errorf("standalone rules must be strings")
	}
	out := []string{}
	for _, x := range list {
		s, ok := x.(string)
		if !ok {
			return nil, fmt.Errorf("standalone rules must be strings")
		}
		out = append(out, s)
	}
	return out, nil
}
func child(m map[string]any, key string) map[string]any {
	if x, ok := m[key].(map[string]any); ok {
		return x
	}
	x := map[string]any{}
	m[key] = x
	return x
}
func Render(c Config) ([]byte, error) {
	if e := Validate(c); e != nil {
		return nil, e
	}
	m := map[string]any{}
	if c.Mode == "standalone" {
		var e error
		m, e = StandaloneConfig(c)
		if e != nil {
			return nil, e
		}
	}
	native, e := NativeRules(m)
	if e != nil {
		return nil, e
	}
	rules, _ := PolicyRules(c)
	rules = append(rules, native...)
	match := false
	for _, r := range native {
		if strings.HasPrefix(strings.ToUpper(strings.TrimSpace(r)), "MATCH,") {
			match = true
		}
	}
	if !match {
		target := map[string]string{"proxy": Target(c), "direct": "DIRECT", "reject": "REJECT"}[c.Final]
		rules = append(rules, "MATCH,"+target)
	}
	m["rules"] = rules
	m["mode"] = "rule"
	m["ipv6"] = false
	m["allow-lan"] = false
	if _, ok := m["log-level"]; !ok {
		m["log-level"] = "info"
	}
	child(m, "profile")["store-fake-ip"] = true
	m["tun"] = map[string]any{"enable": true, "stack": "system", "auto-route": true, "auto-detect-interface": true, "dns-hijack": []string{"any:53", "tcp://any:53"}}
	dns := child(m, "dns")
	dns["enable"] = true
	dns["listen"] = "0.0.0.0:53"
	dns["ipv6"] = false
	if _, ok := dns["enhanced-mode"]; !ok {
		dns["enhanced-mode"] = "fake-ip"
	}
	if _, ok := dns["fake-ip-range"]; !ok {
		dns["fake-ip-range"] = "198.18.0.1/16"
	}
	if _, ok := dns["nameserver"]; !ok {
		dns["nameserver"] = []string{"system"}
	}
	var proxies []any
	if c.Mode == "host" {
		u, _ := c.Upstream()
		port, _ := strconv.Atoi(u.Port())
		p := map[string]any{"name": "agentbox-upstream", "type": u.Scheme, "server": u.Hostname(), "port": port}
		if c.NeedsRelay() {
			p["server"] = c.KeeperIP()
			p["port"] = c.Host.RelayPort
			p["routing-mark"] = RelayMark
		}
		if u.Scheme == "socks5" {
			p["udp"] = !c.NeedsRelay()
		}
		if u.User != nil {
			p["username"] = u.User.Username()
			pw, _ := u.User.Password()
			p["password"] = pw
		}
		proxies = []any{p}
	} else {
		proxies, _ = m["proxies"].([]any)
	}
	if c.Gateway.Enable {
		proxies = append(proxies, map[string]any{"name": "agentbox-gateway-direct", "type": "direct", "routing-mark": GatewayMark})
		child(m, "hosts")["gw.agentbox"] = c.InternalIP()
		m["listeners"] = []any{map[string]any{"name": "agentbox-gw", "type": "tunnel", "listen": c.InternalIP(), "port": 8080, "network": []string{"tcp"}, "target": fmt.Sprintf("%s:%d", c.KeeperIP(), c.Gateway.Port), "proxy": "agentbox-gateway-direct"}, map[string]any{"name": "agentbox-mix", "type": "mixed", "listen": c.EgressIP(), "port": 7891}}
	}
	m["proxies"] = proxies
	return yaml.Marshal(m)
}

// Bootstrap installs the kernel boundary before mihomo opens any listener.
func Bootstrap(c Config) []byte {
	s := fmt.Sprintf(`set -eu
internal_if=$(ip -o -4 addr | awk -v ip='%s' 'split($4,a,"/") && a[1]==ip {print $2}')
egress_if=$(ip -o -4 addr | awk -v ip='%s' 'split($4,a,"/") && a[1]==ip {print $2}')
test -n "$internal_if"
test -n "$egress_if"
iptables -N AGENTBOX_OUT
iptables -A AGENTBOX_OUT -m conntrack --ctstate ESTABLISHED,RELATED -j RETURN
`, c.InternalIP(), c.EgressIP())
	if c.NeedsRelay() {
		s += fmt.Sprintf("iptables -A AGENTBOX_OUT -m mark --mark %d -d %s -p tcp --dport %d -j RETURN\n", RelayMark, c.KeeperIP(), c.Host.RelayPort)
	}
	if c.Gateway.Enable {
		s += fmt.Sprintf("iptables -A AGENTBOX_OUT -m mark --mark %d -d %s -p tcp --dport %d -j RETURN\n", GatewayMark, c.KeeperIP(), c.Gateway.Port)
	}
	s += fmt.Sprintf(`iptables -A AGENTBOX_OUT -d %s -j REJECT
iptables -A AGENTBOX_OUT -d %s -j REJECT
iptables -I OUTPUT 1 -j AGENTBOX_OUT
iptables -I INPUT 1 -i "$internal_if" -d %s -j REJECT
iptables -I INPUT 1 -m conntrack --ctstate ESTABLISHED,RELATED -j ACCEPT
iptables -I FORWARD 1 -i "$internal_if" -o "$egress_if" -j REJECT
exec /mihomo -d /root/.config/mihomo
`, c.Subnet, c.EgressSubnet, c.EgressSubnet)
	return []byte(s)
}
