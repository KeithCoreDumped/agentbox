// Package envstate is the per-workspace environment state file: the
// authority for the active container generation and the applied
// epoch/revision.
package envstate

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strconv"
	"time"

	"github.com/KeithCoreDumped/agentbox/internal/atomicfile"
	"github.com/KeithCoreDumped/agentbox/internal/auxfiles"
	"github.com/KeithCoreDumped/agentbox/internal/envver"
	"github.com/KeithCoreDumped/agentbox/internal/paths"
)

// SchemaVersion is the environment-state schema this CLI writes.
// Schema 3 adds Operation.SnapshotToken; schema 4 marks state written by
// the single-container layout: run
// directories keyed by workspace and serial, and replacement operations.
// Schema 2 and 3 files are read as-is and written as schema 4 on the next
// save; older CLIs refuse schema 4.
const SchemaVersion = 4

// compatSchemaVersion is the oldest schema read without migration.
const compatSchemaVersion = 2

// Operation kinds persisted while maintenance is in flight.
//
// OpReplace saves the writable layer and replaces the container with one
// created from it (grant apply, state migration). OpReset and OpRebuild
// replace the container from an image and discard the writable layer
// (reset, cross-epoch upgrade). OpUpgrade migrates in place.
//
// OpRecreate, OpRollback and OpRemove are journals written by older CLIs; `agentbox upgrade` settles them.
const (
	OpCreate   = "create"
	OpUpgrade  = "upgrade"
	OpReplace  = "replace"
	OpRebuild  = "rebuild"
	OpReset    = "reset"
	OpRecreate = "recreate"
	OpRollback = "rollback"
	OpRemove   = "remove"
)

// Operation status values.
const (
	StatusInProgress = "in_progress"
	StatusFailed     = "failed"
)

// Recoverable maintenance phases. Commands resume from the recorded
// phase instead of allocating a new operation.
const (
	PhaseStopping = "stopping"
	PhaseCommit   = "commit"
	// PhaseFlatten records the decision to flatten the commit of a
	// replacement whose snapshot exceeds the layer limit.
	PhaseFlatten   = "flatten"
	PhaseCreating  = "creating"
	PhaseSwitching = "switching"
	PhaseMigrating = "migrating"
	// PhaseRestoring undoes a cross-epoch upgrade whose replay failed
	// and was not accepted: the candidate is removed and the source
	// container stays active.
	PhaseRestoring = "restoring"
)

// File is one workspace's environment state.
type File struct {
	HelperProtocol   int                   `json:"helperProtocol"`
	SchemaVersion    int                   `json:"schemaVersion"`
	CompatEpoch      int                   `json:"compatEpoch"`
	Revision         int                   `json:"revision"`
	ContainerID      string                `json:"containerId"`
	BaseImage        string                `json:"baseImage"`
	BaseImageDigest  string                `json:"baseImageDigest"`
	ActiveGeneration int                   `json:"activeGeneration"`
	NextAlloc        int                   `json:"nextGeneration"`
	Operation        *Operation            `json:"operation"`
	Generations      map[string]Generation `json:"generations"`
}

// Generation is one retained or active container generation.
type Generation struct {
	HelperProtocol  int    `json:"helperProtocol"`
	ContainerID     string `json:"containerId"`
	Name            string `json:"name"`
	RunDir          string `json:"runDir"`
	CompatEpoch     int    `json:"compatEpoch"`
	Revision        int    `json:"revision"`
	BaseImageDigest string `json:"baseImageDigest"`
	SnapshotImageID string `json:"snapshotImageId,omitempty"`
	SnapshotSource  string `json:"snapshotSource,omitempty"`
	CreatedAt       string `json:"createdAt"`
}

// Operation is an in-flight or failed maintenance action.
type Operation struct {
	Kind                 string          `json:"kind"`
	Status               string          `json:"status"`
	Phase                string          `json:"phase"`
	SourceEpoch          int             `json:"sourceEpoch,omitempty"`
	SourceRevision       int             `json:"sourceRevision,omitempty"`
	TargetEpoch          int             `json:"targetEpoch,omitempty"`
	TargetRevision       int             `json:"targetRevision,omitempty"`
	SourceGeneration     int             `json:"sourceGeneration,omitempty"`
	CandidateGeneration  int             `json:"candidateGeneration,omitempty"`
	TargetGeneration     int             `json:"targetGeneration,omitempty"`
	CandidateID          string          `json:"candidateId,omitempty"`
	CandidateName        string          `json:"candidateName,omitempty"`
	SnapshotImageID      string          `json:"snapshotImageId,omitempty"`
	SnapshotToken        string          `json:"snapshotToken,omitempty"`
	MigrationID          string          `json:"migrationId,omitempty"`
	StepID               string          `json:"stepId,omitempty"`
	CompletedSteps       []string        `json:"completedSteps,omitempty"`
	Error                string          `json:"error,omitempty"`
	OldRunning           bool            `json:"oldRunning"`
	AllowShadow          bool            `json:"allowShadow,omitempty"`
	OverwriteComponents  bool            `json:"overwriteComponents,omitempty"`
	TargetManifestDigest string          `json:"targetManifestDigest,omitempty"`
	TargetImage          string          `json:"targetImage,omitempty"`
	TargetProtocol       int             `json:"targetProtocol,omitempty"`
	TargetManifest       json.RawMessage `json:"targetManifest,omitempty"`
	TmpToken             string          `json:"tmpToken,omitempty"`
	TmpArchive           string          `json:"tmpArchive,omitempty"`
	TmpSHA256            string          `json:"tmpSHA256,omitempty"`
	TmpSize              int64           `json:"tmpSize,omitempty"`
	TmpEntries           int64           `json:"tmpEntries,omitempty"`
	TmpBytes             int64           `json:"tmpBytes,omitempty"`
	TmpClearing          bool            `json:"tmpClearing,omitempty"`
	TmpCleared           bool            `json:"tmpCleared,omitempty"`
	TmpImported          bool            `json:"tmpImported,omitempty"`
	TmpRestored          bool            `json:"tmpRestored,omitempty"`
	// TmpInCommit marks a replacement whose stopped source cannot start
	// because bind sources the new container drops are missing: /tmp is
	// not transferred and stays in the committed snapshot. TmpToken is still set.
	TmpInCommit bool `json:"tmpInCommit,omitempty"`
	// CommitSkipped records that the source's writable layer held nothing
	// beyond what Agentbox wrote when creating it: no commit is made and
	// the new container is created from SnapshotImageID, the source's own
	// snapshot (empty: the base image).
	CommitSkipped bool `json:"commitSkipped,omitempty"`

	// Command is the user command that resumes this operation, for
	// example "grant apply" or "upgrade".
	Command string `json:"command,omitempty"`
	// CommitImageID is the intermediate `docker commit` image of a
	// replacement, removed once the flattened snapshot is loaded.
	CommitImageID string `json:"commitImageId,omitempty"`
	// SourceSnapshotImageID is the snapshot the replaced container was
	// created from; it is removed after the switch when unreferenced.
	SourceSnapshotImageID string `json:"sourceSnapshotImageId,omitempty"`
	// SourceID and SourceName identify the container being replaced.
	SourceID   string `json:"sourceId,omitempty"`
	SourceName string `json:"sourceName,omitempty"`
	// SourceRunDir is the replaced container's run directory.
	SourceRunDir string `json:"sourceRunDir,omitempty"`
	// CandidateRunDir is the replacement's run directory.
	CandidateRunDir string `json:"candidateRunDir,omitempty"`
	// TargetRef is the configured image reference of a reset or rebuild;
	// TargetImage holds the pinned image ID.
	TargetRef string `json:"targetRef,omitempty"`
	// ReplayDone records that the cross-epoch replay into the candidate
	// finished (without failures, or with failures the user accepted), so
	// a resumed switch does not replay again.
	ReplayDone bool `json:"replayDone,omitempty"`
}

// OldFormatError is a state file this version will not take over.
type OldFormatError struct {
	Path   string
	Reason string
}

func (e *OldFormatError) Error() string {
	msg := "old Agentbox state is not supported; remove the old installation and install this version cleanly (see https://github.com/KeithCoreDumped/agentbox/blob/main/docs/user/migration/fresh-install.md)"
	if e.Reason != "" {
		msg += ": " + e.Reason
	}
	if e.Path != "" {
		msg += " (" + e.Path + ")"
	}
	return msg
}

// Version is the applied environment version recorded on the file.
func (f *File) Version() envver.Version {
	if f == nil {
		return envver.Version{}
	}
	return envver.Version{Epoch: f.CompatEpoch, Revision: f.Revision}
}

// Active returns the active generation record, or false if none.
func (f *File) Active() (Generation, bool) {
	if f == nil || f.ActiveGeneration == 0 || f.Generations == nil {
		return Generation{}, false
	}
	g, ok := f.Generations[strconv.Itoa(f.ActiveGeneration)]
	return g, ok
}

// NextGeneration is the next ID that will be allocated. It never goes
// backwards: the persisted nextGeneration watermark wins over live
// records, so clearing a failed operation cannot reuse an ID.
func (f *File) NextGeneration() int {
	max := f.highestGeneration()
	if f != nil && f.NextAlloc > max {
		return f.NextAlloc
	}
	return max + 1
}

func (f *File) highestGeneration() int {
	if f == nil {
		return 0
	}
	max := 0
	if f.ActiveGeneration > max {
		max = f.ActiveGeneration
	}
	for k := range f.Generations {
		n, err := strconv.Atoi(k)
		if err == nil && n > max {
			max = n
		}
	}
	if f.Operation != nil {
		if f.Operation.CandidateGeneration > max {
			max = f.Operation.CandidateGeneration
		}
		if f.Operation.TargetGeneration > max {
			max = f.Operation.TargetGeneration
		}
	}
	return max
}

// AllocateGeneration returns a new generation ID and advances the
// persisted watermark. The caller must Save before creating a
// container so a crash cannot reuse the ID.
func (f *File) AllocateGeneration() int {
	n := f.NextGeneration()
	if n < 1 {
		n = 1
	}
	f.NextAlloc = n + 1
	return n
}

// SetApplied writes epoch/revision to the file and the active
// generation record. In-place upgrades must call this so rollback
// reads the version that is actually on disk.
func (f *File) SetApplied(epoch, revision int) {
	if f == nil {
		return
	}
	f.CompatEpoch = epoch
	f.Revision = revision
	if f.ActiveGeneration == 0 || f.Generations == nil {
		return
	}
	g, ok := f.Generation(f.ActiveGeneration)
	if !ok {
		return
	}
	g.CompatEpoch = epoch
	g.Revision = revision
	f.PutGeneration(f.ActiveGeneration, g)
}

// BlocksSessions reports whether ordinary sessions must stay out.
func (f *File) BlocksSessions() bool {
	if f == nil || f.Operation == nil {
		return false
	}
	switch f.Operation.Status {
	case StatusInProgress, StatusFailed:
		return true
	}
	return false
}

// PutGeneration stores g under id, allocating the map if needed.
func (f *File) PutGeneration(id int, g Generation) {
	if f.Generations == nil {
		f.Generations = map[string]Generation{}
	}
	if g.CreatedAt == "" {
		g.CreatedAt = time.Now().UTC().Format(time.RFC3339)
	}
	f.Generations[strconv.Itoa(id)] = g
}

// Generation returns the record for id.
func (f *File) Generation(id int) (Generation, bool) {
	if f == nil || f.Generations == nil {
		return Generation{}, false
	}
	g, ok := f.Generations[strconv.Itoa(id)]
	return g, ok
}

// DeleteGeneration removes id from the map.
func (f *File) DeleteGeneration(id int) {
	if f != nil && f.Generations != nil {
		delete(f.Generations, strconv.Itoa(id))
	}
}

// SnapshotReferenced reports whether any generation still points at image.
func (f *File) SnapshotReferenced(imageID string) bool {
	if f == nil || imageID == "" {
		return false
	}
	for _, g := range f.Generations {
		if g.SnapshotImageID == imageID {
			return true
		}
	}
	if f.Operation != nil && f.Operation.SnapshotImageID == imageID {
		return true
	}
	return false
}

// Load reads the state file. A missing file is (nil, nil). An
// unsupported schema is OldFormatError; the file is not deleted.
func Load(workspaceID string) (*File, error) {
	path := paths.EnvStateFile(workspaceID)
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var f File
	if err := json.Unmarshal(data, &f); err != nil {
		return nil, &OldFormatError{Path: path, Reason: "cannot parse state file"}
	}
	if f.SchemaVersion > SchemaVersion {
		return nil, fmt.Errorf("state schema is newer than this CLI; install a newer Agentbox CLI")
	}
	if f.SchemaVersion == 1 {
		return nil, fmt.Errorf("management metadata requires migration; run `agentbox upgrade` (metadata is backed up first)")
	}
	if f.SchemaVersion < compatSchemaVersion || f.SchemaVersion > SchemaVersion {
		reason := fmt.Sprintf("schemaVersion %d is not supported", f.SchemaVersion)
		if f.SchemaVersion == 0 {
			reason = "missing schemaVersion"
		}
		return nil, &OldFormatError{Path: path, Reason: reason}
	}
	if f.Generations == nil {
		f.Generations = map[string]Generation{}
	}
	return &f, nil
}

// LoadReferences reads a state file of any schema this CLI understands
// (including one still awaiting migration) for image-reference checks
// only. It never migrates or writes. Unknown or newer files return an
// error so callers can treat their references conservatively.
func LoadReferences(workspaceID string) (*File, error) {
	data, err := os.ReadFile(paths.EnvStateFile(workspaceID))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var f File
	if err := json.Unmarshal(data, &f); err != nil {
		return nil, err
	}
	if f.SchemaVersion < 1 || f.SchemaVersion > SchemaVersion {
		return nil, fmt.Errorf("state schema %d is not readable by this CLI", f.SchemaVersion)
	}
	return &f, nil
}

// Save writes f atomically.
func Save(workspaceID string, f *File) error {
	if f == nil {
		return fmt.Errorf("envstate: nil file")
	}
	if f.SchemaVersion > SchemaVersion {
		return fmt.Errorf("state schema is newer than this CLI; install a newer Agentbox CLI")
	}
	f.SchemaVersion = SchemaVersion
	if f.Generations == nil {
		f.Generations = map[string]Generation{}
	}
	data, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	return atomicfile.Write(paths.EnvStateFile(workspaceID), data, 0o600)
}

// SeedActive writes a minimal active-generation record. Tests use it to
// stand in for a container that already exists.
func SeedActive(workspaceID, containerID, name string, generation int) error {
	if generation <= 0 {
		generation = 1
	}
	f := &File{
		CompatEpoch:      1,
		ContainerID:      containerID,
		ActiveGeneration: generation,
		NextAlloc:        generation + 1,
		Generations:      map[string]Generation{},
	}
	f.PutGeneration(generation, Generation{ContainerID: containerID, Name: name, CompatEpoch: 1})
	return Save(workspaceID, f)
}

// Remove deletes the state file. Missing is not an error.
func Remove(workspaceID string) error {
	err := os.Remove(paths.EnvStateFile(workspaceID))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}

// Migrate upgrades supported post-fresh-install metadata, preserving a backup.
// The caller must hold the workspace maintenance and provisioning locks.
func Migrate(id string) error {
	path := paths.EnvStateFile(id)
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var f File
	if err := json.Unmarshal(data, &f); err != nil {
		return err
	}
	if f.HelperProtocol > auxfiles.ProtocolVersion {
		return fmt.Errorf("container helper requires a newer Agentbox CLI; install a newer CLI")
	}
	if f.SchemaVersion >= compatSchemaVersion && f.SchemaVersion <= SchemaVersion {
		return nil
	}
	if f.SchemaVersion > SchemaVersion {
		return fmt.Errorf("state schema is newer than this CLI; install a newer Agentbox CLI")
	}
	if f.SchemaVersion != 1 {
		return &OldFormatError{Path: path, Reason: "pre-fresh-install metadata cannot be migrated"}
	}
	if err := atomicfile.Write(path+".schema1.backup", data, 0600); err != nil {
		return err
	}
	return Save(id, &f)
}
