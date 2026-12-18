//go:build !linux

package buildid

// started is the executable's identity at process start; without
// /proc/self/exe, a later stat would see a replacement file.
var started = OnDisk()

func running() string { return started }
