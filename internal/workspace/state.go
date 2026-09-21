package workspace

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"

	"github.com/KeithCoreDumped/agentbox/internal/paths"
)

// storeFile mirrors workspaces.json (design 04 §2). Keys are canonical
// workspace paths.
type storeFile struct {
	SchemaVersion int `json:"schemaVersion"`
	Workspaces    map[string]struct {
		Profile   string `json:"profile"`
		ManagedAt string `json:"managedAt"`
	} `json:"workspaces"`
}

// ManagedRoots returns the canonical paths of all managed workspaces.
// A missing registry is empty, not an error; reads are lock-free per
// design 04 §2.
func ManagedRoots() ([]string, error) {
	data, err := os.ReadFile(paths.WorkspacesFile())
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var s storeFile
	if err := json.Unmarshal(data, &s); err != nil {
		return nil, err
	}
	roots := make([]string, 0, len(s.Workspaces))
	for root := range s.Workspaces {
		roots = append(roots, root)
	}
	return roots, nil
}
