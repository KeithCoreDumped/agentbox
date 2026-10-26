//go:build !linux

package uvcache

func Ensure() State { return State{Reason: "uv shared cache requires Linux rootless Docker"} }
func Status() State { return Ensure() }
