package grants

import (
	"encoding/json"
	"fmt"
	"path/filepath"

	"github.com/KeithCoreDumped/agentbox/internal/atomicfile"
	"github.com/KeithCoreDumped/agentbox/internal/rundir"
)

// SnapshotMount is one mount as recorded at docker create, including the
// source (dev, inode) doctor compares against the live host (docs/design/grants.md §5).
type SnapshotMount struct {
	Path  string `json:"path"`
	Mode  string `json:"mode"`
	Dev   uint64 `json:"dev"`
	Inode uint64 `json:"inode"`
}

// SnapshotDevice is one device as recorded at docker create.
type SnapshotDevice struct {
	Path string `json:"path"`
	GID  int    `json:"gid"`
}

// Snapshot is run/<container>/grants.json.
type Snapshot struct {
	ShmSize int64  `json:"shm_size,omitempty"`
	CUDA    string `json:"cuda,omitempty"`
	UV      bool   `json:"uv,omitempty"`
	Conda   bool   `json:"conda,omitempty"`
	GPU     bool   `json:"gpu"`
	Network string `json:"network,omitempty"`
	// Hostname is the hostname override the container was created with.
	Hostname string `json:"hostname,omitempty"`
	// MACAddress is the mac_address last requested for the container's
	// network: at create, or by an in-place grant apply. Docker does not
	// report the configured MAC of a stopped container, and does not tell a
	// requested MAC from an assigned one; this record does.
	MACAddress string           `json:"mac_address,omitempty"`
	Digest     string           `json:"digest"`
	Mounts     []SnapshotMount  `json:"mounts"`
	Devices    []SnapshotDevice `json:"devices,omitempty"`
}

// SnapshotOf records g plus live (dev, inode) of each mount source.
func SnapshotOf(g Grant) (Snapshot, error) {
	s := Snapshot{ShmSize: g.ShmSize, CUDA: g.CUDA, Digest: Digest(g), Network: g.Network, GPU: g.GPU, Conda: g.Conda, UV: g.UV, Hostname: g.Hostname, MACAddress: g.MACAddress}
	for _, m := range g.Mounts {
		dev, ino, err := FileIdent(m.Path)
		if err != nil {
			return Snapshot{}, fmt.Errorf("stat mount %q: %w", m.Path, err)
		}
		s.Mounts = append(s.Mounts, SnapshotMount{Path: m.Path, Mode: m.Mode, Dev: dev, Inode: ino})
	}
	for _, d := range g.Devices {
		s.Devices = append(s.Devices, SnapshotDevice{Path: d.Path, GID: d.GID})
	}
	return s, nil
}

// WriteSnapshot writes grants.json into the container run dir.
func WriteSnapshot(runDir string, g Grant) error {
	s, err := SnapshotOf(g)
	if err != nil {
		return err
	}
	return writeSnapshot(runDir, s)
}

// RecordSnapshotMAC updates the recorded mac_address after the network was
// reconnected in place; the rest of the snapshot is kept as created.
func RecordSnapshotMAC(runDir, mac string) error {
	s, err := ReadSnapshot(runDir)
	if err != nil {
		return err
	}
	s.MACAddress = mac
	return writeSnapshot(runDir, s)
}

func writeSnapshot(runDir string, s Snapshot) error {
	data, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	return atomicfile.Write(filepath.Join(runDir, SnapshotName), data, 0o600)
}

// ReadSnapshot loads grants.json from a container run dir.
func ReadSnapshot(runDir string) (Snapshot, error) {
	// An older container sees the run dir root; never follow a link there.
	data, err := rundir.ReadRegularFile(runDir, SnapshotName, 1<<20)
	if err != nil {
		return Snapshot{}, err
	}
	var s Snapshot
	if err := json.Unmarshal(data, &s); err != nil {
		return Snapshot{}, fmt.Errorf("parsing %s: %w", SnapshotName, err)
	}
	return s, nil
}

// ReplacedMounts lists bind sources whose identity changed since container creation.
func ReplacedMounts(runDir string) []string {
	snap, err := ReadSnapshot(runDir)
	if err != nil {
		return nil
	}
	var out []string
	for _, m := range snap.Mounts {
		dev, ino, err := FileIdent(m.Path)
		if err != nil || dev != m.Dev || ino != m.Inode {
			out = append(out, m.Path)
		}
	}
	return out
}
