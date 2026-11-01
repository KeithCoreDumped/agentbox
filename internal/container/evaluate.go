package container

import (
	"errors"
	"fmt"
	"io"
	"sort"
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
type Assessment struct {
	Container                                 *Info
	State                                     *envstate.File
	Applied, Target                           envver.Version
	Findings                                  []Finding
	Blocked, Upgrade, Recreate, Rebuild, Busy bool
	Retained, Snapshots                       int
	Bytes                                     int64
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
// with pending changes; it names the flag upgrade will require.
func (a Assessment) UpgradeHint() string {
	if a.Rebuild {
		return "workspace has pending changes; run `agentbox upgrade --rebuild` (writable layer will not be merged)"
	}
	return "workspace has pending changes; run `agentbox upgrade`"
}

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
	p, err := ImageAuxProtocol(image)
	if err != nil {
		return fmt.Errorf("target image unavailable: %w; run `agentbox upgrade` to pull it", err)
	}
	if p > auxfiles.ProtocolVersion {
		return fmt.Errorf("image: %w", ErrNewerCLIRequired)
	}
	if p < auxfiles.ProtocolVersion {
		return fmt.Errorf("target image helper is incompatible; run `agentbox upgrade` to pull a current image")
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
		a.add(true, err.Error())
		if errors.Is(err, ErrActiveMissing) {
			a.Unknown = "active container is missing"
			var retained []string
			if st != nil {
				for k := range st.Generations {
					if k != strconv.Itoa(st.ActiveGeneration) {
						retained = append(retained, k)
					}
				}
			}
			if len(retained) > 0 {
				sort.Slice(retained, func(i, j int) bool { return atoi(retained[i]) < atoi(retained[j]) })
				a.add(false, fmt.Sprintf("old containers (generations %s) remain; `agentbox reset` replaces them", strings.Join(retained, ", ")))
			}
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
	if st != nil {
		for k, g := range st.Generations {
			if k != strconv.Itoa(st.ActiveGeneration) {
				a.Bytes += containerSize(g.ContainerID)
			}
		}
	}
	if st != nil {
		seen := map[string]bool{}
		active, _ := st.Active()
		for k, g := range st.Generations {
			if k == strconv.Itoa(st.ActiveGeneration) || g.SnapshotImageID == "" || g.SnapshotImageID == active.SnapshotImageID || seen[g.SnapshotImageID] {
				continue
			}
			seen[g.SnapshotImageID] = true
			a.Bytes += imageSize(g.SnapshotImageID)
		}
		a.Snapshots = len(seen)
	}
	if scan, err := orphanSnapshots(id); err != nil {
		a.add(false, fmt.Sprintf("cannot inspect orphan snapshots: %v", err))
	} else {
		a.Snapshots += len(scan.Orphans)
		for _, snap := range scan.Orphans {
			a.Bytes += imageSize(snap)
		}
		if note := scan.undeterminedNote(); note != "" {
			a.add(false, note)
		}
	}
	if a.Retained > 0 || a.Snapshots > 0 {
		a.add(false, fmt.Sprintf("reclaimable: %d generations, %d snapshots, %d logical bytes including snapshot layers (shared layers may be counted more than once); run `agentbox prune`", a.Retained, a.Snapshots, a.Bytes))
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
		a.add(true, fmt.Sprintf("invalid grant: %v; fix the grant file and run `agentbox config check`", grantErr))
	}
	if grantErr == nil && g.Network == "proxy" {
		if err := checkRootlessNetwork(g.Network); err != nil {
			var proxyErr *ProxyConfigError
			if errors.As(err, &proxyErr) {
				grantInvalid = true
				a.add(true, fmt.Sprintf("invalid grant: %v; run `agentbox config check`", err))
			} else {
				a.add(false, err.Error())
			}
		} else if err := CheckGrantRequirements(g); err != nil {
			grantInvalid = true
			a.add(true, fmt.Sprintf("invalid grant: %v; run `agentbox config check`", err))
		}
	}
	// pending reports a change that upgrade would apply. upgrade, reset and
	// every other maintenance command refuse an invalid grant before doing
	// anything, so while it is invalid the hint points at the grant instead.
	pending := func(blocked bool, change, hint string) {
		if grantInvalid {
			a.add(blocked, change+"; fix the workspace grant first (`agentbox config check`)")
			return
		}
		a.add(blocked, change+"; "+hint)
	}

	imageReady, imageOld := false, false
	if p, err := ImageAuxProtocol(image); err != nil {
		if c != nil {
			a.add(false, "target image is not present locally; `agentbox upgrade` pulls it")
		}
	} else if p > auxfiles.ProtocolVersion {
		a.add(true, "target image requires a newer Agentbox CLI; install a newer CLI")
	} else if p < auxfiles.ProtocolVersion {
		imageOld = true
		if c != nil {
			a.add(false, "target image helper is incompatible; `agentbox upgrade` pulls a current image")
		}
	} else {
		imageReady = true
	}
	if st != nil {
		a.Applied = st.Version()
		if st.Operation != nil {
			a.add(true, pendingOperationError(st).Error())
		}
		snaps := map[string]bool{}
		for k, g := range st.Generations {
			if k == strconv.Itoa(st.ActiveGeneration) {
				continue
			}
			a.Retained++
			if g.SnapshotImageID != "" {
				snaps[g.SnapshotImageID] = true
			}

		}
		a.Snapshots = len(snaps)
	}
	if c == nil {
		if imageReady {
			a.add(false, "container not created; it is created on the first claude/codex/grok or `agentbox exec` run")
		} else if imageOld {
			a.add(true, "container not created and the local image helper is incompatible; run `agentbox upgrade` to pull a current image")
		} else {
			a.add(false, "container not created; the image is pulled when the container is created on the first claude/codex/grok or `agentbox exec` run")
		}
		return a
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
	if held, err := heldExecLocks(c.Name); err != nil {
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
		pending(true, "container helper is incompatible", "run `agentbox upgrade`")
	}
	if st != nil && !a.Applied.Versioned() && !a.Target.Versioned() && st.BaseImageDigest != "" {
		if targetID := ImageDigest(image); targetID != "" && targetID != st.BaseImageDigest {
			a.Upgrade = true
			a.Rebuild = true
			pending(false, "unversioned target image changed", "run `agentbox upgrade --rebuild`; writable layer will not be merged; previous generation is retained")
		}
	}
	if a.Target.Versioned() && (!a.Applied.Versioned() || a.Target.Epoch > a.Applied.Epoch) {
		a.Upgrade = true
		a.Rebuild = true
		pending(false, "environment requires a rebuild", "run `agentbox upgrade --rebuild`; writable layer will not be merged; previous generation is retained")
	} else if a.Target.Epoch == a.Applied.Epoch && a.Target.Revision > a.Applied.Revision {
		a.Upgrade = true
		pending(false, "compatible environment upgrade available", "run `agentbox upgrade`; container modifications are preserved")
	}
	if a.Applied.Versioned() && a.Target.Versioned() && (a.Target.Epoch < a.Applied.Epoch || (a.Target.Epoch == a.Applied.Epoch && a.Target.Revision < a.Applied.Revision)) {
		a.add(false, "configured environment is older than the applied environment; upgrade cannot downgrade it")
	}
	if grantErr == nil {
		if actual := c.GPUState(); actual == GPUUnknown {
			a.add(false, "current GPU request: unknown (Docker inspect lacks HostConfig)")
		} else if actual != ExpectedGPU(g.GPU) {
			a.Recreate = true
		}
		if c.GPUState() == GPUAll {
			a.add(false, "GPU driver: "+GPUDriverState(*c))
		}
		if blocked, note := CUDAStateOf(*c, g).Note(); note != "" {
			a.add(blocked, note)
		}

		if grants.Digest(g) != c.GrantsDigest() || len(grants.ReplacedMounts(paths.RunDir(c.Name))) > 0 {
			a.Recreate = true
		}
		if _, home, err := platform.HostUser(); err == nil {
			wanted := plannedMounts(g, root, paths.RunDir(c.Name), home)
			if g.Conda {
				wanted = append(wanted, recordedCondaMounts(c)...)
			}
			wanted = append(wanted, recordedCUDAMounts(c)...)
			if g.UV {
				wanted = append(wanted, recordedUVPythonMount(c)...)
			}
			if cuErr == nil && c.User != nil && *c.User != cu {
				a.Recreate = true
			}
			if c.Init != nil && !*c.Init {
				a.Recreate = true
			}
			if c.Env != nil {
				found := false
				for _, kv := range c.Env {
					if kv == "HOME="+home {
						found = true
					}
				}
				if !found {
					a.Recreate = true
				}
			}
			if c.Devices != nil {
				if len(*c.Devices) != len(g.Devices) {
					a.Recreate = true
				}
				for _, d := range g.Devices {
					found := false
					for _, have := range *c.Devices {
						if have.PathOnHost == d.Path && have.PathInContainer == d.Path && have.CgroupPermissions == "rwm" {
							found = true
						}
					}
					if !found {
						a.Recreate = true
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
						a.Recreate = true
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
					a.Recreate = true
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
					a.Recreate = true
				}
			}
		}
	}
	for _, n := range HomeNotes(*c) {
		if n == homes.NoteError {
			a.add(true, "invalid HOME layout; run `agentbox doctor`")
		} else if c.HomeLayout() != homes.LayoutVersion {
			a.add(true, "legacy shared HOME is not migrated; preserve/export its volume and follow docs/install-fresh.md")
		}
	}
	if a.Recreate {
		a.Upgrade = true
		pending(false, "creation parameters changed", "run `agentbox upgrade`; writable layer is saved in a snapshot and previous generation is retained; new mounts may require --allow-shadow")
	}
	if len(HostnameNotes(*c)) > 0 {
		a.add(false, "hostname display differs; applied with the next necessary new generation")
	}
	// Upgrade and Rebuild drive the session upgrade notice.
	if grantInvalid {
		a.Upgrade, a.Rebuild = false, false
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

func containerSize(id string) int64 {
	if id == "" {
		return 0
	}
	out, err := runDocker("inspect", "--size", "--format", "{{.SizeRw}}", id)
	if err != nil {
		return 0
	}
	n, _ := strconv.ParseInt(strings.TrimSpace(string(out)), 10, 64)
	return n
}

func protocolFromLabels(labels map[string]string) int {
	n, _ := strconv.Atoi(labels[LabelHelperProtocol])
	return n
}
func reportRetained(id string, w io.Writer) {
	c, err := Find(id)
	if err != nil || c == nil {
		return
	}
	a := Evaluate(c.Workspace(), c.Profile(), c.Image)
	if a.Retained > 0 || a.Snapshots > 0 {
		fmt.Fprintf(w, "agentbox: retained %d generations, %d snapshots, %d logical bytes including snapshot layers (shared layers may be counted more than once); run `agentbox prune` to reclaim\n", a.Retained, a.Snapshots, a.Bytes)
	}
}

func mountMode(mode string) string {
	if mode == "" {
		return "rw"
	}
	return mode
}
