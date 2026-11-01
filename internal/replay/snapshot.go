package replay

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"path"
	"regexp"
	"sort"
	"strings"
)

// CollectorScript is the POSIX sh collector run as root in a container
// (`sh -s` with the script on stdin). The base image runs the same script at
// build time and stores its output as BaselinePath.
//
//go:embed collect.sh
var CollectorScript string

// BaselinePath is the baseline manifest written into the base image.
const BaselinePath = "/usr/share/agentbox/baseline.json"

// CollectorFormat is the document format produced by CollectorScript.
const CollectorFormat = 1

// Snapshot is one parsed collector document.
type Snapshot struct {
	Format    int
	Arch      string
	Epoch     string
	OS        OSInfo
	AptLists  bool
	Packages  map[string]Package // normalized name -> installed package
	Manual    map[string]bool
	Conffiles map[string]string // path -> md5 recorded by dpkg
	Mounts    []string
	Files     map[string]File
	Npm       map[string]NpmPackage // package name -> global package
	Pip       map[string]PipPackage // normalized name -> package
}

// OSInfo comes from /etc/os-release.
type OSInfo struct {
	ID       string `json:"id"`
	Version  string `json:"version"`
	Codename string `json:"codename"`
}

func (o OSInfo) String() string {
	s := strings.TrimSpace(o.ID + " " + o.Version)
	if o.Codename != "" {
		s += " (" + o.Codename + ")"
	}
	return s
}

// Package is one installed dpkg package.
type Package struct {
	Name    string
	Version string
	Status  string
}

// File is one filesystem entry. Type is find's %y (f, l, d, ...).
type File struct {
	Path   string
	Type   string
	Mode   string
	UID    int
	GID    int
	Size   int64
	SHA256 string
	MD5    string
	Link   string
	Owned  bool
}

// NpmPackage is one global npm package under /usr/local/lib/node_modules.
type NpmPackage struct {
	Name    string
	Version string
	Dir     string
	Link    string
}

// PipPackage is one system pip package under /usr/local/lib/python3*.
type PipPackage struct {
	Name    string
	Version string
	Site    string
	Dist    string
	Files   []string // absolute paths from RECORD / installed-files.txt
}

// bstr decodes collector strings: each code point < 256 is one byte.
type bstr string

func (b *bstr) UnmarshalJSON(data []byte) error {
	var s string
	if err := json.Unmarshal(data, &s); err != nil {
		return err
	}
	out := make([]byte, 0, len(s))
	for _, r := range s {
		if r > 0xff {
			// Not produced by the collector; keep the UTF-8 form.
			out = append(out, string(r)...)
			continue
		}
		out = append(out, byte(r))
	}
	*b = bstr(out)
	return nil
}

type rawSnapshot struct {
	Format    int                                  `json:"format"`
	Arch      bstr                                 `json:"arch"`
	Epoch     bstr                                 `json:"epoch"`
	OS        struct{ ID, Version, Codename bstr } `json:"os"`
	AptLists  bool                                 `json:"aptLists"`
	Packages  [][]bstr                             `json:"packages"`
	Manual    []bstr                               `json:"manual"`
	Conffiles [][]bstr                             `json:"conffiles"`
	Mounts    []bstr                               `json:"mounts"`
	Files     []rawFile                            `json:"files"`
	Npm       []rawNpm                             `json:"npm"`
	Pip       []rawPip                             `json:"pip"`
}

type rawFile struct {
	P   bstr  `json:"p"`
	T   bstr  `json:"t"`
	M   bstr  `json:"m"`
	U   int   `json:"u"`
	G   int   `json:"g"`
	S   int64 `json:"s"`
	H   bstr  `json:"h"`
	MD5 bstr  `json:"md5"`
	L   bstr  `json:"l"`
	O   bool  `json:"o"`
}

type rawNpm struct {
	Dir         bstr `json:"dir"`
	Link        bstr `json:"link"`
	PackageJSON bstr `json:"packageJson"`
}

type rawPip struct {
	Site     bstr `json:"site"`
	Dist     bstr `json:"dist"`
	Metadata bstr `json:"metadata"`
	Record   bstr `json:"record"`
}

// ParseSnapshot parses one collector document.
func ParseSnapshot(data []byte) (*Snapshot, error) {
	var r rawSnapshot
	if err := json.Unmarshal(data, &r); err != nil {
		return nil, fmt.Errorf("parse system snapshot: %w", err)
	}
	if r.Format != CollectorFormat {
		return nil, fmt.Errorf("unsupported system snapshot format %d", r.Format)
	}
	s := &Snapshot{
		Format:    r.Format,
		Arch:      string(r.Arch),
		Epoch:     strings.TrimSpace(string(r.Epoch)),
		OS:        OSInfo{ID: string(r.OS.ID), Version: string(r.OS.Version), Codename: string(r.OS.Codename)},
		AptLists:  r.AptLists,
		Packages:  map[string]Package{},
		Manual:    map[string]bool{},
		Conffiles: map[string]string{},
		Files:     map[string]File{},
		Npm:       map[string]NpmPackage{},
		Pip:       map[string]PipPackage{},
	}
	for _, p := range r.Packages {
		if len(p) != 3 {
			continue
		}
		status := string(p[0])
		// db:Status-Abbrev is "<want><status><err>"; status 'i' is installed.
		if len(status) < 2 || status[1] != 'i' {
			continue
		}
		name := s.normName(string(p[1]))
		s.Packages[name] = Package{Name: name, Version: string(p[2]), Status: strings.TrimSpace(status)}
	}
	for _, m := range r.Manual {
		s.Manual[s.normName(strings.TrimSpace(string(m)))] = true
	}
	for _, c := range r.Conffiles {
		if len(c) == 2 {
			s.Conffiles[string(c[0])] = string(c[1])
		}
	}
	for _, m := range r.Mounts {
		s.Mounts = append(s.Mounts, string(m))
	}
	for _, f := range r.Files {
		p := path.Clean(string(f.P))
		s.Files[p] = File{
			Path: p, Type: string(f.T), Mode: string(f.M), UID: f.U, GID: f.G, Size: f.S,
			SHA256: string(f.H), MD5: string(f.MD5), Link: string(f.L), Owned: f.O,
		}
	}
	for _, n := range r.Npm {
		dir := string(n.Dir)
		pkg := NpmPackage{Dir: dir, Link: string(n.Link)}
		var pj struct {
			Name    string `json:"name"`
			Version string `json:"version"`
		}
		if n.PackageJSON != "" && json.Unmarshal([]byte(n.PackageJSON), &pj) == nil {
			pkg.Name, pkg.Version = pj.Name, pj.Version
		}
		if pkg.Name == "" {
			pkg.Name = strings.TrimPrefix(dir, "/usr/local/lib/node_modules/")
		}
		s.Npm[pkg.Name] = pkg
	}
	for _, p := range r.Pip {
		pkg := PipPackage{Site: string(p.Site), Dist: string(p.Dist)}
		for _, line := range strings.Split(string(p.Metadata), "\n") {
			if v, ok := strings.CutPrefix(line, "Name: "); ok && pkg.Name == "" {
				pkg.Name = strings.TrimSpace(v)
			} else if v, ok := strings.CutPrefix(line, "Version: "); ok && pkg.Version == "" {
				pkg.Version = strings.TrimSpace(v)
			}
		}
		if pkg.Name == "" {
			continue
		}
		pkg.Files = recordPaths(pkg.Site, pkg.Dist, string(p.Record))
		s.Pip[NormalizePipName(pkg.Name)] = pkg
	}
	return s, nil
}

// normName drops the native or "all" architecture qualifier.
func (s *Snapshot) normName(n string) string {
	if i := strings.LastIndexByte(n, ':'); i > 0 {
		a := n[i+1:]
		if a == s.Arch || a == "all" {
			return n[:i]
		}
	}
	return n
}

// recordPaths resolves RECORD (csv: path,hash,size) or installed-files.txt
// (paths relative to the egg-info directory) into absolute paths.
func recordPaths(site, dist, record string) []string {
	var out []string
	base := site
	if strings.HasSuffix(dist, ".egg-info") {
		base = path.Join(site, dist)
	}
	for _, line := range strings.Split(record, "\n") {
		line = strings.TrimRight(line, "\r")
		if line == "" {
			continue
		}
		p := line
		if strings.HasSuffix(dist, ".dist-info") {
			p = csvFirst(line)
		}
		if p == "" {
			continue
		}
		if !strings.HasPrefix(p, "/") {
			p = path.Join(base, p)
		}
		out = append(out, path.Clean(p))
	}
	return out
}

func csvFirst(line string) string {
	if strings.HasPrefix(line, `"`) {
		var b strings.Builder
		for i := 1; i < len(line); i++ {
			if line[i] == '"' {
				if i+1 < len(line) && line[i+1] == '"' {
					b.WriteByte('"')
					i++
					continue
				}
				return b.String()
			}
			b.WriteByte(line[i])
		}
		return b.String()
	}
	if i := strings.IndexByte(line, ','); i >= 0 {
		return line[:i]
	}
	return line
}

var pipNameRun = regexp.MustCompile(`[-_.]+`)

// NormalizePipName applies PEP 503 name normalization.
func NormalizePipName(n string) string {
	return strings.ToLower(pipNameRun.ReplaceAllString(n, "-"))
}

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
