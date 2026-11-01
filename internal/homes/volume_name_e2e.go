//go:build agentbox_e2e_volume

package homes

// VolumeName is an isolated volume for Docker end-to-end tests, so they never
// touch the user's agentbox-homes-v1.
const VolumeName = "agentbox-e2e-homes-v1"
