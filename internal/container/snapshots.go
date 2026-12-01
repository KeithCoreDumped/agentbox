package container

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/KeithCoreDumped/agentbox/internal/envstate"
	"github.com/KeithCoreDumped/agentbox/internal/flatten"
	"github.com/KeithCoreDumped/agentbox/internal/homes"
	"github.com/KeithCoreDumped/agentbox/internal/paths"
)

// Image labels written by Commit and by flattening. Other labels
// (workspace ID, managed, ...) are inherited from the committed container.
const (
	labelSnapshotMark      = "io.agentbox.snapshot"
	labelSnapshotOperation = "io.agentbox.operation"
	// labelSnapshotFlattened carries the operation token on the flattened
	// image so a resumed replacement adopts the image an interrupted load
	// produced.
	labelSnapshotFlattened = "io.agentbox.flattened"
	// labelBaseLayers records how many leading layers belong to the base
	// image, so a later flatten works even if the base tag was removed.
	labelBaseLayers = "io.agentbox.base-layers"
)

// SnapshotRepo is the repository of the per-workspace snapshot tag.
const SnapshotRepo = "agentbox-snapshot"

// SnapshotTag is the display tag of a workspace's saved container changes:
// agentbox-snapshot:<id12>.
func SnapshotTag(workspaceID string) string {
	short := workspaceID
	if len(short) > 12 {
		short = short[:12]
	}
	return SnapshotRepo + ":" + short
}

// workspaceSnapshots lists images marked by Agentbox's commit path for
// one workspace, with their labels verified. Commit results are untagged,
// so --all is required: Docker 29 hides untagged images by default, and
// the classic store hides a snapshot that a later commit was layered on.
func workspaceSnapshots(id string, filters ...string) ([]string, []map[string]string, error) {
	if isolatedDiscovery {
		filters = append(filters, "label="+LabelHomeVolume+"="+homes.VolumeName)
	}
	args := []string{"image", "ls", "--all", "-q", "--no-trunc", "--filter", "label=" + labelSnapshotMark + "=true", "--filter", "label=" + LabelWorkspaceID + "=" + id}
	for _, f := range filters {
		args = append(args, "--filter", f)
	}
	out, err := runDocker(args...)
	if err != nil {
		return nil, nil, err
	}
	var ids []string
	var all []map[string]string
	seen := map[string]bool{}
	for _, snap := range strings.Fields(string(out)) {
		if seen[snap] {
			continue
		}
		seen[snap] = true
		labels, err := ImageLabels(snap)
		if err != nil {
			return nil, nil, err
		}
		if isolatedDiscovery && labels[LabelHomeVolume] != homes.VolumeName {
			continue
		}
		if labels[labelSnapshotMark] != "true" || labels[LabelWorkspaceID] != id || labels[LabelManaged] != "true" {
			continue
		}
		ids = append(ids, snap)
		all = append(all, labels)
	}
	return ids, all, nil
}

// snapshotProtected reports whether snap is still referenced by a live
// container, by a state record or by an operation. token is the image's
// operation label, matched against operations whose commit has not
// recorded an image ID yet. When some state file cannot be read, the
// snapshot is kept and unknown names the reason.
func snapshotProtected(snap, token string) (protected bool, unknown string, err error) {
	infos, err := List()
	if err != nil {
		return false, "", err
	}
	for _, c := range infos {
		if c.Image == snap || c.ImageID == snap || c.SnapshotImage() == snap {
			return true, "", nil
		}
	}
	files, err := filepath.Glob(filepath.Join(paths.StateDir(), "environments", "*.json"))
	if err != nil {
		return false, "", err
	}
	for _, file := range files {
		other := strings.TrimSuffix(filepath.Base(file), ".json")
		// Another workspace may come from a newer CLI; read its references
		// without migrating, and keep the snapshot when they cannot be read.
		st, err := envstate.LoadReferences(other)
		if err != nil {
			if unknown == "" {
				unknown = fmt.Sprintf("state %s cannot be read: %v", file, err)
			}
			continue
		}
		if st == nil {
			continue
		}
		for _, g := range st.Generations {
			if g.SnapshotImageID == snap || g.BaseImageDigest == snap {
				return true, "", nil
			}
		}
		if op := st.Operation; op != nil && (op.SnapshotImageID == snap || op.CommitImageID == snap || op.TargetImage == snap || (token != "" && op.SnapshotToken == token)) {
			return true, "", nil
		}
	}
	return unknown != "", unknown, nil
}

// dependentImageError reports the classic image store refusing to delete
// an image that a later commit was layered on.
func dependentImageError(err error) bool {
	return err != nil && strings.Contains(strings.ToLower(err.Error()), "dependent child images")
}

func noSuchImage(err error) bool {
	return err != nil && strings.Contains(strings.ToLower(err.Error()), "no such image")
}

// pruneWorkspaceSnapshots removes this workspace's snapshot and commit
// images that no container, state or operation references. Legacy
// snapshot chains are removed child first: an image refused because a
// child still exists is retried after the other removals. Failures are
// warnings; the next replacement retries.
func pruneWorkspaceSnapshots(id string, w io.Writer) {
	ids, labels, err := workspaceSnapshots(id)
	if err != nil {
		fmt.Fprintf(w, "agentbox: warning: cannot list saved container images: %v\n", err)
		return
	}
	var pending []string
	for i, snap := range ids {
		protected, unknown, err := snapshotProtected(snap, labels[i][labelSnapshotOperation])
		if err != nil {
			fmt.Fprintf(w, "agentbox: warning: %v\n", err)
			return
		}
		if unknown != "" {
			fmt.Fprintf(w, "agentbox: warning: keeping unreferenced image %s: %s\n", shortImageID(snap), unknown)
			continue
		}
		if !protected {
			pending = append(pending, snap)
		}
	}
	for len(pending) > 0 {
		var retry []string
		for _, snap := range pending {
			err := RemoveImage(snap)
			switch {
			case err == nil || noSuchImage(err):
			case dependentImageError(err):
				retry = append(retry, snap)
			default:
				fmt.Fprintf(w, "agentbox: warning: cannot remove old image %s: %v\n", shortImageID(snap), err)
			}
		}
		if len(retry) == len(pending) {
			fmt.Fprintf(w, "agentbox: warning: %d old images are still used by other images and were kept\n", len(retry))
			return
		}
		pending = retry
	}
}

func shortImageID(id string) string {
	id = strings.TrimPrefix(id, "sha256:")
	if len(id) > 12 {
		return id[:12]
	}
	return id
}

// newSnapshotToken returns a random operation token for Commit.
func newSnapshotToken() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

// commitSnapshot returns the `docker commit` image of source for the
// in-flight operation. The token is saved before docker commit and attached
// as a label, so a resume after a crash mid-commit adopts the image the
// daemon finished instead of committing a second one. docker commit pauses
// a running container while it runs; the container is not stopped.
func commitSnapshot(id string, st *envstate.File, source string) (string, error) {
	op := st.Operation
	if op.SnapshotToken != "" {
		ids, labels, err := workspaceSnapshots(id, "label="+labelSnapshotOperation+"="+op.SnapshotToken)
		if err != nil {
			return "", err
		}
		for i, snap := range ids {
			if labels[i][labelSnapshotOperation] == op.SnapshotToken && labels[i][labelSnapshotFlattened] != op.SnapshotToken {
				return snap, nil
			}
		}
	} else {
		token, err := newSnapshotToken()
		if err != nil {
			return "", err
		}
		op.SnapshotToken = token
		if err := envstate.Save(id, st); err != nil {
			return "", err
		}
	}
	return Commit(source, op.SnapshotToken)
}

// adoptFlattened finds the flattened image an interrupted load of this
// operation produced.
func adoptFlattened(id, token string) (string, error) {
	if token == "" {
		return "", nil
	}
	ids, labels, err := workspaceSnapshots(id, "label="+labelSnapshotFlattened+"="+token)
	if err != nil {
		return "", err
	}
	for i, snap := range ids {
		if labels[i][labelSnapshotFlattened] == token {
			return snap, nil
		}
	}
	return "", nil
}

// imageRootFS returns an image's layer diff IDs.
func imageRootFS(ref string) ([]string, error) {
	out, err := runDocker("image", "inspect", "--format", "{{json .RootFS.Layers}}", ref)
	if err != nil {
		return nil, err
	}
	var layers []string
	if err := json.Unmarshal(out, &layers); err != nil {
		return nil, fmt.Errorf("parsing image layers: %w", err)
	}
	return layers, nil
}

// baseLayersOf resolves the base diff IDs of commitID: the base image's
// RootFS when it is still present locally, else the base-layer count the
// previous flatten recorded on the image.
func baseLayersOf(commitID, baseImage string, commitLabels map[string]string) ([]string, error) {
	committed, err := imageRootFS(commitID)
	if err != nil {
		return nil, err
	}
	if baseImage != "" {
		if base, err := imageRootFS(baseImage); err == nil {
			if len(base) >= len(committed) {
				return nil, fmt.Errorf("saved image has no layers above base %s", baseImage)
			}
			for i := range base {
				if committed[i] != base[i] {
					return nil, fmt.Errorf("saved image does not start with the layers of base %s", baseImage)
				}
			}
			return base, nil
		}
	}
	if n, err := strconv.Atoi(commitLabels[labelBaseLayers]); err == nil && n > 0 && n < len(committed) {
		return committed[:n], nil
	}
	return nil, fmt.Errorf("base image %s is not present locally and the saved image does not record its base layers; pull the base image and retry", baseImage)
}

// flattenImage turns the `docker commit` result into base + 1 layer and
// loads it under tag, returning the loaded image ID. It is a variable so
// tests can stub the docker save/load round trip.
type snapshotTransfer struct {
	ctx        context.Context
	dir        string
	excludeTmp bool
	progress   io.Writer
}

var flattenImage = func(commitID string, baseLayers []string, tag string, labels map[string]string, transfer snapshotTransfer) (string, error) {
	includeBase := containerdStore()
	_, err := flattenRoundTripWithTransfer(commitID, baseLayers, tag, labels, includeBase, transfer)
	if !includeBase && errors.Is(err, errLoadRejected) {
		_, err = flattenRoundTripWithTransfer(commitID, baseLayers, tag, labels, true, transfer)
	}
	if err != nil {
		return "", err
	}
	return ImageDigest(tag), nil
}

func containerdStore() bool {
	out, err := runDocker("info", "--format", "{{json .DriverStatus}}")
	if err != nil {
		return false
	}
	var status [][2]string
	if json.Unmarshal(out, &status) != nil {
		return false
	}
	for _, pair := range status {
		if pair[0] == "driver-type" && pair[1] == "io.containerd.snapshotter.v1" {
			return true
		}
	}
	return false
}

var errLoadRejected = errors.New("docker load rejected the archive")

func flattenRoundTrip(commitID string, baseLayers []string, tag string, labels map[string]string, includeBase bool) (flatten.Result, error) {
	return flattenRoundTripWithTransfer(commitID, baseLayers, tag, labels, includeBase, snapshotTransfer{ctx: context.Background(), progress: io.Discard})
}

func flattenRoundTripWithTransfer(commitID string, baseLayers []string, tag string, labels map[string]string, includeBase bool, transfer snapshotTransfer) (flatten.Result, error) {
	tmp, err := os.CreateTemp(transfer.dir, "agentbox-flatten-*.tar")
	if err != nil {
		return flatten.Result{}, err
	}
	defer os.Remove(tmp.Name())
	defer tmp.Close()
	var stderr strings.Builder
	save := exec.CommandContext(transfer.ctx, dockerBin, "save", commitID)
	save.Stderr = &stderr
	stdout, err := save.StdoutPipe()
	if err != nil {
		return flatten.Result{}, err
	}
	if err := save.Start(); err != nil {
		return flatten.Result{}, dockerError(err, "")
	}
	saveCount, finishSave := transferProgress(transfer.progress, "docker save")
	finishMerge := func() {}
	res, ferr := flatten.Flatten(io.TeeReader(stdout, saveCount), tmp, flatten.Options{
		BaseDiffIDs: baseLayers,
		RepoTag:     tag,
		Labels:      labels,
		CreatedBy:   "agentbox: saved container changes",
		IncludeBase: includeBase,
		TempDir:     transfer.dir,
		ExcludeTmp:  transfer.excludeTmp,
		Merging: func() io.Writer {
			finishSave()
			finishSave = func() {}
			var counter *progressCounter
			counter, finishMerge = transferProgress(transfer.progress, "merging snapshot layers")
			return contextWriter{transfer.ctx, counter}
		},
	})
	finishSave()
	finishMerge()
	if ferr != nil {
		_ = save.Process.Kill()
	}
	if werr := save.Wait(); werr != nil {
		return res, fmt.Errorf("docker save: %w", dockerError(werr, stderr.String()))
	}
	if ferr != nil {
		return res, fmt.Errorf("saving container changes: %w", ferr)
	}
	if _, err := tmp.Seek(0, io.SeekStart); err != nil {
		return res, err
	}
	loadCount, finishLoad := transferProgress(transfer.progress, "docker load")
	load := exec.CommandContext(transfer.ctx, dockerBin, "load", "-q")
	stderr.Reset()
	load.Stderr = &stderr
	load.Stdin = io.TeeReader(tmp, loadCount)
	err = load.Run()
	finishLoad()
	if err != nil {
		if !includeBase && transfer.ctx.Err() == nil {
			return res, fmt.Errorf("%w: %v", errLoadRejected, dockerError(err, stderr.String()))
		}
		return res, fmt.Errorf("loading saved container changes: %w", dockerError(err, stderr.String()))
	}
	if got := ImageDigest(tag); !matchesFlattenedImage(got, res) {
		return res, fmt.Errorf("loaded image %s is %s, want %s", tag, shortImageID(got), shortImageID(res.ImageID))
	}
	return res, nil
}

// saveContainerChanges commits source and flattens the result to base + 1
// layer tagged SnapshotTag(id); it returns the new image ID. Interrupted
// attempts are adopted through the operation token.
func saveContainerChanges(ctx context.Context, id string, st *envstate.File, source Info, progress io.Writer) (string, error) {
	op := st.Operation
	if snap, err := adoptFlattened(id, op.SnapshotToken); err != nil {
		return "", err
	} else if snap != "" {
		return snap, nil
	}
	started := time.Now()
	if op.CommitImageID != "" {
		if ok, err := ImagePresent(op.CommitImageID); err != nil {
			return "", err
		} else if !ok {
			op.CommitImageID = ""
		}
	}
	if op.CommitImageID == "" {
		fmt.Fprintln(progress, "agentbox: docker commit")
		commitID, err := commitSnapshot(id, st, source.ID)
		if err != nil {
			return "", err
		}
		op.CommitImageID = commitID
		if err := envstate.Save(id, st); err != nil {
			return "", err
		}
	}
	commitLabels, err := ImageLabels(op.CommitImageID)
	if err != nil {
		return "", err
	}
	base := st.BaseImageDigest
	if base == "" {
		base = st.BaseImage
	}
	baseLayers, err := baseLayersOf(op.CommitImageID, base, commitLabels)
	if err != nil {
		return "", err
	}
	fmt.Fprintf(progress, "agentbox: saving container changes (base %s + 1 layer)\n", displayImage(st.BaseImage))
	labels := map[string]string{
		labelSnapshotFlattened: op.SnapshotToken,
		labelSnapshotOperation: "",
		labelBaseLayers:        strconv.Itoa(len(baseLayers)),
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	transfer := snapshotTransfer{ctx: ctx, progress: progress, excludeTmp: op.TmpCleared}
	if op.TmpToken != "" {
		transfer.dir, err = tmpOperationDir(op)
		if err != nil {
			return "", err
		}
		// A /tmp kept in the commit skipped the export that creates it.
		if err := os.MkdirAll(transfer.dir, 0700); err != nil {
			return "", err
		}
	}
	snap, err := flattenImage(op.CommitImageID, baseLayers, SnapshotTag(id), labels, transfer)
	if err != nil {
		return "", err
	}
	if d := time.Since(started); d >= 10*time.Second {
		fmt.Fprintf(progress, "agentbox: container changes saved (%s)\n", d.Round(time.Second))
	}
	return snap, nil
}

// displayImage shortens an image reference to its final path element.
func displayImage(ref string) string {
	if ref == "" {
		return "the base image"
	}
	if strings.HasPrefix(ref, "sha256:") {
		return shortImageID(ref)
	}
	if i := strings.LastIndexByte(ref, '/'); i >= 0 {
		return ref[i+1:]
	}
	return ref
}

// Classic stores identify an image by its config; containerd stores use the
// OCI manifest. Both must match an exact digest of the archive we generated.
func matchesFlattenedImage(got string, res flatten.Result) bool {
	return got != "" && (got == res.ImageID || (res.ManifestDigest != "" && got == res.ManifestDigest))
}
