package replay

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/KeithCoreDumped/agentbox/internal/atomicfile"
)

// Dir is the per-workspace migration directory StateDir()/migrate/<id12>.
// It holds journal.json while a replay is unfinished and one timestamped
// directory per replay with backups, the report and the final journal.
func Dir(stateDir, id12 string) string {
	return filepath.Join(stateDir, "migrate", id12)
}

// JournalFile is the unfinished replay's journal inside Dir.
const JournalFile = "journal.json"

// RunInput describes one replay into a new container.
type RunInput struct {
	Docker Docker
	// Plan is the confirmed plan; nil resumes the plan stored in the journal.
	Plan *Plan
	// Source is the old container (must be running; it is only read).
	Source string
	// Target is the new container created from the new base (running).
	Target string
	// Dir is Dir(paths.StateDir(), id12).
	Dir      string
	Progress io.Writer
	Now      func() time.Time
}

// Step statuses in the journal.
const (
	stepDone   = "done"
	stepFailed = "failed"
)

type stepState struct {
	Status string `json:"status"`
	Note   string `json:"note,omitempty"`
	Error  string `json:"error,omitempty"`
}

// Journal records an unfinished replay so that a rerun resumes it.
type Journal struct {
	Version    int                   `json:"version"`
	Source     string                `json:"source"`
	Target     string                `json:"target"`
	CreatedAt  time.Time             `json:"createdAt"`
	BackupDir  string                `json:"backupDir"`
	BackupDone bool                  `json:"backupDone"`
	Plan       *Plan                 `json:"plan"`
	Steps      map[string]*stepState `json:"steps"`
	// Files is how the plan's copy list was split against the new
	// container before the first copy. A resumed run reuses it: entries it
	// copied itself must not look like files of the new base.
	Files    *FileSplit `json:"files,omitempty"`
	Complete bool       `json:"complete,omitempty"`
	// Accepted marks a replay with failed items whose new container the
	// user chose to use anyway (Accept).
	Accepted bool `json:"accepted,omitempty"`
	// Discarded marks a replay whose new container was removed after
	// failures (Discard); the old container stayed active.
	Discarded bool `json:"discarded,omitempty"`
}

// FileSplit partitions Plan.Copy: Copy is copied into the new container,
// Conflict already existed there (backed up, reported as not migrated).
type FileSplit struct {
	Copy     []string `json:"copy"`
	Conflict []string `json:"conflict"`
}

// LoadJournal returns the unfinished journal in dir, or nil.
func LoadJournal(dir string) (*Journal, error) {
	data, err := os.ReadFile(filepath.Join(dir, JournalFile))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var j Journal
	if err := json.Unmarshal(data, &j); err != nil {
		return nil, fmt.Errorf("replay journal %s: %w", filepath.Join(dir, JournalFile), err)
	}
	if j.Steps == nil {
		j.Steps = map[string]*stepState{}
	}
	return &j, nil
}

func (j *Journal) save(dir string) error {
	data, err := json.MarshalIndent(j, "", "  ")
	if err != nil {
		return err
	}
	return atomicfile.Write(filepath.Join(dir, JournalFile), append(data, '\n'), 0o600)
}

type runner struct {
	in       RunInput
	d        Docker
	ctx      context.Context
	j        *Journal
	progress io.Writer
	pre      *Snapshot
	src      *Snapshot
	// backups maps a path to its backup location.
	backups map[string]string
	// replaced maps a virtual package to the package apt selects.
	replaced map[string]string
}

// Run replays a plan into the target container, backs up the report-only
// files from the source, and returns the four-group report. The journal is
// saved after every step; rerunning with the same Source resumes it, and a
// new Target container restarts the in-container steps. On success (no
// failed item) the journal moves into the backup directory.
func Run(ctx context.Context, in RunInput) (*Report, error) {
	if in.Docker == nil || in.Source == "" || in.Target == "" || in.Dir == "" {
		return nil, fmt.Errorf("replay: docker, source, target and dir are required")
	}
	now := time.Now
	if in.Now != nil {
		now = in.Now
	}
	r := &runner{in: in, d: in.Docker, ctx: ctx, progress: in.Progress, backups: map[string]string{}, replaced: map[string]string{}}
	if r.progress == nil {
		r.progress = io.Discard
	}
	if err := os.MkdirAll(in.Dir, 0o700); err != nil {
		return nil, err
	}
	j, err := LoadJournal(in.Dir)
	if err != nil {
		return nil, err
	}
	if j != nil && j.Source != in.Source {
		fmt.Fprintf(r.progress, "agentbox: discarding replay journal for another container %s\n", short(j.Source))
		j = nil
	}
	if j == nil {
		if in.Plan == nil {
			return nil, fmt.Errorf("replay: no plan and no journal to resume")
		}
		ts := now().UTC()
		j = &Journal{Version: 1, Source: in.Source, CreatedAt: ts, Plan: in.Plan, Steps: map[string]*stepState{},
			BackupDir: newBackupDir(in.Dir, ts)}
	} else if in.Plan != nil && !samePlan(j.Plan, in.Plan) {
		// The old container changed since the interrupted run: replan, but
		// keep backups already taken.
		j.Plan = in.Plan
		j.Steps = map[string]*stepState{}
		j.Files = nil
		j.BackupDone = false
	}
	if j.Target != in.Target {
		if j.Target != "" {
			fmt.Fprintf(r.progress, "agentbox: new container %s differs from the journal; replaying all steps again\n", short(in.Target))
		}
		j.Target = in.Target
		j.Steps = map[string]*stepState{}
		j.Files = nil
	}
	r.j = j
	if err := j.save(in.Dir); err != nil {
		return nil, err
	}
	p := j.Plan
	if p.Unavailable != "" {
		rep := r.report(nil)
		return rep, r.finish(rep)
	}
	if err := r.backup(); err != nil {
		return nil, err
	}
	if len(p.Copy) > 0 {
		r.src, err = collect(ctx, r.d, in.Source)
		if err != nil {
			return nil, err
		}
	}
	r.pre, err = collect(ctx, r.d, in.Target)
	if err != nil {
		return nil, err
	}
	r.apt()
	r.npm()
	r.pip()
	r.files()
	r.audit()
	post, err := collect(ctx, r.d, in.Target)
	if err != nil {
		return nil, err
	}
	rep := r.report(post)
	return rep, r.finish(rep)
}

func samePlan(a, b *Plan) bool {
	if a == nil || b == nil {
		return a == b
	}
	x, y := *a, *b
	x.CreatedAt, y.CreatedAt = time.Time{}, time.Time{}
	ja, _ := json.Marshal(x)
	jb, _ := json.Marshal(y)
	return bytes.Equal(ja, jb)
}

func (r *runner) step(key string) *stepState {
	return r.j.Steps[key]
}

func (r *runner) done(key string) bool {
	s := r.j.Steps[key]
	return s != nil && s.Status == stepDone
}

func (r *runner) mark(key, status, note string, err error) {
	s := &stepState{Status: status, Note: note}
	if err != nil {
		s.Error = err.Error()
	}
	r.j.Steps[key] = s
	if serr := r.j.save(r.in.Dir); serr != nil {
		fmt.Fprintf(r.progress, "agentbox: warning: cannot save replay journal: %v\n", serr)
	}
}

func (r *runner) exec(argv ...string) (string, error) {
	return execOut(r.ctx, r.d, r.in.Target, argv, nil)
}

// --- backup ---------------------------------------------------------------

func (r *runner) backupPaths() []string {
	var out []string
	p := r.j.Plan
	for _, group := range [][]PathChange{p.Etc, p.Usr, p.LocalBase} {
		for _, c := range group {
			if c.Kind != KindDeleted {
				out = append(out, c.Path)
			}
		}
	}
	return out
}

func (r *runner) backup() error {
	paths := r.backupPaths()
	for _, p := range paths {
		r.backups[p] = filepath.Join(r.j.BackupDir, filepath.FromSlash(strings.TrimPrefix(p, "/")))
	}
	if r.j.BackupDone || len(paths) == 0 {
		return nil
	}
	fmt.Fprintf(r.progress, "agentbox: backing up %s from the old container to %s\n", plural(len(paths), "file", "files"), r.j.BackupDir)
	if err := r.saveFromSource(paths, r.j.BackupDir); err != nil {
		return fmt.Errorf("back up old container files: %w", err)
	}
	r.j.BackupDone = true
	return r.j.save(r.in.Dir)
}

// saveFromSource streams paths from the source container as a tar and
// extracts regular files, symlinks and directories below dest.
func (r *runner) saveFromSource(paths []string, dest string) error {
	if err := os.MkdirAll(dest, 0o700); err != nil {
		return err
	}
	pr, pw := io.Pipe()
	errc := make(chan error, 1)
	go func() {
		err := r.d.Exec(r.ctx, r.in.Source, tarCreate(), nulList(paths), pw, io.Discard)
		pw.CloseWithError(err)
		errc <- err
	}()
	xerr := extractTar(pr, dest)
	if xerr == nil {
		// Drain the tar record padding after the end-of-archive marker.
		_, _ = io.Copy(io.Discard, pr)
	}
	pr.CloseWithError(io.ErrClosedPipe)
	if err := <-errc; err != nil && xerr == nil {
		return err
	}
	return xerr
}

func tarCreate() []string {
	return []string{"tar", "-C", "/", "--numeric-owner", "--xattrs", "--xattrs-include=*", "--no-recursion", "--null", "-T", "-", "-cf", "-"}
}

func tarExtract() []string {
	return []string{"tar", "-C", "/", "--numeric-owner", "--xattrs", "--xattrs-include=*", "-xpf", "-"}
}

func nulList(paths []string) io.Reader {
	var b bytes.Buffer
	for _, p := range paths {
		b.WriteString(strings.TrimPrefix(p, "/"))
		b.WriteByte(0)
	}
	return &b
}

func extractTar(r io.Reader, dest string) error {
	tr := tar.NewReader(r)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		name := path.Clean("/" + h.Name)
		if name == "/" {
			continue
		}
		target := filepath.Join(dest, filepath.FromSlash(name[1:]))
		if !strings.HasPrefix(target, filepath.Clean(dest)+string(filepath.Separator)) {
			continue
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
			return err
		}
		switch h.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, 0o700); err != nil {
				return err
			}
		case tar.TypeReg:
			_ = os.Remove(target)
			f, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
			if err != nil {
				return err
			}
			_, cerr := io.Copy(f, tr)
			if err := f.Close(); cerr == nil {
				cerr = err
			}
			if cerr != nil {
				return cerr
			}
		case tar.TypeSymlink:
			_ = os.Remove(target)
			if err := os.Symlink(h.Linkname, target); err != nil {
				return err
			}
		case tar.TypeLink:
			// Hard links inside the backup are stored as copies.
			src := filepath.Join(dest, filepath.FromSlash(path.Clean("/" + h.Linkname)[1:]))
			data, err := os.ReadFile(src)
			if err != nil {
				return err
			}
			if err := os.WriteFile(target, data, 0o600); err != nil {
				return err
			}
		}
	}
}

// --- apt ------------------------------------------------------------------

var aptEnv = []string{"env", "DEBIAN_FRONTEND=noninteractive", "LC_ALL=C"}

func aptCmd(args ...string) []string {
	return append(append([]string{}, aptEnv...), args...)
}

func (r *runner) apt() {
	p := r.j.Plan
	var install, remove []AptChange
	for _, a := range p.AptInstall {
		if !r.done("apt-install:" + a.Name) {
			install = append(install, a)
		}
	}
	for _, a := range p.AptRemove {
		if !r.done("apt-remove:" + a.Name) {
			remove = append(remove, a)
		}
	}
	if len(install) == 0 && len(remove) == 0 {
		return
	}
	// Already satisfied in the new base.
	var need []AptChange
	for _, a := range install {
		if _, ok := r.pre.Packages[a.Name]; ok {
			if _, err := r.exec(aptCmd("apt-mark", "manual", a.Name)...); err != nil {
				r.mark("apt-install:"+a.Name, stepFailed, "", err)
				continue
			}
			r.mark("apt-install:"+a.Name, stepDone, "already in the new base", nil)
			continue
		}
		need = append(need, a)
	}
	var rm []AptChange
	for _, a := range remove {
		if _, ok := r.pre.Packages[a.Name]; !ok {
			r.mark("apt-remove:"+a.Name, stepDone, "not in the new base", nil)
			continue
		}
		rm = append(rm, a)
	}
	if len(need) == 0 && len(rm) == 0 {
		return
	}
	fmt.Fprintln(r.progress, "agentbox: apt-get update in the new container")
	if _, err := r.exec(aptCmd("apt-get", "update")...); err != nil {
		for _, a := range need {
			r.mark("apt-install:"+a.Name, stepFailed, "", fmt.Errorf("apt-get update failed: %v", err))
		}
		for _, a := range rm {
			r.mark("apt-remove:"+a.Name, stepFailed, "", fmt.Errorf("apt-get update failed: %v", err))
		}
		return
	}
	removing := map[string]bool{}
	for _, a := range rm {
		removing[a.Name] = true
	}
	if len(need) > 0 {
		r.aptInstall(need, removing)
	}
	if len(rm) > 0 {
		r.aptRemove(rm)
	}
}

func names(as []AptChange) []string {
	out := make([]string, len(as))
	for i, a := range as {
		out[i] = a.Name
	}
	return out
}

func (r *runner) aptInstall(need []AptChange, removing map[string]bool) {
	out, err := r.exec(append([]string{"apt-cache", "policy"}, names(need)...)...)
	pol := ParsePolicy(out)
	var avail []AptChange
	for _, a := range need {
		info, ok := pol[a.Name]
		if err == nil && (!ok || info.Candidate == "" || info.Candidate == "(none)") {
			// A virtual package may be provided under a new name (for
			// example the 64-bit time_t renames between Debian releases).
			if repl := r.aptProvider(a.Name); repl != "" {
				r.replaced[a.Name] = repl
				if _, ok := r.pre.Packages[r.pre.normName(repl)]; ok {
					if _, err := r.exec(aptCmd("apt-mark", "manual", repl)...); err != nil {
						r.mark("apt-install:"+a.Name, stepFailed, "", err)
					} else {
						r.markInstalled(a.Name)
					}
					continue
				}
				avail = append(avail, a)
				continue
			}
			r.mark("apt-install:"+a.Name, stepFailed, "", fmt.Errorf("not available from the apt sources of the new container"))
			continue
		}
		avail = append(avail, a)
	}
	if len(avail) == 0 {
		return
	}
	// Refuse installs that would remove packages of the new base.
	ok := r.aptSimulate("install", avail, removing)
	if len(ok) == 0 {
		return
	}
	fmt.Fprintf(r.progress, "agentbox: apt-get install %s\n", strings.Join(r.inst(ok), " "))
	if _, err := r.exec(aptCmd(append([]string{"apt-get", "install", "-y"}, r.inst(ok)...)...)...); err == nil {
		for _, a := range ok {
			r.markInstalled(a.Name)
		}
		return
	}
	for _, a := range ok {
		if _, err := r.exec(aptCmd(append([]string{"apt-get", "install", "-y"}, r.inst([]AptChange{a})...)...)...); err != nil {
			r.mark("apt-install:"+a.Name, stepFailed, "", err)
			continue
		}
		r.markInstalled(a.Name)
	}
}

// aptProvider returns the only real package providing a virtual name (for
// example libcurl4t64 for libcurl4 after the 64-bit time_t rename), or "".
func (r *runner) aptProvider(name string) string {
	out, err := r.exec("apt-cache", "showpkg", name)
	if err != nil {
		return ""
	}
	return parseProvider(out)
}

// parseProvider reads the "Reverse Provides:" section of apt-cache showpkg.
func parseProvider(out string) string {
	_, rest, ok := strings.Cut(out, "\nReverse Provides:")
	if !ok {
		return ""
	}
	seen := map[string]bool{}
	var only string
	for _, line := range strings.Split(rest, "\n")[1:] {
		f := strings.Fields(line)
		if len(f) == 0 {
			continue
		}
		if !seen[f[0]] {
			seen[f[0]] = true
			only = f[0]
		}
	}
	if len(seen) != 1 {
		return ""
	}
	return only
}

// inst maps plan names to the names apt installs.
func (r *runner) inst(set []AptChange) []string {
	out := names(set)
	for i, n := range out {
		if repl := r.replaced[n]; repl != "" {
			out[i] = repl
		}
	}
	return out
}

func (r *runner) markInstalled(name string) {
	note := ""
	if repl := r.replaced[name]; repl != "" {
		note = providedBy + r.pre.normName(repl)
	}
	r.mark("apt-install:"+name, stepDone, note, nil)
}

// providedBy prefixes the step note of a package installed under a new name.
const providedBy = "provided by "

func (r *runner) aptRemove(rm []AptChange) {
	allowed := map[string]bool{}
	for _, a := range rm {
		allowed[a.Name] = true
	}
	ok := r.aptSimulate("remove", rm, allowed)
	if len(ok) == 0 {
		return
	}
	fmt.Fprintf(r.progress, "agentbox: apt-get remove %s\n", strings.Join(names(ok), " "))
	if _, err := r.exec(aptCmd(append([]string{"apt-get", "remove", "-y"}, names(ok)...)...)...); err == nil {
		for _, a := range ok {
			r.mark("apt-remove:"+a.Name, stepDone, "", nil)
		}
		return
	}
	for _, a := range ok {
		if _, err := r.exec(aptCmd("apt-get", "remove", "-y", a.Name)...); err != nil {
			r.mark("apt-remove:"+a.Name, stepFailed, "", err)
			continue
		}
		r.mark("apt-remove:"+a.Name, stepDone, "", nil)
	}
}

var simRemv = regexp.MustCompile(`(?m)^Remv (\S+)`)

// aptSimulate returns the packages whose apt-get -s ACTION removes nothing
// outside allowed; the others are marked failed.
func (r *runner) aptSimulate(action string, pkgs []AptChange, allowed map[string]bool) []AptChange {
	prefix := "apt-" + action + ":"
	extra := func(set []AptChange) ([]string, error) {
		out, err := r.exec(aptCmd(append([]string{"apt-get", "-s", action, "-y"}, r.inst(set)...)...)...)
		if err != nil {
			return nil, err
		}
		var bad []string
		for _, m := range simRemv.FindAllStringSubmatch(out, -1) {
			n := r.pre.normName(m[1])
			if !allowed[n] {
				bad = append(bad, n)
			}
		}
		return bad, nil
	}
	if bad, err := extra(pkgs); err == nil && len(bad) == 0 {
		return pkgs
	}
	var ok []AptChange
	for _, a := range pkgs {
		bad, err := extra([]AptChange{a})
		switch {
		case err != nil:
			r.mark(prefix+a.Name, stepFailed, "", err)
		case len(bad) > 0:
			verb := "installing"
			if action == "remove" {
				verb = "removing"
			}
			r.mark(prefix+a.Name, stepFailed, "", fmt.Errorf("%s it would also remove %s from the new base", verb, strings.Join(bad, ", ")))
		default:
			ok = append(ok, a)
		}
	}
	return ok
}

// --- npm / pip ------------------------------------------------------------

func (r *runner) npm() {
	for _, n := range r.j.Plan.Npm {
		key := "npm:" + n.Name
		if r.done(key) {
			continue
		}
		if c, ok := r.pre.Npm[n.Name]; ok && c.Version == n.Version && n.Version != "" {
			r.mark(key, stepDone, "already in the new base", nil)
			continue
		}
		spec := n.Name
		if n.Version != "" {
			spec += "@" + n.Version
		}
		fmt.Fprintf(r.progress, "agentbox: npm install -g %s\n", spec)
		_, err := r.exec("npm", "install", "-g", "--no-fund", "--no-audit", spec)
		if err == nil {
			r.mark(key, stepDone, "", nil)
			continue
		}
		if n.Version == "" {
			r.mark(key, stepFailed, "", err)
			continue
		}
		fmt.Fprintf(r.progress, "agentbox: %s failed; installing the latest %s\n", spec, n.Name)
		if _, err2 := r.exec("npm", "install", "-g", "--no-fund", "--no-audit", n.Name); err2 != nil {
			r.mark(key, stepFailed, "", fmt.Errorf("%s: %v; latest: %v", spec, err, err2))
			continue
		}
		r.mark(key, stepDone, fmt.Sprintf("%s failed to install (%v); installed the latest version", spec, short1(err)), nil)
	}
}

func pipInstall(specs ...string) []string {
	return append([]string{"env", "PIP_ROOT_USER_ACTION=ignore", "PIP_DISABLE_PIP_VERSION_CHECK=1",
		"python3", "-m", "pip", "install", "--break-system-packages", "--no-input"}, specs...)
}

func (r *runner) pip() {
	var pending []LangChange
	for _, p := range r.j.Plan.Pip {
		key := "pip:" + p.Name
		if r.done(key) {
			continue
		}
		if c, ok := r.pre.Pip[NormalizePipName(p.Name)]; ok && c.Version == p.Version {
			r.mark(key, stepDone, "already in the new base", nil)
			continue
		}
		pending = append(pending, p)
	}
	if len(pending) == 0 {
		return
	}
	specs := make([]string, len(pending))
	for i, p := range pending {
		specs[i] = p.Name + "==" + p.Version
	}
	fmt.Fprintf(r.progress, "agentbox: pip install %s\n", strings.Join(specs, " "))
	if _, err := r.exec(pipInstall(specs...)...); err == nil {
		for _, p := range pending {
			r.mark("pip:"+p.Name, stepDone, "", nil)
		}
		return
	}
	for i, p := range pending {
		key := "pip:" + p.Name
		_, err := r.exec(pipInstall(specs[i])...)
		if err == nil {
			r.mark(key, stepDone, "", nil)
			continue
		}
		fmt.Fprintf(r.progress, "agentbox: %s failed; installing the latest %s\n", specs[i], p.Name)
		if _, err2 := r.exec(pipInstall(p.Name)...); err2 != nil {
			r.mark(key, stepFailed, "", fmt.Errorf("%s: %v; latest: %v", specs[i], err, err2))
			continue
		}
		r.mark(key, stepDone, fmt.Sprintf("%s failed to install (%v); installed the latest version", specs[i], short1(err)), nil)
	}
}

func short1(err error) string {
	s := err.Error()
	if len(s) > 160 {
		s = s[:160] + "..."
	}
	return s
}

// --- files ----------------------------------------------------------------

const (
	keyFiles     = "files"
	keyConflicts = "files-conflicts"
	keyCA        = "post:update-ca-certificates"
	keyLdconfig  = "post:ldconfig"
	keyAudit     = "check:dpkg"
)

// conflicts returns the plan entries to copy and those that already exist
// in the new container. The split is taken once, against the new
// container before anything was copied, and kept in the journal.
func (r *runner) conflicts() (copyList []string, conflict []string) {
	if f := r.j.Files; f != nil {
		return f.Copy, f.Conflict
	}
	if r.pre == nil {
		return nil, nil
	}
	for _, c := range r.j.Plan.Copy {
		if e, ok := r.pre.Files[c.Path]; ok {
			if c.Type == "d" && e.Type == "d" {
				continue
			}
			conflict = append(conflict, c.Path)
			continue
		}
		copyList = append(copyList, c.Path)
	}
	r.j.Files = &FileSplit{Copy: copyList, Conflict: conflict}
	if err := r.j.save(r.in.Dir); err != nil {
		fmt.Fprintf(r.progress, "agentbox: warning: cannot save replay journal: %v\n", err)
	}
	return copyList, conflict
}

func (r *runner) files() {
	if len(r.j.Plan.Copy) == 0 {
		return
	}
	copyList, conflict := r.conflicts()
	for _, p := range conflict {
		r.backups[p] = filepath.Join(r.j.BackupDir, filepath.FromSlash(strings.TrimPrefix(p, "/")))
	}
	if len(conflict) > 0 && !r.done(keyConflicts) {
		var files []string
		for _, p := range conflict {
			if r.j.Plan.copyType(p) != "d" {
				files = append(files, p)
			}
		}
		if err := r.saveFromSource(files, r.j.BackupDir); err != nil {
			r.mark(keyConflicts, stepFailed, "", err)
		} else {
			r.mark(keyConflicts, stepDone, "", nil)
		}
	}
	if len(copyList) > 0 && !r.done(keyFiles) {
		fmt.Fprintf(r.progress, "agentbox: copying %s into the new container\n", plural(len(copyList), "entry", "entries"))
		if err := r.copyFiles(copyList); err != nil {
			r.mark(keyFiles, stepFailed, "", err)
			return
		}
		r.mark(keyFiles, stepDone, "", nil)
	}
	var ca, lib bool
	for _, p := range copyList {
		if strings.HasPrefix(p, "/usr/local/share/ca-certificates/") {
			ca = true
		}
		if strings.HasPrefix(p, "/usr/local/lib/") {
			lib = true
		}
	}
	if ca && !r.done(keyCA) {
		_, err := r.exec("update-ca-certificates")
		r.markErr(keyCA, err)
	}
	if lib && !r.done(keyLdconfig) {
		_, err := r.exec("ldconfig")
		r.markErr(keyLdconfig, err)
	}
}

func (r *runner) markErr(key string, err error) {
	if err != nil {
		r.mark(key, stepFailed, "", err)
	} else {
		r.mark(key, stepDone, "", nil)
	}
}

func (p *Plan) copyType(path string) string {
	for _, c := range p.Copy {
		if c.Path == path {
			return c.Type
		}
	}
	return ""
}

func (r *runner) copyFiles(paths []string) error {
	sort.Strings(paths)
	pr, pw := io.Pipe()
	errc := make(chan error, 1)
	go func() {
		err := r.d.Exec(r.ctx, r.in.Source, tarCreate(), nulList(paths), pw, io.Discard)
		pw.CloseWithError(err)
		errc <- err
	}()
	var errBuf bytes.Buffer
	xerr := r.d.Exec(r.ctx, r.in.Target, tarExtract(), pr, io.Discard, &errBuf)
	pr.CloseWithError(io.ErrClosedPipe)
	serr := <-errc
	if serr != nil {
		return fmt.Errorf("read old container files: %w", serr)
	}
	if xerr != nil {
		return fmt.Errorf("write new container files: %w", xerr)
	}
	return nil
}

// audit runs dpkg --audit and apt-get check after apt changes.
func (r *runner) audit() {
	p := r.j.Plan
	if len(p.AptInstall)+len(p.AptRemove) == 0 {
		return
	}
	out, err := r.exec("dpkg", "--audit")
	if err == nil && strings.TrimSpace(out) != "" {
		err = fmt.Errorf("dpkg --audit: %s", lastLines(out, 5))
	}
	if err == nil {
		_, err = r.exec(aptCmd("apt-get", "check")...)
	}
	r.markErr(keyAudit, err)
}

// --- finish ---------------------------------------------------------------

func (r *runner) finish(rep *Report) error {
	if err := os.MkdirAll(r.j.BackupDir, 0o700); err != nil {
		return err
	}
	if err := atomicfile.Write(filepath.Join(r.j.BackupDir, "report.txt"), []byte(rep.String()), 0o600); err != nil {
		return err
	}
	if !rep.OK() {
		return nil
	}
	r.j.Complete = true
	data, err := json.MarshalIndent(r.j, "", "  ")
	if err != nil {
		return err
	}
	if err := atomicfile.Write(filepath.Join(r.j.BackupDir, JournalFile), append(data, '\n'), 0o600); err != nil {
		return err
	}
	err = os.Remove(filepath.Join(r.in.Dir, JournalFile))
	if errors.Is(err, os.ErrNotExist) {
		err = nil
	}
	return err
}

// SavePlan records a confirmed plan for source in dir before the new
// container exists, so that Run with a nil Plan (including after an
// interruption) replays exactly what was confirmed.
func SavePlan(dir, source string, p *Plan, now time.Time) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if j, err := LoadJournal(dir); err == nil && j != nil && j.Source == source && samePlan(j.Plan, p) {
		return nil
	}
	ts := now.UTC()
	j := &Journal{Version: 1, Source: source, CreatedAt: ts, Plan: p, Steps: map[string]*stepState{},
		BackupDir: newBackupDir(dir, ts)}
	return j.save(dir)
}

// newBackupDir names the backup directory of a new replay after its start
// time, with a suffix when an earlier replay (for example one discarded in
// the same second) already used the name.
func newBackupDir(dir string, ts time.Time) string {
	base := filepath.Join(dir, ts.Format("20060102-150405"))
	name := base
	for i := 2; ; i++ {
		if _, err := os.Lstat(name); errors.Is(err, os.ErrNotExist) {
			return name
		}
		name = fmt.Sprintf("%s-%d", base, i)
	}
}

// Accept settles a replay with failed items whose new container the user
// chose to use: the report (with OutcomeAccepted, keeping the failed items
// and their retry commands) and the journal, marked complete, move into
// the backup directory. It is also called after a successful replay and
// with a nil rep to finish an interrupted accept; without an unfinished
// journal it does nothing.
func Accept(dir string, rep *Report) error {
	_, err := settle(dir, rep, OutcomeAccepted)
	return err
}

// Discard settles a replay with failed items whose new container is
// removed: the report (with OutcomeRestored) stays in the backup
// directory with the backups, the journal moves there marked discarded,
// and no unfinished journal is left, so the next upgrade collects and
// confirms a new plan instead of resuming this one. rep may be nil when an
// interrupted restore is finished. It returns the backup directory ("" when
// there was no unfinished journal).
func Discard(dir string, rep *Report) (string, error) {
	return settle(dir, rep, OutcomeRestored)
}

func settle(dir string, rep *Report, outcome string) (string, error) {
	j, err := LoadJournal(dir)
	if err != nil || j == nil {
		return "", err
	}
	if err := os.MkdirAll(j.BackupDir, 0o700); err != nil {
		return "", err
	}
	reportPath := filepath.Join(j.BackupDir, "report.txt")
	switch {
	case rep != nil:
		if !rep.OK() {
			rep.Outcome = outcome
		}
		if err := atomicfile.Write(reportPath, []byte(rep.String()), 0o600); err != nil {
			return "", err
		}
	case outcome == OutcomeRestored:
		// Finishing an interrupted restore: Run wrote the report without
		// the outcome.
		data, err := os.ReadFile(reportPath)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		note := outcomeNote(outcome, -1, "")
		if !bytes.Contains(data, []byte(note)) {
			if err := atomicfile.Write(reportPath, append(data, note...), 0o600); err != nil {
				return "", err
			}
		}
	}
	if outcome == OutcomeAccepted {
		j.Complete = true
		j.Accepted = rep == nil || !rep.OK()
	} else {
		j.Discarded = true
	}
	data, err := json.MarshalIndent(j, "", "  ")
	if err != nil {
		return "", err
	}
	if err := atomicfile.Write(filepath.Join(j.BackupDir, JournalFile), append(data, '\n'), 0o600); err != nil {
		return "", err
	}
	if err := os.Remove(filepath.Join(dir, JournalFile)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	return j.BackupDir, nil
}
