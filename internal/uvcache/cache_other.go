//go:build !linux

package uvcache

import "github.com/KeithCoreDumped/agentbox/internal/hostinput"

func Ensure(readers ...*hostinput.Reader) State {
	return State{Reason: "uv shared cache requires Linux rootless Docker"}
}
func Status(readers ...*hostinput.Reader) State { return Ensure(readers...) }

// Unmount is a no-op: the FUSE cache view exists only on Linux.
func Unmount() error { return nil }

// Mounted is always false: the FUSE cache view exists only on Linux.
func Mounted() bool { return false }
