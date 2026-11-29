package container

import (
	"fmt"
	"io"

	"github.com/KeithCoreDumped/agentbox/internal/auxfiles"
	"github.com/KeithCoreDumped/agentbox/internal/envstate"
)

// staleReplaceJournal returns the replacement of command that an earlier
// CLI recorded before creating the new container, or nil. Its source
// container is untouched and its intermediate images still hold /tmp, and
// its pinned target image may carry an older helper protocol. The command
// discards it and plans afresh from the configured image (plan
// 261129-upgrade-without-export §4).
func staleReplaceJournal(st *envstate.File, command string) *envstate.Operation {
	op := opOf(st)
	if op == nil || legacyJournal(op) || op.Command != command || !needsTmpMigration(op) {
		return nil
	}
	return op
}

// discardStaleJournal removes the intermediate images of the stale
// journal planned and clears the operation. The caller holds the
// maintenance lock.
func discardStaleJournal(id string, planned *envstate.Operation, progress io.Writer) (*envstate.File, error) {
	st, err := envstate.Load(id)
	if err != nil {
		return nil, err
	}
	op := opOf(st)
	if op == nil || op.Kind != planned.Kind || op.Command != planned.Command || op.SourceID != planned.SourceID ||
		op.SnapshotToken != planned.SnapshotToken || !needsTmpMigration(op) {
		return nil, fmt.Errorf("the unfinished %s changed after planning; rerun agentbox %s", planned.Command, planned.Command)
	}
	fmt.Fprintf(progress, "agentbox: discarding the unfinished %s started by an earlier Agentbox CLI\n", op.Command)
	if err := removeJournalImages(id, op); err != nil {
		return nil, fmt.Errorf("removing images of the unfinished %s: %w", op.Command, err)
	}
	st.Operation = nil
	if err := envstate.Save(id, st); err != nil {
		return nil, err
	}
	return st, nil
}

// removeJournalImages removes the commit and flattened images of a
// pre-creation replacement, never the source container's own image.
func removeJournalImages(id string, op *envstate.Operation) error {
	keep := map[string]bool{"": true, op.SourceSnapshotImageID: true}
	if source, err := inspectByNameOrID(op.SourceID); err != nil {
		return err
	} else if source != nil {
		keep[source.ImageID] = true
	}
	images := []string{op.CommitImageID, op.SnapshotImageID}
	if op.SnapshotToken != "" {
		ids, _, err := workspaceSnapshots(id, "label="+labelSnapshotOperation+"="+op.SnapshotToken)
		if err != nil {
			return err
		}
		images = append(images, ids...)
		snap, err := adoptFlattened(id, op.SnapshotToken)
		if err != nil {
			return err
		}
		images = append(images, snap)
	}
	for _, image := range images {
		if keep[image] {
			continue
		}
		if err := RemoveImage(image); err != nil && !noSuchImage(err) {
			return err
		}
	}
	return nil
}

// journalImageError explains an unfinished operation whose pinned image
// carries an older helper than this CLI drives.
func journalImageError(op *envstate.Operation, err error) error {
	if p, perr := ImageAuxProtocol(op.TargetImage); perr == nil && p < auxfiles.ProtocolVersion {
		return fmt.Errorf("the unfinished %s was started by an earlier Agentbox CLI with image %s (helper protocol %d; this CLI needs %d); finish it with that CLI version, then rerun agentbox %s", op.Command, shortImageID(op.TargetImage), p, auxfiles.ProtocolVersion, op.Command)
	}
	return err
}
