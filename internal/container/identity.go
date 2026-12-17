package container

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/KeithCoreDumped/agentbox/internal/grants"
	"github.com/KeithCoreDumped/agentbox/internal/workspace"
)

// Machine identity of workspace containers: the grant's mac_address and
// hostname. hostname is a create parameter covered by the grant digest.
// mac_address is compared with the container's actual MAC and changed in
// place by reconnecting the network through the Engine API.

const bridgeNetwork = "bridge"

// workspaceNetwork is the one network c is attached to.
func workspaceNetwork(c Info) string {
	if c.Labels[LabelNetwork] == "proxy" {
		return proxyName
	}
	return bridgeNetwork
}

// recordedMAC is the mac_address last requested for c ("" for none or for
// a container without a grant snapshot).
func recordedMAC(c Info) string {
	s, err := grants.ReadSnapshot(c.RunDir())
	if err != nil {
		return ""
	}
	return s.MACAddress
}

// currentMAC is c's MAC address on its network. Docker reports none for a
// stopped container that has run before; the recorded request stands in.
func currentMAC(c Info) string {
	if mac := c.MACs[workspaceNetwork(c)]; mac != "" {
		return mac
	}
	if c.Running() {
		return ""
	}
	return recordedMAC(c)
}

// networkAttached reports whether c is connected to its network. Unknown
// attachment (inspect output without networks) counts as attached.
func networkAttached(c Info) bool {
	if c.Networks == nil {
		return true
	}
	_, ok := c.Networks[workspaceNetwork(c)]
	return ok
}

// identityDrift lists the differences between c's network attachment and
// the grant that `grant apply` fixes in place: the network is not
// connected, or mac_address is set and differs from the actual MAC. An
// unset mac_address is not checked (Docker assigns a new MAC on restart).
func identityDrift(c Info, g grants.Grant) []string {
	var out []string
	net := workspaceNetwork(c)
	if !networkAttached(c) {
		out = append(out, "not connected to network "+net)
	} else if g.MACAddress != "" {
		if cur := currentMAC(c); cur != g.MACAddress {
			out = append(out, "MAC address is "+dashNone(cur)+", grant mac_address is "+g.MACAddress)
		}
	}
	return out
}

// networkChanges lists the in-place changes `grant apply` makes: drift plus
// a removed mac_address whose address the container still carries.
func networkChanges(c Info, g grants.Grant) []string {
	var out []string
	if !networkAttached(c) {
		out = append(out, "reconnect network "+workspaceNetwork(c))
	}
	cur := currentMAC(c)
	switch {
	case g.MACAddress != "" && (cur != g.MACAddress || !networkAttached(c)):
		out = append(out, "mac_address "+g.MACAddress)
	case g.MACAddress == "" && recordedMAC(c) != "":
		out = append(out, "mac_address removed (Docker assigns an address)")
	}
	return out
}

// MACNotes reports identity drift for list and status: "stale-mac" when
// mac_address differs from the actual MAC, "network-detached" when the
// container is not connected to its network.
func MACNotes(c Info) []string {
	g, err := grants.LoadWithConda(c.Workspace(), c.Profile(), recordedCondaPrefix(&c))
	if err != nil {
		return nil
	}
	return identityNotes(c, g)
}

func identityNotes(c Info, g grants.Grant) []string {
	if !networkAttached(c) {
		return []string{"network-detached"}
	}
	if g.MACAddress != "" && currentMAC(c) != g.MACAddress {
		return []string{"stale-mac"}
	}
	return nil
}

// listManaged lists every managed container; tests replace it.
var listManaged = List

// declaredMACs lists the MACs in managed workspaces' grant files; tests
// replace it.
var declaredMACs = grants.DeclaredMACs

// checkMACConflict rejects mac for workspaceID when another managed
// workspace container carries it, or another managed workspace's grant
// declares it. Duplicate MACs on one bridge cut both containers off.
func checkMACConflict(workspaceID, mac string) error {
	infos, err := listManaged()
	if err != nil {
		return fmt.Errorf("checking mac_address %s against other workspaces: %w", mac, err)
	}
	for _, c := range infos {
		if c.WorkspaceID() == workspaceID {
			continue
		}
		used := c.MACs[workspaceNetwork(c)] == mac || (!c.Running() && recordedMAC(c) == mac)
		for _, m := range c.MACs {
			used = used || m == mac
		}
		if used {
			return fmt.Errorf("mac_address %s is already used by container %s (workspace %s); each workspace on this host needs a distinct MAC address", mac, c.Name, dashNone(c.Workspace()))
		}
	}
	declared, err := declaredMACs()
	if err != nil {
		return fmt.Errorf("checking mac_address %s against other grants: %w", mac, err)
	}
	for _, d := range declared {
		if d.MAC == mac && workspace.ID(d.Workspace, d.Profile) != workspaceID {
			return fmt.Errorf("mac_address %s is also declared in %s; each workspace on this host needs a distinct MAC address", mac, d.Path)
		}
	}
	return nil
}

// errMACIgnored marks a daemon that accepted network connect but did not
// apply the MAC address.
var errMACIgnored = errors.New("the Docker daemon did not apply the MAC address on network connect")

// macReconnect is the in-place step of `grant apply`; tests replace it.
var macReconnect = reconnectNetwork

// reconnectNetwork disconnects c from its network and connects it again
// with mac ("" lets Docker assign one), then reads the result back. On
// failure it reconnects with the previous MAC; if that fails too the
// container is left disconnected, which evaluation reports and a rerun of
// `grant apply` repairs. A running proxy workspace gets its default route
// injected again. It returns the container as inspected afterwards.
func reconnectNetwork(c Info, mac string, progress io.Writer) (*Info, error) {
	client, err := newEngineClient()
	if err != nil {
		return nil, err
	}
	if !client.supportsMACConnect() {
		return nil, fmt.Errorf("%w (daemon API %s, needs %s)", errMACIgnored, client.version, minMACConnectAPI)
	}
	net := workspaceNetwork(c)
	attached := networkAttached(c)
	prev := currentMAC(c)
	disconnect := func() error {
		_, err := runDocker("network", "disconnect", net, c.ID)
		return err
	}
	if attached {
		if err := disconnect(); err != nil {
			return nil, err
		}
	}
	fmt.Fprintf(progress, "agentbox: reconnecting %s to network %s\n", c.Name, net)
	failure := client.connectNetwork(net, c.ID, mac)
	var after *Info
	if failure == nil {
		after, failure = inspectByNameOrID(c.ID)
		if failure == nil && after == nil {
			failure = fmt.Errorf("container %s disappeared", c.Name)
		}
	}
	if failure == nil {
		if _, ok := after.Networks[net]; !ok {
			failure = fmt.Errorf("container %s is not connected to %s after network connect", c.Name, net)
		} else if mac != "" && after.MACs[net] != mac {
			failure = fmt.Errorf("%w (requested %s, Docker reports %s)", errMACIgnored, mac, dashNone(after.MACs[net]))
		}
	}
	if failure != nil {
		if !attached {
			// Nothing to restore; a container connected with another
			// address stays connected.
			return nil, failure
		}
		// Restore the previous address. A container that was attached
		// without a known address gets one assigned by Docker.
		if cur, err := inspectByNameOrID(c.ID); err == nil && cur != nil {
			if _, ok := cur.Networks[net]; ok {
				_ = disconnect()
			}
		}
		if err := client.connectNetwork(net, c.ID, prev); err != nil {
			return nil, fmt.Errorf("%w; restoring the previous MAC address also failed: %v; the container is not connected to %s, rerun `agentbox grant apply`", failure, err, net)
		}
		if c.Running() && net == proxyName {
			if restored, err := inspectByNameOrID(c.ID); err == nil && restored != nil {
				if err := reinjectProxyRoute(*restored, progress); err != nil {
					return nil, fmt.Errorf("%w; restored the previous MAC address but the proxy route: %v", failure, err)
				}
			}
		}
		return nil, fmt.Errorf("%w; the previous MAC address was restored", failure)
	}
	if err := grants.RecordSnapshotMAC(c.RunDir(), mac); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	if after.Running() && net == proxyName {
		if err := reinjectProxyRoute(*after, progress); err != nil {
			return nil, err
		}
	}
	return after, nil
}

// reinjectProxyRoute restores the default route of a running proxy
// workspace via the sidecar. Reconnecting keeps StartedAt, so the
// proxy-route marker is removed first to make startContainer inject again.
var reinjectProxyRoute = func(c Info, progress io.Writer) error {
	if err := os.Remove(filepath.Join(c.RunDir(), "proxy-route")); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return startContainer(c, progress)
}
