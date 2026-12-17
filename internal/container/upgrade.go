package container

import (
	"archive/tar"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/KeithCoreDumped/agentbox/internal/atomicfile"
	"github.com/KeithCoreDumped/agentbox/internal/auxfiles"
	"github.com/KeithCoreDumped/agentbox/internal/envstate"
	"github.com/KeithCoreDumped/agentbox/internal/envver"
	"github.com/KeithCoreDumped/agentbox/internal/grants"
	"github.com/KeithCoreDumped/agentbox/internal/homes"
	"github.com/KeithCoreDumped/agentbox/internal/migrate"
	"github.com/KeithCoreDumped/agentbox/internal/paths"
	"github.com/KeithCoreDumped/agentbox/internal/release"
	"github.com/KeithCoreDumped/agentbox/internal/replay"
	"github.com/KeithCoreDumped/agentbox/internal/workspace"
)

// Upgrade applies image-side maintenance. It migrates legacy state
// (docs/design/upgrade-and-migration.md §9), then
// either migrates the environment in the existing container (same epoch;
// the container ID is kept and new image files are copied in) or, across
// epochs, creates a new system environment (crossEpochRebuild). Every
// confirmation is asked before anything changes; declining returns
// ErrDeclined with nothing changed. The caller pulls the image first.
func Upgrade(root, profile, imageTag string, opts Options, progress io.Writer) (*Info, error) {
	if profile == "" {
		profile = workspace.DefaultProfile
	}
	id, unlock, err := lockedMaintenance(root, profile)
	if err != nil {
		return nil, err
	}
	defer unlock()
	plan, err := planUpgradeLocked(root, profile, id, imageTag)
	if err != nil {
		return nil, err
	}
	for _, p := range plan.Prompts {
		if err := confirmMaintenance(opts, p, progress); err != nil {
			return nil, err
		}
	}
	c, err := executeUpgrade(root, profile, id, plan, opts.Yes, progress)
	if err == nil && plan.restoreStopped && c != nil && c.Running() {
		if err := Stop(c.ID); err != nil {
			return c, fmt.Errorf("restoring stopped state of %s: %w", c.Name, err)
		}
		c.State = "exited"
	}
	return c, err
}

// Plan is what a maintenance command will do for one workspace and the
// confirmations it needs. `--all` callers show every plan, confirm once,
// then run each workspace with AcceptKeys.
type Plan struct {
	Workspace string
	Container string
	Actions   []string
	Prompts   []Prompt

	// upgrade execution state
	image          string // pinned image ID
	ref            string // configured reference
	decision       upgradeDecision
	olds           []oldContainer
	migrate        bool // replace a legacy-layout container
	overwrite      bool
	resumeOnly     bool
	restoreStopped bool
	staleJournal   *envstate.Operation // discarded before executing
	notCreated     bool
	busy           bool         // planned while sessions held the workspace
	tmpInCommit    bool         // the replacement keeps /tmp in the commit (tmp_commit.go)
	inPlace        bool         // grant apply only reconnects the network (mac_address)
	replay         *replay.Plan // cross-epoch system changes to replay
}

// PlanUpgrade computes the upgrade plan without changing anything. A
// stopped container may be started briefly to check for hidden files and
// newer components.
func PlanUpgrade(root, profile, imageTag string) (*Plan, error) {
	if profile == "" {
		profile = workspace.DefaultProfile
	}
	id, unlock, err := lockedMaintenance(root, profile)
	if err != nil {
		return nil, err
	}
	defer unlock()
	return planUpgradeLocked(root, profile, id, imageTag)
}

type upgradeKind int

const (
	upgradeNone    upgradeKind = iota // already current: helper and image files only
	upgradeInPlace                    // same epoch, migration chain
	upgradeCross                      // new system environment
)

type upgradeDecision struct {
	kind            upgradeKind
	current, target envver.Version
	man             *release.Manifest
	chain           []release.Migration
}

func planUpgradeLocked(root, profile, id, imageTag string) (*Plan, error) {
	plan := &Plan{Workspace: root, ref: imageTag}
	st, err := envstate.Load(id)
	if err != nil {
		return nil, err
	}
	if stale := staleReplaceJournal(st, "upgrade"); stale != nil {
		// Plan from an in-memory state without the journal; execution
		// discards it first.
		plan.staleJournal = stale
		cp := *st
		cp.Operation = nil
		st = &cp
		plan.Actions = append(plan.Actions, "discard the unfinished upgrade started by an earlier Agentbox CLI (the container is unchanged) and start over")
	}
	pinnedByJournal := false
	if st != nil && st.Operation != nil && st.Operation.TargetImage != "" && !legacyJournal(st.Operation) {
		imageTag = st.Operation.TargetImage
		pinnedByJournal = true
	}
	if err := RequireLocalImage(imageTag); err != nil {
		if pinnedByJournal {
			return nil, journalImageError(st.Operation, err)
		}
		return nil, err
	}
	// Freeze the local image ID for every step of this invocation and retries.
	plan.image = ImageDigest(imageTag)
	if plan.image == "" {
		return nil, fmt.Errorf("target image %s is not present locally", imageTag)
	}
	if st != nil && st.Operation != nil && !legacyJournal(st.Operation) {
		switch {
		case st.Operation.Kind == envstate.OpUpgrade,
			st.Operation.Command == "upgrade" && (st.Operation.Kind == envstate.OpReplace || st.Operation.Kind == envstate.OpRebuild):
		case st.Operation.Kind == envstate.OpCreate:
			return nil, pendingOperationError(st)
		default:
			return nil, pendingOperationError(st)
		}
	}
	if op := opOf(st); op != nil && !legacyJournal(op) && op.Kind != envstate.OpUpgrade {
		// A replacement of this command resumes; the old container may
		// already be gone.
		plan.resumeOnly = true
		plan.Container = op.SourceName
		plan.restoreStopped = op.Kind == envstate.OpReplace && !op.OldRunning
		if crossEpochReplay(op) && op.Phase == envstate.PhaseRestoring {
			plan.Actions = append(plan.Actions, "finish restoring the old container after a failed replay (nothing is upgraded)")
		} else {
			plan.Actions = append(plan.Actions, "resume the unfinished upgrade")
		}
		return plan, nil
	}
	c, err := Find(id)
	if err != nil {
		return nil, err
	}
	if c == nil {
		if st != nil && st.Operation != nil && !legacyJournal(st.Operation) {
			return nil, pendingOperationError(st)
		}
		plan.notCreated = true
		plan.Actions = append(plan.Actions, "container not created; it is created from the current image on first use")
		return plan, nil
	}
	plan.Container = c.Name
	if c.HomeLayout() != homes.LayoutVersion {
		return nil, fmt.Errorf("legacy shared HOME is not migrated; preserve its volume and follow https://github.com/KeithCoreDumped/agentbox/blob/main/docs/user/migration/fresh-install.md")
	}
	if p, err := AppliedProtocol(*c); err != nil {
		return nil, err
	} else if p > auxfiles.ProtocolVersion {
		return nil, fmt.Errorf("container helper requires a newer Agentbox CLI; install a newer CLI")
	}
	if held, err := heldExecLocks(*c); err != nil {
		return nil, err
	} else if len(held) > 0 {
		return nil, ErrActiveExec
	}
	// Validate the current grant before any maintenance: a new container
	// may be created from it.
	g, err := CheckWorkspaceGrant(root, profile, c)
	if err != nil {
		return nil, err
	}
	if st != nil && st.Operation != nil && !legacyJournal(st.Operation) {
		plan.Actions = append(plan.Actions, "resume the unfinished upgrade")
		if st.Operation.Kind == envstate.OpUpgrade && st.Operation.MigrationID != "helper" && !st.Operation.OverwriteComponents {
			man, err := manifestForRetry(st, nil)
			if err != nil {
				return nil, err
			}
			chain, err := migrate.Chain(man.Migrations, st.Operation.SourceRevision, st.Operation.TargetRevision)
			if err != nil {
				return nil, err
			}
			done := map[string]bool{}
			for _, k := range st.Operation.CompletedSteps {
				done[k] = true
			}
			if p, err := componentPrompt(*c, man, chain, done); err != nil {
				return nil, err
			} else if p != nil {
				plan.Prompts = append(plan.Prompts, *p)
			}
		}
		return plan, nil
	}
	if st != nil && legacyJournal(st.Operation) {
		plan.Actions = append(plan.Actions, "settle an unfinished operation from an earlier Agentbox version")
	}
	plan.olds, err = oldContainers(id, st, c)
	if err != nil {
		return nil, err
	}
	if p := oldContainersPrompt(id, plan.olds); p != nil {
		plan.Prompts = append(plan.Prompts, *p)
		plan.Actions = append(plan.Actions, p.Question[:len(p.Question)-1])
	}
	stv := st
	if stv == nil {
		stv = stateFromContainer(*c, imageTag)
	}
	plan.decision, err = decideUpgrade(*c, stv, imageTag, plan.image)
	if err != nil {
		return nil, err
	}
	switch plan.decision.kind {
	case upgradeCross:
		rp, err := prepareReplay(*c, st, io.Discard)
		if err != nil {
			return nil, fmt.Errorf("collecting system changes of %s: %w", c.Name, err)
		}
		plan.replay = rp
		plan.Prompts = append(plan.Prompts, crossEpochReplayPrompt(*c, rp, plan.decision.current, plan.decision.target))
		plan.Actions = append(plan.Actions, fmt.Sprintf("create a new system environment %s and replay system changes (apt, npm/pip, /usr/local, /opt) into it", plan.decision.target))
		if sp, err := shadowPrompt(*c, g, root); err != nil {
			return nil, err
		} else if sp != nil {
			plan.Prompts = append(plan.Prompts, *sp)
		}
		return plan, nil
	}
	if c.LegacyLayout() || !c.SplitRun() {
		plan.migrate = true
		plan.restoreStopped = !c.Running()
		if err := addReplacementPrompt(plan, *c, st, root, g); err != nil {
			return nil, err
		}
		plan.Actions = append(plan.Actions, fmt.Sprintf("move to the container name %s and save container changes", workspace.ContainerName(root, profile)))
		if sp, err := shadowPrompt(*c, g, root); err != nil {
			return nil, err
		} else if sp != nil {
			plan.Prompts = append(plan.Prompts, *sp)
		}
	}
	switch plan.decision.kind {
	case upgradeInPlace:
		plan.Actions = append(plan.Actions, fmt.Sprintf("migrate %s -> %s in the existing container", plan.decision.current, plan.decision.target))
		if p, err := componentPrompt(*c, plan.decision.man, plan.decision.chain, nil); err != nil {
			return nil, err
		} else if p != nil {
			plan.Prompts = append(plan.Prompts, *p)
		}
	default:
		plan.Actions = append(plan.Actions, fmt.Sprintf("environment %s is current; update the helper and image files if needed", plan.decision.current))
	}
	return plan, nil
}

// decideUpgrade compares the applied environment with the target image.
func decideUpgrade(c Info, st *envstate.File, imageTag, pinned string) (upgradeDecision, error) {
	var d upgradeDecision
	d.current = st.Version()
	if !d.current.Versioned() {
		d.current = c.Version()
	}
	man, err := loadRelease(imageTag)
	if err != nil {
		return d, err
	}
	d.man = man
	d.target = ImageVersion(imageTag)
	if man != nil {
		d.target = man.Version()
	}
	switch {
	case !d.target.Versioned() && !d.current.Versioned():
		if st.BaseImageDigest != "" && st.BaseImageDigest != pinned {
			d.kind = upgradeCross
		}
		return d, nil
	case !d.current.Versioned() || !d.target.Versioned():
		d.kind = upgradeCross
		return d, nil
	case d.target.Epoch < d.current.Epoch || (d.target.Epoch == d.current.Epoch && d.target.Revision < d.current.Revision):
		return d, fmt.Errorf("target %s is behind current %s", d.target, d.current)
	case d.target.Epoch > d.current.Epoch:
		d.kind = upgradeCross
		return d, nil
	case d.target.Revision == d.current.Revision:
		return d, nil
	}
	if man == nil {
		return d, fmt.Errorf("no environment manifest for %s; run `agentbox upgrade` with network access to fetch it", d.target)
	}
	d.chain, err = migrate.Chain(man.Migrations, d.current.Revision, d.target.Revision)
	if err != nil {
		return d, err
	}
	d.kind = upgradeInPlace
	return d, nil
}

// componentPrompt lists components installed in the container that are
// newer than the published versions the migration would install
// (formerly --overwrite-components).
func componentPrompt(c Info, man *release.Manifest, chain []release.Migration, done map[string]bool) (*Prompt, error) {
	if man == nil || man.Components == nil {
		return nil, nil
	}
	var checks []release.Step
	for _, mig := range chain {
		for _, step := range mig.Steps {
			if step.Component == "" || len(step.Check) == 0 || done[mig.ID+"/"+step.ID] {
				continue
			}
			checks = append(checks, step)
		}
	}
	if len(checks) == 0 {
		return nil, nil
	}
	wasRunning := c.Running()
	if !wasRunning {
		if err := Start(c.ID); err != nil {
			return nil, err
		}
		defer func() { _ = Stop(c.ID) }()
	}
	var items []string
	seen := map[string]bool{}
	for _, step := range checks {
		want := man.Components[step.Component].Version
		if want == "" || seen[step.Component] {
			continue
		}
		out, err := execRoot(c.ID, step.Check)
		if err != nil {
			continue
		}
		have := migrate.ParseCLIVersion(out)
		if have != "" && migrate.CompareVersions(have, want) > 0 {
			seen[step.Component] = true
			items = append(items, fmt.Sprintf("%s %s (published %s)", step.Component, have, want))
		}
	}
	if len(items) == 0 {
		return nil, nil
	}
	return &Prompt{
		Kind:      "components",
		Workspace: c.WorkspaceID(),
		Summary:   fmt.Sprintf("The upgrade installs the published versions of components that are newer in %s:", c.Name),
		Items:     items,
		Question:  "Replace?",
	}, nil
}

func executeUpgrade(root, profile, id string, plan *Plan, yes bool, progress io.Writer) (*Info, error) {
	if plan.staleJournal != nil {
		if _, err := discardStaleJournal(id, plan.staleJournal, progress); err != nil {
			return nil, err
		}
		plan.staleJournal = nil
	}
	if plan.notCreated {
		fmt.Fprintln(progress, "agentbox: container not created; it is created from the current image on first use")
		return nil, nil
	}
	st, err := envstate.Load(id)
	if err != nil {
		return nil, err
	}
	finish := func(c *Info, err error) (*Info, error) {
		if err == nil && c != nil {
			if perr := prepareToolMountPoints(id, plan.image); perr != nil {
				fmt.Fprintf(progress, "agentbox: warning: %v\n", perr)
			}
			// A stopped container gets the stand-in on its next start.
			if c.Running() {
				installWSLRegStub(*c, progress)
			}
		}
		return c, err
	}
	if op := opOf(st); op != nil && !legacyJournal(op) && (op.Kind == envstate.OpReplace || op.Kind == envstate.OpRebuild) {
		var g grants.Grant
		if crossEpochReplay(op) && op.Phase == envstate.PhaseRestoring {
			// Finishing a restore creates nothing; the grant is not used.
			_, err := resumeReplace(root, profile, id, st, g, yes, progress)
			return nil, err
		}
		if op.Kind == envstate.OpRebuild {
			g, err = CheckWorkspaceGrant(root, profile, nil)
		} else {
			old, _ := inspectByNameOrID(op.SourceID)
			g, err = CheckWorkspaceGrant(root, profile, old)
		}
		if err != nil {
			return nil, err
		}
		fmt.Fprintln(progress, "agentbox: resuming the unfinished upgrade")
		c2, err := resumeReplace(root, profile, id, st, g, yes, progress)
		if err != nil || op.Kind == envstate.OpRebuild {
			return finish(c2, err)
		}
		// A finished migration replacement continues with the
		// environment upgrade.
		plan2, err := planUpgradeLocked(root, profile, id, plan.ref)
		if err != nil {
			return nil, err
		}
		for _, p := range plan2.Prompts {
			if p.Kind != "components" {
				return nil, &ConfirmationRequiredError{Prompt: p}
			}
		}
		return executeUpgrade(root, profile, id, plan2, yes, progress)
	}
	c, err := Find(id)
	if err != nil {
		return nil, err
	}
	if c == nil {
		return nil, fmt.Errorf("no container for %s", root)
	}
	if st == nil {
		st = stateFromContainer(*c, plan.ref)
	}
	overwrite := false
	for _, p := range plan.Prompts {
		if p.Kind == "components" {
			overwrite = true
		}
	}
	// Resume this command's own unfinished in-place upgrade.
	if op := st.Operation; op != nil && !legacyJournal(op) {
		switch op.Kind {
		case envstate.OpUpgrade:
			if op.MigrationID == "helper" {
				if err := upgradeHelper(id, plan.image, c, st, progress); err != nil {
					return nil, failMaintenance(id, st, nil, false, err)
				}
				st.Operation = nil
				if err := envstate.Save(id, st); err != nil {
					return nil, err
				}
				return finish(c, deliverImageFiles(*c, plan.image, progress))
			}
			c2, err := retryUpgrade(root, profile, id, plan.image, *c, st, overwrite, progress)
			if err != nil {
				return nil, err
			}
			return finish(c2, deliverImageFiles(*c2, plan.image, progress))
		}
	}

	if legacyJournal(st.Operation) {
		if err := settleLegacyJournal(id, st, c, progress); err != nil {
			return nil, err
		}
	}
	if len(plan.olds) > 0 {
		if err := removeOldContainers(id, st, plan.olds, progress); err != nil {
			return nil, err
		}
	}
	if plan.decision.kind == upgradeCross {
		// A new system environment records the current host resources.
		g, err := CheckWorkspaceGrant(root, profile, nil)
		if err != nil {
			return nil, err
		}
		if err := saveReplayPlan(id, c.ID, plan.replay); err != nil {
			return nil, err
		}
		return finish(crossEpochRebuild(root, profile, id, *c, st, g, plan.image, plan.ref, plan.decision.target, yes, progress))
	}
	g, err := CheckWorkspaceGrant(root, profile, c)
	if err != nil {
		return nil, err
	}
	if plan.migrate {
		fmt.Fprintf(progress, "agentbox: moving %s to the current container layout\n", c.Name)
		if err := beginReplace(root, profile, id, *c, st, replaceSpec{kind: envstate.OpReplace, command: "upgrade", image: plan.image, tmpInCommit: plan.tmpInCommit}); err != nil {
			return nil, err
		}
		c, err = resumeReplace(root, profile, id, st, g, yes, progress)
		if err != nil {
			return nil, err
		}
	}
	switch plan.decision.kind {
	case upgradeInPlace:
		c2, err := runUpgrade(root, profile, id, plan.image, *c, st, plan.decision.man, plan.decision.chain, plan.decision.current, plan.decision.target, overwrite, progress)
		if err != nil {
			return nil, err
		}
		c = c2
	default:
		if err := upgradeHelper(id, plan.image, c, st, progress); err != nil {
			return nil, err
		}
		fmt.Fprintf(progress, "agentbox: environment %s is current\n", plan.decision.current)
	}
	return finish(c, deliverImageFiles(*c, plan.image, progress))
}

// crossEpochRebuild replaces the container with one created from the new
// image. The writable layer is not kept; resumeReplace replays the
// confirmed system changes (crossepoch.go) before removing the old
// container.
func crossEpochRebuild(root, profile, id string, old Info, st *envstate.File, g grants.Grant, pinned, ref string, target envver.Version, yes bool, progress io.Writer) (*Info, error) {
	if _, err := prepareCreate(root, profile, pinned, progress); err != nil {
		return nil, err
	}
	fmt.Fprintf(progress, "agentbox: creating a new system environment %s\n", target)
	if err := beginReplace(root, profile, id, old, st, replaceSpec{kind: envstate.OpRebuild, command: "upgrade", image: pinned, ref: ref, target: target}); err != nil {
		return nil, err
	}
	return resumeReplace(root, profile, id, st, g, yes, progress)
}

func retryUpgrade(root, profile, id, imageTag string, c Info, st *envstate.File, overwrite bool, progress io.Writer) (*Info, error) {
	man, err := manifestForRetry(st, nil)
	if err != nil {
		return nil, err
	}
	from := st.Operation.SourceRevision
	to := st.Operation.TargetRevision
	chain, err := migrate.Chain(man.Migrations, from, to)
	if err != nil {
		return nil, err
	}
	overwrite = overwrite || st.Operation.OverwriteComponents
	current := envver.Version{Epoch: st.CompatEpoch, Revision: from}
	if st.Operation.SourceEpoch != 0 {
		current.Epoch = st.Operation.SourceEpoch
	}
	target := envver.Version{Epoch: st.Operation.TargetEpoch, Revision: to}
	if target.Epoch == 0 {
		target.Epoch = st.CompatEpoch
	}
	return runUpgrade(root, profile, id, imageTag, c, st, man, chain, current, target, overwrite, progress)
}

func runUpgrade(root, profile, id, imageTag string, c Info, st *envstate.File, man *release.Manifest, chain []release.Migration, current, target envver.Version, overwrite bool, progress io.Writer) (*Info, error) {
	// Migration steps write the writable layer for good.
	if err := dropWriteBaseline(c); err != nil {
		return nil, err
	}
	if !c.Running() {
		if err := Start(c.ID); err != nil {
			return nil, err
		}
		c.State = "running"
	}
	completed := map[string]bool{}
	resuming := st.Operation != nil && st.Operation.Kind == envstate.OpUpgrade
	if resuming {
		for _, s := range st.Operation.CompletedSteps {
			completed[s] = true
		}
		if overwrite {
			st.Operation.OverwriteComponents = true
		}
	} else {
		st.Operation = &envstate.Operation{
			Kind:                envstate.OpUpgrade,
			TargetImage:         imageTag,
			TargetProtocol:      auxfiles.ProtocolVersion,
			Status:              envstate.StatusInProgress,
			Phase:               envstate.PhaseMigrating,
			SourceRevision:      current.Revision,
			TargetRevision:      target.Revision,
			SourceEpoch:         current.Epoch,
			TargetEpoch:         target.Epoch,
			SourceGeneration:    c.Generation(),
			OverwriteComponents: overwrite,
			Command:             "upgrade",
		}
		if err := attachManifest(st.Operation, man); err != nil {
			return nil, err
		}
	}
	if err := envstate.Save(id, st); err != nil {
		return nil, err
	}

	execStep := func(argv []string) (string, error) {
		return execRoot(c.ID, argv)
	}
	copyFn := func(src, dst string) error {
		return replaceHelper(c.Name, imageTag, src, dst)
	}
	drop := func() { auxfiles.DropCachedProtocol(c.RunDir()) }

	for _, mig := range chain {
		st.Operation.MigrationID = mig.ID
		for _, step := range mig.Steps {
			key := mig.ID + "/" + step.ID
			fmt.Fprintf(progress, "agentbox: migration %s, step %s\n", mig.ID, step.ID)
			st.Operation.StepID = step.ID
			if err := envstate.Save(id, st); err != nil {
				return nil, err
			}
			want := ""
			if step.Component != "" && man.Components != nil {
				want = man.Components[step.Component].Version
			}
			_, err := migrate.RunStep(step, execStep, copyFn, drop, overwrite || st.Operation.OverwriteComponents, want, completed[key])
			if err != nil {
				return nil, failMaintenance(id, st, nil, false, err)
			}
			if step.Kind == "helper" {
				got, err := auxProtocol(exec.Command(dockerBin, "exec", c.ID, GuestExecBin, auxfiles.ProtocolFlag))
				if err != nil {
					return nil, failMaintenance(id, st, nil, false, err)
				}
				if got != auxfiles.ProtocolVersion {
					return nil, failMaintenance(id, st, nil, false, fmt.Errorf("migrated helper is incompatible"))
				}
				st.HelperProtocol = got
				if g, ok := st.Active(); ok {
					g.HelperProtocol = got
					st.PutGeneration(st.ActiveGeneration, g)
				}
			}
			if !completed[key] {
				completed[key] = true
				st.Operation.CompletedSteps = append(st.Operation.CompletedSteps, key)
				if err := envstate.Save(id, st); err != nil {
					return nil, err
				}
			}
		}
		st.SetApplied(target.Epoch, mig.To)
		if err := envstate.Save(id, st); err != nil {
			return nil, err
		}
		source := metadataSource(st.Version(), c.SnapshotImage())
		if err := writeRunMetadata(c.RunDir(), c.SplitRun(), root, profile, id, st.BaseImage, c.Generation(), st.Version(), source); err != nil {
			return nil, err
		}
		fmt.Fprintf(progress, "agentbox: migrated to e%d-r%d\n", st.CompatEpoch, st.Revision)
	}
	if err := upgradeHelper(id, imageTag, &c, st, progress); err != nil {
		return nil, failMaintenance(id, st, nil, false, err)
	}
	st.SetApplied(target.Epoch, target.Revision)
	st.Operation = nil
	if err := envstate.Save(id, st); err != nil {
		return nil, err
	}
	source := metadataSource(target, c.SnapshotImage())
	if err := writeRunMetadata(c.RunDir(), c.SplitRun(), root, profile, id, st.BaseImage, c.Generation(), target, source); err != nil {
		return nil, err
	}
	fmt.Fprintf(progress, "agentbox: environment is %s; migrated in the existing container\n", target)
	return &c, nil
}

func loadRelease(imageTag string) (*release.Manifest, error) {
	labels, err := ImageLabels(imageTag)
	if err != nil {
		return nil, nil
	}
	v := release.VersionFromLabels(labels)
	if !v.Versioned() {
		return nil, nil
	}
	m, err := release.LoadCached()
	if err != nil {
		return nil, err
	}
	if m != nil && m.Version() == v && isPublishedBaseImage(imageTag) && releaseMatchesImage(imageTag) {
		return m, nil
	}
	return nil, fmt.Errorf("local environment manifest is missing or does not match target image; run `agentbox upgrade` with network access to fetch it")
}

type cachedImage struct {
	Ref string `json:"ref"`
	ID  string `json:"id"`
}

func releaseMatchesImage(ref string) bool {
	data, err := os.ReadFile(paths.ReleaseManifest() + ".image")
	if err != nil {
		return false
	}
	var bound cachedImage
	if json.Unmarshal(data, &bound) != nil {
		return false
	}
	id := ImageDigest(ref)
	return id != "" && bound.Ref == ref && bound.ID == id
}

func cacheRelease(ref string, m *release.Manifest) error {
	id := ImageDigest(ref)
	if id == "" {
		return fmt.Errorf("cannot bind environment manifest to local image %s", ref)
	}
	if err := release.SaveCached(m); err != nil {
		return err
	}
	data, err := json.Marshal(cachedImage{Ref: ref, ID: id})
	if err != nil {
		return err
	}
	return atomicfile.Write(paths.ReleaseManifest()+".image", data, 0o600)
}

func isPublishedBaseImage(ref string) bool {
	if !strings.HasPrefix(ref, "ghcr.io/") {
		return false
	}
	name := strings.SplitN(ref, "@", 2)[0]
	if i := strings.LastIndexByte(name, ':'); i >= 0 {
		name = name[:i]
	}
	return filepath.Base(name) == "agentbox-base"
}

func replaceHelper(containerName, srcImage, src, dest string) error {
	if src == "" {
		src = GuestExecBin
	}
	if dest == "" {
		dest = GuestExecBin
	}
	tmpName := "agentbox-helper-" + filepath.Base(containerName)
	existing, err := inspectByNameOrID(tmpName)
	if err != nil && !strings.Contains(strings.ToLower(err.Error()), "no such") {
		return fmt.Errorf("helper source lookup: %w", err)
	}
	if existing != nil {
		if existing.Labels["io.agentbox.helper-source"] != containerName || existing.Labels["io.agentbox.helper-image"] != srcImage {
			return fmt.Errorf("helper source name is occupied by an unrelated container")
		}
	} else if _, err := runScopedCreate("--name", tmpName, "--label", "io.agentbox.helper-source="+containerName, "--label", "io.agentbox.helper-image="+srcImage, srcImage, "true"); err != nil {
		return fmt.Errorf("helper source: %w", err)
	}
	defer func() { _ = Remove(tmpName) }()
	host, err := os.CreateTemp("", "agentbox-exec-")
	if err != nil {
		return err
	}
	hostPath := host.Name()
	host.Close()
	defer os.Remove(hostPath)
	if _, err := runDocker("cp", tmpName+":"+src, hostPath); err != nil {
		return fmt.Errorf("copy helper from image: %w", err)
	}
	data, err := os.ReadFile(hostPath)
	if err != nil {
		return err
	}
	if len(data) == 0 {
		return fmt.Errorf("helper source is empty")
	}
	sum := sha256.Sum256(data)
	want := hex.EncodeToString(sum[:])
	script := `set -eu
dest=$1; want=$2
dir=$(dirname "$dest")
tmp=$(mktemp "$dir/.agentbox-exec.XXXXXXXX")
trap 'rm -f "$tmp"' EXIT
cat > "$tmp"
chmod 0755 "$tmp"
test -s "$tmp"
actual=$(sha256sum "$tmp")
test "${actual%% *}" = "$want"
mv -f "$tmp" "$dest"`
	cmd := exec.Command(dockerBin, "exec", "-i", "-u", "0", containerName, "sh", "-c", script, "sh", dest, want)
	cmd.Stdin = bytes.NewReader(data)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("install helper: %w", dockerError(err, string(out)))
	}
	return nil
}

// readImageFile returns one regular file from an image without running
// it: the env image is FROM scratch and has no shell or cat. The
// placeholder command is never executed.
func readImageFile(ref, name string) ([]byte, error) {
	out, err := runDocker("create", "--platform", envImagePlatform, ref, "none")
	if err != nil {
		return nil, err
	}
	cid := strings.TrimSpace(string(out))
	defer runDocker("rm", "-f", cid)
	archive, err := runDocker("cp", cid+":"+name, "-")
	if err != nil {
		return nil, err
	}
	tr := tar.NewReader(bytes.NewReader(archive))
	hdr, err := tr.Next()
	if err != nil {
		return nil, fmt.Errorf("%s in %s: %w", name, ref, err)
	}
	if hdr.Typeflag != tar.TypeReg {
		return nil, fmt.Errorf("%s in %s is not a regular file", name, ref)
	}
	return io.ReadAll(tr)
}

// envImagePlatform pins the env image platform. It is FROM scratch and
// holds only arch-independent manifest.json, and published tags are
// immutable: e1-r2 exists only as linux/amd64, so pulling with the host
// platform fails on arm64.
const envImagePlatform = "linux/amd64"

// EnvManifestRef is the env image PullRelease pulls for imageTag: for a
// versioned local image the tag comes from its epoch/revision labels.
func EnvManifestRef(imageTag string) string {
	v := ImageVersion(imageTag)
	if !v.Versioned() {
		return release.EnvImageRef(imageTag)
	}
	name := strings.SplitN(imageTag, "@", 2)[0]
	if i := strings.LastIndexByte(name, ':'); i > strings.LastIndexByte(name, '/') {
		name = name[:i]
	}
	return strings.Replace(name, "agentbox-base", "agentbox-env", 1) + ":" + v.String()
}

// PullRelease pulls the companion env image and caches the manifest.
// Existing containers are not modified.
func PullRelease(imageTag string, w io.Writer) error {
	ref := EnvManifestRef(imageTag)
	v := ImageVersion(imageTag)
	if err := pullImage(w, "pull", "--platform", envImagePlatform, ref); err != nil {
		if v.Versioned() {
			return fmt.Errorf("cannot pull target environment manifest: %w", err)
		}
		// Unversioned/local tags have no env image; that is not fatal.
		if !errors.Is(err, ErrDockerNotFound) {
			fmt.Fprintf(w, "agentbox: environment manifest %s not pulled: %v\n", ref, err)
		}
		return nil
	}
	out, err := readImageFile(ref, "/manifest.json")
	if err != nil {
		return fmt.Errorf("reading environment manifest: %w", err)
	}
	m, err := release.Parse(out)
	if err != nil {
		return err
	}
	if m.Version() != ImageVersion(imageTag) {
		return fmt.Errorf("environment manifest version %s does not match image %s", m.Version(), imageTag)
	}
	return cacheRelease(imageTag, m)
}

func upgradeHelper(id, image string, c *Info, st *envstate.File, progress io.Writer) error {
	p, err := AppliedProtocol(*c)
	if err != nil {
		return err
	}
	if p > auxfiles.ProtocolVersion {
		return fmt.Errorf("container helper requires a newer CLI; install a newer Agentbox CLI")
	}
	if p == auxfiles.ProtocolVersion {
		if st.Operation != nil && st.Operation.MigrationID == "helper" {
			st.Operation = nil
		}
		st.HelperProtocol = p
		if g, ok := st.Active(); ok {
			g.HelperProtocol = p
			st.PutGeneration(st.ActiveGeneration, g)
		}
		return envstate.Save(id, st)
	}
	if st.Operation == nil {
		st.Operation = &envstate.Operation{Kind: envstate.OpUpgrade, Status: envstate.StatusInProgress, Phase: envstate.PhaseMigrating, MigrationID: "helper", TargetImage: image, TargetProtocol: auxfiles.ProtocolVersion}
		if err := envstate.Save(id, st); err != nil {
			return err
		}
	}
	standalone := st.Operation.MigrationID == "helper"
	if err := dropWriteBaseline(*c); err != nil {
		return failMaintenance(id, st, nil, false, err)
	}
	if !c.Running() {
		if err := Start(c.ID); err != nil {
			return failMaintenance(id, st, nil, false, err)
		}
		c.State = "running"
	}
	if err := replaceHelper(c.Name, image, GuestExecBin, GuestExecBin); err != nil {
		return failMaintenance(id, st, nil, false, err)
	}
	// Verify the installed binary after the migration (never during evaluation).
	got, err := auxProtocol(exec.Command(dockerBin, "exec", c.ID, GuestExecBin, auxfiles.ProtocolFlag))
	if err != nil {
		return failMaintenance(id, st, nil, false, err)
	}
	if got != auxfiles.ProtocolVersion {
		return failMaintenance(id, st, nil, false, fmt.Errorf("installed helper verification failed"))
	}
	st.HelperProtocol = got
	if g, ok := st.Active(); ok {
		g.HelperProtocol = got
		st.PutGeneration(st.ActiveGeneration, g)
	}
	if standalone {
		st.Operation = nil
	}
	fmt.Fprintln(progress, "agentbox: helper upgraded in the existing container")
	return envstate.Save(id, st)
}

// NotCreated reports that the workspace has no container yet; a grant
// applies when the container is created.
func (p *Plan) NotCreated() bool { return p.notCreated }

// Pending reports that running the plan changes the container: there are
// actions, or an interrupted replacement to resume.
func (p *Plan) Pending() bool { return p.resumeOnly || len(p.Actions) > 0 }

// Busy reports that the plan was computed while sessions held the
// workspace; running it fails with ErrActiveExec until they end.
func (p *Plan) Busy() bool { return p.busy }

// InPlace reports a grant apply that only reconnects the network
// (mac_address) and keeps the container.
func (p *Plan) InPlace() bool { return p.inPlace }

// ResumeOnly reports that the plan only resumes an unfinished operation.
func (p *Plan) ResumeOnly() bool { return p.resumeOnly }
