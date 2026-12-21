package container

import (
	"context"
	"slices"
	"testing"

	"github.com/KeithCoreDumped/agentbox/internal/netrelay"
	"github.com/KeithCoreDumped/agentbox/internal/sshbridge"
)

func TestSweepRelayHelpers(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	live := "0123456789abcdef0123456789abcdef"
	dead := "fedcba9876543210fedcba9876543210"
	helpers := []netrelay.Helper{
		{ID: "h-live", Owner: sshbridge.RelayOwner(live)},
		{ID: "h-dead", Owner: sshbridge.RelayOwner(dead)},
		{ID: "h-pid", Owner: "12345"},              // a launcher default, not ours
		{ID: "h-other", Owner: dead + ".00000000"}, // another state directory
	}
	oldL, oldS, oldR := sweepListHelpers, sweepLiveSessions, sweepRemove
	t.Cleanup(func() { sweepListHelpers, sweepLiveSessions, sweepRemove = oldL, oldS, oldR })
	sweepListHelpers = func(context.Context) ([]netrelay.Helper, error) { return helpers, nil }
	sweepLiveSessions = func() ([]sshbridge.RemoteInbound, error) { return []sshbridge.RemoteInbound{{ID: live}}, nil }
	var removed []string
	sweepRemove = func(_ context.Context, ids ...string) error { removed = append(removed, ids...); return nil }

	orphans, err := SweepRelayHelpers(context.Background(), true)
	if err != nil || len(orphans) != 1 || orphans[0].ID != "h-dead" || len(removed) != 0 {
		t.Fatalf("dry run: %v %v removed %v", orphans, err, removed)
	}
	if _, err := SweepRelayHelpers(context.Background(), false); err != nil || !slices.Equal(removed, []string{"h-dead"}) {
		t.Fatalf("sweep: %v removed %v", err, removed)
	}
}
