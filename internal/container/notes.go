package container

import (
	"github.com/KeithCoreDumped/agentbox/internal/grants"
	"github.com/KeithCoreDumped/agentbox/internal/homes"
)

// ImageStale compares configured image identity with creation labels.
func ImageStale(c Info, tag, digest string) bool {
	image, actual := c.Labels[LabelImage], c.Labels[LabelImageDigest]
	return (image != "" && image != tag) || (digest != "" && actual != "" && digest != actual)
}

// GrantNotes is shared by session notices and management diagnostics.
func GrantNotes(c Info) []string {
	g, err := grants.Load(c.Workspace(), c.Profile())
	if err != nil {
		return []string{"grant-error"}
	}
	if grants.Digest(g) != c.GrantsDigest() {
		return []string{"stale-grant"}
	}
	return nil
}

// HomeNotes reports HOME layout diagnostics for list/inspect/session.
func HomeNotes(c Info) []string {
	notes := homes.ContainerNotes(c.HomeLayout(), c.HomeVolume(), c.HomeID(), c.WorkspaceID())
	if len(notes) > 0 || c.HomeLayout() != homes.LayoutVersion {
		return notes
	}
	if err := homes.CheckWorkspaceMounts(c.HostMounts, mustHome(), c.WorkspaceID()); err != nil {
		return []string{homes.NoteError}
	}
	return nil
}
