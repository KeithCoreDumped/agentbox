package container

import (
	"context"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/KeithCoreDumped/agentbox/internal/envstate"
	"github.com/KeithCoreDumped/agentbox/internal/envver"
	"github.com/KeithCoreDumped/agentbox/internal/paths"
	"github.com/KeithCoreDumped/agentbox/internal/replay"
)

// Cross-epoch replay (plan 261102-cross-epoch-replay): the upgrade
// collects the old container's system changes, confirms them, creates the
// new container, replays them into it and removes the old container only
// when the replay reports no failures.

// replayDocker runs the replay through the docker CLI. Tests replace it
// or the two entry points below.
var replayDocker = func() replay.Docker { return replay.CLI{Bin: dockerBin} }

var (
	replayPrepare = replay.Prepare
	replayRun     = replay.Run
)

func replayDir(id string) string { return replay.Dir(paths.StateDir(), id[:12]) }

// prepareReplay returns the replay plan for the old container: the plan of
// an interrupted replay of the same container, or a fresh collection. The
// old container is started for the collection and returned to its state.
func prepareReplay(c Info, st *envstate.File, progress io.Writer) (*replay.Plan, error) {
	id := c.WorkspaceID()
	if j, err := replay.LoadJournal(replayDir(id)); err == nil && j != nil && c.SameID(j.Source) {
		return j.Plan, nil
	}
	wasRunning := c.Running()
	if !wasRunning {
		if err := Start(c.ID); err != nil {
			return nil, err
		}
		defer restoreRunning(c.ID, false)
	}
	in := replay.PlanInput{Docker: replayDocker(), Source: c.ID, Progress: progress}
	if st != nil {
		in.BaseImage, in.BaseImageID = st.BaseImage, st.BaseImageDigest
	}
	return replayPrepare(context.Background(), in)
}

func crossEpochReplayPrompt(c Info, p *replay.Plan, current, target envver.Version) Prompt {
	return Prompt{
		Kind:      "cross-epoch",
		Workspace: c.WorkspaceID(),
		Summary:   strings.TrimRight(replay.ConfirmText(p, c.Name, current.String(), target.String()), "\n"),
		Question:  "Continue?",
	}
}

// replayIntoCandidate replays the confirmed plan into the new container.
// It returns an error, keeping the old container, the new container and
// the journal, when any item failed; rerunning `agentbox upgrade` resumes.
func replayIntoCandidate(id string, old *Info, candidate Info, progress io.Writer) error {
	if old == nil {
		return fmt.Errorf("old container was removed before its system changes were replayed; run `agentbox reset`")
	}
	if !old.Running() {
		if err := Start(old.ID); err != nil {
			return err
		}
	}
	dir := replayDir(id)
	in := replay.RunInput{Docker: replayDocker(), Source: old.ID, Target: candidate.ID, Dir: dir, Progress: progress}
	if j, err := replay.LoadJournal(dir); err != nil {
		return err
	} else if j == nil || !old.SameID(j.Source) {
		// No confirmed plan recorded (an operation begun by an earlier
		// version): collect now; the user confirmed the new environment.
		p, err := replayPrepare(context.Background(), replay.PlanInput{Docker: replayDocker(), Source: old.ID, Progress: progress})
		if err != nil {
			return err
		}
		in.Plan = p
	}
	rep, err := replayRun(context.Background(), in)
	if rep != nil {
		fmt.Fprint(progress, rep.String())
	}
	if err != nil {
		return fmt.Errorf("replaying system changes: %w; the old container is kept, rerun `agentbox upgrade`", err)
	}
	if !rep.OK() {
		return fmt.Errorf("%d system changes failed to replay; the old container is kept, fix them and rerun `agentbox upgrade`", len(rep.Failed))
	}
	return nil
}

func saveReplayPlan(id, source string, p *replay.Plan) error {
	if p == nil {
		return nil
	}
	return replay.SavePlan(replayDir(id), source, p, time.Now())
}
