package container

import (
	"context"

	"github.com/KeithCoreDumped/agentbox/internal/netrelay"
	"github.com/KeithCoreDumped/agentbox/internal/sshbridge"
)

// Hooks for SweepRelayHelpers.
var (
	sweepListHelpers  = netrelay.ListHelpers
	sweepLiveSessions = sshbridge.RemoteInboundSessions
	sweepRemove       = netrelay.RemoveHelpers
)

// SweepRelayHelpers removes netns relay helper containers
// (docs/plans/261221-remote.md §3.3) whose owning ssh-proxy session is no
// longer live. Only helpers owned by this state directory are considered
// (sshbridge.RelayOwner); helpers of other users or state directories on
// the same daemon are left alone. Helpers are listed before sessions, so
// a helper started by a live session is never taken for an orphan. With
// dryRun it only reports. It returns the orphans found.
func SweepRelayHelpers(ctx context.Context, dryRun bool) ([]netrelay.Helper, error) {
	helpers, err := sweepListHelpers(ctx)
	if err != nil || len(helpers) == 0 {
		return nil, err
	}
	sessions, err := sweepLiveSessions()
	if err != nil {
		return nil, err
	}
	live := map[string]bool{}
	for _, s := range sessions {
		live[s.ID] = true
	}
	var orphans []netrelay.Helper
	var ids []string
	for _, h := range helpers {
		id, ours := sshbridge.ParseRelayOwner(h.Owner)
		if !ours || live[id] {
			continue
		}
		orphans = append(orphans, h)
		ids = append(ids, h.ID)
	}
	if dryRun || len(ids) == 0 {
		return orphans, nil
	}
	return orphans, sweepRemove(ctx, ids...)
}
