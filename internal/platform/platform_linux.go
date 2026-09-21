//go:build linux

package platform

// Any Linux path is bind-mountable.
var dockerShareableDirs []string
