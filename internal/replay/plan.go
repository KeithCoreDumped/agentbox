package replay

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"path"
	"regexp"
	"sort"
	"strings"
	"time"
)

// PlanVersion is the Plan schema stored in journals.
const PlanVersion = 1

// Plan is the result of collect + diff + filter: what replay will restore in
// the new container and what it only reports.
type Plan struct {
	Version   int       `json:"version"`
	Source    string    `json:"source"`
	CreatedAt time.Time `json:"createdAt"`
	// Baseline describes where the old base's baseline came from.
	Baseline string `json:"baseline"`
	// Unavailable is set when no baseline could be obtained; nothing is
	// restored and the report only says so.
	Unavailable string `json:"unavailable,omitempty"`
	SourceOS    string `json:"sourceOS,omitempty"`

	AptInstall []AptChange  `json:"aptInstall,omitempty"`
	AptRemove  []AptChange  `json:"aptRemove,omitempty"`
	Npm        []LangChange `json:"npm,omitempty"`
	Pip        []LangChange `json:"pip,omitempty"`
	// Copy lists unowned new entries under /usr/local and /opt, parents
	// first. Directories are included only when they hold copied entries or
	// are empty.
	Copy []PathChange `json:"copy,omitempty"`

	// Report-only categories.
	Etc        []PathChange `json:"etc,omitempty"`        // added/modified/deleted /etc files
	Usr        []PathChange `json:"usr,omitempty"`        // unowned files elsewhere in /usr
	LocalBase  []PathChange `json:"localBase,omitempty"`  // modified/deleted base files in /usr/local, /opt
	Debs       []AptChange  `json:"debs,omitempty"`       // not installed from an apt source
	NpmLinks   []LangChange `json:"npmLinks,omitempty"`   // npm link'ed globals
	NpmRemoved []LangChange `json:"npmRemoved,omitempty"` // base globals removed
	PipRemoved []LangChange `json:"pipRemoved,omitempty"` // base packages removed

	Filtered []Filtered `json:"filtered,omitempty"`
}

// AptChange is one apt package to install or remove.
type AptChange struct {
	Name    string `json:"name"`
	Version string `json:"version,omitempty"` // version in the old container (or old base for removals)
}

// LangChange is one npm or pip package.
type LangChange struct {
	Name    string `json:"name"`
	Version string `json:"version,omitempty"`
	Link    string `json:"link,omitempty"`
}

// PathChange is one filesystem change.
type PathChange struct {
	Path string `json:"path"`
	Kind string `json:"kind"` // added, modified, deleted
	Type string `json:"type,omitempty"`
	Size int64  `json:"size,omitempty"`
}

// Filtered is a change that replay deliberately ignores.
type Filtered struct {
	Path   string `json:"path"`
	Reason string `json:"reason"`
}

// Change kinds.
const (
	KindAdded    = "added"
	KindModified = "modified"
	KindDeleted  = "deleted"
)

// PlanInput selects the old container and its base image.
type PlanInput struct {
	Docker Docker
	// Source is the old container. It must be running.
	Source string
	// BaseImage is the old base image (tag or ID). Used only when Source has
	// no baseline manifest: a throwaway container of it is collected instead.
	BaseImage string
	// BaseImageID is the recorded image ID of the old base. When set, a local
	// image with this ID is preferred, and a pulled BaseImage must match it.
	BaseImageID string
	// Progress receives one-line status messages; nil discards them.
	Progress io.Writer
	Now      func() time.Time
}

// Prepare collects the old container, obtains the old base's baseline,
// and returns the diff after filtering. A Plan with Unavailable set is
// returned (with a nil error) when the baseline cannot be obtained.
func Prepare(ctx context.Context, in PlanInput) (*Plan, error) {
	if in.Docker == nil || in.Source == "" {
		return nil, fmt.Errorf("replay: docker and source container are required")
	}
	now := time.Now
	if in.Now != nil {
		now = in.Now
	}
	progress := in.Progress
	if progress == nil {
		progress = io.Discard
	}
	fmt.Fprintf(progress, "agentbox: collecting system changes in %s\n", in.Source)
	cur, err := collect(ctx, in.Docker, in.Source)
	if err != nil {
		return nil, err
	}
	base, from, reason := baseline(ctx, in, progress)
	if base == nil {
		return &Plan{Version: PlanVersion, Source: in.Source, CreatedAt: now().UTC(), Unavailable: reason, SourceOS: cur.OS.String()}, nil
	}
	p := Diff(base, cur)
	p.Source = in.Source
	p.CreatedAt = now().UTC()
	p.Baseline = from
	if cur.AptLists && len(p.AptInstall) > 0 {
		if err := classifyDebs(ctx, in.Docker, in.Source, p); err != nil {
			fmt.Fprintf(progress, "agentbox: warning: cannot check apt sources in the old container: %v\n", err)
		}
	}
	return p, nil
}

func baseline(ctx context.Context, in PlanInput, progress io.Writer) (*Snapshot, string, string) {
	var buf bytes.Buffer
	if err := in.Docker.Exec(ctx, in.Source, []string{"cat", BaselinePath}, nil, &buf, io.Discard); err == nil {
		if s, perr := ParseSnapshot(buf.Bytes()); perr == nil {
			return s, "baseline manifest " + BaselinePath, ""
		}
	}
	if in.BaseImage == "" && in.BaseImageID == "" {
		return nil, "", "the old base image is unknown and the container has no baseline manifest"
	}
	image := ""
	if in.BaseImageID != "" {
		if id, err := in.Docker.ImageID(ctx, in.BaseImageID); err == nil && id != "" {
			image = id
		}
	}
	if image == "" && in.BaseImage != "" {
		id, _ := in.Docker.ImageID(ctx, in.BaseImage)
		if id == "" || (in.BaseImageID != "" && id != in.BaseImageID) {
			fmt.Fprintf(progress, "agentbox: pulling old base image %s to determine the original system state\n", in.BaseImage)
			if err := in.Docker.Pull(ctx, in.BaseImage); err != nil {
				return nil, "", fmt.Sprintf("old base image %s is not available: %v", in.BaseImage, err)
			}
			id, _ = in.Docker.ImageID(ctx, in.BaseImage)
		}
		if id == "" {
			return nil, "", fmt.Sprintf("old base image %s is not available", in.BaseImage)
		}
		if in.BaseImageID != "" && id != in.BaseImageID {
			return nil, "", fmt.Sprintf("old base image %s is now %s, not the recorded %s", in.BaseImage, short(id), short(in.BaseImageID))
		}
		image = id
	}
	if image == "" {
		return nil, "", fmt.Sprintf("old base image %s is not available locally", short(in.BaseImageID))
	}
	fmt.Fprintf(progress, "agentbox: collecting the original system state from old base image %s\n", displayImage(in.BaseImage, image))
	var out, errBuf bytes.Buffer
	if err := in.Docker.RunImage(ctx, image, []string{"sh", "-s"}, strings.NewReader(CollectorScript), &out, &errBuf); err != nil {
		return nil, "", fmt.Sprintf("cannot collect old base image %s: %v", displayImage(in.BaseImage, image), err)
	}
	s, err := ParseSnapshot(out.Bytes())
	if err != nil {
		return nil, "", fmt.Sprintf("cannot collect old base image %s: %v", displayImage(in.BaseImage, image), err)
	}
	return s, "live collection of " + displayImage(in.BaseImage, image), ""
}

func displayImage(ref, id string) string {
	if ref != "" {
		return ref
	}
	return short(id)
}

func short(id string) string {
	id = strings.TrimPrefix(id, "sha256:")
	if len(id) > 12 {
		return id[:12]
	}
	return id
}

// Diff compares an old container snapshot with its base's baseline.
func Diff(base, cur *Snapshot) *Plan {
	p := &Plan{Version: PlanVersion, SourceOS: cur.OS.String()}
	diffApt(base, cur, p)
	diffLang(base, cur, p)
	diffFiles(base, cur, p)
	return p
}

func diffApt(base, cur *Snapshot, p *Plan) {
	for _, n := range sortedKeys(cur.Manual) {
		pkg, ok := cur.Packages[n]
		if !ok || base.Manual[n] {
			continue
		}
		p.AptInstall = append(p.AptInstall, AptChange{Name: n, Version: pkg.Version})
	}
	for _, n := range sortedKeys(base.Packages) {
		if _, ok := cur.Packages[n]; ok {
			continue
		}
		p.AptRemove = append(p.AptRemove, AptChange{Name: n, Version: base.Packages[n].Version})
	}
}

func diffLang(base, cur *Snapshot, p *Plan) {
	for _, n := range sortedKeys(cur.Npm) {
		c := cur.Npm[n]
		if b, ok := base.Npm[n]; ok && b.Version == c.Version && b.Link == c.Link {
			continue
		}
		if c.Link != "" {
			p.NpmLinks = append(p.NpmLinks, LangChange{Name: c.Name, Version: c.Version, Link: c.Link})
			continue
		}
		p.Npm = append(p.Npm, LangChange{Name: c.Name, Version: c.Version})
	}
	for _, n := range sortedKeys(base.Npm) {
		if _, ok := cur.Npm[n]; !ok {
			p.NpmRemoved = append(p.NpmRemoved, LangChange{Name: base.Npm[n].Name, Version: base.Npm[n].Version})
		}
	}
	for _, n := range sortedKeys(cur.Pip) {
		c := cur.Pip[n]
		if b, ok := base.Pip[n]; ok && b.Version == c.Version {
			continue
		}
		p.Pip = append(p.Pip, LangChange{Name: c.Name, Version: c.Version})
	}
	for _, n := range sortedKeys(base.Pip) {
		if _, ok := cur.Pip[n]; !ok {
			p.PipRemoved = append(p.PipRemoved, LangChange{Name: base.Pip[n].Name, Version: base.Pip[n].Version})
		}
	}
}

type root int

const (
	rootNone  root = iota
	rootEtc        // /etc
	rootLocal      // /usr/local and /opt
	rootUsr        // rest of /usr (unowned files only)
)

func rootOf(p string) root {
	switch {
	case p == "/etc" || strings.HasPrefix(p, "/etc/"):
		return rootEtc
	case p == "/usr/local" || strings.HasPrefix(p, "/usr/local/") || p == "/opt" || strings.HasPrefix(p, "/opt/"):
		return rootLocal
	case strings.HasPrefix(p, "/usr/"):
		return rootUsr
	}
	return rootNone
}

func sameEntry(a, b File) bool {
	return a.Type == b.Type && a.SHA256 == b.SHA256 && a.Link == b.Link &&
		a.Mode == b.Mode && a.UID == b.UID && a.GID == b.GID
}

func diffFiles(base, cur *Snapshot, p *Plan) {
	f := newFilter(base, cur)
	var added []File
	for _, k := range sortedKeys(cur.Files) {
		c := cur.Files[k]
		r := rootOf(k)
		if r == rootNone || k == "/etc" || k == "/usr/local" || k == "/opt" {
			continue
		}
		b, inBase := base.Files[k]
		if inBase && sameEntry(b, c) {
			continue
		}
		if inBase && c.Type == "d" && b.Type == "d" {
			continue // directory metadata only
		}
		kind := KindAdded
		if inBase {
			kind = KindModified
		}
		if reason := f.reason(c, kind); reason != "" {
			if c.Type != "d" {
				p.Filtered = append(p.Filtered, Filtered{Path: k, Reason: reason})
			}
			continue
		}
		pc := PathChange{Path: k, Kind: kind, Type: c.Type, Size: c.Size}
		switch r {
		case rootEtc:
			if c.Type != "d" {
				p.Etc = append(p.Etc, pc)
			}
		case rootUsr:
			p.Usr = append(p.Usr, pc)
		case rootLocal:
			if kind == KindAdded {
				added = append(added, c)
			} else if c.Type != "d" {
				p.LocalBase = append(p.LocalBase, pc)
			}
		}
	}
	for _, k := range sortedKeys(base.Files) {
		b := base.Files[k]
		if _, ok := cur.Files[k]; ok || b.Type == "d" {
			continue
		}
		r := rootOf(k)
		if r == rootNone {
			continue
		}
		if reason := f.reason(b, KindDeleted); reason != "" {
			p.Filtered = append(p.Filtered, Filtered{Path: k, Reason: reason})
			continue
		}
		pc := PathChange{Path: k, Kind: KindDeleted, Type: b.Type}
		switch r {
		case rootEtc:
			p.Etc = append(p.Etc, pc)
		case rootUsr:
			p.Usr = append(p.Usr, pc)
		case rootLocal:
			p.LocalBase = append(p.LocalBase, pc)
		}
	}
	p.Copy = copySet(added, cur)
}

// copySet keeps added non-directories, plus added directories that hold a
// kept entry or are empty in the old container.
func copySet(added []File, cur *Snapshot) []PathChange {
	keep := map[string]bool{}
	isAdded := map[string]bool{}
	for _, a := range added {
		isAdded[a.Path] = true
	}
	for _, a := range added {
		if a.Type == "d" {
			continue
		}
		keep[a.Path] = true
		for d := path.Dir(a.Path); isAdded[d]; d = path.Dir(d) {
			keep[d] = true
		}
	}
	hasChild := map[string]bool{}
	for k := range cur.Files {
		hasChild[path.Dir(k)] = true
	}
	for _, a := range added {
		if a.Type == "d" && !hasChild[a.Path] {
			keep[a.Path] = true
			for d := path.Dir(a.Path); isAdded[d]; d = path.Dir(d) {
				keep[d] = true
			}
		}
	}
	var out []PathChange
	for _, a := range added {
		if keep[a.Path] {
			out = append(out, PathChange{Path: a.Path, Kind: KindAdded, Type: a.Type, Size: a.Size})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out
}

type filter struct {
	base, cur *Snapshot
	pipFiles  map[string]string
}

func newFilter(base, cur *Snapshot) *filter {
	f := &filter{base: base, cur: cur, pipFiles: map[string]string{}}
	for _, s := range []*Snapshot{base, cur} {
		for _, p := range s.Pip {
			for _, file := range p.Files {
				f.pipFiles[file] = p.Name
			}
		}
	}
	return f
}

var accountFiles = map[string]bool{
	"/etc/passwd": true, "/etc/group": true, "/etc/shadow": true, "/etc/gshadow": true,
	"/etc/subuid": true, "/etc/subgid": true, "/etc/.pwd.lock": true,
}

var runtimeFiles = map[string]bool{
	"/etc/hostname": true, "/etc/hosts": true, "/etc/resolv.conf": true, "/etc/mtab": true,
}

var generatedNames = map[string]bool{
	"icon-theme.cache": true, "loaders.cache": true, "giomodule.cache": true,
	"gschemas.compiled": true, "mime.cache": true, "immodules.cache": true,
}

var serviceLink = regexp.MustCompile(`^/etc/(rc[0-6S]\.d/|systemd/(system|user)/[^/]+\.(wants|requires)/)`)

// reason returns why a change is ignored, or "".
func (f *filter) reason(e File, kind string) string {
	p := e.Path
	name := path.Base(p)
	switch {
	case strings.HasPrefix(name, "orbstack-root"):
		return "injected by OrbStack"
	case strings.HasPrefix(p, "/etc/ssl/certs/"):
		return "generated by update-ca-certificates"
	case strings.HasPrefix(p, "/etc/alternatives/") || (e.Type == "l" && strings.HasPrefix(e.Link, "/etc/alternatives/")):
		return "managed by update-alternatives"
	case p == "/etc/ld.so.cache":
		return "generated by ldconfig"
	case accountFiles[strings.TrimSuffix(p, "-")]:
		return "account database (the workspace user is recreated by agentbox, package users by apt)"
	case runtimeFiles[p]:
		return "provided by the container runtime"
	case p == "/etc/machine-id" || p == "/var/lib/dbus/machine-id":
		return "generated per system"
	case e.Type == "l" && serviceLink.MatchString(p):
		return "service link managed by package scripts"
	case p == "/usr/local/bin/agentbox-exec" || strings.HasPrefix(p, "/usr/share/agentbox/") || p == "/opt/agentbox" || strings.HasPrefix(p, "/opt/agentbox/"):
		return "managed by agentbox"
	case strings.HasSuffix(p, ".pyc") || strings.Contains(p, "/__pycache__/"):
		return "Python bytecode cache"
	case p == "/usr/local/lib/node_modules" || strings.HasPrefix(p, "/usr/local/lib/node_modules/"):
		return "part of a global npm package (reinstalled by npm)"
	case e.Type == "l" && npmWrapper(p, e.Link):
		return "npm command wrapper (regenerated by npm)"
	}
	if pkg, ok := f.pipFiles[p]; ok {
		return "installed by pip package " + pkg + " (reinstalled by pip)"
	}
	if rootOf(p) == rootUsr {
		switch {
		case p == "/usr/share/info/dir" || p == "/usr/share/info/dir.old":
			return "generated by install-info"
		case generatedNames[name] || strings.HasPrefix(name, "fonts.cache-"):
			return "generated cache"
		case strings.HasPrefix(p, "/usr/share/mime/"):
			return "generated by update-mime-database"
		case p == "/usr/lib/locale/locale-archive":
			return "generated by locale-gen"
		}
	}
	switch kind {
	case KindDeleted:
		// A dpkg file gone together with its package (purged or upgraded).
		if e.Owned {
			if _, still := f.cur.Conffiles[p]; !still {
				return "removed together with its dpkg package"
			}
		}
	default:
		if e.Owned {
			if want, ok := f.cur.Conffiles[p]; ok {
				if e.MD5 != "" && e.MD5 == want {
					return "unmodified conffile of an installed package (provided by apt)"
				}
				return ""
			}
			return "installed by a dpkg package"
		}
	}
	return ""
}

func npmWrapper(p, link string) bool {
	if !strings.HasPrefix(p, "/usr/local/bin/") {
		return false
	}
	t := link
	if !strings.HasPrefix(t, "/") {
		t = path.Join(path.Dir(p), t)
	}
	return strings.HasPrefix(path.Clean(t), "/usr/local/lib/node_modules/")
}

// classifyDebs moves packages whose installed version came from no apt
// source (dpkg -i of a local .deb) from AptInstall to Debs.
func classifyDebs(ctx context.Context, d Docker, container string, p *Plan) error {
	names := make([]string, 0, len(p.AptInstall))
	for _, a := range p.AptInstall {
		names = append(names, a.Name)
	}
	out, err := execOut(ctx, d, container, append([]string{"apt-cache", "policy"}, names...), nil)
	if err != nil {
		return err
	}
	pol := ParsePolicy(out)
	var keep []AptChange
	for _, a := range p.AptInstall {
		if info, ok := pol[a.Name]; ok && info.Installed != "" && info.LocalOnly {
			p.Debs = append(p.Debs, a)
			continue
		}
		keep = append(keep, a)
	}
	p.AptInstall = keep
	return nil
}

// Policy is one package block of `apt-cache policy`.
type Policy struct {
	Installed string
	Candidate string
	// LocalOnly reports that the installed version is listed only by
	// /var/lib/dpkg/status, i.e. no configured apt source provides it.
	LocalOnly bool
}

var (
	policyHeader  = regexp.MustCompile(`^(\S+):$`)
	policyVersion = regexp.MustCompile(`^ (\*\*\*| {3}) (\S+) (-?\d+)$`)
	policySource  = regexp.MustCompile(`^\s+(-?\d+) (.+)$`)
)

// ParsePolicy parses `apt-cache policy PKG...` output.
func ParsePolicy(out string) map[string]Policy {
	res := map[string]Policy{}
	var name string
	var cur Policy
	inInstalled := false
	sources := 0
	flush := func() {
		if name == "" {
			return
		}
		if cur.Installed != "" && cur.Installed != "(none)" {
			cur.LocalOnly = sources == 0
		}
		res[name] = cur
	}
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimRight(line, "\r")
		if m := policyHeader.FindStringSubmatch(line); m != nil {
			if inInstalled {
				inInstalled = false
			}
			flush()
			name, cur, sources = m[1], Policy{}, 0
			continue
		}
		t := strings.TrimSpace(line)
		if v, ok := strings.CutPrefix(t, "Installed: "); ok {
			cur.Installed = v
			continue
		}
		if v, ok := strings.CutPrefix(t, "Candidate: "); ok {
			cur.Candidate = v
			continue
		}
		if m := policyVersion.FindStringSubmatch(line); m != nil {
			inInstalled = m[1] == "***"
			continue
		}
		if m := policySource.FindStringSubmatch(line); m != nil && inInstalled {
			if strings.TrimSpace(m[2]) != "/var/lib/dpkg/status" {
				sources++
			}
		}
	}
	flush()
	return res
}

// Counts summarizes a plan for the confirmation text.
type Counts struct {
	AptInstall, AptRemove, Npm, Pip, Files             int
	EtcChanged, EtcDeleted, Usr, LocalBase, Debs, Lang int
}

// Count summarizes p.
func (p *Plan) Count() Counts {
	c := Counts{AptInstall: len(p.AptInstall), AptRemove: len(p.AptRemove), Npm: len(p.Npm), Pip: len(p.Pip),
		Usr: len(p.Usr), LocalBase: len(p.LocalBase), Debs: len(p.Debs),
		Lang: len(p.NpmLinks) + len(p.NpmRemoved) + len(p.PipRemoved)}
	for _, f := range p.Copy {
		if f.Type != "d" {
			c.Files++
		}
	}
	for _, e := range p.Etc {
		if e.Kind == KindDeleted {
			c.EtcDeleted++
		} else {
			c.EtcChanged++
		}
	}
	return c
}

// ConfirmQuestion follows ConfirmText; the caller asks it with the shared
// interaction rules (non-interactive use requires --yes).
const ConfirmQuestion = "Continue? [y/N]"

// ConfirmText is the cross-epoch confirmation text, without the question.
// name is the workspace container's display name; from/to are environment
// versions such as e2-r5 and e3-r1.
func ConfirmText(p *Plan, name, from, to string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Upgrading %s from %s to %s creates a new system environment.\n", name, from, to)
	if p.Unavailable != "" {
		fmt.Fprintf(&b, "System changes in the old container cannot be determined: %s.\n", p.Unavailable)
		b.WriteString("Nothing will be restored; apt packages, /usr/local, /opt and /etc changes are lost.\n")
		b.WriteString("HOME, the workspace and grant mounts are not affected.\n")
		return b.String()
	}
	c := p.Count()
	var restore []string
	if n := c.AptInstall; n > 0 {
		restore = append(restore, plural(n, "apt package", "apt packages"))
	}
	if n := c.AptRemove; n > 0 {
		restore = append(restore, plural(n, "apt removal", "apt removals"))
	}
	if n := c.Npm; n > 0 {
		restore = append(restore, plural(n, "npm package", "npm packages"))
	}
	if n := c.Pip; n > 0 {
		restore = append(restore, plural(n, "pip package", "pip packages"))
	}
	if n := c.Files; n > 0 {
		restore = append(restore, plural(n, "file", "files")+" in /usr/local and /opt")
	}
	if len(restore) == 0 {
		b.WriteString("Will try to restore: nothing (no restorable system changes found).\n")
	} else {
		fmt.Fprintf(&b, "Will try to restore: %s.\n", strings.Join(restore, ", "))
	}
	var backed []string
	if n := c.EtcChanged; n > 0 {
		backed = append(backed, plural(n, "modified file", "modified files")+" in /etc")
	}
	if n := c.Usr; n > 0 {
		backed = append(backed, plural(n, "file", "files")+" in /usr")
	}
	if n := c.LocalBase; n > 0 {
		backed = append(backed, plural(n, "changed base file", "changed base files")+" in /usr/local and /opt")
	}
	if len(backed) > 0 {
		fmt.Fprintf(&b, "Will not restore (backed up and listed): %s.\n", strings.Join(backed, ", "))
	}
	var listed []string
	if n := c.EtcDeleted; n > 0 {
		listed = append(listed, plural(n, "deleted file", "deleted files")+" in /etc")
	}
	if n := c.Debs; n > 0 {
		listed = append(listed, plural(n, "package", "packages")+" not from an apt source")
	}
	if n := c.Lang; n > 0 {
		listed = append(listed, plural(n, "linked or removed npm/pip package", "linked or removed npm/pip packages"))
	}
	if len(listed) > 0 {
		fmt.Fprintf(&b, "Will not restore (listed only): %s.\n", strings.Join(listed, ", "))
	}
	b.WriteString("HOME, the workspace and grant mounts are not affected.\n")
	return b.String()
}

func plural(n int, one, many string) string {
	if n == 1 {
		return "1 " + one
	}
	return fmt.Sprintf("%d %s", n, many)
}
