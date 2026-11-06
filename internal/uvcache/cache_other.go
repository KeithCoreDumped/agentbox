//go:build !linux

package uvcache

func Ensure() State { return State{Reason: "uv shared cache requires Linux rootless Docker"} }
func Status() State { return Ensure() }

// Unmount is a no-op: the FUSE cache view exists only on Linux.
func Unmount() error { return nil }

// Mounted is always false: the FUSE cache view exists only on Linux.
func Mounted() bool { return false }
