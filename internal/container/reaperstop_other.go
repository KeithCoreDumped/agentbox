//go:build !unix

package container

import "errors"

func signalLegacyReaper(Info, string) error {
	return errors.New("stopping an outdated reaper is not supported on this platform")
}
