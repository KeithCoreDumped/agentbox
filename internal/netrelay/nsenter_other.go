//go:build !linux

package netrelay

import (
	"context"
	"errors"
	"time"
)

func nsenterUsable() bool { return false }

func (l *Launcher) startNsenter(ctx context.Context, st State, idle time.Duration) (*Session, State, error) {
	return nil, st, &nsenterError{errors.New("not supported on this platform")}
}
