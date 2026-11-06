package container

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/KeithCoreDumped/agentbox/internal/envstate"
	"github.com/KeithCoreDumped/agentbox/internal/fslock"
	"github.com/KeithCoreDumped/agentbox/internal/paths"
)

// SnapshotTagRepo is the repository of per-workspace snapshot tags
// (`agentbox-snapshot:<id12>`, plan 261102-container-replacement §3).
const SnapshotTagRepo = "agentbox-snapshot"

// SnapshotImage is one snapshot image owned by a workspace.
type SnapshotImage struct {
	ID      string
	Tag     string
	Created string
}

// Display is the tag when there is one, otherwise the 12-char image ID.
func (s SnapshotImage) Display() string {
	if s.Tag != "" {
		return s.Tag
	}
	return ShortImageID(s.ID)
}

// ShortImageID shortens a docker image or container ID to 12 hex chars.
func ShortImageID(id string) string {
	id = strings.TrimPrefix(id, "sha256:")
	if len(id) > 12 {
		return id[:12]
	}
	return id
}

// displayNameOrID shows a container reference that may be either a
// name or a Docker ID: a full hex ID is shortened to 12 characters, a
// name is kept as is.
func displayNameOrID(s string) string {
	id := strings.TrimPrefix(s, "sha256:")
	if len(id) <= 12 {
		return s
	}
	for _, r := range id {
		if !strings.ContainsRune("0123456789abcdef", r) {
			return s
		}
	}
	return id[:12]
}

// WorkspaceResources is everything Agentbox created for one workspace
// apart from the registry entry, grant file and HOME, which callers
// handle (plan 261102-cli-workspace-unit §3.4).
type WorkspaceResources struct {
	ID         string
	Containers []Info
	Snapshots  []SnapshotImage
	// State is nil when there is no environment state; StateErr reports
	// a state file that exists but cannot be read.
	State    *envstate.File
	StateErr error
	RunDirs  []string
}

// Session is one live session holding an exec lock.
type Session struct {
	Container string
	ExecID    string
	CLI       string
	Started   time.Time
}

// InspectWorkspace lists a workspace's containers, snapshots, state and
// run directories without changing anything.
func InspectWorkspace(id string) (WorkspaceResources, error) {
	res := WorkspaceResources{ID: id}
	st, err := envstate.Load(id)
	if err != nil {
		res.StateErr = err
	} else {
		res.State = st
	}
	infos, err := ListWorkspace(id)
	if err != nil {
		return res, err
	}
	sort.Slice(infos, func(i, j int) bool { return infos[i].Name < infos[j].Name })
	res.Containers = infos
	snaps, err := workspaceSnapshotImages(id)
	if err != nil {
		return res, err
	}
	res.Snapshots = snaps
	res.RunDirs = workspaceRunDirs(id, res)
	return res, nil
}

// workspaceSnapshotImages finds snapshots by label (current untagged
// commits) and by the per-workspace tag.
func workspaceSnapshotImages(id string) ([]SnapshotImage, error) {
	ids, _, err := workspaceSnapshots(id)
	if err != nil {
		return nil, err
	}
	var out []SnapshotImage
	seen := map[string]bool{}
	for _, snap := range ids {
		seen[snap] = true
		out = append(out, SnapshotImage{ID: snap, Created: imageCreated(snap)})
	}
	if len(id) >= 12 {
		tag := SnapshotTagRepo + ":" + id[:12]
		if b, err := runDocker("image", "inspect", "--format", "{{.Id}}", tag); err == nil {
			snap := strings.TrimSpace(string(b))
			labels, _ := ImageLabels(snap)
			if labels[LabelWorkspaceID] == id {
				if seen[snap] {
					for i := range out {
						if out[i].ID == snap {
							out[i].Tag = tag
						}
					}
				} else {
					out = append(out, SnapshotImage{ID: snap, Tag: tag, Created: imageCreated(snap)})
				}
			}
		}
	}
	return out, nil
}

func imageCreated(id string) string {
	b, err := runDocker("image", "inspect", "--format", "{{.Created}}", id)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// workspaceRunDirs lists existing run directories of the workspace's
// containers (run/<id12>/<serial>), of generations recorded by an earlier
// Agentbox version (run/<container name>) and of in-flight candidates.
func workspaceRunDirs(id string, res WorkspaceResources) []string {
	cands := map[string]bool{}
	runRoot := filepath.Join(paths.StateDir(), "run")
	add := func(p string) {
		if p == "" {
			return
		}
		p = filepath.Clean(p)
		if !strings.HasPrefix(p, runRoot+string(os.PathSeparator)) {
			return
		}
		if _, err := os.Stat(p); err == nil {
			cands[p] = true
		}
	}
	addName := func(name string) {
		if name == "" || filepath.Base(name) != name || name == "." || name == ".." {
			return
		}
		add(paths.RunDir(name))
	}
	for _, c := range res.Containers {
		add(c.RunDir())
		addName(c.Name)
	}
	if st := res.State; st != nil {
		for _, g := range st.Generations {
			add(legacyRunDir(g))
		}
		if st.Operation != nil {
			addName(st.Operation.CandidateName)
		}
	}
	if len(id) >= 12 {
		// The per-workspace root holding every serial.
		add(paths.WorkspaceRunRoot(id[:12]))
	}
	out := make([]string, 0, len(cands))
	for p := range cands {
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

// ActiveSessions lists sessions holding exec locks in any of the
// workspace's containers.
func ActiveSessions(res WorkspaceResources) []Session {
	var out []Session
	for _, c := range res.Containers {
		out = append(out, containerSessions(c)...)
	}
	return out
}

func containerSessions(c Info) []Session {
	held, err := heldExecLocks(c)
	if err != nil {
		return nil
	}
	var out []Session
	for _, file := range held {
		s := Session{Container: c.Name, ExecID: strings.TrimSuffix(file, ".lock")}
		path := filepath.Join(paths.RunExecDir(c.RunDir()), file)
		if fi, err := os.Stat(path); err == nil {
			s.Started = fi.ModTime()
		}
		if b, err := os.ReadFile(path); err == nil {
			s.CLI = strings.TrimSpace(string(b))
		}
		out = append(out, s)
	}
	return out
}

// ErrPendingOperation marks an unfinished maintenance journal.
var ErrPendingOperation = errors.New("unfinished maintenance")

// PendingOperation returns the recovery error for an unfinished
// maintenance journal, nil when there is none.
func PendingOperation(st *envstate.File) error {
	if err := pendingOperationError(st); err != nil {
		return fmt.Errorf("%w: %v", ErrPendingOperation, err)
	}
	return nil
}

// RemovalBlocker is PendingOperation for workspace removal: an
// unfinished create journal does not block it, since a create has no
// old container or backups to protect and removal deletes whatever it
// left. Every other journal still has to be finished first.
func RemovalBlocker(st *envstate.File) error {
	if st != nil && st.Operation != nil && st.Operation.Kind == envstate.OpCreate {
		return nil
	}
	return PendingOperation(st)
}

// RemoveWorkspace deletes every container, snapshot image, run directory,
// the environment state and the lock files of one workspace. It holds the
// exclusive maintenance and provisioning locks for the whole removal and
// runs also (grant file, registry entry, HOME) before releasing them.
// Active sessions, including a create still running under the shared
// maintain lock, fail with ErrActiveExec; an unfinished maintenance
// journal other than a create fails with ErrPendingOperation.
func RemoveWorkspace(id string, progress io.Writer, also func() error) error {
	unlockM, err := LockExclusive(id)
	if err != nil {
		return err
	}
	locked := true
	defer func() {
		if locked {
			unlockM()
		}
	}()
	unlockP, err := lockProvision(id)
	if err != nil {
		return err
	}
	defer unlockP()
	res, err := InspectWorkspace(id)
	if err != nil && !(errors.Is(err, ErrDockerNotFound) && res.State == nil && res.StateErr == nil) {
		// Without docker only a workspace that never had a container
		// can be removed.
		return err
	}
	if res.State != nil {
		// State or a container written by a newer CLI is left alone.
		if err := CheckWritable(id); err != nil {
			return err
		}
	}
	if sessions := ActiveSessions(res); len(sessions) > 0 {
		return ErrActiveExec
	}
	if res.State != nil {
		if err := RemovalBlocker(res.State); err != nil {
			return err
		}
	}
	for _, c := range res.Containers {
		if err := Remove(c.ID); err != nil && !noSuchContainer(err) {
			return fmt.Errorf("remove container %s: %w", c.Name, err)
		}
		fmt.Fprintf(progress, "agentbox: removed container %s\n", c.Name)
	}
	if err := removeSnapshotImages(res.Snapshots, progress); err != nil {
		return err
	}
	for _, dir := range res.RunDirs {
		if err := os.RemoveAll(dir); err != nil {
			return fmt.Errorf("remove run directory %s: %w", dir, err)
		}
	}
	if err := removeStateFile(id); err != nil {
		return err
	}
	if also != nil {
		if err := also(); err != nil {
			return err
		}
	}
	// The lock files go last: removing them while held is safe on Unix,
	// and a waiter that then locks the unlinked inode finds the registry
	// entry gone.
	for _, p := range []string{paths.MaintainLock(id), paths.ProvisionLock(id)} {
		if err := os.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	unlockM()
	locked = false
	return nil
}

// removeStateFile deletes the environment state even when it is in a
// format this version cannot read.
func removeStateFile(id string) error {
	if err := envstate.Remove(id); err == nil {
		return nil
	}
	err := os.Remove(paths.EnvStateFile(id))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// removeSnapshotImages deletes snapshots; children of a chain go first,
// so retry while each round makes progress.
func removeSnapshotImages(snaps []SnapshotImage, progress io.Writer) error {
	left := append([]SnapshotImage{}, snaps...)
	for len(left) > 0 {
		var next []SnapshotImage
		var lastErr error
		for _, s := range left {
			// --no-prune: every snapshot of the workspace is listed and
			// removed here, child first; an untagged parent that is not
			// listed is not Agentbox's to delete.
			args := []string{"image", "rm", "--no-prune"}
			if s.Tag != "" {
				// Untag first so the ID removal below is not refused for
				// a tag still pointing at it.
				_, _ = runDocker("image", "rm", "--no-prune", s.Tag)
			}
			_, err := runDocker(append(args, s.ID)...)
			if err != nil && !noSuchImage(err) {
				if dependentImageError(err) {
					next = append(next, s)
					lastErr = err
					continue
				}
				return fmt.Errorf("remove snapshot %s: %w", s.Display(), err)
			}
			fmt.Fprintf(progress, "agentbox: removed image %s\n", s.Display())
		}
		if len(next) == len(left) {
			return fmt.Errorf("remove snapshot %s: %w", next[0].Display(), lastErr)
		}
		left = next
	}
	return nil
}

// RemoveLockFiles removes a workspace's lock files when nothing holds
// them; used for HOME-only leftovers that have no other state.
func RemoveLockFiles(id string) {
	for _, p := range []string{paths.MaintainLock(id), paths.ProvisionLock(id)} {
		if held, err := fslock.Held(p); err == nil && !held {
			_ = os.Remove(p)
		}
	}
}
