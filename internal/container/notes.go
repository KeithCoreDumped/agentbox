package container

import "github.com/KeithCoreDumped/agentbox/internal/grants"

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
