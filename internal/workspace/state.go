package workspace

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/KeithCoreDumped/agentbox/internal/atomicfile"
	"github.com/KeithCoreDumped/agentbox/internal/fslock"
	"github.com/KeithCoreDumped/agentbox/internal/paths"
)

// DefaultProfile is the only profile in the first version
// (docs/design/workspace.md §5); it still participates in the identity hash.
const DefaultProfile = "default"

// storeSchemaVersion is workspaces.json's schemaVersion field.
const storeSchemaVersion = 1

// Entry is one managed-workspace record in workspaces.json.
type Entry struct {
	Profile   string `json:"profile"`
	ManagedAt string `json:"managedAt"`
}

// storeFile mirrors workspaces.json (docs/design/host-state-and-logging.md §2). Keys are canonical
// workspace paths.
type storeFile struct {
	SchemaVersion int              `json:"schemaVersion"`
	Workspaces    map[string]Entry `json:"workspaces"`
}

// Entries returns the full managed-workspace registry keyed by canonical
// path. A missing registry is empty, not an error; reads are lock-free
// per docs/design/host-state-and-logging.md §2.
func Entries() (map[string]Entry, error) {
	s, err := readStore()
	if err != nil {
		return nil, err
	}
	return s.Workspaces, nil
}

// ManagedRoots returns the canonical paths of all managed workspaces.
func ManagedRoots() ([]string, error) {
	s, err := readStore()
	if err != nil {
		return nil, err
	}
	if len(s.Workspaces) == 0 {
		return nil, nil
	}
	roots := make([]string, 0, len(s.Workspaces))
	for root := range s.Workspaces {
		roots = append(roots, root)
	}
	return roots, nil
}

// Manage records canonicalPath as a managed workspace under profile.
// canonicalPath must already be canonical (see Canonicalize); it is
// NFC-normalized before use as a registry key. Idempotent: returns false
// when the path is already managed.
func Manage(canonicalPath, profile string) (bool, error) {
	unlock, err := lockStore()
	if err != nil {
		return false, err
	}
	defer unlock()

	s, err := readStore()
	if err != nil {
		return false, err
	}
	key := normalizeNFC(canonicalPath)
	if _, ok := s.Workspaces[key]; ok {
		return false, nil
	}
	if s.Workspaces == nil {
		s.Workspaces = map[string]Entry{}
	}
	s.Workspaces[key] = Entry{Profile: profile, ManagedAt: time.Now().Format(time.RFC3339)}
	return true, writeStore(s)
}

// Unmanage removes the registry entry for path. It only edits
// workspaces.json — the workspace's container, if any, is left running
// and shows as `unmanaged` in `agentbox list` (docs/design/host-state-and-logging.md §2). Returns
// false when the path was not managed.
func Unmanage(path string) (bool, error) {
	unlock, err := lockStore()
	if err != nil {
		return false, err
	}
	defer unlock()

	s, err := readStore()
	if err != nil {
		return false, err
	}
	key := normalizeNFC(path)
	if _, ok := s.Workspaces[key]; !ok {
		return false, nil
	}
	delete(s.Workspaces, key)
	return true, writeStore(s)
}

// lockStore takes the registry write lock (locks/workspaces.lock,
// docs/design/host-state-and-logging.md §2).
func lockStore() (func() error, error) {
	return fslock.Lock(filepath.Join(paths.LocksDir(), "workspaces.lock"))
}

func readStore() (*storeFile, error) {
	data, err := os.ReadFile(paths.WorkspacesFile())
	if errors.Is(err, fs.ErrNotExist) {
		return &storeFile{Workspaces: map[string]Entry{}}, nil
	}
	if err != nil {
		return nil, err
	}
	var s storeFile
	if err := json.Unmarshal(data, &s); err != nil {
		return nil, err
	}
	if s.SchemaVersion > storeSchemaVersion {
		return nil, fmt.Errorf("workspace registry schema is newer than this CLI; install a newer Agentbox CLI")
	}
	if s.SchemaVersion != storeSchemaVersion {
		return nil, fmt.Errorf("unsupported workspace registry schema; see https://github.com/KeithCoreDumped/agentbox/blob/main/docs/user/migration/fresh-install.md")
	}
	if s.Workspaces == nil {
		s.Workspaces = map[string]Entry{}
	}
	return &s, nil
}

// writeStore persists s via temp-file + rename so a crash mid-write never
// leaves a truncated registry (docs/design/host-state-and-logging.md §2).
func writeStore(s *storeFile) error {
	s.SchemaVersion = storeSchemaVersion
	data, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	return atomicfile.Write(paths.WorkspacesFile(), data, 0o600)
}
