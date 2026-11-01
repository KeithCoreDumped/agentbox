//go:build !agentbox_e2e_volume

package homes

// VolumeName is the single Agentbox-managed named volume. The v1 suffix is
// the volume layout version and evolves independently of the container
// schema. Docker end-to-end tests build with the agentbox_e2e_volume tag to
// use an isolated volume instead (volume_name_e2e.go).
const VolumeName = "agentbox-homes-v1"
