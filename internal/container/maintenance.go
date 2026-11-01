package container

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/KeithCoreDumped/agentbox/internal/envstate"
	"github.com/KeithCoreDumped/agentbox/internal/grants"
	"github.com/KeithCoreDumped/agentbox/internal/homes"
	"github.com/KeithCoreDumped/agentbox/internal/paths"
	"github.com/KeithCoreDumped/agentbox/internal/pkgcfg"
	"github.com/KeithCoreDumped/agentbox/internal/uvcache"
	"github.com/KeithCoreDumped/agentbox/internal/workspace"
)

// ApplyResult reports what ApplyGrant did.
type ApplyResult struct {
	// Container is the workspace container after the call (nil when not
	// created).
	Container *Info
	// Changes describes the grant and host differences that were applied.
	Changes []string
	// Replaced reports that a new container was created (the writable
	// layer was saved into it). False when only session-level keys
	// changed or nothing changed.
	Replaced bool
	// NotCreated reports a workspace whose container does not exist yet;
	// the grant applies when it is created.
	NotCreated bool
}

// ApplyGrant makes the container match the workspace grant and the
// host-derived resources (CUDA Toolkit, uv Python directory, conda prefix,
// device groups, user uid). When only session-level keys (permission)
// changed nothing is done; otherwise the writable layer is saved
// (flattened to base + 1 layer), a new container is created with the new
// parameters, and the old one is removed after the new one is ready
// (plan 261102-container-replacement §2.1). imageTag is the configured
// image; it supplies the HOME helper. An unfinished `grant apply` is
// resumed.
func ApplyGrant(root, profile, imageTag string, opts Options, progress io.Writer) (*ApplyResult, error) {
	if profile == "" {
		profile = workspace.DefaultProfile
	}
	id, unlock, err := lockedMaintenance(root, profile)
	if err != nil {
		return nil, err
	}
	defer unlock()
	plan, g, err := planApplyLocked(root, profile, id, imageTag)
	if err != nil {
		return nil, err
	}
	res := &ApplyResult{Changes: plan.Actions, NotCreated: plan.notCreated}
	if plan.notCreated {
		fmt.Fprintf(progress, "agentbox: grant %s is valid; it applies when the container is created\n", filepath.Base(grants.FilePath(root, profile)))
		return res, nil
	}
	st, err := envstate.Load(id)
	if err != nil {
		return nil, err
	}
	var c *Info
	if !plan.resumeOnly {
		if c, err = Find(id); err != nil {
			return nil, err
		}
	}
	res.Container = c
	if !plan.resumeOnly && len(plan.Actions) == 0 {
		fmt.Fprintf(progress, "agentbox: grant %s: the container already matches; nothing to apply\n", filepath.Base(grants.FilePath(root, profile)))
		return res, nil
	}
	for _, p := range plan.Prompts {
		if err := opts.confirm(p); err != nil {
			return nil, err
		}
	}
	started := time.Now()
	if !plan.resumeOnly {
		fmt.Fprintf(progress, "agentbox: applying grant %s: %s\n", filepath.Base(grants.FilePath(root, profile)), strings.Join(plan.Actions, ", "))
		if st == nil {
			st = stateFromContainer(*c, imageTag)
		}
		if err := beginReplace(root, profile, id, *c, st, replaceSpec{kind: envstate.OpReplace, command: "grant apply", image: plan.image}); err != nil {
			return nil, err
		}
	} else {
		fmt.Fprintln(progress, "agentbox: resuming the unfinished grant apply")
	}
	c, err = resumeReplace(root, profile, id, st, g, progress)
	if err != nil {
		return nil, err
	}
	res.Container, res.Replaced = c, true
	fmt.Fprintf(progress, "agentbox: grant applied (%s)\n", time.Since(started).Round(time.Second))
	return res, nil
}

// PlanApplyGrant computes what ApplyGrant would do without changing
// anything.
func PlanApplyGrant(root, profile, imageTag string) (*Plan, error) {
	if profile == "" {
		profile = workspace.DefaultProfile
	}
	id, unlock, err := lockedMaintenance(root, profile)
	if err != nil {
		return nil, err
	}
	defer unlock()
	plan, _, err := planApplyLocked(root, profile, id, imageTag)
	return plan, err
}

func planApplyLocked(root, profile, id, imageTag string) (*Plan, grants.Grant, error) {
	plan := &Plan{Workspace: root, ref: imageTag}
	st, err := envstate.Load(id)
	if err != nil {
		return nil, grants.Grant{}, err
	}
	// Host-derived resources are detected afresh: a new container records
	// the current conda prefix, CUDA Toolkit and uv Python directory.
	g, err := CheckWorkspaceGrant(root, profile, nil)
	if err != nil {
		return nil, grants.Grant{}, err
	}
	if st != nil && st.Operation != nil {
		op := st.Operation
		if op.Kind != envstate.OpReplace || op.Command != "grant apply" {
			if legacyJournal(op) {
				return nil, g, errNeedsUpgrade
			}
			return nil, g, pendingOperationError(st)
		}
		plan.resumeOnly = true
		plan.image = op.TargetImage
		plan.Container = op.SourceName
		return plan, g, nil
	}
	c, err := Find(id)
	if err != nil {
		return nil, g, err
	}
	if c == nil {
		plan.notCreated = true
		return plan, g, nil
	}
	plan.Container = c.Name
	if len(oldGenerationRecords(st)) > 0 || c.LegacyLayout() {
		return nil, g, errNeedsUpgrade
	}
	if err := checkReplaceable(*c); err != nil {
		return nil, g, err
	}
	if err := RequireLocalImage(imageTag); err != nil {
		return nil, g, err
	}
	plan.image = ImageDigest(imageTag)
	if plan.image == "" {
		return nil, g, fmt.Errorf("image %s is not present locally; run `agentbox upgrade`", imageTag)
	}
	plan.Actions = applyChanges(root, *c, g)
	if len(plan.Actions) == 0 {
		return plan, g, nil
	}
	if sp, err := shadowPrompt(*c, g, root); err != nil {
		return nil, g, err
	} else if sp != nil {
		plan.Prompts = append(plan.Prompts, *sp)
	}
	return plan, g, nil
}

// applyChanges describes why c must be replaced to match g, or nil.
func applyChanges(root string, c Info, g grants.Grant) []string {
	var changes []string
	if snap, err := grants.ReadSnapshot(c.RunDir()); err == nil {
		changes = append(changes, grantDiff(snap, g)...)
	} else if grants.Digest(g) != c.GrantsDigest() {
		changes = append(changes, "grant changed")
	}
	if replaced := grants.ReplacedMounts(c.RunDir()); len(replaced) > 0 {
		changes = append(changes, fmt.Sprintf("%d mount sources replaced on the host", len(replaced)))
	}
	changes = append(changes, hostDrift(c, g)...)
	cu, cuErr := containerUser()
	if len(changes) == 0 && createDrift(root, &c, g, cu, cuErr) {
		changes = append(changes, "container creation parameters differ")
	}
	return dedupe(changes)
}

func dedupe(in []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, s := range in {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

func plural(n int, one, many string) string {
	if n == 1 {
		return "1 " + one
	}
	return strconv.Itoa(n) + " " + many
}

// grantDiff compares the grant recorded at create with g. Permission is a
// session-level key and never appears.
func grantDiff(old grants.Snapshot, g grants.Grant) []string {
	var out []string
	oldMounts := map[string]string{}
	for _, m := range old.Mounts {
		oldMounts[m.Path] = m.Mode
	}
	added, removed, changed := 0, 0, 0
	newMounts := map[string]bool{}
	for _, m := range g.Mounts {
		newMounts[m.Path] = true
		mode, ok := oldMounts[m.Path]
		switch {
		case !ok:
			added++
		case mode != m.Mode:
			changed++
		}
	}
	for p := range oldMounts {
		if !newMounts[p] {
			removed++
		}
	}
	if added > 0 {
		out = append(out, plural(added, "mount added", "mounts added"))
	}
	if removed > 0 {
		out = append(out, plural(removed, "mount removed", "mounts removed"))
	}
	if changed > 0 {
		out = append(out, plural(changed, "mount mode changed", "mount modes changed"))
	}
	oldDev := map[string]int{}
	for _, d := range old.Devices {
		oldDev[d.Path] = d.GID
	}
	dAdded, dRemoved, dGID := 0, 0, 0
	newDev := map[string]bool{}
	for _, d := range g.Devices {
		newDev[d.Path] = true
		gid, ok := oldDev[d.Path]
		switch {
		case !ok:
			dAdded++
		case gid != d.GID:
			dGID++
		}
	}
	for p := range oldDev {
		if !newDev[p] {
			dRemoved++
		}
	}
	if dAdded > 0 {
		out = append(out, plural(dAdded, "device added", "devices added"))
	}
	if dRemoved > 0 {
		out = append(out, plural(dRemoved, "device removed", "devices removed"))
	}
	if dGID > 0 {
		out = append(out, plural(dGID, "device group id changed", "device group ids changed"))
	}
	onOff := func(b bool) string {
		if b {
			return "on"
		}
		return "off"
	}
	if old.GPU != g.GPU {
		out = append(out, "gpu "+onOff(g.GPU))
	}
	if old.ShmSize != g.ShmSize {
		out = append(out, "shm_size changed")
	}
	oldNet, newNet := old.Network, g.Network
	if oldNet == "" {
		oldNet = "default"
	}
	if newNet == "" {
		newNet = "default"
	}
	if oldNet != newNet {
		out = append(out, "network "+newNet)
	}
	if old.UV != g.UV {
		out = append(out, "uv "+onOff(g.UV))
	}
	if old.Conda != g.Conda {
		out = append(out, "conda "+onOff(g.Conda))
	}
	if old.CUDA != g.CUDA {
		out = append(out, "cuda changed")
	}
	return out
}

// hostDrift lists host-derived resources that changed since c was created.
func hostDrift(c Info, g grants.Grant) []string {
	var out []string
	if s := CUDAStateOf(c, g); s.Missing {
		out = append(out, "recorded CUDA Toolkit is missing on the host")
	} else if s.Rebuild {
		out = append(out, fmt.Sprintf("host CUDA Toolkit is now %s", dashNone(s.Host)))
	}
	if g.UV && c.Labels[uvcache.Label] == "true" {
		recorded := c.Labels[uvcache.PythonLabel]
		if current, err := resolveUVPython(); err == nil && current != recorded {
			out = append(out, "host uv Python directory is now "+current)
		} else if recorded != "" && len(uvPythonEnvFinding(c, recorded)) > 0 {
			out = append(out, "uv Python environment differs")
		}
	}
	if g.Conda {
		if recorded, err := pkgcfg.ParseCondaLabel(c.Labels[pkgcfg.CondaLabel]); err == nil && recorded != nil {
			if g.CondaPrefix != "" && g.CondaPrefix != recorded.Prefix {
				out = append(out, "host conda prefix is now "+g.CondaPrefix)
			} else if changed, err := pkgcfg.CompareConda(recorded); err == nil && len(changed) > 0 {
				out = append(out, "host conda directories changed")
			}
		}
	}
	if cu, err := containerUser(); err == nil && c.User != nil && *c.User != cu {
		out = append(out, "host user id changed")
	}
	if c.Devices != nil {
		for _, want := range deviceGroups(g.Devices) {
			found := false
			for _, gid := range c.GroupAdd {
				if gid == strconv.Itoa(want) {
					found = true
				}
			}
			if !found {
				out = append(out, "device group ids changed")
				break
			}
		}
	}
	return out
}

// Reset replaces the container with a clean one created from the current
// image and the current grant; the writable layer is discarded after
// confirmation (plan 261102-container-replacement §2). HOME, the workspace
// and grant mounts are kept. A container removed outside Agentbox is
// recreated without confirmation, and a workspace without a container gets
// its first one. An unfinished reset is resumed.
func Reset(root, profile, imageTag string, opts Options, progress io.Writer) (*Info, error) {
	if profile == "" {
		profile = workspace.DefaultProfile
	}
	id, unlock, err := lockedMaintenance(root, profile)
	if err != nil {
		return nil, err
	}
	defer unlock()
	st, err := envstate.Load(id)
	if err != nil {
		return nil, err
	}
	if st != nil && st.Operation != nil {
		op := st.Operation
		switch {
		case op.Kind == envstate.OpReset && op.Command == "reset":
			g, err := CheckWorkspaceGrant(root, profile, nil)
			if err != nil {
				return nil, err
			}
			fmt.Fprintln(progress, "agentbox: resuming the unfinished reset")
			return resumeReplace(root, profile, id, st, g, progress)
		case op.Kind == envstate.OpCreate:
			if op.TargetImage != "" {
				imageTag = op.TargetImage
			}
			g, err := prepareCreate(root, profile, imageTag, progress)
			if err != nil {
				return nil, err
			}
			c, _, err := createFirst(root, profile, id, imageTag, g, st, progress)
			return c, err
		case legacyJournal(op):
			return nil, errNeedsUpgrade
		default:
			return nil, pendingOperationError(st)
		}
	}
	if err := ensureImage(imageTag, progress); err != nil {
		return nil, err
	}
	if err := RequireLocalImage(imageTag); err != nil {
		return nil, err
	}
	pinned := ImageDigest(imageTag)
	if pinned == "" {
		return nil, fmt.Errorf("image %s is not present locally", imageTag)
	}
	old, err := Find(id)
	if errors.Is(err, ErrActiveMissing) {
		if err := clearMissingActive(id, st, progress); err != nil {
			return nil, err
		}
		st, old, err = nil, nil, nil
		if st, err = envstate.Load(id); err != nil {
			return nil, err
		}
	}
	if err != nil {
		return nil, err
	}
	if old == nil {
		g, err := prepareCreate(root, profile, imageTag, progress)
		if err != nil {
			return nil, err
		}
		fmt.Fprintf(progress, "agentbox: creating container %s\n", workspace.ContainerName(root, profile))
		c, _, err := createFirst(root, profile, id, imageTag, g, st, progress)
		return c, err
	}
	if len(oldGenerationRecords(st)) > 0 {
		return nil, errNeedsUpgrade
	}
	if err := checkReplaceable(*old); err != nil {
		return nil, err
	}
	// A clean container records the current host resources.
	g, err := CheckWorkspaceGrant(root, profile, nil)
	if err != nil {
		return nil, err
	}
	prompts := []Prompt{{
		Kind:      "reset",
		Workspace: id,
		Summary: fmt.Sprintf("Reset creates a new container for %s from %s and the current grant.\n"+
			"Changes made in container %s outside HOME, the workspace and grant mounts are discarded.", root, displayImage(imageTag), old.Name),
		Question: "Reset the container?",
	}}
	if sp, err := shadowPrompt(*old, g, root); err != nil {
		return nil, err
	} else if sp != nil {
		prompts = append(prompts, *sp)
	}
	for _, p := range prompts {
		if err := opts.confirm(p); err != nil {
			return nil, err
		}
	}
	if st == nil {
		st = stateFromContainer(*old, imageTag)
	}
	target := ImageVersion(pinned)
	if err := beginReplace(root, profile, id, *old, st, replaceSpec{kind: envstate.OpReset, command: "reset", image: pinned, ref: imageTag, target: target}); err != nil {
		return nil, err
	}
	return resumeReplace(root, profile, id, st, g, progress)
}

// clearMissingActive drops the state of a container removed outside
// Agentbox so a new one can be created. Earlier-version generations that
// still have containers must be migrated by upgrade first.
func clearMissingActive(id string, st *envstate.File, progress io.Writer) error {
	if st == nil {
		return nil
	}
	olds, err := oldContainers(id, st, nil)
	if err != nil {
		return err
	}
	for _, o := range olds {
		if o.info != nil && o.generation != st.ActiveGeneration {
			return errNeedsUpgrade
		}
	}
	if g, ok := st.Active(); ok {
		dir := g.RunDir
		if dir == "" && g.Name != "" && filepath.Base(g.Name) == g.Name {
			dir = paths.RunDir(g.Name)
		}
		removeRunDir(dir, "", progress)
	}
	// Keep the serial watermark so the new container gets a new run
	// directory.
	st.Generations = map[string]envstate.Generation{}
	st.ActiveGeneration = 0
	st.ContainerID = ""
	st.Operation = nil
	if err := envstate.Save(id, st); err != nil {
		return err
	}
	pruneWorkspaceSnapshots(id, progress)
	return nil
}

// RemoveWorkspace removes every container of the workspace (including
// containers from earlier Agentbox versions), their run directories, the
// workspace's saved-change images and its environment state. HOME, the
// grant file and the registry entry are not touched. It takes the
// maintenance and provisioning locks and refuses while a session is active
// or a maintenance operation is unfinished.
func RemoveWorkspace(root, profile string, progress io.Writer) error {
	if profile == "" {
		profile = workspace.DefaultProfile
	}
	id := workspace.ID(root, profile)
	unlockM, err := LockExclusive(id)
	if err != nil {
		return err
	}
	defer unlockM()
	unlockP, err := lockProvision(id)
	if err != nil {
		return err
	}
	defer unlockP()
	if err := CheckWritable(id); err != nil {
		return err
	}
	st, err := envstate.Load(id)
	if err != nil {
		return err
	}
	if st != nil && st.Operation != nil {
		return pendingOperationError(st)
	}
	infos, err := ListWorkspace(id)
	if err != nil {
		return err
	}
	sort.Slice(infos, func(i, j int) bool { return infos[i].Name < infos[j].Name })
	if _, err := Find(id); errors.Is(err, ErrActiveMissing) {
		fmt.Fprintln(progress, "agentbox: the container was removed outside Agentbox; clearing workspace state")
	}
	for _, c := range infos {
		if held, err := heldExecLocks(c); err != nil {
			return err
		} else if len(held) > 0 {
			return ErrActiveExec
		}
	}
	for _, c := range infos {
		if err := Remove(c.ID); err != nil && !noSuchContainer(err) {
			return err
		}
		fmt.Fprintf(progress, "agentbox: removed container %s\n", c.Name)
		removeRunDir(c.RunDir(), "", progress)
	}
	if st != nil {
		for _, g := range st.Generations {
			removeRunDir(legacyRunDir(g), "", progress)
		}
	}
	_ = os.Remove(paths.WorkspaceRunRoot(id[:12]))
	if err := envstate.Remove(id); err != nil {
		return err
	}
	pruneWorkspaceSnapshots(id, progress)
	return nil
}

// RemoveActive is RemoveWorkspace followed by the HOME retention notice.
func RemoveActive(root, profile string, progress io.Writer) error {
	if err := RemoveWorkspace(root, profile, progress); err != nil {
		return err
	}
	fmt.Fprintf(progress, "agentbox: CLI history is kept in %s; %s\n", homes.VolumeName, homes.PruneWarning)
	return nil
}

// PullImageAndRelease pulls the configured image and its environment
// manifest for upgrade. When the registry is unreachable but the image is
// present locally, upgrade continues with the local image after a warning.
func PullImageAndRelease(imageTag string, w io.Writer) error {
	present, perr := ImagePresent(imageTag)
	if err := PullImage(imageTag, w); err != nil {
		if perr != nil || !present {
			return fmt.Errorf("pull %s: %w", imageTag, err)
		}
		fmt.Fprintf(w, "agentbox: warning: cannot pull %s (%v); using the local image\n", imageTag, err)
		if loadErr := checkCachedRelease(imageTag); loadErr != nil {
			return loadErr
		}
		return nil
	}
	if err := PullRelease(imageTag, w); err != nil {
		// Unversioned and local images have no environment manifest.
		if ImageVersion(imageTag).Versioned() {
			return err
		}
		fmt.Fprintf(w, "agentbox: environment manifest not available for %s: %v\n", imageTag, err)
	}
	return nil
}

func checkCachedRelease(imageTag string) error {
	if !ImageVersion(imageTag).Versioned() {
		return nil
	}
	if _, err := loadRelease(imageTag); err != nil {
		return err
	}
	return nil
}
