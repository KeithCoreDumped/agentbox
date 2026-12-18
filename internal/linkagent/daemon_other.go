//go:build !linux

package linkagent

import "errors"

func Ensure(Registration) error { return errors.New("link agent requires Linux rootless") }
func Unregister(string) error   { return nil }
func RunDaemon() int            { return 1 }

// ReplaceOutdated has no daemon to replace off Linux.
func ReplaceOutdated() (bool, error) { return false, nil }

func UnregisterContainer(string) error { return nil }
func Inspect(Registration) ([]string, error) {
	return nil, errors.New("link agent requires Linux rootless")
}
