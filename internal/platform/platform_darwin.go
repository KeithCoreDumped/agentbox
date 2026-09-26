//go:build darwin

package platform

// dockerShareableDirs: macOS `manage` rejects workspace paths outside
// these prefixes (design 02 §2).
var dockerShareableDirs = []string{"/Users", "/Volumes", "/private", "/tmp"}
