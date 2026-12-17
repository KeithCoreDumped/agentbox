package container

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/KeithCoreDumped/agentbox/internal/envstate"
	"github.com/KeithCoreDumped/agentbox/internal/paths"
	"github.com/KeithCoreDumped/agentbox/internal/rundir"
)

type transferStats struct {
	Entries        int64
	Bytes          int64
	Sockets        int64
	Mounts         int64
	SkippedDevices int64
	// KeptExisting counts imported entries skipped because the target
	// already had a newer entry at that path (helpers that report it).
	KeptExisting int64
}

type progressCounter struct{ bytes atomic.Int64 }

func (p *progressCounter) Write(b []byte) (int, error) {
	p.bytes.Add(int64(len(b)))
	return len(b), nil
}

func transferProgress(out io.Writer, stage string) (*progressCounter, func()) {
	fmt.Fprintf(out, "agentbox: %s\n", stage)
	counter := &progressCounter{}
	start := time.Now()
	done, stopped := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(stopped)
		t := time.NewTicker(30 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-done:
				return
			case now := <-t.C:
				n := counter.bytes.Load()
				fmt.Fprintf(out, "agentbox: %s: %s (%s/s)\n", stage, transferSize(n), transferSize(int64(float64(n)/now.Sub(start).Seconds())))
			}
		}
	}()
	return counter, func() { close(done); <-stopped }
}

// TransferSize formats a byte count as Agentbox reports data sizes.
func TransferSize(n int64) string { return transferSize(n) }

func transferSize(n int64) string {
	switch {
	case n >= 1e9:
		return fmt.Sprintf("%.1f GB", float64(n)/1e9)
	case n >= 1e6:
		return fmt.Sprintf("%.1f MB", float64(n)/1e6)
	default:
		return fmt.Sprintf("%d B", n)
	}
}

func tmpOperationDir(op *envstate.Operation) (string, error) {
	if len(op.TmpToken) != 32 {
		return "", fmt.Errorf("invalid /tmp transfer token")
	}
	if _, err := hex.DecodeString(op.TmpToken); err != nil {
		return "", fmt.Errorf("invalid /tmp transfer token: %w", err)
	}
	return filepath.Join(paths.StateDir(), "tmp", op.TmpToken), nil
}

func tmpArchivePath(op *envstate.Operation) (string, error) {
	dir, err := tmpOperationDir(op)
	if err != nil {
		return "", err
	}
	p := filepath.Join(dir, "tmp.tar")
	if op.TmpArchive != "" && op.TmpArchive != p {
		return "", fmt.Errorf("unexpected /tmp archive path %s", op.TmpArchive)
	}
	return p, nil
}

// tmpHelper stages the target image's helper in the run bind, away from
// the container's writable layer. The target image may also be the upgrade
// image while the candidate is still using the source base.
var tmpHelper = stageTmpHelper
var tmpExec = runTmpHelper

func stageTmpHelper(c Info, image, dir, token string) (string, func(), error) {
	name := "agentbox-tmp-helper-" + token
	container, err := inspectByNameOrID(name)
	if err != nil && !noSuchContainer(err) {
		return "", nil, err
	}
	if container != nil {
		if container.Labels["io.agentbox.tmp-helper"] != token {
			return "", nil, fmt.Errorf("helper container name %s is occupied", name)
		}
	} else if _, err := runScopedCreate("--name", name, "--label", "io.agentbox.tmp-helper="+token, image, "true"); err != nil {
		return "", nil, err
	}
	defer func() { _ = Remove(name) }()
	host := filepath.Join(dir, "helper")
	if _, err := runDocker("cp", name+":"+GuestExecBin, host); err != nil {
		return "", nil, fmt.Errorf("copying current /tmp helper: %w", err)
	}
	defer os.Remove(host)
	data, err := os.ReadFile(host)
	if err != nil {
		return "", nil, err
	}
	rw, err := rundir.Open(c.RunRW())
	if err != nil {
		return "", nil, err
	}
	rel := ".tmp-helper-" + token
	if err := rw.WriteFile(rel, data, 0755); err != nil {
		rw.Close()
		return "", nil, err
	}
	guest := path.Join("/run/agentbox", rel)
	cleanup := func() {
		_ = rw.Remove(rel)
		rw.Close()
	}
	return guest, cleanup, nil
}

func runTmpHelper(ctx context.Context, c Info, helper, action string, in io.Reader, out io.Writer) (transferStats, error) {
	args := []string{"exec", "-u", "0"}
	if in != nil {
		args = append(args, "-i")
	}
	cmd := exec.CommandContext(ctx, dockerBin, append(args, c.ID, helper, action)...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	var stderr strings.Builder
	cmd.Stdin, cmd.Stdout, cmd.Stderr = in, out, &stderr
	if err := cmd.Run(); err != nil {
		return transferStats{}, dockerError(err, stderr.String())
	}
	var result transferStats
	if n, err := fmt.Sscanf(stderr.String(), "tmp entries=%d bytes=%d sockets=%d mounts=%d skipped_devices=%d kept_existing=%d", &result.Entries, &result.Bytes, &result.Sockets, &result.Mounts, &result.SkippedDevices, &result.KeptExisting); n < 4 {
		return result, fmt.Errorf("reading /tmp transfer report: %w", err)
	}
	return result, nil
}

func startTmpSource(c Info) error {
	if c.Running() {
		return nil
	}
	if err := checkBindSources(c); err != nil {
		return err
	}
	if err := rawStart(c.ID); err != nil {
		return fmt.Errorf("starting stopped container %s for /tmp transfer: %w", c.Name, err)
	}
	return nil
}

func prepareTmpTransfer(ctx context.Context, id string, st *envstate.File, old Info, w io.Writer) error {
	op := st.Operation
	if op.TmpCleared {
		return nil
	}
	dir, err := tmpOperationDir(op)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	p, err := tmpArchivePath(op)
	if err != nil {
		return err
	}
	if err := startTmpSource(old); err != nil {
		return err
	}
	helper, cleanup, err := tmpHelper(old, op.TargetImage, dir, op.TmpToken)
	if err != nil {
		return err
	}
	defer cleanup()
	reuseArchive := op.TmpArchive != ""
	if !reuseArchive {
		if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
			return err
		}
		f, err := os.OpenFile(p, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if err != nil {
			return err
		}
		hash := sha256.New()
		counter, finish := transferProgress(w, "exporting /tmp")
		stats, exportErr := tmpExec(ctx, old, helper, "--tmp-export", nil, io.MultiWriter(f, hash, counter))
		finish()
		if err := errors.Join(exportErr, f.Sync(), f.Close()); err != nil {
			return err
		}
		df, err := os.Open(dir)
		if err != nil {
			return err
		}
		if err := errors.Join(df.Sync(), df.Close()); err != nil {
			return err
		}
		op.TmpArchive, op.TmpSize = p, counter.bytes.Load()
		op.TmpSHA256 = hex.EncodeToString(hash.Sum(nil))
		op.TmpEntries, op.TmpBytes = stats.Entries, stats.Bytes
		fmt.Fprintf(w, "agentbox: exported %d /tmp entries (%s), skipped %d sockets and %d mounts\n", stats.Entries, transferSize(stats.Bytes), stats.Sockets, stats.Mounts)
		if err := envstate.Save(id, st); err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if reuseArchive {
		if err := checkTmpArchive(ctx, op); err != nil {
			return err
		}
	}
	op.TmpClearing = true
	if err := envstate.Save(id, st); err != nil {
		return err
	}
	fmt.Fprintln(w, "agentbox: clearing /tmp")
	// Wait for the destructive command even after cancellation. On a hard
	// kill the next invocation stops the container before restoring.
	if _, err := tmpExec(context.Background(), old, helper, "--tmp-clear", nil, nil); err != nil {
		return err
	}
	op.TmpCleared = true
	if err := envstate.Save(id, st); err != nil {
		return err
	}
	if err := decideSkipCommit(ctx, id, st, old, helper, w); err != nil {
		return err
	}
	if !op.OldRunning {
		if err := Stop(old.ID); err != nil {
			return err
		}
	}
	return ctx.Err()
}

type contextWriter struct {
	context.Context
	io.Writer
}

func (w contextWriter) Write(b []byte) (int, error) {
	if err := w.Err(); err != nil {
		return 0, err
	}
	return w.Writer.Write(b)
}

func openCheckedTmpArchive(ctx context.Context, op *envstate.Operation) (*os.File, error) {
	p, err := tmpArchivePath(op)
	if err != nil {
		return nil, err
	}
	f, err := os.Open(p)
	if err != nil {
		return nil, err
	}
	h := sha256.New()
	n, err := io.Copy(contextWriter{ctx, h}, f)
	if err != nil {
		f.Close()
		return nil, fmt.Errorf("checking /tmp archive %s: %w", p, err)
	}
	if n != op.TmpSize || hex.EncodeToString(h.Sum(nil)) != op.TmpSHA256 {
		f.Close()
		return nil, fmt.Errorf("/tmp archive %s failed integrity check", p)
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

func checkTmpArchive(ctx context.Context, op *envstate.Operation) error {
	f, err := openCheckedTmpArchive(ctx, op)
	if err != nil {
		return err
	}
	return f.Close()
}

// importTmpTransfer unpacks the archive into c's /tmp. clearFirst empties
// c's /tmp first, for a candidate whose /tmp comes from an image the
// archive supersedes.
func importTmpTransfer(ctx context.Context, c Info, op *envstate.Operation, w io.Writer, stage string, restore, clearFirst bool) error {
	f, err := openCheckedTmpArchive(ctx, op)
	if err != nil {
		return err
	}
	defer f.Close()
	p := f.Name()
	helper, cleanup, err := tmpHelper(c, op.TargetImage, filepath.Dir(p), op.TmpToken)
	if err != nil {
		return err
	}
	defer cleanup()
	if clearFirst {
		if _, err := tmpExec(ctx, c, helper, "--tmp-clear", nil, nil); err != nil {
			return fmt.Errorf("clearing /tmp of %s: %w", c.Name, err)
		}
	}
	counter, finish := transferProgress(w, stage)
	defer finish()
	action := "--tmp-import"
	if restore {
		action = "--tmp-restore"
	}
	report, err := tmpExec(ctx, c, helper, action, io.TeeReader(f, counter), nil)
	if err != nil {
		return err
	}
	if report.Entries != op.TmpEntries || report.Bytes != op.TmpBytes || counter.bytes.Load() != op.TmpSize {
		return fmt.Errorf("/tmp transfer count mismatch: got %d entries, %d data bytes, %d archive bytes", report.Entries, report.Bytes, counter.bytes.Load())
	}
	if report.SkippedDevices > 0 {
		fmt.Fprintf(w, "agentbox: warning: skipped %d device entries while importing /tmp\n", report.SkippedDevices)
	}
	if report.KeptExisting > 0 && !restore {
		fmt.Fprintf(w, "agentbox: kept %d newer /tmp entries saved with the container changes; their exported copies were skipped\n", report.KeptExisting)
	}
	return nil
}

func discardTmpFiles(op *envstate.Operation) error {
	if op.TmpToken == "" {
		return nil
	}
	dir, err := tmpOperationDir(op)
	if err != nil {
		return err
	}
	return os.RemoveAll(dir)
}

func inspectTmpRestoreSource(ctx context.Context, oldID string, commitPending bool, progress io.Writer) (*Info, error) {
	current, err := inspectByNameOrID(oldID)
	if err != nil || current == nil || current.State != "paused" || !commitPending {
		return current, err
	}
	// The daemon can still be committing after the Agentbox process died.
	// Let it unpause the source before running an exec or clearing /tmp again.
	fmt.Fprintln(progress, "agentbox: waiting for Docker to finish the interrupted commit")
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for current.State == "paused" {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-ticker.C:
		}
		current, err = inspectByNameOrID(oldID)
		if err != nil || current == nil {
			return current, err
		}
	}
	return current, nil
}

func restoreTmpSource(ctx context.Context, id string, st *envstate.File, old *Info, progress io.Writer, keepArchive bool) error {
	op := st.Operation
	if op.TmpToken == "" || op.TmpImported {
		return nil
	}
	// A /tmp kept in the commit never left the source: nothing to import
	// back (tmpInCommit is false for TmpClearing journals anyway).
	if op.TmpClearing && !op.TmpRestored && !op.TmpInCommit {
		if old == nil {
			return fmt.Errorf("source container is missing")
		}
		current, err := inspectTmpRestoreSource(ctx, old.ID, keepArchive && op.SnapshotToken != "" && op.CommitImageID == "" && op.Phase == envstate.PhaseCommit, progress)
		if err != nil {
			return err
		}
		if current == nil {
			return fmt.Errorf("source container is missing")
		}
		*old = *current
		// A partially completed clear can outlive its Docker CLI.
		if old.Running() && !op.TmpCleared {
			if err := Stop(old.ID); err != nil {
				return err
			}
			old.State = "exited"
		}
		if err := startTmpSource(*old); err != nil {
			return err
		}
		old.State = "running"
		if err := importTmpTransfer(ctx, *old, op, progress, "restoring /tmp in the old container", true, false); err != nil {
			return err
		}
		op.TmpRestored = true
		if err := envstate.Save(id, st); err != nil {
			return err
		}
	}
	if old != nil && !op.OldRunning {
		if err := Stop(old.ID); err != nil {
			return err
		}
		old.State = "exited"
	}
	if phaseAtLeast(op, envstate.PhaseCreating) && op.CandidateName != "" {
		c, err := inspectByNameOrID(op.CandidateName)
		if err != nil && !noSuchContainer(err) {
			return err
		}
		if c != nil {
			if c.WorkspaceID() != id || c.Labels[LabelManaged] != "true" || c.ID == op.SourceID {
				return fmt.Errorf("cannot remove unrelated candidate %s", c.Name)
			}
			if err := Remove(c.ID); err != nil && !noSuchContainer(err) {
				return err
			}
		}
	}
	if !keepArchive {
		if err := discardTmpFiles(op); err != nil {
			return err
		}
		op.TmpArchive, op.TmpSHA256 = "", ""
		op.TmpSize, op.TmpEntries, op.TmpBytes = 0, 0, 0
	}
	op.TmpClearing, op.TmpCleared, op.TmpRestored = false, false, false
	op.CandidateID = ""
	if op.CommitSkipped {
		// The old container runs again and may change: decide anew.
		op.CommitSkipped, op.SnapshotImageID = false, ""
	}
	op.Phase = envstate.PhaseCommit
	if op.SnapshotImageID != "" {
		op.Phase = envstate.PhaseCreating
	}
	return envstate.Save(id, st)
}

func parseDockerBytes(out []byte) (int64, error) {
	return strconv.ParseInt(strings.TrimSpace(string(out)), 10, 64)
}

// A pre-creation journal from an older CLI may hold a commit or flattened
// image that still includes /tmp. Forget its token only after removing those
// images so a retry cannot adopt them as products of the new flow.
func migrateTmpJournal(id string, st *envstate.File) error {
	op := st.Operation
	if err := removeJournalImages(id, op); err != nil {
		return err
	}
	token, err := newSnapshotToken()
	if err != nil {
		return err
	}
	op.CommitImageID, op.SnapshotImageID, op.SnapshotToken = "", "", ""
	op.TmpToken = token
	return envstate.Save(id, st)
}
