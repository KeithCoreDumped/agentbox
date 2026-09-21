//go:build darwin

package platform

// dockerShareableDirs: macOS `manage` rejects workspace paths outside
// these prefixes (design 02 §2).
var dockerShareableDirs = []string{"/Users", "/Volumes", "/private", "/tmp"}

// ContainerUser is empty on macOS: OrbStack maps file ownership, so the
// image's default user is correct and forcing a uid would break
// /home/agent writability (design 02 §6).
func ContainerUser() string { return "" }
