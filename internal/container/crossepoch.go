package container

import (
	"context"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"time"

	"github.com/KeithCoreDumped/agentbox/internal/envstate"
	"github.com/KeithCoreDumped/agentbox/internal/envver"
	"github.com/KeithCoreDumped/agentbox/internal/paths"
	"github.com/KeithCoreDumped/agentbox/internal/prompt"
	"github.com/KeithCoreDumped/agentbox/internal/replay"
)

// Cross-epoch replay (docs/design/upgrade-and-migration.md §8): the upgrade
// collects the old container's system changes, confirms them, creates the
// new container, replays them into it and removes the old container when
// the replay reports no failures or the user accepts the failures in a
// terminal without --yes. Otherwise (answer N, no terminal, or --yes,
// which neither asks nor accepts) the upgrade is undone: the new container is removed and the old one stays
// active (restoreAfterReplay).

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

// replayIntoCandidate replays the confirmed plan into the new container
// and prints the report. An error (the replay could not run to its report,
// for example the CLI was interrupted or docker failed) keeps the old
// container, the new container and the journal; rerunning `agentbox
// upgrade` resumes. A report with failed items is returned without error:
// the caller asks whether to use the new container anyway or restores
// the old one (settleReplay).
func replayIntoCandidate(id string, old *Info, candidate Info, progress io.Writer) (*replay.Report, error) {
	if old == nil {
		return nil, fmt.Errorf("old container was removed before its system changes were replayed; run `agentbox reset`")
	}
	// Replayed changes belong to the user, not to provisioning.
	if err := dropWriteBaseline(candidate); err != nil {
		return nil, err
	}
	if !old.Running() {
		if err := Start(old.ID); err != nil {
			return nil, err
		}
	}
	dir := replayDir(id)
	in := replay.RunInput{Docker: replayDocker(), Source: old.ID, Target: candidate.ID, Dir: dir, Progress: progress}
	if j, err := replay.LoadJournal(dir); err != nil {
		return nil, err
	} else if j == nil || !old.SameID(j.Source) {
		// No confirmed plan recorded (an operation begun by an earlier
		// version): collect now; the user confirmed the new environment.
		p, err := replayPrepare(context.Background(), replay.PlanInput{Docker: replayDocker(), Source: old.ID, Progress: progress})
		if err != nil {
			return nil, err
		}
		in.Plan = p
	}
	rep, err := replayRun(context.Background(), in)
	if err != nil {
		if rep != nil {
			fmt.Fprint(progress, rep.String())
		}
		return nil, fmt.Errorf("replaying system changes: %w; the old container is kept, rerun `agentbox upgrade` to resume", err)
	}
	fmt.Fprint(progress, rep.String())
	return rep, nil
}

// askAcceptReplayFailures asks whether to use the new container although
// n system changes failed to replay. Only a terminal can accept, and only
// without --yes (settleReplay does not ask then, as --yes does not imply
// --delete-home); without a terminal the answer is no, which restores the
// old container. Tests replace it or the prompt answers.
var askAcceptReplayFailures = func(w io.Writer, n int) bool {
	if !prompt.Interactive() {
		return false
	}
	return prompt.Ask(w, fmt.Sprintf("%s failed to replay. Use the new container anyway?", plural(n, "system change", "system changes")))
}

// ReplayRestoredError reports a cross-epoch upgrade that was undone after
// replay failures: the new container was removed, the old container is
// active and unchanged, and the report stays in BackupDir.
type ReplayRestoredError struct {
	Container string
	// Failed lists the failed items ("kind name: reason"); empty when an
	// interrupted restore was finished.
	Failed    []string
	BackupDir string
}

func (e *ReplayRestoredError) Error() string {
	var b strings.Builder
	if len(e.Failed) > 0 {
		fmt.Fprintf(&b, "upgrade not applied, nothing was changed: %s failed to replay:\n", plural(len(e.Failed), "system change", "system changes"))
		for _, f := range e.Failed {
			b.WriteString("  " + f + "\n")
		}
	} else {
		b.WriteString("upgrade not applied, nothing was changed: the interrupted restore after a failed replay is finished\n")
	}
	name := e.Container
	if name == "" {
		name = "the old container"
	}
	fmt.Fprintf(&b, "The new container was removed; %s is active and usable as before.\n", name)
	b.WriteString("Fix these items in it (for example `agentbox exec -- sudo ...`) or undo those changes there, then rerun `agentbox upgrade`; it collects the changes again and starts a new replay.")
	if e.BackupDir != "" {
		fmt.Fprintf(&b, "\nReport and backups: %s", e.BackupDir)
	}
	return b.String()
}

// settleReplay decides what happens after a replay with failed items:
// the user accepts them in a terminal (the switch continues and the
// report keeps the failed items with their retry commands), or the
// upgrade is undone (restoreAfterReplay). With yes (--yes) it does not
// ask and restores, with or without a terminal.
func settleReplay(id string, st *envstate.File, old *Info, rep *replay.Report, yes bool, progress io.Writer) error {
	if rep.OK() {
		return markReplayDone(id, st, rep, progress)
	}
	if yes {
		fmt.Fprintf(progress, "agentbox: not asking whether to use the new container: --yes does not accept failed replays; rerun `agentbox upgrade` without --yes in a terminal to choose\n")
		return restoreAfterReplay(id, st, old, rep, progress)
	}
	if askAcceptReplayFailures(progress, len(rep.Failed)) {
		if err := markReplayDone(id, st, rep, progress); err != nil {
			return err
		}
		fmt.Fprintf(progress, "agentbox: using the new container; the failed items stay in the report with their retry commands (run them with `agentbox exec -- CMD`): %s\n", filepath.Join(rep.BackupDir, "report.txt"))
		return nil
	}
	return restoreAfterReplay(id, st, old, rep, progress)
}

// markReplayDone records the finished replay in the operation before the
// replay journal is settled, so an interruption before the switch
// completes resumes the switch without replaying again.
func markReplayDone(id string, st *envstate.File, rep *replay.Report, progress io.Writer) error {
	st.Operation.ReplayDone = true
	if err := envstate.Save(id, st); err != nil {
		return err
	}
	if err := replay.Accept(replayDir(id), rep); err != nil {
		fmt.Fprintf(progress, "agentbox: warning: cannot settle the replay journal: %v\n", err)
	}
	return nil
}

// restoreAfterReplay undoes a cross-epoch upgrade whose replay failed:
// it settles the replay journal as discarded (the report and backups
// stay on the host and the next upgrade starts a new replay), removes the
// new container and its run directory, returns the old container to its
// running state and clears the operation. Every step is idempotent; the
// operation stays in PhaseRestoring until the end, so an interrupted
// restore finishes when `agentbox upgrade` is rerun. rep is nil then.
func restoreAfterReplay(id string, st *envstate.File, old *Info, rep *replay.Report, progress io.Writer) error {
	op := st.Operation
	fail := func(err error) error {
		return failMaintenance(id, st, nil, false, fmt.Errorf("restoring the old container after the failed replay: %w; rerun `agentbox upgrade` to finish restoring", err))
	}
	if op.Phase != envstate.PhaseRestoring {
		if err := setOpPhase(id, st, envstate.PhaseRestoring); err != nil {
			return err
		}
	}
	fmt.Fprintln(progress, "agentbox: restoring the old container; removing the new container")
	backupDir, err := replay.Discard(replayDir(id), rep)
	if err != nil {
		return fail(err)
	}
	if backupDir == "" && rep != nil {
		backupDir = rep.BackupDir
	}
	for _, ref := range []string{op.CandidateID, op.CandidateName} {
		if ref == "" {
			continue
		}
		c, err := inspectByNameOrID(ref)
		if err != nil && !noSuchContainer(err) {
			return fail(err)
		}
		if c == nil {
			continue
		}
		if c.SameID(op.SourceID) || c.WorkspaceID() != id {
			continue
		}
		if err := Remove(c.ID); err != nil && !noSuchContainer(err) {
			return fail(err)
		}
	}
	if old == nil && op.SourceID != "" {
		old, err = inspectByNameOrID(op.SourceID)
		if err != nil && !noSuchContainer(err) {
			return fail(err)
		}
	}
	if old != nil {
		restoreRunning(old.ID, op.OldRunning)
	}
	removeRunDir(op.CandidateRunDir, op.SourceRunDir, progress)
	name := op.SourceName
	st.Operation = nil
	if err := envstate.Save(id, st); err != nil {
		return err
	}
	e := &ReplayRestoredError{Container: name, BackupDir: backupDir}
	if rep != nil {
		for _, it := range rep.Failed {
			s := it.Kind + " " + it.Name
			if it.Reason != "" {
				s += ": " + it.Reason
			}
			e.Failed = append(e.Failed, s)
		}
	}
	return e
}

func saveReplayPlan(id, source string, p *replay.Plan) error {
	if p == nil {
		return nil
	}
	return replay.SavePlan(replayDir(id), source, p, time.Now())
}
