// Package platform holds the few genuinely platform-dependent pieces.
// Files split as platform_darwin.go / platform_linux.go /
// platform_windows.go per docs/design/00-overview.md §2. No abstract
// interfaces for single-implementation features.
package platform

import "errors"

var errUnsupported = errors.New("unsupported on this platform")

// DockerShareableDirs lists host path prefixes Docker can bind-mount.
// Only meaningful on macOS (design 02 §2); nil on Linux where any path
// is shareable.
func DockerShareableDirs() []string { return dockerShareableDirs }
