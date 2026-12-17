package container

import (
	"github.com/KeithCoreDumped/agentbox/internal/envstate"
	"github.com/KeithCoreDumped/agentbox/internal/envver"
	"github.com/KeithCoreDumped/agentbox/internal/grants"
	"github.com/KeithCoreDumped/agentbox/internal/homes"
	"github.com/KeithCoreDumped/agentbox/internal/workspace"
)

// UnversionedTargetChanged reports whether an unversioned target image
// (targetID, the local image ID; "" when absent) differs from the base
// the workspace was created from. `agentbox upgrade` then creates a new
// system environment, the cross case of decideUpgrade. Without a
// recorded base ID, a versioned applied environment always differs from
// an unversioned target.
func UnversionedTargetChanged(applied, target envver.Version, st *envstate.File, targetID string) bool {
	if target.Versioned() || targetID == "" {
		return false
	}
	if st != nil && st.BaseImageDigest != "" {
		return targetID != st.BaseImageDigest
	}
	return applied.Versioned()
}

// ImageStale is kept for grant/image identity checks that are not
// versioned. Versioned environments use UpgradeNotes instead of digest
// mismatch.
func ImageStale(c Info, tag, digest string) bool {
	if c.Version().Versioned() {
		return false
	}
	image, actual := c.Labels[LabelImage], c.Labels[LabelImageDigest]
	return (image != "" && image != tag) || (digest != "" && actual != "" && digest != actual)
}

// UpgradeNotes describes how applied compares to latest.
func UpgradeNotes(applied, latest envver.Version) []string {
	if !applied.Versioned() {
		return []string{"unversioned"}
	}
	if !latest.Versioned() {
		return nil
	}
	if latest.Epoch > applied.Epoch {
		return []string{"new-epoch"}
	}
	if latest.Epoch == applied.Epoch && latest.Revision > applied.Revision {
		return []string{"upgrade"}
	}
	return nil
}

// AppliedVersion prefers envstate over container labels.
func AppliedVersion(workspaceID string, c Info) envver.Version {
	st, err := envstate.Load(workspaceID)
	if err == nil && st != nil && (st.CompatEpoch > 0 || st.Revision > 0) {
		return st.Version()
	}
	return c.Version()
}

// GrantNotes is shared by session notices and management diagnostics.
func GrantNotes(c Info) []string {
	g, err := grants.LoadWithConda(c.Workspace(), c.Profile(), recordedCondaPrefix(&c))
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

// HostnameNotes reports containers whose display hostname predates or
// differs from the derived one (docs/design/workspace.md §3). Cosmetic only: shown by
// list/inspect/doctor, not as a session notice. It compares with the
// effective hostname; a grant hostname override is covered by the grant
// digest (stale-grant) instead.
func HostnameNotes(c Info) []string {
	override, err := grants.LoadHostname(c.Workspace(), c.Profile())
	if err == nil && override != "" {
		return nil
	}
	if c.Hostname != workspace.Hostname(c.Workspace(), c.Profile()) {
		return []string{"stale-hostname"}
	}
	return nil
}
