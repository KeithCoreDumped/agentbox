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
	"path/filepath"
	"strings"

	"github.com/KeithCoreDumped/agentbox/internal/atomicfile"
	"github.com/KeithCoreDumped/agentbox/internal/auxfiles"
	"github.com/KeithCoreDumped/agentbox/internal/envstate"
	"github.com/KeithCoreDumped/agentbox/internal/envver"
	"github.com/KeithCoreDumped/agentbox/internal/migrate"
	"github.com/KeithCoreDumped/agentbox/internal/paths"
	"github.com/KeithCoreDumped/agentbox/internal/release"
	"github.com/KeithCoreDumped/agentbox/internal/workspace"
)

// UpgradeOptions selects compatible migration vs epoch rebuild.
type UpgradeOptions struct {
	Rebuild             bool
	Retry               bool
	OverwriteComponents bool
}

// Upgrade applies a compatible revision migration, or an explicit
// cross-epoch rebuild when Rebuild is set.
func Upgrade(root, profile, imageTag string, opts UpgradeOptions, progress io.Writer) (*Info, error) {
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
	return upgradeLocked(root, profile, id, imageTag, opts, progress)
}

func upgradeLocked(root, profile, id, imageTag string, opts UpgradeOptions, progress io.Writer) (*Info, error) {
	c, err := Find(id)
	if err != nil {
		return nil, err
	}
	if c == nil {
		return nil, fmt.Errorf("no container for %s", root)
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
			if !opts.Retry {
				return nil, pendingOperationError(st)
			}
			return retryUpgrade(root, profile, id, imageTag, *c, st, opts, progress)
		case envstate.OpRebuild:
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
	man, err := loadRelease(imageTag)
	if err != nil {
		return nil, err
	}
	target := ImageVersion(imageTag)
	if man != nil {
		target = man.Version()
	}

	if !current.Versioned() || !target.Versioned() {
		if !opts.Rebuild {
			return nil, fmt.Errorf("image is %s; switching to a published GHCR environment requires `agentbox upgrade --rebuild`", envver.Unversioned)
		}
		return rebuildLocked(root, profile, id, imageTag, *c, st, target, progress)
	}
	if target.Epoch < current.Epoch || (target.Epoch == current.Epoch && target.Revision < current.Revision) {
		return nil, fmt.Errorf("target %s is behind current %s", target, current)
	}
	if target.Epoch > current.Epoch {
		if !opts.Rebuild {
			return nil, fmt.Errorf("breaking environment upgrade %s -> %s requires `agentbox upgrade --rebuild`", current, target)
		}
		return rebuildLocked(root, profile, id, imageTag, *c, st, target, progress)
	}
	if target.Revision == current.Revision {
		fmt.Fprintf(progress, "agentbox: already at %s\n", current)
		if !c.Running() {
			if err := Start(c.ID); err != nil {
				return nil, err
			}
			c.State = "running"
		}
		return c, nil
	}
	if man == nil {
		return nil, fmt.Errorf("no environment manifest for %s; run `agentbox image update`", target)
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

	exec := func(argv []string) (string, error) {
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
			st.Operation.StepID = step.ID
			if err := envstate.Save(id, st); err != nil {
				return nil, err
			}
			want := ""
			if step.Component != "" && man.Components != nil {
				want = man.Components[step.Component].Version
			}
			_, err := migrate.RunStep(step, exec, copyFn, drop, opts.OverwriteComponents, want, completed[key])
			if err != nil {
				return nil, failMaintenance(id, st, nil, false, err)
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

func rebuildLocked(root, profile, id, imageTag string, old Info, st *envstate.File, target envver.Version, progress io.Writer) (*Info, error) {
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
	return &release.Manifest{
		SchemaVersion: release.SchemaVersion,
		CompatEpoch:   v.Epoch,
		Revision:      v.Revision,
		Components:    release.ComponentsFromLabels(labels),
	}, nil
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
	name := ref
	if i := strings.LastIndexByte(ref, ':'); i >= 0 {
		name = ref[:i]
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
	if _, err := runDocker("create", "--name", tmpName, srcImage, "true"); err != nil {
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
	out, err := runDocker("create", ref, "none")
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

// PullRelease pulls the companion env image and caches the manifest.
// Existing containers are not modified.
func PullRelease(imageTag string, w io.Writer) error {
	ref := release.EnvImageRef(imageTag)
	if err := PullImage(ref, w); err != nil {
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
