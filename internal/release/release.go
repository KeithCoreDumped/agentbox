// Package release loads the GHCR environment manifest that binds epoch,
// revision, image digests, component versions, and the migration chain
// (plan 260927-retain-states).
package release

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"strings"

	"github.com/KeithCoreDumped/agentbox/internal/atomicfile"
	"github.com/KeithCoreDumped/agentbox/internal/envver"
	"github.com/KeithCoreDumped/agentbox/internal/paths"
)

// SchemaVersion is the only supported manifest schema.
const SchemaVersion = 1

const (
	LabelEpoch    = "io.agentbox.compat-epoch"
	LabelRevision = "io.agentbox.revision"
	LabelClaude   = "io.agentbox.claude-code.version"
	LabelCodex    = "io.agentbox.codex.version"
	LabelGrok     = "io.agentbox.grok.version"
	LabelStatus   = "io.agentbox.ccstatusline.version"
)

// Manifest is the immutable GHCR environment document.
type Manifest struct {
	SchemaVersion int                  `json:"schemaVersion"`
	CompatEpoch   int                  `json:"compatEpoch"`
	Revision      int                  `json:"revision"`
	Images        map[string]ImageArch `json:"images"`
	Components    map[string]Component `json:"components"`
	Migrations    []Migration          `json:"migrations"`
	Checksums     map[string]string    `json:"checksums"`
}

// ImageArch is one platform's published image digest.
type ImageArch struct {
	Digest string `json:"digest"`
}

// Component is a version-pinned in-image tool.
type Component struct {
	Version string `json:"version"`
	Path    string `json:"path,omitempty"`
}

// Migration is one revision-to-revision step.
type Migration struct {
	From  int    `json:"from"`
	To    int    `json:"to"`
	ID    string `json:"id"`
	Steps []Step `json:"steps"`
}

// Step is one check/apply/verify unit inside a migration.
type Step struct {
	ID        string   `json:"id"`
	Kind      string   `json:"kind"` // component, helper, command
	Component string   `json:"component,omitempty"`
	Check     []string `json:"check,omitempty"`
	Apply     []string `json:"apply,omitempty"`
	Verify    []string `json:"verify,omitempty"`
	HelperSrc string   `json:"helperSrc,omitempty"`
	HelperDst string   `json:"helperDst,omitempty"`
}

// Version is the published environment version.
func (m *Manifest) Version() envver.Version {
	if m == nil {
		return envver.Version{}
	}
	return envver.Version{Epoch: m.CompatEpoch, Revision: m.Revision}
}

// Parse decodes and validates a manifest document.
func Parse(data []byte) (*Manifest, error) {
	var m Manifest
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, fmt.Errorf("environment manifest: %w", err)
	}
	if m.SchemaVersion != SchemaVersion {
		return nil, fmt.Errorf("environment manifest schemaVersion %d is not supported", m.SchemaVersion)
	}
	if m.CompatEpoch <= 0 || m.Revision <= 0 {
		return nil, fmt.Errorf("environment manifest is missing epoch/revision")
	}
	if m.Images == nil {
		m.Images = map[string]ImageArch{}
	}
	if m.Components == nil {
		m.Components = map[string]Component{}
	}
	if m.Checksums == nil {
		m.Checksums = map[string]string{}
	}
	return &m, nil
}

// EnvImageRef maps a managed base-image tag to the companion env
// manifest image (agentbox-base → agentbox-env, same tag).
func EnvImageRef(imageTag string) string {
	name, tag, ok := strings.Cut(imageTag, ":")
	if !ok {
		name, tag = imageTag, "latest"
	}
	name = strings.Replace(name, "agentbox-base", "agentbox-env", 1)
	if !strings.Contains(name, "agentbox-env") {
		name = name + "-env"
	}
	return name + ":" + tag
}

// LoadCached returns the last pulled manifest, or nil if none.
func LoadCached() (*Manifest, error) {
	data, err := os.ReadFile(paths.ReleaseManifest())
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return Parse(data)
}

// SaveCached writes m as the local release pointer. Callers must only
// do this after the GHCR artefacts exist.
func SaveCached(m *Manifest) error {
	if m == nil {
		return fmt.Errorf("release: nil manifest")
	}
	data, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	return atomicfile.Write(paths.ReleaseManifest(), data, 0o600)
}

// VersionFromLabels reads epoch/revision from image OCI labels. An
// empty revision is unversioned.
func VersionFromLabels(labels map[string]string) envver.Version {
	if labels == nil {
		return envver.Version{}
	}
	var v envver.Version
	fmt.Sscanf(labels[LabelEpoch], "%d", &v.Epoch)
	fmt.Sscanf(labels[LabelRevision], "%d", &v.Revision)
	return v
}

// ComponentsFromLabels reconstructs component versions from image labels.
func ComponentsFromLabels(labels map[string]string) map[string]Component {
	out := map[string]Component{}
	if labels == nil {
		return out
	}
	if v := labels[LabelClaude]; v != "" {
		out["claude"] = Component{Version: v, Path: "/usr/local/bin/claude"}
	}
	if v := labels[LabelCodex]; v != "" {
		out["codex"] = Component{Version: v, Path: "/usr/local/bin/codex"}
	}
	if v := labels[LabelGrok]; v != "" {
		out["grok"] = Component{Version: v, Path: "/usr/local/bin/grok"}
	}
	if v := labels[LabelStatus]; v != "" {
		out["ccstatusline"] = Component{Version: v, Path: "/usr/local/bin/ccstatusline"}
	}
	return out
}

// WriteJSON writes m to w. Used by tests and the env-image build.
func WriteJSON(w io.Writer, m *Manifest) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(m)
}

// Digest is a stable sha256 of the manifest document. Checksums are
// included so a stored upgrade target can be compared byte-for-byte
// with the original published artefact.
func Digest(m *Manifest) (string, error) {
	if m == nil {
		return "", fmt.Errorf("release: nil manifest")
	}
	norm := *m
	if norm.Images == nil {
		norm.Images = map[string]ImageArch{}
	}
	if norm.Components == nil {
		norm.Components = map[string]Component{}
	}
	if norm.Checksums == nil {
		norm.Checksums = map[string]string{}
	}
	if norm.Migrations == nil {
		norm.Migrations = []Migration{}
	}
	data, err := json.Marshal(&norm)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	return "sha256:" + hex.EncodeToString(sum[:]), nil
}

// ChecksumBytes is sha256:<hex> of data.
func ChecksumBytes(data []byte) string {
	sum := sha256.Sum256(data)
	return "sha256:" + hex.EncodeToString(sum[:])
}
