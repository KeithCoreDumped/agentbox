//go:build linux

package platform

import (
	"os"
	"strconv"
)

// Any Linux path is bind-mountable.
var dockerShareableDirs []string

// ContainerUser returns "uid:gid" for docker create --user: on Linux
// Docker Engine the container process must run as the host user or files
// created in the bind-mounted workspace come out root-owned
// (design 02 §6).
func ContainerUser() string {
	return strconv.Itoa(os.Getuid()) + ":" + strconv.Itoa(os.Getgid())
}
