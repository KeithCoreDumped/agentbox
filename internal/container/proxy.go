package container

import (
	"bytes"
	"encoding/json"
	"fmt"
	"github.com/KeithCoreDumped/agentbox/internal/atomicfile"
	"github.com/KeithCoreDumped/agentbox/internal/config"
	"github.com/KeithCoreDumped/agentbox/internal/fslock"
	"github.com/KeithCoreDumped/agentbox/internal/grants"
	"github.com/KeithCoreDumped/agentbox/internal/hostinput"
	"github.com/KeithCoreDumped/agentbox/internal/linkagent"
	"github.com/KeithCoreDumped/agentbox/internal/paths"
	"github.com/KeithCoreDumped/agentbox/internal/proxy"
	"github.com/KeithCoreDumped/agentbox/internal/rundir"
	"github.com/KeithCoreDumped/agentbox/internal/uvcache"
	"io"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
)

const LabelNetwork = "agentbox.network"
const LabelProxyTopology = "agentbox.proxy-topology"
const proxyName = "agentbox-proxy"
const proxyEgress = "agentbox-proxy-egress"
const proxyBridge = "abx-proxy"

type ProxyConfigError struct{ Err error }

func (e *ProxyConfigError) Error() string { return e.Err.Error() }
func (e *ProxyConfigError) Unwrap() error { return e.Err }

type proxyTopology struct{ Subnet, EgressSubnet, InternalID, EgressID, Bridge string }

func (t proxyTopology) Digest() string {
	b, _ := json.Marshal(t)
	return proxy.Hash(append(b, []byte("l2-v1")...))
}

type proxyNetwork struct {
	ID              string `json:"Id"`
	Internal        bool
	Driver          string
	Options, Labels map[string]string
	IPAM            struct {
		Config []struct{ Subnet, Gateway, IPRange string }
	}
}

func proxyConfig() (proxy.Config, error) {
	c, e := config.Load()
	if e != nil {
		return proxy.Config{}, &ProxyConfigError{e}
	}
	if c.Proxy == nil {
		return proxy.Config{}, &ProxyConfigError{fmt.Errorf("network=proxy requires [proxy] configuration")}
	}
	// Validated here rather than in config.Load so a broken [proxy] only
	// affects proxied workspaces.
	if e = proxy.Validate(*c.Proxy); e != nil {
		return proxy.Config{}, &ProxyConfigError{e}
	}
	return *c.Proxy, nil
}

// refreshProxyInfo re-reads a just-started proxied container so notes see
// its new StartedAt rather than the pre-start value.
func refreshProxyInfo(c *Info) {
	if c.Labels[LabelNetwork] != "proxy" {
		return
	}
	if fresh, e := inspectByNameOrID(c.ID); e == nil && fresh != nil {
		*c = *fresh
	}
}
func proxyPlatform() (string, error) {
	if err := checkRootlessNetwork("proxy"); err != nil {
		return "", err
	}
	b, e := runDocker("info", "--format", "{{.OperatingSystem}}")
	if e != nil {
		return "", e
	}
	osName := strings.ToLower(string(b))
	if strings.Contains(osName, "desktop") || strings.Contains(osName, "orbstack") {
		return "", &ProxyConfigError{fmt.Errorf("Docker Desktop/OrbStack proxy networking is not yet supported; Linux Engine/WSL2 mirrored is required")}
	}
	return "linux-engine", nil
}

// CheckGrantRequirements runs the checks create applies to a parsed grant
// beyond the file itself, so every caller (create, maintenance, status,
// `agentbox grant check`, doctor) rejects the same grants before any
// journal is written: network = "proxy" needs a valid [proxy] section,
// checked first and without Docker, then a supported Docker platform;
// uv = true needs Linux rootless Docker. grants.Parse only checks what the
// host itself provides (OS, host uv on PATH), never the Docker daemon.
// Unsupported settings are ProxyConfigError; a Docker query failure is
// returned as is.
func CheckGrantRequirements(g grants.Grant) error {
	if g.Network == "proxy" {
		if _, err := proxyConfig(); err != nil {
			return err
		}
		if _, err := proxyPlatform(); err != nil {
			return err
		}
	}
	if g.UV {
		if err := checkUVPlatform(); err != nil {
			return err
		}
	}
	return nil
}

// hostGOOS is the host OS for platform checks; tests replace it.
var hostGOOS = runtime.GOOS

// checkUVPlatform rejects uv = true unless Docker is Linux rootless: the
// shared cache is a FUSE overlay mounted by the host user.
func checkUVPlatform() error {
	if hostGOOS != "linux" {
		return &ProxyConfigError{fmt.Errorf("uv = true requires Linux rootless Docker")}
	}
	rootless, err := dockerRootless()
	if err != nil {
		return err
	}
	if !rootless {
		return &ProxyConfigError{fmt.Errorf("uv = true requires Linux rootless Docker")}
	}
	return nil
}

func readProxyNetwork(name string) (*proxyNetwork, error) {
	b, e := runDocker("network", "inspect", name)
	if e != nil {
		if strings.Contains(strings.ToLower(e.Error()), "not found") || strings.Contains(strings.ToLower(e.Error()), "no such network") {
			return nil, nil
		}
		return nil, e
	}
	var list []proxyNetwork
	if e = json.Unmarshal(b, &list); e != nil || len(list) != 1 {
		return nil, fmt.Errorf("invalid proxy network inspection")
	}
	return &list[0], nil
}
func checkProxyNetwork(n *proxyNetwork, subnet string, internal bool) error {
	role := "proxy-egress"
	if internal {
		role = "proxy-network"
	}
	if n.Driver != "bridge" || n.Internal != internal || n.Labels["agentbox.role"] != role || len(n.IPAM.Config) != 1 {
		return fmt.Errorf("proxy network ownership or parameters mismatch")
	}
	ipam := n.IPAM.Config[0]
	if ipam.Subnet != subnet || ipam.IPRange != proxy.DynamicRange(subnet) || ipam.Gateway != proxy.Address(subnet, 1) {
		return fmt.Errorf("proxy network subnet, gateway or allocation range mismatch; subnet migration is unsupported")
	}
	if internal && (n.Options["com.docker.network.bridge.inhibit_ipv4"] != "true" || n.Options["com.docker.network.bridge.name"] != proxyBridge) {
		return fmt.Errorf("proxy internal bridge parameters mismatch")
	}
	return nil
}
func ensureProxyNetworks(c proxy.Config) (proxyTopology, error) {
	var old proxyTopology
	state := filepath.Join(paths.ProxyDir(), "topology.json")
	e := proxy.ReadJSON(state, &old)
	if e != nil && !os.IsNotExist(e) {
		return old, e
	}
	stored := e == nil
	if stored && (old.Subnet != c.Subnet || old.EgressSubnet != c.EgressSubnet) {
		return old, &ProxyConfigError{fmt.Errorf("proxy subnet migration is unsupported; restore the deployed subnets")}
	}
	t := proxyTopology{Subnet: c.Subnet, EgressSubnet: c.EgressSubnet, Bridge: proxyBridge}
	for _, x := range []struct {
		name, subnet, role string
		internal           bool
	}{{proxyName, c.Subnet, "proxy-network", true}, {proxyEgress, c.EgressSubnet, "proxy-egress", false}} {
		n, e := readProxyNetwork(x.name)
		if e != nil {
			return t, e
		}
		if n == nil {
			if stored {
				return t, fmt.Errorf("deployed proxy network is missing; refusing to replace the network IDs existing containers use")
			}
			args := []string{"network", "create", "--driver", "bridge", "--subnet", x.subnet, "--gateway", proxy.Address(x.subnet, 1), "--ip-range", proxy.DynamicRange(x.subnet), "--label", "agentbox.role=" + x.role}
			if x.internal {
				args = append(args, "--internal", "-o", "com.docker.network.bridge.inhibit_ipv4=true", "-o", "com.docker.network.bridge.name="+proxyBridge)
			}
			if _, e = runDocker(append(args, x.name)...); e != nil {
				return t, e
			}
			n, e = readProxyNetwork(x.name)
			if e != nil || n == nil {
				return t, fmt.Errorf("cannot inspect created proxy network")
			}
		}
		if e = checkProxyNetwork(n, x.subnet, x.internal); e != nil {
			return t, e
		}
		if x.internal {
			t.InternalID = n.ID
		} else {
			t.EgressID = n.ID
		}
	}
	if stored && old != t {
		return t, fmt.Errorf("proxy network IDs changed; starting existing containers requires the original topology")
	}
	if !stored {
		e = proxy.WriteJSON(state, t)
	}
	return t, e
}
func proxyL2(c proxy.Config) error {
	script := `set -eu
iptables -S DOCKER-USER >/dev/null
if ! iptables -C DOCKER-USER -i abx-proxy -o abx-proxy -m physdev --physdev-is-bridged -m comment --comment agentbox-proxy-l2-v1 -j ACCEPT 2>/dev/null; then
iptables -I DOCKER-USER -i abx-proxy -o abx-proxy -m physdev --physdev-is-bridged -m comment --comment agentbox-proxy-l2-v1 -j ACCEPT
fi
`
	_, e := runDocker("run", "--rm", "--network", "host", "--cap-add", "NET_ADMIN", "--entrypoint", "/bin/sh", c.Ref(), "-c", script)
	if e != nil {
		return fmt.Errorf("proxy internal L2 rule unavailable (iptables/DOCKER-USER/physdev required): %w", e)
	}
	return nil
}

// The caller holds ProxyLock through docker create.
func prepareProxyCreate(o *createOpts) error {
	c, e := proxyConfig()
	if e != nil {
		return e
	}
	if _, e = proxyPlatform(); e != nil {
		return e
	}
	t, e := ensureProxyNetworks(c)
	if e != nil {
		return e
	}
	o.ProxyTopology = t.Digest()
	return atomicfile.Write(filepath.Join(o.RunDir, "resolv.conf"), []byte("nameserver "+c.InternalIP()+"\noptions ndots:0\n"), 0600)
}
func proxyCandidate(c Info, o createOpts) error {
	if o.Grant.Network != "proxy" {
		if c.Labels[LabelNetwork] == "proxy" {
			return fmt.Errorf("unexpected proxy network label")
		}
		return nil
	}
	if c.Labels[LabelNetwork] != "proxy" || c.Labels[LabelProxyTopology] == "" {
		return fmt.Errorf("missing proxy network labels")
	}
	if o.ProxyTopology != "" && o.ProxyTopology != c.Labels[LabelProxyTopology] {
		return fmt.Errorf("proxy topology mismatch")
	}
	_, attached := c.Networks[proxyName]
	if len(c.Networks) != 1 || !attached {
		return fmt.Errorf("workspace must have exactly the proxy internal network")
	}
	if e := checkProxyTopology(c); e != nil {
		return e
	}
	for _, m := range c.HostMounts {
		if m.Target == "/etc/resolv.conf" && m.Type == "bind" && m.Source == filepath.Join(o.RunDir, "resolv.conf") && m.ReadOnly {
			return nil
		}
	}
	return fmt.Errorf("missing readonly proxy resolv.conf mount")
}
func checkProxyTopology(c Info) error {
	var t proxyTopology
	if e := proxy.ReadJSON(filepath.Join(paths.ProxyDir(), "topology.json"), &t); e != nil {
		return e
	}
	cfg, err := proxyConfig()
	if err != nil {
		return err
	}
	if cfg.Subnet != t.Subnet || cfg.EgressSubnet != t.EgressSubnet {
		return &ProxyConfigError{fmt.Errorf("proxy subnet migration is unsupported; restore the deployed subnets")}
	}
	if e := checkProxyAttachment(c, t); e != nil {
		return e
	}
	n, e := readProxyNetwork(proxyName)
	if e != nil || n == nil || n.ID != t.InternalID {
		return fmt.Errorf("original proxy internal network is unavailable")
	}
	return nil
}

// checkProxyAttachment uses inspected workspace metadata without loading pending
// configuration or inspecting the network again. Docker reports no network ID
// for a container that never started, or that was reconnected while stopped
// (grant apply changing mac_address); the check after start covers it.
func checkProxyAttachment(c Info, t proxyTopology) error {
	_, attached := c.Networks[proxyName]
	if c.Labels[LabelProxyTopology] != t.Digest() || !attached || len(c.Networks) != 1 || (c.Networks[proxyName] != t.InternalID && !(!c.Running() && c.Networks[proxyName] == "")) {
		return fmt.Errorf("proxy topology is incompatible with this container; restore the original proxy topology")
	}
	return nil
}

func renderProxy(c proxy.Config, t proxyTopology) (proxy.Snapshot, []byte, []byte, error) {
	var s proxy.Snapshot
	b, e := proxy.Render(c)
	if e != nil {
		return s, nil, nil, &ProxyConfigError{e}
	}
	if e = requireProxyImage(c.Ref()); e != nil {
		return s, nil, nil, e
	}
	// Entry points reject other platforms via proxyPlatform, so the only
	// rendered branch is Linux Engine; no docker info per render.
	boot := proxy.Bootstrap(c)
	s = proxy.Snapshot{Config: c, Image: ImageDigest(c.Ref()), Platform: "linux-engine", Topology: t.Digest()}
	snap, _ := json.Marshal(s)
	s.Digest = proxy.Hash(bytes.Join([][]byte{snap, b, boot}, []byte{0}))
	return s, b, boot, nil
}
func proxyPending(c proxy.Config, t proxyTopology) (proxy.Snapshot, error) {
	s, b, boot, e := renderProxy(c, t)
	if e != nil {
		return s, e
	}
	dir := filepath.Join(paths.ProxyDir(), "pending", s.Digest)
	if e = atomicfile.Write(filepath.Join(dir, "config.yaml"), b, 0600); e != nil {
		return s, e
	}
	if e = atomicfile.Write(filepath.Join(dir, "bootstrap.sh"), boot, 0600); e != nil {
		return s, e
	}
	if e = proxy.WriteJSON(filepath.Join(dir, "snapshot.json"), s); e != nil {
		return s, e
	}
	if _, e = runDocker("run", "--rm", "-v", filepath.Join(dir, "config.yaml")+":/root/.config/mihomo/config.yaml:ro", s.Image, "-t", "-d", "/root/.config/mihomo"); e != nil {
		return s, &ProxyConfigError{fmt.Errorf("mihomo rejected generated configuration")}
	}
	return s, nil
}
func ProxyCheck() error {
	c, e := proxyConfig()
	if e != nil {
		return e
	}
	if _, e = proxyPlatform(); e != nil {
		return e
	}
	var t proxyTopology
	t.Subnet = c.Subnet
	t.EgressSubnet = c.EgressSubnet
	s, e := proxyPending(c, t)
	_ = os.RemoveAll(filepath.Join(paths.ProxyDir(), "pending", s.Digest))
	if e != nil {
		return e
	}
	if c.NeedsRelay() {
		u, _ := c.Upstream()
		conn, e := net.DialTimeout("tcp", u.Host, 3*time.Second)
		if e != nil {
			return fmt.Errorf("host loopback upstream is unreachable")
		}
		conn.Close()
	}
	return nil
}
func ensureProxyLocked(restart bool) (proxy.Snapshot, error) {
	if _, e := proxyPlatform(); e != nil {
		return proxy.Snapshot{}, e
	}
	a, active, ae := proxy.LoadActive(paths.ProxyDir())
	sidecar, e := proxySidecar()
	if e != nil {
		return proxy.Snapshot{}, e
	}
	if sidecar != nil && (sidecar.Labels["agentbox.role"] != "proxy" || sidecar.Labels[LabelCreatedBy] != "agentbox") {
		return proxy.Snapshot{}, fmt.Errorf("refusing foreign agentbox-proxy container")
	}
	if sidecar != nil && sidecar.Running() && !restart {
		if ae != nil {
			return active, fmt.Errorf("proxy active state is inconsistent; run `agentbox config apply`")
		}
		// Recover the deployed version even if pending configuration is broken.
		t, err := ensureProxyNetworks(active.Config)
		if err != nil {
			return active, err
		}
		return ensureRunningProxy(a, active, *sidecar, t)
	}
	c, e := proxyConfig()
	if e != nil {
		return proxy.Snapshot{}, e
	}
	t, e := ensureProxyNetworks(c)
	if e != nil {
		return proxy.Snapshot{}, e
	}
	// Nothing pre-pulls the sidecar image; fetch it on first start.
	if e = ensureImage(c.Ref(), os.Stderr); e != nil {
		return proxy.Snapshot{}, e
	}
	s, b, boot, e := renderProxy(c, t)
	if e != nil {
		return s, e
	}
	if ae == nil && a.Status == "ready" && s.Digest == a.Digest && sidecar != nil && !restart {
		if e = proxyL2(active.Config); e != nil {
			return s, e
		}
		if e = rawStart(proxyName); e != nil {
			return s, e
		}
		if e = waitProxyDNS(active); e != nil {
			return s, e
		}
		if e = ensureProxyKeeper(active); e != nil {
			return s, e
		}
		return active, nil
	}
	// Validate before disturbing the old version; no values from mihomo errors are printed.
	if _, e = proxyPending(c, t); e != nil {
		return s, e
	}
	if e = stopProxyKeeper(); e != nil {
		return s, e
	}
	proxy.NewStore(paths.ProxyDir()).Clear()
	dir := filepath.Join(paths.ProxyDir(), "active", s.Digest)
	for _, x := range []struct {
		name string
		data []byte
	}{{"config.yaml", b}, {"bootstrap.sh", boot}} {
		if e = atomicfile.Write(filepath.Join(dir, x.name), x.data, 0600); e != nil {
			return s, e
		}
	}
	if e = proxy.WriteJSON(filepath.Join(dir, "snapshot.json"), s); e != nil {
		return s, e
	}
	pointer := filepath.Join(paths.ProxyDir(), "active.json")
	if e = proxy.WriteJSON(pointer, proxy.Active{Digest: s.Digest, Status: "applying"}); e != nil {
		return s, e
	}
	fail := func(err error) (proxy.Snapshot, error) {
		_ = proxy.WriteJSON(pointer, proxy.Active{Digest: s.Digest, Status: "failed"})
		_ = stopProxyKeeper()
		if x, _ := proxySidecar(); x != nil && x.Labels["agentbox.role"] == "proxy" {
			_ = Stop(proxyName)
		}
		return s, err
	}
	if sidecar != nil {
		if _, e = runDocker("rm", "-fv", proxyName); e != nil {
			return fail(e)
		}
	}
	args := []string{"create", "--name", proxyName, "--hostname", proxyName, "--label", "agentbox.role=proxy", "--label", "agentbox.created-by=agentbox", "--label", "agentbox.proxy-digest=" + s.Digest, "--cap-add", "NET_ADMIN", "--device", "/dev/net/tun", "--sysctl", "net.ipv4.ip_forward=1", "--sysctl", "net.ipv4.conf.all.rp_filter=0", "--network", proxyName, "--ip", c.InternalIP(), "-v", filepath.Join(dir, "config.yaml") + ":/root/.config/mihomo/config.yaml:ro", "-v", filepath.Join(dir, "bootstrap.sh") + ":/agentbox-bootstrap.sh:ro", "--entrypoint", "/bin/sh", s.Image, "/agentbox-bootstrap.sh"}
	if _, e = runDocker(args...); e != nil {
		return fail(e)
	}
	if _, e = runDocker("network", "connect", "--ip", c.EgressIP(), proxyEgress, proxyName); e != nil {
		return fail(e)
	}
	if e = proxyL2(c); e != nil {
		return fail(e)
	}
	if e = rawStart(proxyName); e != nil {
		return fail(e)
	}
	if e = waitProxyDNS(s); e != nil {
		return fail(e)
	}
	if e = ensureProxyKeeper(s); e != nil {
		return fail(e)
	}
	if e = proxy.WriteJSON(pointer, proxy.Active{Digest: s.Digest, Status: "ready"}); e != nil {
		return fail(e)
	}
	pruneProxyVersions(s.Digest)
	return s, nil
}

// ensureRunningProxy resumes an interrupted final readiness commit using the
// deployed snapshot. The caller holds the exclusive proxy lock.
func ensureRunningProxy(a proxy.Active, s proxy.Snapshot, sidecar Info, t proxyTopology) (proxy.Snapshot, error) {
	if (a.Status != "ready" && a.Status != "applying") || s.Digest != a.Digest || sidecar.Labels["agentbox.proxy-digest"] != a.Digest || s.Topology != t.Digest() {
		return s, fmt.Errorf("proxy active state is inconsistent; run `agentbox config apply`")
	}
	if e := proxyL2(s.Config); e != nil {
		return s, e
	}
	if a.Status == "applying" {
		if e := waitProxyDNS(s); e != nil {
			return s, e
		}
	}
	if e := ensureProxyKeeper(s); e != nil {
		return s, e
	}
	if a.Status == "applying" {
		if e := proxy.WriteJSON(filepath.Join(paths.ProxyDir(), "active.json"), proxy.Active{Digest: s.Digest, Status: "ready"}); e != nil {
			return s, e
		}
		pruneProxyVersions(s.Digest)
	}
	return s, nil
}

// pruneProxyVersions drops superseded snapshots once a version is ready.
// Only the sidecar of the ready version mounts files from active/.
func pruneProxyVersions(keep string) {
	_ = os.RemoveAll(filepath.Join(paths.ProxyDir(), "pending"))
	dir := filepath.Join(paths.ProxyDir(), "active")
	entries, _ := os.ReadDir(dir)
	for _, x := range entries {
		if x.Name() != keep {
			_ = os.RemoveAll(filepath.Join(dir, x.Name()))
		}
	}
}
func waitProxyDNS(s proxy.Snapshot) error {
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if current, e := proxySidecar(); e != nil || current == nil || !current.Running() {
			return fmt.Errorf("proxy sidecar failed to start; inspect `agentbox logs --proxy`")
		}
		if _, e := runDocker("exec", proxyName, "/bin/sh", "-c", `test -e /sys/class/net/Meta && awk '$2 ~ /:0035$/ && $4 == "0A" { found=1 } END { exit !found }' /proc/net/tcp /proc/net/tcp6`); e == nil {
			return nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	return fmt.Errorf("proxy TUN readiness timeout")
}

// readyProxy is read under the shared proxy lock and uses only the active
// snapshot. Pending changes cannot alter an existing session's components.
func readyProxy(c Info) (proxy.Snapshot, bool) {
	a, s, e := proxy.LoadActive(paths.ProxyDir())
	if e != nil || a.Status != "ready" || s.Topology != c.Labels[LabelProxyTopology] {
		return s, false
	}
	sidecar, e := proxySidecar()
	if e != nil || sidecar == nil || !sidecar.Running() || sidecar.Labels[LabelCreatedBy] != "agentbox" || sidecar.Labels["agentbox.role"] != "proxy" || sidecar.Labels["agentbox.proxy-digest"] != a.Digest {
		return s, false
	}
	return s, proxyKeeperReady(a.Digest)
}

func startContainer(c Info, w io.Writer, readers ...*hostinput.Reader) (err error) {
	input := hostinput.First(readers)
	if input == nil {
		input = HostInput()
	}
	if !c.Running() {
		if e := os.Remove(forwardPath(c.RunDir())); e != nil && !os.IsNotExist(e) {
			return e
		}
		if err = checkBindSources(c); err != nil {
			return err
		}
		if err = checkLegacyResolvConf(c); err != nil {
			return err
		}
		if c.Labels[uvcache.Label] == "true" {
			if err = uvcache.EnsureRoot(); err != nil {
				return err
			}
		}
		if err = ensureToolMountSources(); err != nil {
			return err
		}
		// Offline: callers holding the provisioning lock never download here.
		if _, _, err = refreshRunTools(c, true, input); err != nil {
			return err
		}
	}

	defer func() {
		if err != nil && !c.Running() {
			err = gpuStartError(c, err)
		}
		if err == nil && !c.Running() {
			recordGPUDriver(c)
			if c.Labels[uvcache.Label] == "true" {
				if state := ensureUVCache(input); state.Active {
					if e := ensureUVLinks(c, state); e != nil {
						_ = linkagent.Unregister(c.RunRW())
						if w != nil {
							fmt.Fprintf(w, "agentbox: %s%v\n", linkagent.WarningPrefix, e)
						}
					}
				}
			}
		}
	}()
	if c.Labels[LabelNetwork] != "proxy" {
		if c.Running() {
			return nil
		}
		return rawStart(c.ID)
	}
	if !c.Running() {
		if e := checkProxyTopology(c); e != nil {
			return e
		}
	}
	// Keep the start and route injection under a shared lock. If an idle
	// keeper stopped the sidecar while exchanging locks, ensure it again.
	var s proxy.Snapshot
	var t proxyTopology
	var unlock func() error
	for attempt := 0; attempt < 3; attempt++ {
		var e error
		unlock, e = fslock.LockShared(paths.ProxyLock())
		if e != nil {
			return e
		}
		if e = proxy.ReadJSON(filepath.Join(paths.ProxyDir(), "topology.json"), &t); e == nil {
			e = checkProxyAttachment(c, t)
		}
		if e != nil {
			_ = unlock()
			return e
		}
		var ready bool
		s, ready = readyProxy(c)
		if ready {
			break
		}
		_ = unlock()
		unlock = nil
		exclusive, err := fslock.Lock(paths.ProxyLock())
		if err != nil {
			return err
		}
		_, err = ensureProxyLocked(false)
		_ = exclusive()
		if err != nil {
			return err
		}
	}
	if unlock == nil {
		return fmt.Errorf("proxy changed repeatedly during workspace start")
	}
	defer unlock()
	var e error
	if !c.Running() {
		if e = rawStart(c.ID); e != nil {
			return e
		}
	}
	current, e := inspectByNameOrID(c.ID)
	if e != nil || current == nil {
		return fmt.Errorf("cannot inspect started proxy workspace")
	}
	if e = checkProxyAttachment(*current, t); e != nil {
		return e
	}
	if current.StartedAt == "" {
		_ = Stop(c.ID)
		return fmt.Errorf("missing workspace start timestamp")
	}
	marker := filepath.Join(c.RunDir(), "proxy-route")
	saved, _ := rundir.ReadRegularFile(c.RunDir(), "proxy-route", 4096)
	if string(saved) == current.StartedAt {
		return nil
	}
	image := c.ImageID
	if image == "" {
		image = c.Image
	}
	if _, e = runDocker("run", "--rm", "--network", "container:"+c.ID, "--cap-add", "NET_ADMIN", "--user", "0", "--entrypoint", "ip", image, "route", "replace", "default", "via", s.Config.InternalIP()); e != nil {
		_ = Stop(c.ID)
		return fmt.Errorf("proxy route injection failed: %w", e)
	}
	if e = atomicfile.Write(marker, []byte(current.StartedAt), 0600); e != nil {
		_ = Stop(c.ID)
	}
	return e
}
func ProxyRestart() error {
	unlock, e := fslock.Lock(paths.ProxyLock())
	if e != nil {
		return e
	}
	defer unlock()
	_, e = ensureProxyLocked(true)
	return e
}
func ProxyStop(force bool) error {
	unlock, e := fslock.Lock(paths.ProxyLock())
	if e != nil {
		return e
	}
	defer unlock()
	ids, e := psIDs("label="+LabelNetwork+"=proxy", "status=running")
	if e != nil {
		return e
	}
	if len(ids) > 0 && !force {
		return fmt.Errorf("proxied workspaces are running; use --force")
	}
	if e = stopProxyKeeper(); e != nil {
		return e
	}
	c, e := proxySidecar()
	if e != nil {
		return e
	}
	if c != nil {
		if c.Labels["agentbox.role"] != "proxy" || c.Labels[LabelCreatedBy] != "agentbox" {
			return fmt.Errorf("refusing foreign sidecar")
		}
		if c.Running() {
			e = Stop(proxyName)
		}
	}
	proxy.NewStore(paths.ProxyDir()).Clear()
	return e
}

// ProxyNoteMessage explains a ProxyNotes code for users.
func ProxyNoteMessage(note string) string {
	switch note {
	case "proxy-down":
		return "proxy-down: sidecar or keeper is not running; the next session restores it"
	case "route-missing":
		return "route-missing: default route not injected since the last start; the next session restores it"
	case "stale-proxy":
		return "stale-proxy: proxy configuration changed; run `agentbox config apply` to apply"
	}
	return note
}
func ProxyNotes(c Info) []string {
	if c.Labels[LabelNetwork] != "proxy" {
		return nil
	}
	if err := checkRootlessNetwork("proxy"); err != nil {
		return []string{err.Error()}
	}
	out := []string{"network: proxy"}
	a, s, e := proxy.LoadActive(paths.ProxyDir())
	side, _ := proxySidecar()
	if c.Running() && (e != nil || a.Status != "ready" || side == nil || !side.Running() || !proxyKeeperReady(s.Digest)) {
		out = append(out, "proxy-down")
	}
	saved, _ := rundir.ReadRegularFile(c.RunDir(), "proxy-route", 4096)
	if c.Running() && (c.StartedAt == "" || string(saved) != c.StartedAt) {
		out = append(out, "route-missing")
	}
	if cfg, ce := proxyConfig(); ce == nil && e == nil {
		var t proxyTopology
		if proxy.ReadJSON(filepath.Join(paths.ProxyDir(), "topology.json"), &t) == nil {
			current, _, _, re := renderProxy(cfg, t)
			if re == nil && current.Digest != a.Digest {
				out = append(out, "stale-proxy")
			}
		}
	}
	return out
}
func ProxyStatus(w io.Writer) error {
	c, e := proxyConfig()
	if e != nil {
		return e
	}
	fmt.Fprintf(w, "Mode: %s\nImage: %s\nNetworks: %s (%s), %s (%s)\nGateway: %t\n", c.Mode, c.Ref(), proxyName, c.Subnet, proxyEgress, c.EgressSubnet, c.Gateway.Enable)
	if c.CustomImage() {
		fmt.Fprintf(w, "Image override: custom (built-in %s)\n", proxy.DefaultImage)
	}
	platform, pe := proxyPlatform()
	if pe != nil {
		fmt.Fprintln(w, "Platform: unsupported")
	} else {
		fmt.Fprintln(w, "Platform: "+platform)
	}
	side, se := proxySidecar()
	if se != nil {
		return se
	}
	if side == nil {
		fmt.Fprintln(w, "Sidecar: absent")
	} else {
		fmt.Fprintln(w, "Sidecar: "+side.State)
	}
	a, s, ae := proxy.LoadActive(paths.ProxyDir())
	if ae == nil {
		fmt.Fprintf(w, "Active: %s\nKeeper ready: %t\nActive gateway: %t\n", a.Status, proxyKeeperReady(s.Digest), s.Config.Gateway.Enable)
		if s.Config.NeedsRelay() {
			fmt.Fprintf(w, "Active relay: %s:%d\n", s.Config.KeeperIP(), s.Config.Host.RelayPort)
		}
		if s.Config.Gateway.Enable {
			fmt.Fprintf(w, "Active gateway listener: %s:%d\n", s.Config.KeeperIP(), s.Config.Gateway.Port)
		}
		// Configuration digests are not shown; only whether they match.
		applied := "unknown"
		var t proxyTopology
		if proxy.ReadJSON(filepath.Join(paths.ProxyDir(), "topology.json"), &t) == nil {
			if desired, _, _, err := renderProxy(c, t); err == nil {
				applied = "yes"
				if desired.Digest != a.Digest {
					applied = "no"
				}
			}
		}
		fmt.Fprintf(w, "Configuration applied: %s\n", applied)
		if applied == "no" {
			fmt.Fprintln(w, "stale-proxy")
		}
	}
	count := proxy.NewStore(paths.ProxyDir()).Count()
	fmt.Fprintf(w, "Gateway registrations: %d\n", count)
	list, e := List()
	if e != nil {
		return e
	}
	for _, ws := range list {
		if ws.Labels[LabelNetwork] == "proxy" {
			fmt.Fprintf(w, "%s %s %s\n", ws.Name, ws.State, strings.Join(ProxyNotes(ws), ", "))
		}
	}
	return nil
}
func ProxyLogs(follow bool, out, errout io.Writer) error {
	args := []string{"logs"}
	if follow {
		args = append(args, "-f")
	}
	args = append(args, proxyName)
	mu := &sync.Mutex{}
	out = proxyLogWriter{mu: mu, out: out}
	errout = proxyLogWriter{mu: mu, out: errout}
	path := filepath.Join(paths.ProxyDir(), "keeper.log")
	if !follow {
		if data, e := os.ReadFile(path); e == nil {
			_, _ = out.Write(data)
		}
	}
	cmd := exec.Command(dockerBin, args...)
	cmd.Stdout = out
	cmd.Stderr = errout
	if !follow {
		return cmd.Run()
	}
	done, joined := make(chan struct{}), make(chan struct{})
	go func() { defer close(joined); followKeeperLog(path, out, done) }()
	e := cmd.Run()
	close(done)
	<-joined
	return e
}

// ProxyDoctor never creates networks, starts containers or installs rules.
func ProxyDoctor(w io.Writer) error {
	c, e := proxyConfig()
	if e != nil {
		return e
	}
	if _, e = proxyPlatform(); e != nil {
		return e
	}
	if e = requireProxyImage(c.Ref()); e != nil {
		return e
	}
	for _, x := range []struct {
		name, subnet string
		internal     bool
	}{{proxyName, c.Subnet, true}, {proxyEgress, c.EgressSubnet, false}} {
		n, err := readProxyNetwork(x.name)
		if err != nil {
			return err
		}
		if n != nil {
			if err = checkProxyNetwork(n, x.subnet, x.internal); err != nil {
				return err
			}
		}
	}
	if c.NeedsRelay() {
		u, _ := c.Upstream()
		conn, e := net.DialTimeout("tcp", u.Host, 3*time.Second)
		if e != nil {
			return fmt.Errorf("host loopback upstream is unreachable")
		}
		conn.Close()
	}
	egressBridge := ""
	if n, err := readProxyNetwork(proxyEgress); err == nil && n != nil {
		egressBridge = n.Options["com.docker.network.bridge.name"]
		if egressBridge == "" && len(n.ID) >= 12 {
			egressBridge = "br-" + n.ID[:12]
		}
	}
	if b, e := exec.Command("ip", "-j", "-4", "route").Output(); e == nil {
		var routes []struct{ Dst, Dev string }
		if json.Unmarshal(b, &routes) == nil {
			for _, r := range routes {
				if r.Dst == "default" || r.Dev == proxyBridge || r.Dev == egressBridge {
					continue
				}
				p, err := netip.ParsePrefix(r.Dst)
				if err != nil {
					continue
				}
				for _, sub := range []string{c.Subnet, c.EgressSubnet} {
					sp, _ := netip.ParsePrefix(sub)
					if p.Overlaps(sp) {
						return fmt.Errorf("proxy subnet overlaps a host route on %s", r.Dev)
					}
				}
			}
		}
	}
	return ProxyStatus(w)
}

func requireProxyImage(ref string) error {
	present, e := ImagePresent(ref)
	if e != nil {
		return e
	}
	if !present {
		return fmt.Errorf("proxy image is missing; run `agentbox upgrade` to pull it")
	}
	return nil
}

func proxySidecar() (*Info, error) {
	b, e := runDocker("inspect", "--type", "container", proxyName)
	if e != nil && (strings.Contains(strings.ToLower(e.Error()), "no such object") || strings.Contains(strings.ToLower(e.Error()), "no such container")) {
		return nil, nil
	}
	if e != nil {
		return nil, e
	}
	list, e := decodeContainerInspect(b)
	if e != nil {
		return nil, e
	}
	if len(list) != 1 {
		return nil, fmt.Errorf("invalid sidecar inspect result")
	}
	return &list[0], nil
}

// CheckProxySupport rejects rootless before touching sidecars or keepers.
func CheckProxySupport() error { return checkRootlessNetwork("proxy") }
func checkRootlessNetwork(network string) error {
	rootless, err := dockerRootless()
	if err != nil {
		return err
	}
	if rootless && network == "proxy" {
		return &ProxyConfigError{fmt.Errorf("rootless Docker does not support proxy networking")}
	}
	return nil
}

// checkLegacyResolvConf refuses to start a legacy-layout proxy workspace
// whose resolv.conf bind source is not a regular file. The whole run
// directory is container-writable there, and dockerd resolves the bind
// source on every start, so a planted symlink would be followed by Docker
// itself. The container is stopped here, so nothing races the check.
func checkLegacyResolvConf(c Info) error {
	if c.SplitRun() || c.Labels[LabelNetwork] != "proxy" {
		return nil
	}
	fi, err := os.Lstat(filepath.Join(c.RunDir(), "resolv.conf"))
	if err != nil || !fi.Mode().IsRegular() {
		return fmt.Errorf("container %s cannot start: run directory entry resolv.conf is not a regular file; run `agentbox upgrade`", c.Name)
	}
	return nil
}
