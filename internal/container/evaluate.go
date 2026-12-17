package container

import (
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/KeithCoreDumped/agentbox/internal/auxfiles"
	"github.com/KeithCoreDumped/agentbox/internal/envstate"
	"github.com/KeithCoreDumped/agentbox/internal/envver"
	"github.com/KeithCoreDumped/agentbox/internal/fslock"
	"github.com/KeithCoreDumped/agentbox/internal/grants"
	"github.com/KeithCoreDumped/agentbox/internal/homes"
	"github.com/KeithCoreDumped/agentbox/internal/paths"
	"github.com/KeithCoreDumped/agentbox/internal/platform"
	"github.com/KeithCoreDumped/agentbox/internal/workspace"
)

type Finding struct {
	Blocked bool
	Message string
}

// Assessment is shared by status, doctor, provisioning and maintenance.
// Evaluation only reads local metadata and Docker inspect results.
//
// Each finding names exactly one command: Upgrade means `agentbox upgrade` has work (new revision, epoch,
// helper protocol, image files, state migration); Rebuild marks the
// cross-epoch case of it; GrantApply means the container differs from the
// grant or from host-derived resources and `agentbox grant apply` replaces
// it; Migrate means state from an earlier Agentbox version.
type Assessment struct {
	Container                                   *Info
	State                                       *envstate.File
	Applied, Target                             envver.Version
	Findings                                    []Finding
	Blocked, Upgrade, GrantApply, Rebuild, Busy bool
	Migrate                                     bool
	// Unknown is set when the applied environment cannot be determined
	// (for example the active container was removed outside Agentbox);
	// Applied and Target are then meaningless.
	Unknown string
}

func (a *Assessment) add(blocked bool, message string) {
	a.Findings = append(a.Findings, Finding{blocked, message})
	a.Blocked = a.Blocked || blocked
}
func (a Assessment) Messages() string {
	var ss []string
	for _, f := range a.Findings {
		if f.Blocked {
			ss = append(ss, f.Message)
		}
	}
	return strings.Join(ss, "; ")
}

// UpgradeHint is the single-line session notice for usable workspaces
// with pending maintenance.
func (a Assessment) UpgradeHint() string {
	switch {
	case a.Upgrade && a.GrantApply:
		return "workspace has pending changes; run `agentbox upgrade` and `agentbox grant apply`"
	case a.GrantApply:
		return "the container differs from the workspace grant; run `agentbox grant apply`"
	}
	return "workspace has pending changes; run `agentbox upgrade`"
}

// Pending reports whether the session notice applies.
func (a Assessment) Pending() bool { return a.Upgrade || a.GrantApply }

func AppliedProtocol(c Info) (int, error) {
	st, err := envstate.Load(c.WorkspaceID())
	if err != nil {
		return 0, err
	}
	if st != nil && st.HelperProtocol > 0 {
		return st.HelperProtocol, nil
	}
	n, _ := strconv.Atoi(c.Labels[LabelHelperProtocol])
	return n, nil
}

// ErrNewerCLIRequired marks images or containers whose helper protocol
// is newer than this CLI understands.
var ErrNewerCLIRequired = errors.New("requires a newer Agentbox CLI; install a newer CLI")

func RequireLocalImage(image string) error {
	if err := requirePresentImage(image); err != nil {
		return err
	}
	p, err := ImageAuxProtocol(image)
	if err != nil {
		return fmt.Errorf("target image unavailable: %w; run `agentbox upgrade` to pull it", err)
	}
	if p > auxfiles.ProtocolVersion {
		return fmt.Errorf("image: %w", ErrNewerCLIRequired)
	}
	if p < auxfiles.ProtocolVersion {
		return fmt.Errorf("target image helper is incompatible; run `agentbox upgrade` to pull a compatible image")
	}
	return nil
}
func Evaluate(root, profile, image string) Assessment {
	id := workspace.ID(root, profile)
	st, err := envstate.Load(id)
	if err != nil {
		a := Assessment{Unknown: "environment state cannot be read"}
		a.add(true, err.Error())
		return a
	}
	c, err := Find(id)
	if err != nil {
		a := Assessment{State: st, Unknown: "active container cannot be resolved"}
		if st != nil && st.Operation != nil {
			// An interrupted replacement may have removed the old
			// container already; resuming it is the fix.
			a.add(true, pendingOperationError(st).Error())
			return a
		}
		a.add(true, err.Error())
		if errors.Is(err, ErrActiveMissing) {
			a.Unknown = "container is missing"
		}
		return a
	}
	a := EvaluateExisting(root, profile, image, c, st)
	// Proxy notes cost several docker calls; only status/doctor need them
	// here. Sessions collect them once in the shim.
	if c != nil {
		for _, note := range ProxyNotes(*c) {
			a.add(false, ProxyNoteMessage(note))
		}
	}
	return a
}
func EvaluateExisting(root, profile, image string, c *Info, st *envstate.File) Assessment {
	a := Assessment{Container: c, State: st, Target: ImageVersion(image)}
	cu, cuErr := containerUser()
	if cuErr != nil {
		a.add(false, fmt.Sprintf("container user: unknown: %v", cuErr))
	}
	g, grantErr := grants.LoadWithConda(root, profile, recordedCondaPrefix(c))
	grantInvalid := grantErr != nil
	if grantErr != nil {
		a.add(true, fmt.Sprintf("invalid grant: %v; fix the grant file and run `agentbox grant check`", grantErr))
	}
	// The same platform checks create runs before it writes a journal, so a
	// grant create would reject is never reported usable (also when the
	// container is not created yet).
	if grantErr == nil && (g.Network == "proxy" || g.UV) {
		// Rootless proxy is named before a missing [proxy] section; a
		// Docker mode query failure is only a note.
		err := checkRootlessNetwork(g.Network)
		var proxyErr *ProxyConfigError
		if err == nil {
			err = CheckGrantRequirements(g)
		} else if !errors.As(err, &proxyErr) {
			a.add(false, err.Error())
			err = nil
		}
		if err != nil {
			grantInvalid = true
			a.add(true, fmt.Sprintf("invalid grant: %v; run `agentbox grant check`", err))
		}
	}
	// pending reports a change that upgrade would apply. upgrade, reset and
	// every other maintenance command refuse an invalid grant before doing
	// anything, so while it is invalid the hint points at the grant instead.
	pending := func(blocked bool, change, hint string) {
		if grantInvalid {
			a.add(blocked, change+"; fix the workspace grant first (`agentbox grant check`)")
			return
		}
		a.add(blocked, change+"; "+hint)
	}

	imageReady, imageOld := false, false
	if p, err := ImageAuxProtocol(image); err != nil {
		if c != nil {
			a.add(false, "target image is not present locally; run `agentbox upgrade` to pull it")
		}
	} else if p > auxfiles.ProtocolVersion {
		a.add(true, "target image requires a newer Agentbox CLI; install a newer CLI")
	} else if p < auxfiles.ProtocolVersion {
		imageOld = true
		if c != nil {
			a.add(false, "target image helper is incompatible; run `agentbox upgrade` to pull a compatible image")
		}
	} else {
		imageReady = true
	}
	if st != nil {
		a.Applied = st.Version()
		if st.Operation != nil {
			a.add(true, pendingOperationError(st).Error())
		}
	}
	if c == nil {
		switch {
		case imageOld:
			a.add(true, "container not created and the local image helper is incompatible; run `agentbox upgrade` to pull a current image")
		case st != nil && st.Operation != nil:
			// Sessions refuse an open journal (an unfinished create
			// included); its hint above names the command instead.
		case imageReady:
			a.add(false, "container not created; it is created on the first claude/codex/grok or `agentbox exec` run")
		default:
			a.add(false, "container not created; the image is pulled when the container is created on the first claude/codex/grok or `agentbox exec` run")
		}
		return a
	}
	if legacy := legacyFindings(st, *c); len(legacy) > 0 {
		a.Migrate = true
		a.Upgrade = true
		for _, m := range legacy {
			a.add(false, m+"; run `agentbox upgrade`")
		}
	}
	if !c.SplitRun() {
		a.Migrate = true
		a.Upgrade = true
		pending(false, "host run directory needs private control-file isolation", "run `agentbox upgrade`")
	}
	if st == nil {
		a.Applied = c.Version()
	}
	if busy, err := fslock.Held(paths.MaintainLock(workspace.ID(root, profile))); err != nil {
		a.add(true, err.Error())
	} else if busy {
		a.Busy = true
		a.add(false, "workspace is busy; maintenance must wait until active sessions or operations end")
	}
	// Busy is informational; it blocks maintenance but ordinary sessions remain usable.
	if held, err := heldExecLocks(*c); err != nil {
		a.add(true, err.Error())
	} else if len(held) > 0 {
		a.Busy = true
		a.add(false, "active sessions; maintenance must wait until they end")
	}
	p, err := AppliedProtocol(*c)
	if err != nil {
		a.add(true, err.Error())
	} else if p > auxfiles.ProtocolVersion {
		a.add(true, "container helper requires a newer Agentbox CLI; install a newer CLI")
	} else if p < auxfiles.ProtocolVersion {
		a.Upgrade = true
		pending(p < auxfiles.MinRunnableProtocol, "container helper is incompatible", "run `agentbox upgrade`")
	}
	// An unversioned target that differs from the applied base, whether
	// the applied environment is versioned or not, is the cross case of
	// upgrade.
	if !a.Target.Versioned() && UnversionedTargetChanged(a.Applied, a.Target, st, ImageDigest(image)) {
		a.Upgrade = true
		a.Rebuild = true
		pending(false, "unversioned target image differs from the applied environment", "run `agentbox upgrade` (creates a new system environment; asks before discarding container changes)")
	}
	if a.Target.Versioned() && (!a.Applied.Versioned() || a.Target.Epoch > a.Applied.Epoch) {
		a.Upgrade = true
		a.Rebuild = true
		pending(false, fmt.Sprintf("new environment %s is available with a new system environment", a.Target), "run `agentbox upgrade` (asks before discarding container changes)")
	} else if a.Target.Epoch == a.Applied.Epoch && a.Target.Revision > a.Applied.Revision {
		a.Upgrade = true
		pending(false, fmt.Sprintf("environment %s is available", a.Target), "run `agentbox upgrade` (migrates in place; container changes are kept)")
	}
	if a.Applied.Versioned() && a.Target.Versioned() && (a.Target.Epoch < a.Applied.Epoch || (a.Target.Epoch == a.Applied.Epoch && a.Target.Revision < a.Applied.Revision)) {
		a.add(false, "configured environment is older than the applied environment; upgrade cannot downgrade it")
	}
	if grantErr == nil {
		if actual := c.GPUState(); actual == GPUUnknown {
			a.add(false, "current GPU request: unknown (Docker inspect lacks HostConfig)")
		}
		if GPUOn(c.GPUState()) {
			a.add(false, "GPU driver: "+GPUDriverState(*c))
		}
		if blocked, note := CUDAStateOf(*c, g).Note(); note != "" {
			a.add(blocked, note)
		}
		if createDrift(root, c, g, cu, cuErr) {
			a.GrantApply = true
		}
	}
	for _, n := range HomeNotes(*c) {
		if n == homes.NoteError {
			a.add(true, "invalid HOME layout; run `agentbox doctor`")
		} else if c.HomeLayout() != homes.LayoutVersion {
			a.add(true, "legacy shared HOME is not migrated; preserve/export its volume and follow https://github.com/KeithCoreDumped/agentbox/blob/main/docs/user/migration/fresh-install.md")
		}
	}
	if a.GrantApply {
		pending(false, "the container differs from the workspace grant or host resources", "run `agentbox grant apply` (keeps container changes)")
	}
	if grantErr == nil {
		// Network identity is fixed in place; it does not block sessions.
		for _, d := range identityDrift(*c, g) {
			a.GrantApply = true
			pending(false, "container "+d, "run `agentbox grant apply` (reconnects the network in place)")
		}
	}
	if len(HostnameNotes(*c)) > 0 {
		a.add(false, "hostname display differs; applied when the container is next replaced")
	}
	// Upgrade, GrantApply and Rebuild drive the session notice.
	if grantInvalid {
		a.Upgrade, a.Rebuild, a.GrantApply = false, false, false
	}
	// A running container's mounts are live. A stopped one whose bind
	// source is gone cannot start; report it with start's own message.
	if !c.Running() {
		if err := checkBindSources(*c); err != nil {
			a.add(true, err.Error())
		}
	}
	return a
}
func atoi(s string) int {
	n, _ := strconv.Atoi(s)
	return n
}

func protocolFromLabels(labels map[string]string) int {
	n, _ := strconv.Atoi(labels[LabelHelperProtocol])
	return n
}
func mountMode(mode string) string {
	if mode == "" {
		return "rw"
	}
	return mode
}

// createDrift reports whether c's creation parameters differ from what a
// container created now from g would get: GPU request, grant digest,
// replaced mount sources, container user, init, HOME, devices and their
// groups, and the planned mount set (including the recorded conda, CUDA
// and uv Python mounts).
func createDrift(root string, c *Info, g grants.Grant, cu string, cuErr error) bool {
	if c.CapDrop != nil && !slices.Contains(*c.CapDrop, "MKNOD") && !slices.Contains(*c.CapDrop, "CAP_MKNOD") {
		return true
	}
	if actual := c.GPUState(); actual != GPUUnknown && actual != ExpectedGPU(g) {
		return true
	}
	if grants.Digest(g) != c.GrantsDigest() || len(grants.ReplacedMounts(c.RunDir())) > 0 {
		return true
	}
	_, home, err := platform.HostUser()
	if err != nil {
		return false
	}
	wanted := plannedMounts(g, root, c.RunDir(), home)
	if g.Conda {
		wanted = append(wanted, recordedCondaMounts(c)...)
	}
	wanted = append(wanted, recordedCUDAMounts(c)...)
	if g.UV {
		wanted = append(wanted, recordedUVPythonMount(c)...)
	}
	if cuErr == nil && c.User != nil && *c.User != cu {
		return true
	}
	if c.Init != nil && !*c.Init {
		return true
	}
	if c.Env != nil {
		found := false
		for _, kv := range c.Env {
			if kv == "HOME="+home {
				found = true
			}
		}
		if !found {
			return true
		}
	}
	if c.Devices != nil {
		if len(*c.Devices) != len(g.Devices) {
			return true
		}
		for _, d := range g.Devices {
			found := false
			for _, have := range *c.Devices {
				if have.PathOnHost == d.Path && have.PathInContainer == d.Path && have.CgroupPermissions == "rwm" {
					found = true
				}
			}
			if !found {
				return true
			}
		}
		for _, want := range deviceGroups(g.Devices) {
			found := false
			for _, gid := range c.GroupAdd {
				if gid == strconv.Itoa(want) {
					found = true
				}
			}
			if !found {
				return true
			}
		}
	}
	for _, have := range c.LiveMounts() {
		found := false
		for _, want := range wanted {
			if have.Destination == want.Destination {
				found = true
			}
		}
		if !found {
			return true
		}
	}
	for _, want := range wanted {
		found := false
		for _, have := range c.LiveMounts() {
			if want.Destination == have.Destination && want.Source == have.Source && mountMode(want.Mode) == mountMode(have.Mode) {
				found = true
				break
			}
		}
		if !found {
			return true
		}
	}
	return false
}
