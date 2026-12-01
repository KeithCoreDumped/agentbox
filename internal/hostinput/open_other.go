//go:build !darwin && !linux

package hostinput

import "os"

func openRegular(_ *os.Root, _ string) (*os.File, error) {
	return nil, os.ErrInvalid
}

func setBlocking(_ *os.File) error { return os.ErrInvalid }
