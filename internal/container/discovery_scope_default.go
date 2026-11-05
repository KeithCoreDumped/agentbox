//go:build !agentbox_e2e_volume

package container

// The acceptance build isolates discovery by HOME volume, not by XDG roots.
const isolatedDiscovery = false
