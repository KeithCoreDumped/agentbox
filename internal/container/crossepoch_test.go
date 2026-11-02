//go:build darwin || linux

package container

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/KeithCoreDumped/agentbox/internal/envstate"
	"github.com/KeithCoreDumped/agentbox/internal/prompt"
	"github.com/KeithCoreDumped/agentbox/internal/replay"
	"github.com/KeithCoreDumped/agentbox/internal/workspace"
)

// replayStub replaces the cross-epoch replay. mode selects the outcome of
// the next Run: "ok", "fail" (one failed apt item) or "error" (no report,
// like an interrupted run).
type replayStub struct {
	mode     string
	prepares int
	runs     int
	// plans records whether each Run got a fresh plan (true) or resumed
	// the journal's plan (false).
	plans []bool
}

func stubReplayModes(t *testing.T, mode string) *replayStub {
	t.Helper()
	s := &replayStub{mode: mode}
	oldP, oldR := replayPrepare, replayRun
	t.Cleanup(func() { replayPrepare, replayRun = oldP, oldR })
	replayPrepare = func(_ context.Context, in replay.PlanInput) (*replay.Plan, error) {
		s.prepares++
		return &replay.Plan{Version: 1, Source: in.Source, AptInstall: []replay.AptChange{{Name: "htop"}}}, nil
	}
	replayRun = func(_ context.Context, in replay.RunInput) (*replay.Report, error) {
		s.runs++
		s.plans = append(s.plans, in.Plan != nil)
		j, err := replay.LoadJournal(in.Dir)
		if err != nil || j == nil || j.Source != in.Source {
			t.Errorf("replay journal %+v %v for source %s", j, err, in.Source)
			return nil, errors.New("no journal")
		}
		j.Target = in.Target
		switch s.mode {
		case "error":
			return nil, errors.New("interrupted")
		case "fail":
			return &replay.Report{BackupDir: j.BackupDir, Failed: []replay.Item{{Kind: "apt", Name: "htop", Reason: "not available from the apt sources of the new container", Retry: "sudo apt-get install -y htop"}}}, nil
		}
		return &replay.Report{BackupDir: j.BackupDir, Restored: []replay.Item{{Kind: "apt", Name: "htop"}}}, nil
	}
	return s
}

func candidateExists(t *testing.T, root string) bool {
	t.Helper()
	c, err := inspectByNameOrID(workspace.CandidateName(root, "default"))
	if err != nil && !noSuchContainer(err) {
		t.Fatal(err)
	}
	return c != nil
}

// assertRestored checks that the upgrade was undone: the old container
// is the active one in its original state, the new container is gone,
// no operation or unfinished replay journal is left, and the report
// stays on the host.
func assertRestored(t *testing.T, root, id string, old *Info, err error) *ReplayRestoredError {
	t.Helper()
	var restored *ReplayRestoredError
	if !errors.As(err, &restored) {
		t.Fatalf("want ReplayRestoredError, got %v", err)
	}
	c, ierr := inspectByNameOrID(old.ID)
	if ierr != nil || c == nil {
		t.Fatalf("old container gone: %v", ierr)
	}
	if c.Running() != old.Running() {
		t.Errorf("old container running=%v, was %v", c.Running(), old.Running())
	}
	if candidateExists(t, root) {
		t.Error("new container kept after restore")
	}
	st, _ := envstate.Load(id)
	if st.Operation != nil || !old.SameID(st.ContainerID) {
		t.Fatalf("state after restore: op=%+v container=%s", st.Operation, st.ContainerID)
	}
	if j, _ := replay.LoadJournal(replayDir(id)); j != nil {
		t.Error("unfinished replay journal kept after restore; a rerun would resume it")
	}
	if pendingOperationError(st) != nil {
		t.Error("workspace still blocked")
	}
	if err := CheckWritable(id); err != nil {
		t.Errorf("workspace not usable after restore: %v", err)
	}
	return restored
}

func settledJournals(t *testing.T, id string) []*replay.Journal {
	t.Helper()
	dirs, _ := filepath.Glob(filepath.Join(replayDir(id), "*", replay.JournalFile))
	var out []*replay.Journal
	for _, d := range dirs {
		j, err := replay.LoadJournal(filepath.Dir(d))
		if err != nil || j == nil {
			t.Fatalf("journal %s: %v", d, err)
		}
		out = append(out, j)
	}
	return out
}

// Without a terminal, failures restore the old container; --yes does not
// accept them; the rerun collects and confirms a new plan and replays into a new
// container.
func TestCrossEpochReplayFailureRestoresWithoutTerminal(t *testing.T) {
	defer prompt.SetNonInteractiveForTest()()
	s := stubReplayModes(t, "fail")
	root, id, old := crossEpochFixture(t)
	var out bytes.Buffer
	_, err := Upgrade(root, "default", testPublishedImage, Options{Yes: true}, &out)
	restored := assertRestored(t, root, id, old, err)
	if len(restored.Failed) != 1 || !strings.Contains(err.Error(), "apt htop: not available") || !strings.Contains(err.Error(), "rerun `agentbox upgrade`") || !strings.Contains(err.Error(), "nothing was changed") {
		t.Errorf("restore message: %v", err)
	}
	if strings.Contains(out.String(), "[y/N]") {
		t.Errorf("asked without a terminal:\n%s", out.String())
	}
	if !strings.Contains(out.String(), "--yes does not accept failed replays") {
		t.Errorf("restore under --yes does not say why it did not ask:\n%s", out.String())
	}
	if js := settledJournals(t, id); len(js) != 1 || !js[0].Discarded {
		t.Fatalf("settled journals %+v", js)
	}
	report, _ := os.ReadFile(filepath.Join(settledJournals(t, id)[0].BackupDir, "report.txt"))
	if !strings.Contains(string(report), "Nothing was changed") || !strings.Contains(string(report), "retry: sudo apt-get install -y htop") {
		t.Errorf("report.txt:\n%s", report)
	}

	// A rerun starts over: new plan (prepare runs again), new container.
	s.mode = "ok"
	prepares := s.prepares
	_, err = Upgrade(root, "default", testPublishedImage, Options{}, io.Discard)
	var need *ConfirmationRequiredError
	if !errors.As(err, &need) || need.Prompt.Kind != "cross-epoch" {
		t.Fatalf("rerun did not ask for a new replay: %v", err)
	}
	if s.prepares == prepares {
		t.Fatal("rerun reused the discarded plan")
	}
	c, err := Upgrade(root, "default", testPublishedImage, Options{Yes: true}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if c.ID == old.ID || s.runs != 2 {
		t.Fatalf("rerun runs=%d container=%s", s.runs, c.ID)
	}
	onlyContainer(t, root, id)
	js := settledJournals(t, id)
	if len(js) != 2 || js[0].BackupDir == js[1].BackupDir || js[0].Discarded == js[1].Discarded {
		t.Fatalf("want one discarded and one new replay: %+v", js)
	}
}

// With --yes, failures restore without asking even in a terminal: --yes
// never accepts them.
func TestCrossEpochReplayFailureYesRestoresInTerminal(t *testing.T) {
	// An answer is available, but --yes must not ask for it.
	defer prompt.SetAnswersForTest("y\n")()
	stubReplayModes(t, "fail")
	root, id, old := crossEpochFixture(t)
	var out bytes.Buffer
	_, err := Upgrade(root, "default", testPublishedImage, Options{Yes: true}, &out)
	assertRestored(t, root, id, old, err)
	if strings.Contains(out.String(), "[y/N]") {
		t.Errorf("asked with --yes:\n%s", out.String())
	}
	if !strings.Contains(out.String(), "--yes does not accept failed replays; rerun `agentbox upgrade` without --yes in a terminal to choose") {
		t.Errorf("restore under --yes does not say why it did not ask:\n%s", out.String())
	}
	if !strings.Contains(out.String(), "Failed (1)") {
		t.Errorf("report not printed:\n%s", out.String())
	}
}

// Answering N in a terminal restores like the non-interactive case.
func TestCrossEpochReplayFailureAnswerNoRestores(t *testing.T) {
	defer prompt.SetAnswersForTest("y\nn\n")()
	stubReplayModes(t, "fail")
	root, id, old := crossEpochFixture(t)
	var out bytes.Buffer
	_, err := Upgrade(root, "default", testPublishedImage, Options{Confirm: func(Prompt) (bool, error) { return prompt.Ask(io.Discard, "Continue?"), nil }}, &out)
	assertRestored(t, root, id, old, err)
	if !strings.Contains(out.String(), "1 system change failed to replay. Use the new container anyway? [y/N]") {
		t.Errorf("question missing:\n%s", out.String())
	}
	if !strings.Contains(out.String(), "Failed (1)") {
		t.Errorf("report not printed before the question:\n%s", out.String())
	}
}

// Answering y uses the new container: the old container and its
// snapshot go, the journal is settled as accepted and the report keeps
// the failed item with its retry command.
func TestCrossEpochReplayFailureAcceptedInTerminal(t *testing.T) {
	stubReplayModes(t, "fail")
	root, id, old := crossEpochFixture(t)
	// Without --yes: the first answer confirms the upgrade, the second
	// accepts the failures.
	defer prompt.SetAnswersForTest("y\ny\n")()
	var out bytes.Buffer
	c, err := Upgrade(root, "default", testPublishedImage, Options{Confirm: func(Prompt) (bool, error) { return prompt.Ask(io.Discard, "Continue?"), nil }}, &out)
	if err != nil {
		t.Fatalf("accepted failures: %v\n%s", err, out.String())
	}
	if !strings.Contains(out.String(), "1 system change failed to replay. Use the new container anyway? [y/N]") {
		t.Errorf("question missing:\n%s", out.String())
	}
	if c.ID == old.ID {
		t.Fatal("old container still active")
	}
	if cur, _ := inspectByNameOrID(old.ID); cur != nil {
		t.Fatal("old container kept after accepting")
	}
	onlyContainer(t, root, id)
	js := settledJournals(t, id)
	if len(js) != 1 || !js[0].Complete || !js[0].Accepted {
		t.Fatalf("settled journals %+v", js)
	}
	if j, _ := replay.LoadJournal(replayDir(id)); j != nil {
		t.Error("unfinished journal left")
	}
	report, _ := os.ReadFile(filepath.Join(js[0].BackupDir, "report.txt"))
	if !strings.Contains(string(report), "retry: sudo apt-get install -y htop") || !strings.Contains(string(report), "The new container is used although 1 item failed") {
		t.Errorf("report.txt:\n%s", report)
	}
}

// An interrupted replay (no report) keeps both containers and resumes
// from the journal on the rerun without a new plan; failures then follow
// the same rule.
func TestCrossEpochInterruptedReplayResumesThenRestores(t *testing.T) {
	defer prompt.SetNonInteractiveForTest()()
	s := stubReplayModes(t, "error")
	root, id, old := crossEpochFixture(t)
	_, err := Upgrade(root, "default", testPublishedImage, Options{Yes: true}, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "rerun `agentbox upgrade` to resume") {
		t.Fatalf("interrupted replay: %v", err)
	}
	if !candidateExists(t, root) {
		t.Fatal("new container removed after an interruption")
	}
	if st, _ := envstate.Load(id); st.Operation == nil {
		t.Fatal("operation cleared after an interruption")
	}
	if j, _ := replay.LoadJournal(replayDir(id)); j == nil {
		t.Fatal("journal lost after an interruption")
	}
	s.mode = "fail"
	prepares := s.prepares
	// No confirmation needed: resuming what was confirmed.
	_, err = Upgrade(root, "default", testPublishedImage, Options{}, io.Discard)
	assertRestored(t, root, id, old, err)
	if s.prepares != prepares || s.runs != 2 || s.plans[1] {
		t.Fatalf("resume prepares=%d->%d runs=%d plans=%v", prepares, s.prepares, s.runs, s.plans)
	}
}

// A restore interrupted after it began finishes on the rerun.
func TestCrossEpochInterruptedRestoreFinishes(t *testing.T) {
	defer prompt.SetNonInteractiveForTest()()
	s := stubReplayModes(t, "error")
	root, id, old := crossEpochFixture(t)
	if _, err := Upgrade(root, "default", testPublishedImage, Options{Yes: true}, io.Discard); err == nil {
		t.Fatal("want interruption")
	}
	// Simulate a crash right after the restore was recorded.
	st, _ := envstate.Load(id)
	st.Operation.Phase = envstate.PhaseRestoring
	if err := envstate.Save(id, st); err != nil {
		t.Fatal(err)
	}
	if err := pendingOperationError(st); err == nil || !strings.Contains(err.Error(), "finish restoring the old container") {
		t.Fatalf("hint: %v", err)
	}
	plan, err := PlanUpgrade(root, "default", testPublishedImage)
	if err != nil || len(plan.Prompts) != 0 || !strings.Contains(strings.Join(plan.Actions, ";"), "finish restoring") {
		t.Fatalf("plan %+v %v", plan, err)
	}
	runs := s.runs
	_, err = Upgrade(root, "default", testPublishedImage, Options{}, io.Discard)
	restored := assertRestored(t, root, id, old, err)
	if len(restored.Failed) != 0 || s.runs != runs {
		t.Fatalf("finishing the restore replayed or listed items: %+v runs=%d", restored, s.runs)
	}
	if js := settledJournals(t, id); len(js) != 1 || !js[0].Discarded {
		t.Fatalf("settled journals %+v", js)
	}
}

// After the replay finished (or its failures were accepted), an
// interrupted switch resumes without replaying again.
func TestCrossEpochSwitchResumesWithoutReplay(t *testing.T) {
	defer prompt.SetNonInteractiveForTest()()
	s := stubReplayModes(t, "error")
	root, id, old := crossEpochFixture(t)
	if _, err := Upgrade(root, "default", testPublishedImage, Options{Yes: true}, io.Discard); err == nil {
		t.Fatal("want interruption")
	}
	st, _ := envstate.Load(id)
	st.Operation.ReplayDone = true
	if err := envstate.Save(id, st); err != nil {
		t.Fatal(err)
	}
	runs := s.runs
	c, err := Upgrade(root, "default", testPublishedImage, Options{}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if s.runs != runs || c.ID == old.ID {
		t.Fatalf("resumed switch replayed: runs %d -> %d", runs, s.runs)
	}
	onlyContainer(t, root, id)
	if j, _ := replay.LoadJournal(replayDir(id)); j != nil {
		t.Error("unfinished journal left after the switch")
	}
}
