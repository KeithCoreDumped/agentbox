package homes

import (
	"encoding/json"
	"fmt"
)

// Entry is one homes/<id> directory as reported by the helper.
type Entry struct {
	ID       string   `json:"id"`
	Identity Identity `json:"identity"`
	Home     bool     `json:"home"`
	Bytes    int64    `json:"bytes"`
	Error    string   `json:"error,omitempty"`
}

// ParseEntries decodes --home-list JSON.
func ParseEntries(data []byte) ([]Entry, error) {
	if len(data) == 0 {
		return nil, nil
	}
	var entries []Entry
	if err := json.Unmarshal(data, &entries); err != nil {
		return nil, err
	}
	return entries, nil
}

// OrphanKind classifies a volume entry against the registry and live
// containers. "none" means the directory is still referenced.
type OrphanKind string

const (
	OrphanNone        OrphanKind = ""
	OrphanUnmanaged   OrphanKind = "unmanaged"
	OrphanPathGone    OrphanKind = "path-gone"
	OrphanNoContainer OrphanKind = "no-container"
)

// ClassifyEntry reports why a volume directory might be leftover.
// referenced is true when a container currently carries this home-id.
func ClassifyEntry(e Entry, registry map[string]string, referenced bool, pathExists func(string) bool) OrphanKind {
	if e.Error != "" {
		return OrphanUnmanaged
	}
	profile, managed := registry[e.Identity.Workspace]
	if !managed || profile != e.Identity.Profile || workspaceIDMismatch(e) {
		return OrphanUnmanaged
	}
	if pathExists != nil && e.Identity.Workspace != "" && !pathExists(e.Identity.Workspace) {
		if !referenced {
			return OrphanPathGone
		}
	}
	if !referenced {
		return OrphanNoContainer
	}
	return OrphanNone
}

func workspaceIDMismatch(e Entry) bool {
	return e.ID != e.Identity.WorkspaceID
}

// Mount is the subset of docker inspect HostConfig.Mounts used to verify
// a workspace container's HOME.
type Mount struct {
	Type     string
	Source   string
	Target   string
	ReadOnly bool
	Name     string
	Subpath  string
	NoCopy   bool
}

// CheckWorkspaceMounts verifies the container only mounts this
// workspace's HOME subpath from the Agentbox volume, never the volume
// root or homes/.
func CheckWorkspaceMounts(mounts []Mount, home, id string) error {
	if !ValidID(id) {
		return fmt.Errorf("home id %q is not a workspace id", id)
	}
	want := HomeRel(id)
	var found bool
	for _, m := range mounts {
		if m.Type != "volume" {
			continue
		}
		src := m.Source
		if src == "" {
			src = m.Name
		}
		if src != VolumeName {
			continue
		}
		if m.Target != home {
			return fmt.Errorf("volume %s is mounted at %s, want HOME %s", VolumeName, m.Target, home)
		}
		if m.Subpath == "" {
			return fmt.Errorf("volume %s is mounted without volume-subpath (would expose every workspace HOME)", VolumeName)
		}
		if m.Subpath != want {
			return fmt.Errorf("volume-subpath %s does not match %s", m.Subpath, want)
		}
		if !m.NoCopy {
			return fmt.Errorf("volume %s is mounted without volume-nocopy", VolumeName)
		}
		found = true
	}
	if !found {
		return fmt.Errorf("container HOME %s is not a volume-subpath mount of %s", home, VolumeName)
	}
	return nil
}
