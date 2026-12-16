//go:build !linux

package sshd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
)

// Serve requires Linux (it runs inside the container).
func Serve(context.Context, io.ReadWriteCloser, Options) error {
	return errors.New("sshd: requires Linux")
}

// SessionMain requires Linux.
func SessionMain([]string) int {
	fmt.Fprintln(os.Stderr, "agentbox-exec: sshd session requires Linux")
	return 90
}
