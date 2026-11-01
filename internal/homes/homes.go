// Package homes implements the shared Docker volume that stores one
// isolated container HOME per workspace ID.
//
// See docs/plans/260927-workspace-cli-home.md and design 02 §7.
package homes

import (
	"encoding/json"
	"fmt"
	"path"
	"regexp"
	"strings"

	"github.com/KeithCoreDumped/agentbox/internal/mountspec"
	"github.com/KeithCoreDumped/agentbox/internal/workspace"
)

const (
	// VolumeName is the single Agentbox-managed named volume. The v1
	// suffix is the volume layout version and evolves independently of
	// the container schema.
	VolumeName = "agentbox-homes-v1"

	// LayoutVersion is stored on the volume, on each identity.json, and
	// on workspace containers as agentbox.home-layout.
	LayoutVersion = "shared-volume-subpath-v1"

	// GuestRoot is where helper containers mount the volume root.
	// Ordinary workspace containers never see this path.
	GuestRoot = "/agentbox-homes"

	// IdentitySchema is identity.json's schemaVersion.
	IdentitySchema = 1

	// LabelManaged / LabelLayout / LabelCreatedBy are applied to the
	// named volume. An existing volume with a different set is refused.
	LabelManaged   = "agentbox.managed"
	LabelLayout    = "agentbox.home-layout"
	LabelCreatedBy = "agentbox.created-by"

	// Container labels for the workspace HOME mount.
	LabelHomeLayout = "agentbox.home-layout"
	LabelHomeVolume = "agentbox.home-volume"
	LabelHomeID     = "agentbox.home-id"
)

// LegacyVolumeName is the pre-isolation per-profile volume that old
// containers still mount as HOME.
func LegacyVolumeName(profile string) string {
	if profile == "" {
		profile = workspace.DefaultProfile
	}
	return "agentbox-home-" + profile
}

var idRe = regexp.MustCompile(`^[0-9a-f]{64}$`)

// ShortID is the 12-char display form of a workspace ID.
func ShortID(id string) string {
	if len(id) > 12 {
		return id[:12]
	}
	return id
}

// ValidID reports whether s is a full workspace identity hash.
func ValidID(s string) bool { return idRe.MatchString(s) }

// Identity is homes/<id>/identity.json. It never carries credentials or
// conversation content.
type Identity struct {
	SchemaVersion int    `json:"schemaVersion"`
	Layout        string `json:"layout"`
	Workspace     string `json:"workspace"`
	Profile       string `json:"profile"`
	WorkspaceID   string `json:"workspaceId"`
}

// NewIdentity builds the identity record for (root, profile).
func NewIdentity(root, profile, id string) Identity {
	if profile == "" {
		profile = workspace.DefaultProfile
	}
	return Identity{
		SchemaVersion: IdentitySchema,
		Layout:        LayoutVersion,
		Workspace:     root,
		Profile:       profile,
		WorkspaceID:   id,
	}
}

// Check reports whether got matches the expected identity exactly.
func (got Identity) Check(want Identity) error {
	switch {
	case got.SchemaVersion != want.SchemaVersion:
		return fmt.Errorf("identity schema %d does not match %d", got.SchemaVersion, want.SchemaVersion)
	case got.Layout != want.Layout:
		return fmt.Errorf("identity layout %q does not match %q", got.Layout, want.Layout)
	case got.Workspace != want.Workspace:
		return fmt.Errorf("identity workspace does not match")
	case got.Profile != want.Profile:
		return fmt.Errorf("identity profile %q does not match %q", got.Profile, want.Profile)
	case got.WorkspaceID != want.WorkspaceID:
		return fmt.Errorf("identity workspace id does not match")
	}
	return nil
}

// ParseIdentity decodes identity.json. Unknown fields are ignored so a
// newer writer remains readable; required fields are still checked.
func ParseIdentity(data []byte) (Identity, error) {
	var id Identity
	if err := json.Unmarshal(data, &id); err != nil {
		return Identity{}, fmt.Errorf("identity.json: %w", err)
	}
	if id.SchemaVersion != IdentitySchema {
		return Identity{}, fmt.Errorf("identity.json schemaVersion %d, want %d", id.SchemaVersion, IdentitySchema)
	}
	if id.Layout != LayoutVersion {
		return Identity{}, fmt.Errorf("identity.json layout %q, want %q", id.Layout, LayoutVersion)
	}
	if !ValidID(id.WorkspaceID) {
		return Identity{}, fmt.Errorf("identity.json workspaceId is not a workspace id")
	}
	if id.Workspace == "" || id.Profile == "" {
		return Identity{}, fmt.Errorf("identity.json missing workspace or profile")
	}
	return id, nil
}

// MarshalIdentity serializes identity.json.
func MarshalIdentity(id Identity) ([]byte, error) {
	return json.MarshalIndent(id, "", "  ")
}

// EntryRel is homes/<id> relative to the volume root, using slash
// separators as they appear inside the Linux volume.
func EntryRel(id string) string {
	return path.Join("homes", id)
}

// HomeRel is the volume-subpath mounted as the workspace HOME.
func HomeRel(id string) string {
	return path.Join("homes", id, "home")
}

const identityName = "identity.json"

// IdentityRel is homes/<id>/identity.json.
func IdentityRel(id string) string {
	return path.Join("homes", id, identityName)
}

// CreateMountSpec is the docker --mount value for a workspace container.
// volume-subpath requires HomeRel(id) to already exist.
func CreateMountSpec(dst, id string) string {
	return "type=volume,src=" + VolumeName + "," + mountspec.Field("dst", dst) +
		",volume-subpath=" + HomeRel(id) + ",volume-nocopy"
}

// VolumeLabels are applied at docker volume create.
func VolumeLabels() map[string]string {
	return map[string]string{
		LabelManaged:   "true",
		LabelLayout:    LayoutVersion,
		LabelCreatedBy: "agentbox",
	}
}

// CheckVolumeLabels refuses to take over a same-named volume that is
// missing Agentbox labels or carries a different layout.
func CheckVolumeLabels(labels map[string]string) error {
	if labels == nil {
		labels = map[string]string{}
	}
	want := VolumeLabels()
	for k, v := range want {
		if labels[k] != v {
			return fmt.Errorf("docker volume %s exists but is not an Agentbox home volume (label %s); refusing to take over unlabeled or foreign data", VolumeName, k)
		}
	}
	return nil
}

// CLIStateNames are HOME-relative paths that must not be covered by a
// workspace bind mount or grant (the volume subpath is the source of
// CLI state).
var CLIStateNames = []string{".claude", ".claude.json", ".codex", ".grok"}

// ToolUpdateDirs are HOME-relative CLI self-update targets covered by
// read-only empty mounts.
var ToolUpdateDirs = []string{".local/share/claude", ".codex/packages", ".grok/downloads"}

// CoversCLIState reports whether p would hide this workspace's CLI HOME
// state or a tool update mount if bind-mounted at the same path inside
// the container. Ancestors and descendants of a reserved path both count.
func CoversCLIState(p, home string) bool {
	if home == "" || p == "" {
		return false
	}
	for _, names := range [][]string{CLIStateNames, ToolUpdateDirs} {
		for _, name := range names {
			target := home + "/" + name
			if workspace.Covers(p, target) || workspace.Covers(target, p) {
				return true
			}
		}
	}
	return false
}

// NoteLegacy / NoteError / NoteOrphan are list/doctor markers.
const (
	NoteLegacy = "legacy-shared-home"
	NoteError  = "home-error"
	NoteOrphan = "home-orphan"
)

// ContainerNotes inspects workspace-container labels. A missing layout
// label is the pre-isolation shared profile volume.
func ContainerNotes(layout, volume, homeID, workspaceID string) []string {
	switch {
	case layout == "":
		return []string{NoteLegacy}
	case layout != LayoutVersion, volume != VolumeName, homeID != workspaceID, !ValidID(homeID):
		return []string{NoteError}
	}
	return nil
}

// PruneWarning is printed by the unmanage confirmation and doctor:
// docker volume prune --all can delete the named volume after the last
// container reference disappears, taking every workspace HOME with it.
const PruneWarning = "docker volume prune --all can delete " + VolumeName + " after the last container is removed, including every workspace's CLI history; back up with `agentbox export` or `agentbox export --all` before pruning"

// MinDockerVersion is the first Engine release with volume-subpath
// (Docker Engine 26.1).
const MinDockerMajor, MinDockerMinor = 26, 1

// DockerSupportsSubpath parses a docker server version string.
func DockerSupportsSubpath(version string) bool {
	major, minor, ok := parseDockerVersion(version)
	if !ok {
		return false
	}
	return major > MinDockerMajor || (major == MinDockerMajor && minor >= MinDockerMinor)
}

func parseDockerVersion(v string) (major, minor int, ok bool) {
	v = strings.TrimSpace(v)
	if v == "" {
		return 0, 0, false
	}
	if i := strings.IndexAny(v, "-+"); i >= 0 {
		v = v[:i]
	}
	parts := strings.Split(v, ".")
	if len(parts) < 2 {
		return 0, 0, false
	}
	if _, err := fmt.Sscanf(parts[0], "%d", &major); err != nil {
		return 0, 0, false
	}
	if _, err := fmt.Sscanf(parts[1], "%d", &minor); err != nil {
		return 0, 0, false
	}
	return major, minor, true
}
