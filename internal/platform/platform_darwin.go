//go:build darwin

package platform

// dockerShareableDirs: macOS `manage` rejects workspace paths outside
// these prefixes (docs/design/workspace.md §2).
var dockerShareableDirs = []string{"/Users", "/Volumes", "/private", "/tmp"}
