package container

import (
	"fmt"
	"io"
	"strconv"
	"strings"
)

// orphanSnapshots discovers only images marked by Agentbox's commit path.
// A live container, generation or operation anywhere can protect an image.
func orphanSnapshots(id string) ([]string, error) {
	out, err := runDocker("image", "ls", "-q", "--no-trunc", "--filter", "label=io.agentbox.snapshot=true", "--filter", "label="+LabelWorkspaceID+"="+id)
	if err != nil {
		return nil, err
	}
	var ids []string
	seen := map[string]bool{}
	for _, snap := range strings.Fields(string(out)) {
		if seen[snap] {
			continue
		}
		seen[snap] = true
		labels, err := ImageLabels(snap)
		if err != nil {
			return nil, err
		}
		if labels["io.agentbox.snapshot"] != "true" || labels[LabelWorkspaceID] != id || labels[LabelManaged] != "true" {
			continue
		}
		protected, err := snapshotProtected(id, 0, snap)
		if err != nil {
			return nil, err
		}
		if !protected {
			ids = append(ids, snap)
		}
	}
	return ids, nil
}
func pruneOrphanSnapshots(id string, w io.Writer) error {
	ids, err := orphanSnapshots(id)
	if err != nil {
		return err
	}
	for _, snap := range ids {
		if err := RemoveImage(snap); err != nil {
			if dependentImageError(err) {
				fmt.Fprintf(w, "agentbox: snapshot %s is a parent of a newer snapshot; kept\n", snap)
				continue
			}
			return fmt.Errorf("prune snapshot %s: %w; retry `agentbox prune`", snap, err)
		}
		fmt.Fprintf(w, "agentbox: pruned unreferenced snapshot %s\n", snap)
	}
	return nil
}
func imageSize(id string) int64 {
	out, err := runDocker("image", "inspect", "--format", "{{.Size}}", id)
	if err != nil {
		return 0
	}
	n, _ := strconv.ParseInt(strings.TrimSpace(string(out)), 10, 64)
	return n
}
