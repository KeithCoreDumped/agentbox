//go:build darwin || linux

package container

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/KeithCoreDumped/agentbox/internal/fslock"
	"github.com/KeithCoreDumped/agentbox/internal/paths"
	"github.com/KeithCoreDumped/agentbox/internal/proxy"
)

func TestProxySidecarUsesTypedInspect(t *testing.T) {
	// A network shares the sidecar's name. Untyped inspect can return that
	// network and make first provisioning attempt to remove a foreign object.
	fakeDocker(t, `#!/bin/sh
if [ "$1 $2 $3 $4" = "inspect --type container agentbox-proxy" ]; then
 echo 'Error: No such container: agentbox-proxy' >&2
 exit 1
fi
printf '[{"Name":"agentbox-proxy","Id":"network-id"}]'
`)
	c, e := proxySidecar()
	if e != nil || c != nil {
		t.Fatalf("absent sidecar = %#v, %v", c, e)
	}
}

func TestProxyTopologyRejectsRetainedNetworkReplacement(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	cfg := proxy.Default()
	cfg.Host.Upstream = "socks5://localhost:7890"
	top := proxyTopology{Subnet: cfg.Subnet, EgressSubnet: cfg.EgressSubnet, InternalID: "original", EgressID: "egress", Bridge: proxyBridge}
	if e := proxy.WriteJSON(filepath.Join(paths.ProxyDir(), "topology.json"), top); e != nil {
		t.Fatal(e)
	}
	c := Info{State: "exited", Labels: map[string]string{LabelNetwork: "proxy", LabelProxyTopology: top.Digest()}, Networks: map[string]string{proxyName: "replacement"}}
	// checkProxyTopology reads configuration as well as stored IDs.
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	if e := os.MkdirAll(paths.ConfigDir(), 0700); e != nil {
		t.Fatal(e)
	}
	if e := os.WriteFile(filepath.Join(paths.ConfigDir(), "config.toml"), []byte("[proxy.host]\nupstream=\"socks5://localhost:9\"\n"), 0600); e != nil {
		t.Fatal(e)
	}
	if e := checkProxyTopology(c); e == nil {
		t.Fatal("accepted replacement network for retained generation")
	}
}

func proxyStateFixture(t *testing.T, status string) (proxyTopology, proxy.Snapshot, Info) {
	t.Helper()
	// Keep the Unix control socket path below the platform length limit.
	root, err := os.MkdirTemp("", "abx-proxy-test-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	t.Setenv("XDG_STATE_HOME", root)
	cfg := proxy.Default()
	cfg.Host.Upstream = "socks5://localhost:7890"
	top := proxyTopology{Subnet: cfg.Subnet, EgressSubnet: cfg.EgressSubnet, InternalID: "internal", EgressID: "egress", Bridge: proxyBridge}
	s := proxy.Snapshot{Digest: proxy.Hash([]byte("deployed")), Config: cfg, Topology: top.Digest()}
	for path, v := range map[string]any{
		"topology.json": top,
		"active.json":   proxy.Active{Digest: s.Digest, Status: status},
		filepath.Join("active", s.Digest, "snapshot.json"): s,
	} {
		if err := proxy.WriteJSON(filepath.Join(paths.ProxyDir(), path), v); err != nil {
			t.Fatal(err)
		}
	}
	c := Info{ID: "cid", Name: "managed-test", State: "running", StartedAt: "started", Labels: map[string]string{LabelNetwork: "proxy", LabelProxyTopology: top.Digest()}, Networks: map[string]string{proxyName: top.InternalID}}
	return top, s, c
}

func serveTestProxyKeeper(t *testing.T, digest string) {
	t.Helper()
	unlock, err := fslock.Lock(filepath.Join(paths.ProxyDir(), "keeper.lock"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = unlock() })
	l, err := net.Listen("unix", keeperSocket())
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/health" {
			t.Errorf("unexpected keeper request: %s", r.URL.Path)
		}
		_ = json.NewEncoder(w).Encode(proxy.Active{Digest: digest, Status: "ready"})
	})}
	go server.Serve(l)
	t.Cleanup(func() { _ = server.Close() })
}

func proxyInspectJSON(t *testing.T, c Info) string {
	t.Helper()
	networks := map[string]any{}
	for name, id := range c.Networks {
		networks[name] = map[string]string{"NetworkID": id}
	}
	b, err := json.Marshal([]any{map[string]any{
		"Id": c.ID, "Name": "/" + c.Name,
		"State":           map[string]string{"Status": c.State, "StartedAt": c.StartedAt},
		"Config":          map[string]any{"Labels": c.Labels},
		"NetworkSettings": map[string]any{"Networks": networks},
	}})
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestRunningProxyWorkspaceUsesDeployedTopology(t *testing.T) {
	for _, scenario := range []string{"unchanged", "extra-network", "replaced-network", "changed-after-inspect"} {
		t.Run(scenario, func(t *testing.T) {
			_, s, c := proxyStateFixture(t, "ready")
			serveTestProxyKeeper(t, s.Digest)
			// Pending configuration must not break a healthy deployed workspace.
			t.Setenv("XDG_CONFIG_HOME", t.TempDir())
			if err := os.MkdirAll(paths.ConfigDir(), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(paths.ConfigDir(), "config.toml"), []byte("invalid = ["), 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(paths.RunDir(c.Name), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(paths.RunDir(c.Name), "proxy-route"), []byte(c.StartedAt), 0600); err != nil {
				t.Fatal(err)
			}
			current := c
			if scenario == "extra-network" {
				c.Networks["unexpected"] = "other"
			}
			if scenario == "replaced-network" {
				c.Networks[proxyName] = "replacement"
			}
			if scenario == "changed-after-inspect" {
				current.Networks = map[string]string{proxyName: "replacement"}
			}
			sidecar := Info{Name: proxyName, State: "running", Labels: map[string]string{LabelCreatedBy: "agentbox", "agentbox.role": "proxy", "agentbox.proxy-digest": s.Digest}}
			fakeDocker(t, fmt.Sprintf(`#!/bin/sh
if [ "$1 $2 $3 $4" = "inspect --type container agentbox-proxy" ]; then
 printf '%%s\n' '%s'
elif [ "$1 $2" = "inspect cid" ]; then
 printf '%%s\n' '%s'
else
 echo "unexpected Docker call: $*" >&2
 exit 1
fi
`, proxyInspectJSON(t, sidecar), proxyInspectJSON(t, current)))
			err := startContainer(c, nil)
			if scenario == "unchanged" {
				if err != nil {
					t.Fatal(err)
				}
			} else if err == nil || !strings.Contains(err.Error(), "topology is incompatible") {
				t.Fatalf("changed attachment accepted or wrong failure: %v", err)
			}
		})
	}
}

func TestRunningProxyResumesApplying(t *testing.T) {
	for _, scenario := range []string{"ready", "tun-unavailable", "keeper-unavailable", "failed", "digest-mismatch", "topology-mismatch"} {
		t.Run(scenario, func(t *testing.T) {
			status := "applying"
			if scenario == "failed" {
				status = "failed"
			}
			top, s, _ := proxyStateFixture(t, status)
			a := proxy.Active{Digest: s.Digest, Status: status}
			sidecar := Info{Name: proxyName, State: "running", Labels: map[string]string{"agentbox.proxy-digest": s.Digest}}
			if scenario == "digest-mismatch" {
				sidecar.Labels["agentbox.proxy-digest"] = proxy.Hash([]byte("different"))
			}
			if scenario == "topology-mismatch" {
				s.Topology = "different"
			}
			if scenario == "keeper-unavailable" {
				old := spawnProxyKeeper
				spawnProxyKeeper = func(*os.File) error { return fmt.Errorf("keeper spawn failed") }
				t.Cleanup(func() { spawnProxyKeeper = old })
			} else {
				serveTestProxyKeeper(t, s.Digest)
			}
			observed := sidecar
			if scenario == "tun-unavailable" {
				observed.State = "exited"
			}
			calls := filepath.Join(t.TempDir(), "calls")
			fakeDocker(t, fmt.Sprintf(`#!/bin/sh
printf '%%s\n' "$*" >> '%s'
case "$1" in
 run) [ "$2 $3 $4" = "--rm --network host" ] ;;
 inspect) printf '%%s\n' '%s' ;;
 exec) [ "$2" = "agentbox-proxy" ] ;;
 *) exit 1 ;;
esac
`, calls, proxyInspectJSON(t, observed)))
			// A successful resume also finishes version cleanup.
			oldVersion := filepath.Join(paths.ProxyDir(), "active", proxy.Hash([]byte("old")))
			if err := os.MkdirAll(oldVersion, 0700); err != nil {
				t.Fatal(err)
			}
			got, err := ensureRunningProxy(a, s, sidecar, top)
			active, snapshot, loadErr := proxy.LoadActive(paths.ProxyDir())
			if loadErr != nil {
				t.Fatal(loadErr)
			}
			if scenario == "ready" {
				if err != nil || active.Status != "ready" || got.Digest != s.Digest || snapshot.Digest != s.Digest {
					t.Fatalf("resume = %v, active = %#v", err, active)
				}
				if _, err := os.Stat(oldVersion); !os.IsNotExist(err) {
					t.Fatalf("superseded snapshot remains: %v", err)
				}
				data, _ := os.ReadFile(calls)
				if !strings.Contains(string(data), "exec agentbox-proxy") {
					t.Fatal("resume did not verify TUN/DNS")
				}
			} else if err == nil || active.Status != status {
				t.Fatalf("unsafe resume: error = %v, active = %#v", err, active)
			}
		})
	}
}

func TestEnsureProxyRecoversApplyingDespiteInvalidPendingConfig(t *testing.T) {
	top, s, _ := proxyStateFixture(t, "applying")
	serveTestProxyKeeper(t, s.Digest)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	if err := os.MkdirAll(paths.ConfigDir(), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(paths.ConfigDir(), "config.toml"), []byte("invalid = ["), 0600); err != nil {
		t.Fatal(err)
	}
	networkJSON := func(id, subnet, role string, internal bool) string {
		b, err := json.Marshal([]any{map[string]any{
			"Id": id, "Driver": "bridge", "Internal": internal,
			"Labels":  map[string]string{"agentbox.role": role},
			"Options": map[string]string{"com.docker.network.bridge.inhibit_ipv4": "true", "com.docker.network.bridge.name": proxyBridge},
			"IPAM": map[string]any{"Config": []any{map[string]string{
				"Subnet": subnet, "Gateway": proxy.Address(subnet, 1), "IPRange": proxy.DynamicRange(subnet),
			}}},
		}})
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	sidecar := Info{Name: proxyName, State: "running", Labels: map[string]string{LabelCreatedBy: "agentbox", "agentbox.role": "proxy", "agentbox.proxy-digest": s.Digest}}
	fakeDocker(t, fmt.Sprintf(`#!/bin/sh
case "$1 $2" in
 "info --format") echo 'Linux Engine' ;;
 "inspect --type"|"inspect agentbox-proxy") printf '%%s\n' '%s' ;;
 "network inspect")
  if [ "$3" = "agentbox-proxy" ]; then
   printf '%%s\n' '%s'
  elif [ "$3" = "agentbox-proxy-egress" ]; then
   printf '%%s\n' '%s'
  else exit 1; fi ;;
 "run --rm") [ "$3 $4" = "--network host" ] ;;
 "exec agentbox-proxy") exit 0 ;;
 *) echo "unexpected Docker call: $*" >&2; exit 1 ;;
esac
`, proxyInspectJSON(t, sidecar), networkJSON(top.InternalID, top.Subnet, "proxy-network", true), networkJSON(top.EgressID, top.EgressSubnet, "proxy-egress", false)))
	unlock, err := fslock.Lock(paths.ProxyLock())
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	got, err := ensureProxyLocked(false)
	if err != nil {
		t.Fatal(err)
	}
	a, active, err := proxy.LoadActive(paths.ProxyDir())
	if err != nil || a.Status != "ready" || got.Digest != s.Digest || active.Config.Host.Upstream != s.Config.Host.Upstream {
		t.Fatalf("deployed recovery = %#v, %v", a, err)
	}
}
