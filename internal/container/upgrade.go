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
	"github.com/KeithCoreDumped/agentbox/internal/workspace"
)

// UpgradeOptions selects compatible migration vs epoch rebuild.
type UpgradeOptions struct {
	Rebuild             bool
	Retry               bool
	AllowShadow         bool
	OverwriteComponents bool
}

// Upgrade applies a compatible revision migration, or an explicit
// cross-epoch rebuild when Rebuild is set.
func Upgrade(root, profile, imageTag string, opts UpgradeOptions, progress io.Writer) (*Info, error) {
	if err := checkWorkspaceDaemon(root, profile); err != nil {
		return nil, err
	}
	if profile == "" {
		profile = workspace.DefaultProfile
	}
	id := workspace.ID(root, profile)
	unlockM, err := LockExclusive(id)
	if err != nil {
		return nil, err
	}
	defer unlockM()
	unlockP, err := lockProvision(id)
	if err != nil {
		return nil, err
	}
	defer unlockP()
	if err := envstate.Migrate(id); err != nil {
		return nil, err
	}
	st, err := envstate.Load(id)
	if err != nil {
		return nil, err
	}
	if st != nil && st.Operation != nil {
		switch st.Operation.Kind {
		case envstate.OpUpgrade, envstate.OpRecreate, envstate.OpRebuild:
		default:
			return nil, pendingOperationError(st)
		}
	}
	if st != nil && st.Operation != nil && st.Operation.TargetImage != "" {
		imageTag = st.Operation.TargetImage
	}
	if err := RequireLocalImage(imageTag); err != nil {
		return nil, err
	}
	// Freeze the local image ID for every step in this invocation and retries.
	pinned := ImageDigest(imageTag)
	if pinned == "" {
		return nil, fmt.Errorf("target image missing; run `agentbox upgrade` to pull it")
	}
	// Resolve/cache the manifest using the configured reference before pinning.
	var man *release.Manifest
	if st != nil && st.Operation != nil {
		if st.Operation.Kind == envstate.OpUpgrade && st.Operation.MigrationID != "helper" {
			man, err = manifestForRetry(st, nil)
		}
	} else {
		man, err = loadRelease(imageTag)
	}
	if err != nil {
		return nil, err
	}
	// Validate the current grant before any maintenance, including a no-op
	// version upgrade. Evaluation alone can turn an invalid grant into findings
	// without requesting a recreate, which must not report upgrade success.
	currentContainer, err := Find(id)
	if err != nil {
		return nil, err
	}
	if _, err := CheckWorkspaceGrant(root, profile, currentContainer); err != nil {
		return nil, err
	}
	// Revoke GPU authorization before migrations that may need to start the
	// source container. Snapshotting a stopped container does not require its
	// NVIDIA hook to work, and the new generation retains the applied version
	// until ordinary helper/component migration succeeds.
	if st == nil || st.Operation == nil {
		current, findErr := Find(id)
		if findErr != nil {
			return nil, findErr
		}
		if current != nil && !current.Running() && current.GPUState() == GPUAll {
			g, grantErr := grants.LoadWithConda(root, profile, recordedCondaPrefix(current))
			if grantErr != nil {
				return nil, grantErr
			}
			if !g.GPU {
				fmt.Fprintln(progress, "agentbox: revoking GPU authorization in a snapshot generation before environment migration")
				if _, err := recreateLocked(root, profile, id, pinned, RecreateOptions{AllowShadow: opts.AllowShadow}, progress); err != nil {
					return nil, err
				}
			}
		}
	}
	c, err := upgradeLocked(root, profile, id, pinned, opts, progress, man)
	if err != nil {
		return nil, err
	}
	st, err = envstate.Load(id)
	if err != nil {
		return nil, err
	}
	a := EvaluateExisting(root, profile, pinned, c, st)
	if a.Recreate || (opts.Rebuild && cudaRebuild(root, profile, c)) {
		c, err = recreateLocked(root, profile, id, pinned, RecreateOptions{AllowShadow: opts.AllowShadow}, progress)
	}
	if err == nil {
		if perr := prepareToolMountPoints(id, pinned); perr != nil {
			fmt.Fprintf(progress, "agentbox: warning: %v\n", perr)
		}
		reportRetained(id, progress)
	}
	return c, err
}

func upgradeLocked(root, profile, id, imageTag string, opts UpgradeOptions, progress io.Writer, man *release.Manifest) (*Info, error) {
	c, err := Find(id)
	if err != nil {
		return nil, err
	}
	if c == nil {
		return nil, fmt.Errorf("no container for %s", root)
	}
	if c.HomeLayout() != homes.LayoutVersion {
		return nil, fmt.Errorf("legacy shared HOME is not migrated; preserve its volume and follow docs/install-fresh.md")
	}
	p, err := AppliedProtocol(*c)
	if err != nil {
		return nil, err
	}
	if p > auxfiles.ProtocolVersion {
		return nil, fmt.Errorf("container helper requires a newer Agentbox CLI; install a newer CLI")
	}
	held, err := heldExecLocks(c.Name)
	if err != nil {
		return nil, err
	}
	if len(held) > 0 {
		return nil, ErrActiveExec
	}
	st, err := envstate.Load(id)
	if err != nil {
		return nil, err
	}
	if st == nil {
		st = stateFromContainer(*c, imageTag)
	}

	if st.Operation != nil {
		switch st.Operation.Kind {
		case envstate.OpUpgrade:
			opts.Retry = true
			if st.Operation.MigrationID == "helper" {
				if err := upgradeHelper(id, imageTag, c, st, progress); err != nil {
					return nil, failMaintenance(id, st, nil, false, err)
				}
				st.Operation = nil
				if err := envstate.Save(id, st); err != nil {
					return nil, err
				}
				return c, nil
			}
			return retryUpgrade(root, profile, id, imageTag, *c, st, opts, progress)
		case envstate.OpRecreate:
			return recreateLocked(root, profile, id, imageTag, RecreateOptions{AllowShadow: opts.AllowShadow}, progress)
		case envstate.OpRebuild:
			st.Operation.AllowShadow = st.Operation.AllowShadow || opts.AllowShadow
			if !opts.Rebuild {
				return nil, pendingOperationError(st)
			}
			return resumeRebuild(root, profile, id, imageTag, *c, st, progress)
		default:
			return nil, pendingOperationError(st)
		}
	}
	if opts.Retry {
		return nil, fmt.Errorf("no upgrade to retry")
	}

	current := st.Version()
	if !current.Versioned() {
		current = c.Version()
	}

	target := ImageVersion(imageTag)
	if man != nil {
		target = man.Version()
	}

	if !target.Versioned() && !current.Versioned() {
		if st.BaseImageDigest != "" && st.BaseImageDigest != imageTag {
			if !opts.Rebuild {
				return nil, fmt.Errorf("unversioned target image changed; run `agentbox upgrade --rebuild`; old writable layer will not be merged")
			}
			g, err := prepareCreate(root, profile, imageTag, progress)
			if err != nil {
				return nil, err
			}
			if err := checkRecreateShadow(*c, g, root, opts.AllowShadow); err != nil {
				return nil, err
			}
			return rebuildLocked(root, profile, id, imageTag, *c, st, target, opts.AllowShadow, progress)
		}
		if err := upgradeHelper(id, imageTag, c, st, progress); err != nil {
			return nil, err
		}
		return c, nil
	}
	if !current.Versioned() || !target.Versioned() {
		if !opts.Rebuild {
			return nil, fmt.Errorf("image is %s; switching to a published GHCR environment requires `agentbox upgrade --rebuild`", envver.Unversioned)
		}
		g, err := prepareCreate(root, profile, imageTag, progress)
		if err != nil {
			return nil, err
		}
		if err := checkRecreateShadow(*c, g, root, opts.AllowShadow); err != nil {
			return nil, err
		}
		return rebuildLocked(root, profile, id, imageTag, *c, st, target, opts.AllowShadow, progress)
	}
	if target.Epoch < current.Epoch || (target.Epoch == current.Epoch && target.Revision < current.Revision) {
		return nil, fmt.Errorf("target %s is behind current %s", target, current)
	}
	if target.Epoch > current.Epoch {
		if !opts.Rebuild {
			return nil, fmt.Errorf("breaking environment upgrade %s -> %s requires `agentbox upgrade --rebuild`", current, target)
		}
		g, err := prepareCreate(root, profile, imageTag, progress)
		if err != nil {
			return nil, err
		}
		if err := checkRecreateShadow(*c, g, root, opts.AllowShadow); err != nil {
			return nil, err
		}
		return rebuildLocked(root, profile, id, imageTag, *c, st, target, opts.AllowShadow, progress)
	}
	if target.Revision == current.Revision {
		if err := upgradeHelper(id, imageTag, c, st, progress); err != nil {
			return nil, err
		}
		fmt.Fprintf(progress, "agentbox: already at %s\n", current)
		if !c.Running() && !EvaluateExisting(root, profile, imageTag, c, st).Recreate && !(opts.Rebuild && cudaRebuild(root, profile, c)) {
			if err := Start(c.ID); err != nil {
				return nil, err
			}
			c.State = "running"
		}
		return c, nil
	}
	if man == nil {
		return nil, fmt.Errorf("no environment manifest for %s; run `agentbox upgrade` to pull it", target)
	}
	chain, err := migrate.Chain(man.Migrations, current.Revision, target.Revision)
	if err != nil {
		return nil, err
	}
	return runUpgrade(root, profile, id, imageTag, *c, st, man, chain, current, target, opts, progress)
}

func retryUpgrade(root, profile, id, imageTag string, c Info, st *envstate.File, opts UpgradeOptions, progress io.Writer) (*Info, error) {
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
	opts.OverwriteComponents = opts.OverwriteComponents || st.Operation.OverwriteComponents
	current := envver.Version{Epoch: st.CompatEpoch, Revision: from}
	if st.Operation.SourceEpoch != 0 {
		current.Epoch = st.Operation.SourceEpoch
	}
	target := envver.Version{Epoch: st.Operation.TargetEpoch, Revision: to}
	if target.Epoch == 0 {
		target.Epoch = st.CompatEpoch
	}
	return runUpgrade(root, profile, id, imageTag, c, st, man, chain, current, target, opts, progress)
}

func runUpgrade(root, profile, id, imageTag string, c Info, st *envstate.File, man *release.Manifest, chain []release.Migration, current, target envver.Version, opts UpgradeOptions, progress io.Writer) (*Info, error) {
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
		if opts.OverwriteComponents {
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
			OverwriteComponents: opts.OverwriteComponents,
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
	drop := func() { auxfiles.DropCachedProtocol(paths.RunDir(c.Name)) }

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
			_, err := migrate.RunStep(step, execStep, copyFn, drop, opts.OverwriteComponents, want, completed[key])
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
		if err := writeRunMetadata(paths.RunDir(c.Name), root, profile, id, st.BaseImage, c.Generation(), st.Version(), source); err != nil {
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
	if err := writeRunMetadata(paths.RunDir(c.Name), root, profile, id, st.BaseImage, c.Generation(), target, source); err != nil {
		return nil, err
	}
	fmt.Fprintf(progress, "agentbox: environment is %s; container was not rebuilt\n", target)
	return &c, nil
}

func rebuildLocked(root, profile, id, imageTag string, old Info, st *envstate.File, target envver.Version, allowShadow bool, progress io.Writer) (*Info, error) {
	if op, err := existingOperation(st, envstate.OpRebuild); err != nil {
		return nil, err
	} else if op != nil {
		return resumeRebuild(root, profile, id, imageTag, old, st, progress)
	}
	if _, err := prepareCreate(root, profile, imageTag, progress); err != nil {
		return nil, err
	}
	gen := st.AllocateGeneration()
	name := workspace.GenerationName(root, profile, gen)
	wasRunning := old.Running()
	st.Operation = &envstate.Operation{
		Kind:                envstate.OpRebuild,
		AllowShadow:         allowShadow,
		TargetImage:         imageTag,
		Status:              envstate.StatusInProgress,
		Phase:               envstate.PhaseStopping,
		SourceGeneration:    old.Generation(),
		CandidateGeneration: gen,
		CandidateName:       name,
		OldRunning:          wasRunning,
		SourceEpoch:         st.CompatEpoch,
		SourceRevision:      st.Revision,
		TargetEpoch:         target.Epoch,
		TargetRevision:      target.Revision,
	}
	if err := envstate.Save(id, st); err != nil {
		return nil, err
	}
	return resumeRebuild(root, profile, id, imageTag, old, st, progress)
}

func resumeRebuild(root, profile, id, imageTag string, old Info, st *envstate.File, progress io.Writer) (*Info, error) {
	op := st.Operation
	wasRunning := op.OldRunning
	gen := op.CandidateGeneration
	name := op.CandidateName
	target := envver.Version{Epoch: op.TargetEpoch, Revision: op.TargetRevision}
	g, err := prepareCreate(root, profile, imageTag, progress)
	if err != nil {
		return nil, failMaintenance(id, st, &old, wasRunning, err)
	}
	if err := checkRecreateShadow(old, g, root, op.AllowShadow); err != nil {
		return nil, failMaintenance(id, st, &old, wasRunning, err)
	}

	if !phaseAtLeast(op, envstate.PhaseCreating) {
		if err := setOpPhase(id, st, envstate.PhaseStopping); err != nil {
			return nil, err
		}
		if old.Running() {
			if err := Stop(old.ID); err != nil {
				return nil, failMaintenance(id, st, &old, wasRunning, err)
			}
		}
		if err := setOpPhase(id, st, envstate.PhaseCreating); err != nil {
			return nil, failMaintenance(id, st, &old, wasRunning, err)
		}
	} else if err := stopOldForResume(id, st, &old, wasRunning); err != nil {
		return nil, err
	}

	fmt.Fprintf(progress, "agentbox: rebuilding %s at %s; previous generation %d is kept for rollback\n", name, target, old.Generation())
	digest := ImageDigest(imageTag)
	source := metadataSource(target, "")
	o, err := newCreateOpts(root, profile, id, imageTag, digest, name, gen, target, source, "", g)
	if err != nil {
		return nil, failMaintenance(id, st, &old, wasRunning, err)
	}
	candidate, err := ensureCandidate(st, o, progress)
	if err != nil {
		return nil, failMaintenance(id, st, &old, wasRunning, err)
	}
	if err := setOpPhase(id, st, envstate.PhaseSwitching); err != nil {
		return nil, failMaintenance(id, st, &old, wasRunning, err)
	}
	if err := commitActive(id, st, gen, candidate, o); err != nil {
		return nil, failMaintenance(id, st, &old, wasRunning, err)
	}
	return candidate, nil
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
	return nil, fmt.Errorf("local environment manifest is missing or does not match target image; run `agentbox upgrade` to pull it")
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
	} else if _, err := runDocker("create", "--name", tmpName, "--label", "io.agentbox.helper-source="+containerName, "--label", "io.agentbox.helper-image="+srcImage, srcImage, "true"); err != nil {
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
	guestTmp := "/tmp/agentbox-exec.new"
	if _, err := runDocker("cp", hostPath, containerName+":"+guestTmp); err != nil {
		return fmt.Errorf("copy helper into container: %w", err)
	}
	script := `set -eu
dest=$1; source=$2; want=$3
dir=$(dirname "$dest")
tmp=$(mktemp "$dir/.agentbox-exec.XXXXXXXX")
trap 'rm -f "$tmp"' EXIT
cp "$source" "$tmp"
chmod 0755 "$tmp"
test -s "$tmp"
actual=$(sha256sum "$tmp")
test "${actual%% *}" = "$want"
mv -f "$tmp" "$dest"
rm -f "$source"`
	if _, err := execRoot(containerName, []string{"sh", "-c", script, "sh", dest, guestTmp, want}); err != nil {
		return fmt.Errorf("install helper: %w", err)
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

// PullRelease pulls the companion env image and caches the manifest.
// Existing containers are not modified.
func PullRelease(imageTag string, w io.Writer) error {
	ref := release.EnvImageRef(imageTag)
	v := ImageVersion(imageTag)
	if v.Versioned() {
		name := strings.SplitN(imageTag, "@", 2)[0]
		if i := strings.LastIndexByte(name, ':'); i > strings.LastIndexByte(name, '/') {
			name = name[:i]
		}
		ref = strings.Replace(name, "agentbox-base", "agentbox-env", 1) + ":" + v.String()
	}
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
