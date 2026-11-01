package container

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/KeithCoreDumped/agentbox/internal/envstate"
)

// Image labels written by Commit. Other labels (workspace ID, managed,
// generation) are inherited from the committed container.
const (
	labelSnapshotMark      = "io.agentbox.snapshot"
	labelSnapshotOperation = "io.agentbox.operation"
)

// snapshotScan is the result of classifying a workspace's snapshots.
// Undetermined snapshots are kept because some state file that could
// reference them cannot be read; Reason names the first such file.
type snapshotScan struct {
	Orphans      []string
	Undetermined int
	Reason       string
}

// workspaceSnapshots lists images marked by Agentbox's commit path for
// one workspace, with their labels verified. Snapshots are untagged, so
// --all is required: Docker 29 hides untagged images by default, and the
// classic store hides a snapshot that a later commit was layered on.
func workspaceSnapshots(id string, filters ...string) ([]string, []map[string]string, error) {
	args := []string{"image", "ls", "--all", "-q", "--no-trunc", "--filter", "label=" + labelSnapshotMark + "=true", "--filter", "label=" + LabelWorkspaceID + "=" + id}
	for _, f := range filters {
		args = append(args, "--filter", f)
	}
	out, err := runDocker(args...)
	if err != nil {
		return nil, nil, err
	}
	var ids []string
	var all []map[string]string
	seen := map[string]bool{}
	for _, snap := range strings.Fields(string(out)) {
		if seen[snap] {
			continue
		}
		seen[snap] = true
		labels, err := ImageLabels(snap)
		if err != nil {
			return nil, nil, err
		}
		if labels[labelSnapshotMark] != "true" || labels[LabelWorkspaceID] != id || labels[LabelManaged] != "true" {
			continue
		}
		ids = append(ids, snap)
		all = append(all, labels)
	}
	return ids, all, nil
}

// orphanSnapshots discovers only images marked by Agentbox's commit path.
// A live container, generation or operation anywhere can protect an image.
func orphanSnapshots(id string) (snapshotScan, error) {
	var scan snapshotScan
	ids, labels, err := workspaceSnapshots(id)
	if err != nil {
		return scan, err
	}
	for i, snap := range ids {
		protected, unknown, err := snapshotProtected(id, 0, snap, labels[i][labelSnapshotOperation])
		if err != nil {
			return scan, err
		}
		if unknown != "" {
			scan.Undetermined++
			if scan.Reason == "" {
				scan.Reason = unknown
			}
			continue
		}
		if !protected {
			scan.Orphans = append(scan.Orphans, snap)
		}
	}
	return scan, nil
}

// undeterminedNote explains snapshots kept because references are unknown.
func (s snapshotScan) undeterminedNote() string {
	if s.Undetermined == 0 {
		return ""
	}
	return fmt.Sprintf("%d snapshots cannot be classified and are kept: %s", s.Undetermined, s.Reason)
}

func pruneOrphanSnapshots(id string, w io.Writer) error {
	scan, err := orphanSnapshots(id)
	if err != nil {
		return err
	}
	for _, snap := range scan.Orphans {
		if err := RemoveImage(snap); err != nil {
			if dependentImageError(err) {
				fmt.Fprintf(w, "agentbox: snapshot %s is a parent of a newer snapshot; kept\n", ShortImageID(snap))
				continue
			}
			return fmt.Errorf("remove snapshot %s: %w", ShortImageID(snap), err)
		}
		fmt.Fprintf(w, "agentbox: removed unreferenced snapshot %s\n", ShortImageID(snap))
	}
	if note := scan.undeterminedNote(); note != "" {
		fmt.Fprintf(w, "agentbox: %s\n", note)
	}
	return nil
}

// newSnapshotToken returns a random operation token for Commit.
func newSnapshotToken() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

// commitSnapshot returns the snapshot of source for the in-flight
// operation. The token is saved before docker commit and attached as a
// label, so a resume after a crash mid-commit adopts the image the daemon
// finished instead of committing a second one. Only the token is trusted:
// the generation label also matches older snapshots of the same source.
func commitSnapshot(id string, st *envstate.File, source string, progress io.Writer) (string, error) {
	op := st.Operation
	if op.SnapshotToken != "" {
		ids, labels, err := workspaceSnapshots(id, "label="+labelSnapshotOperation+"="+op.SnapshotToken)
		if err != nil {
			return "", err
		}
		for i, snap := range ids {
			if labels[i][labelSnapshotOperation] == op.SnapshotToken {
				fmt.Fprintf(progress, "agentbox: adopting snapshot %s from the interrupted commit\n", ShortImageID(snap))
				return snap, nil
			}
		}
	} else {
		token, err := newSnapshotToken()
		if err != nil {
			return "", err
		}
		op.SnapshotToken = token
		if err := envstate.Save(id, st); err != nil {
			return "", err
		}
	}
	fmt.Fprintln(progress, "agentbox: saving writable-layer snapshot (this may take several minutes)")
	started := time.Now()
	snap, err := Commit(source, op.SnapshotToken)
	fmt.Fprintf(progress, "agentbox: snapshot phase took %s\n", time.Since(started).Round(time.Second))
	return snap, err
}
func imageSize(id string) int64 {
	out, err := runDocker("image", "inspect", "--format", "{{.Size}}", id)
	if err != nil {
		return 0
	}
	n, _ := strconv.ParseInt(strings.TrimSpace(string(out)), 10, 64)
	return n
}
