// Package proxy renders and validates proxy policy without invoking Docker.
package proxy

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

const DefaultImage = "docker.io/metacubex/mihomo:v1.19.32"
const RelayMark = 17890
const GatewayMark = 18080

type Config struct {
	Mode          string     `toml:"mode"`
	Image         string     `toml:"image"`
	Digest        string     `toml:"digest"`
	Subnet        string     `toml:"subnet"`
	EgressSubnet  string     `toml:"egress_subnet"`
	Final         string     `toml:"final"`
	Reject        []string   `toml:"reject"`
	Direct        []string   `toml:"direct"`
	Proxy         []string   `toml:"proxy"`
	Host          Host       `toml:"host"`
	Standalone    Standalone `toml:"standalone"`
	Gateway       Gateway    `toml:"gateway"`
	FinalExplicit bool       `toml:"-"`
}
type Host struct {
	Upstream  string `toml:"upstream"`
	RelayPort int    `toml:"relay_port"`
}
type Standalone struct {
	Config string `toml:"config"`
	Target string `toml:"target"`
}
type Gateway struct {
	Enable bool `toml:"enable"`
	Port   int  `toml:"port"`
}

func Default() Config {
	return Config{Mode: "host", Image: DefaultImage, Subnet: "198.51.100.0/24", EgressSubnet: "203.0.113.0/24", Final: "proxy", Host: Host{RelayPort: 17890}, Gateway: Gateway{Port: 18080}}
}

// CustomImage reports an image override. Agentbox renders for DefaultImage, so
// an override should only mirror that same version.
func (c Config) CustomImage() bool { return c.Image != DefaultImage }
func (c Config) Ref() string {
	if c.Digest == "" {
		return c.Image
	}
	if strings.Contains(c.Digest, "@") {
		return c.Digest
	}
	name := c.Image
	if i := strings.LastIndex(name, ":"); i > strings.LastIndex(name, "/") {
		name = name[:i]
	}
	return name + "@" + c.Digest
}
func Hash(data []byte) string { h := sha256.Sum256(data); return hex.EncodeToString(h[:]) }
func Address(subnet string, offset uint32) string {
	p, err := netip.ParsePrefix(subnet)
	if err != nil || !p.Addr().Is4() {
		return ""
	}
	b := p.Masked().Addr().As4()
	v := uint32(b[0])<<24 | uint32(b[1])<<16 | uint32(b[2])<<8 | uint32(b[3])
	v += offset
	return netip.AddrFrom4([4]byte{byte(v >> 24), byte(v >> 16), byte(v >> 8), byte(v)}).String()
}
func DynamicRange(subnet string) string {
	p, _ := netip.ParsePrefix(subnet)
	bits := p.Bits() + 1
	return Address(subnet, uint32(1)<<(32-bits)) + "/" + strconv.Itoa(bits)
}
func (c Config) InternalIP() string { return Address(c.Subnet, 2) }
func (c Config) EgressIP() string   { return Address(c.EgressSubnet, 2) }
func (c Config) KeeperIP() string   { return Address(c.EgressSubnet, 1) }
func (c Config) Upstream() (*url.URL, error) {
	u, e := url.Parse(c.Host.Upstream)
	if e != nil || u.Hostname() == "" || u.Port() == "" || u.Path != "" && u.Path != "/" || u.RawQuery != "" || u.Fragment != "" || u.Scheme != "http" && u.Scheme != "socks5" {
		return nil, fmt.Errorf("proxy.host.upstream must be an http:// or socks5:// URL with an explicit port")
	}
	n, e := strconv.Atoi(u.Port())
	if e != nil || n < 1 || n > 65535 {
		return nil, fmt.Errorf("proxy.host.upstream has an invalid port")
	}
	return u, nil
}
func Loopback(host string) bool {
	host = strings.ToLower(host)
	return host == "localhost" || net.ParseIP(host) != nil && net.ParseIP(host).IsLoopback()
}
func (c Config) NeedsRelay() bool {
	if c.Mode != "host" {
		return false
	}
	u, e := c.Upstream()
	return e == nil && Loopback(u.Hostname())
}
func (c Config) Redacted() Config {
	if u, e := c.Upstream(); e == nil && u.User != nil {
		u.User = url.User("REDACTED")
		c.Host.Upstream = u.String()
	}
	return c
}
func Expand(path string) (string, error) {
	if path == "~" || strings.HasPrefix(path, "~/") {
		h, e := os.UserHomeDir()
		if e != nil {
			return "", e
		}
		return filepath.Join(h, strings.TrimPrefix(path, "~/")), nil
	}
	return path, nil
}
func Validate(c Config) error {
	var errs []string
	add := func(s string) { errs = append(errs, s) }
	if c.Mode != "host" && c.Mode != "standalone" {
		add("proxy.mode must be host or standalone")
	}
	if c.Image == "" {
		add("proxy.image is empty")
	}
	a, ae := netip.ParsePrefix(c.Subnet)
	b, be := netip.ParsePrefix(c.EgressSubnet)
	for _, x := range []struct {
		name string
		p    netip.Prefix
		e    error
	}{{"subnet", a, ae}, {"egress_subnet", b, be}} {
		if x.e != nil || !x.p.Addr().Is4() || x.p.Bits() > 24 || x.p != x.p.Masked() {
			add("proxy." + x.name + " must be a canonical IPv4 subnet with prefix <= 24")
			continue
		}
		for _, protected := range []string{"10.0.0.0/8", "127.0.0.0/8", "198.18.0.0/15", "224.0.0.0/4"} {
			p := netip.MustParsePrefix(protected)
			if x.p.Overlaps(p) {
				add("proxy." + x.name + " overlaps an unsupported reserved range")
			}
		}
	}
	if ae == nil && be == nil && a.Overlaps(b) {
		add("proxy subnets overlap")
	}
	if c.Final != "proxy" && c.Final != "direct" && c.Final != "reject" {
		add("proxy.final must be proxy, direct or reject")
	}
	if c.Host.RelayPort < 1 || c.Host.RelayPort > 65535 || c.Gateway.Port < 1 || c.Gateway.Port > 65535 {
		add("proxy listener ports must be between 1 and 65535")
	}
	if c.Gateway.Enable && c.NeedsRelay() && c.Host.RelayPort == c.Gateway.Port {
		add("proxy relay and gateway ports conflict")
	}
	if c.Mode == "host" {
		if _, e := c.Upstream(); e != nil {
			add(e.Error())
		}
	}
	if _, e := PolicyRules(c); e != nil {
		add(e.Error())
	}
	if c.Mode == "standalone" {
		if _, e := StandaloneConfig(c); e != nil {
			add(e.Error())
		}
	}
	if len(errs) > 0 {
		return fmt.Errorf("%s", strings.Join(errs, "; "))
	}
	return nil
}
