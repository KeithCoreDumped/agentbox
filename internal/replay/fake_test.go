package replay

import (
	"archive/tar"
	"context"
	"crypto/md5"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"strings"
	"sync"
)

// fakeSys is an in-memory Debian-like container.
type fakeSys struct {
	arch      string
	packages  map[string]string // installed name -> version
	manual    map[string]bool
	conffiles map[string]string
	files     map[string]fakeFile
	npm       map[string]string // global npm name -> version
	pip       map[string]string // name -> version
	baseline  []byte            // content of BaselinePath, nil = absent
	lists     bool
	// repo is what apt-get update makes available: name -> candidate version.
	repo map[string]string
	// conflicts: installing key removes the listed packages.
	conflicts map[string][]string
	// localOnly marks installed packages with no apt source.
	localOnly map[string]bool
	// npmVersions/pipVersions: installable versions; "" key = latest.
	npmVersions map[string][]string
	pipVersions map[string][]string

	updateFails bool
	updated     bool
	calls       []string
	mu          sync.Mutex
}

type fakeFile struct {
	typ     string // f, l, d
	content string
	link    string
	mode    string
	owned   bool
}

func newFakeSys() *fakeSys {
	return &fakeSys{arch: "arm64", packages: map[string]string{}, manual: map[string]bool{},
		conffiles: map[string]string{}, files: map[string]fakeFile{}, npm: map[string]string{},
		pip: map[string]string{}, repo: map[string]string{}, conflicts: map[string][]string{},
		localOnly: map[string]bool{}, npmVersions: map[string][]string{}, pipVersions: map[string][]string{}}
}

func (s *fakeSys) clone() *fakeSys {
	c := newFakeSys()
	c.arch = s.arch
	for k, v := range s.packages {
		c.packages[k] = v
	}
	for k, v := range s.manual {
		c.manual[k] = v
	}
	for k, v := range s.conffiles {
		c.conffiles[k] = v
	}
	for k, v := range s.files {
		c.files[k] = v
	}
	for k, v := range s.npm {
		c.npm[k] = v
	}
	for k, v := range s.pip {
		c.pip[k] = v
	}
	c.lists = s.lists
	return c
}

func (s *fakeSys) put(path, content string) {
	s.files[path] = fakeFile{typ: "f", content: content, mode: "644"}
}

func hexSum(h []byte) string { return hex.EncodeToString(h) }

// snapshotJSON renders the collector document for this system.
func (s *fakeSys) snapshotJSON() map[string]any {
	var pk [][]string
	for _, n := range sortedKeys(s.packages) {
		pk = append(pk, []string{"ii ", n, s.packages[n]})
	}
	var man []string
	for _, n := range sortedKeys(s.manual) {
		man = append(man, n)
	}
	var cf [][]string
	for _, p := range sortedKeys(s.conffiles) {
		cf = append(cf, []string{p, s.conffiles[p]})
	}
	var files []map[string]any
	for _, p := range sortedKeys(s.files) {
		f := s.files[p]
		m := map[string]any{"p": p, "t": f.typ, "m": f.mode, "u": 0, "g": 0, "s": len(f.content)}
		if f.typ == "f" {
			h := sha256.Sum256([]byte(f.content))
			m["h"] = hexSum(h[:])
			if strings.HasPrefix(p, "/etc/") {
				mh := md5.Sum([]byte(f.content))
				m["md5"] = hexSum(mh[:])
			}
		}
		if f.typ == "l" {
			m["l"] = f.link
		}
		if f.owned {
			m["o"] = true
		}
		files = append(files, m)
	}
	var npm []map[string]any
	for _, n := range sortedKeys(s.npm) {
		pj, _ := json.Marshal(map[string]string{"name": n, "version": s.npm[n]})
		npm = append(npm, map[string]any{"dir": "/usr/local/lib/node_modules/" + n, "link": "", "packageJson": string(pj)})
	}
	var pip []map[string]any
	for _, n := range sortedKeys(s.pip) {
		dist := n + "-" + s.pip[n] + ".dist-info"
		pip = append(pip, map[string]any{"site": "/usr/local/lib/python3.13/dist-packages", "dist": dist,
			"metadata": "Metadata-Version: 2.1\nName: " + n + "\nVersion: " + s.pip[n],
			"record":   n + ".py,sha256=x,1\n" + dist + "/RECORD,,"})
	}
	return map[string]any{"format": 1, "arch": s.arch, "epoch": "2", "os": map[string]string{"id": "debian", "version": "13", "codename": "trixie"},
		"aptLists": s.lists, "packages": pk, "manual": man, "conffiles": cf, "mounts": []string{}, "files": files, "npm": npm, "pip": pip}
}

// fakeDocker dispatches commands to fake systems by container name.
type fakeDocker struct {
	mu     sync.Mutex
	sys    map[string]*fakeSys
	images map[string]*fakeSys
	pulled []string
	// pullable images (by ref) that Pull makes local.
	remote map[string]*fakeSys
}

func newFakeDocker() *fakeDocker {
	return &fakeDocker{sys: map[string]*fakeSys{}, images: map[string]*fakeSys{}, remote: map[string]*fakeSys{}}
}

func (d *fakeDocker) ImageID(_ context.Context, ref string) (string, error) {
	if _, ok := d.images[ref]; ok {
		return "sha256:" + ref, nil
	}
	return "", nil
}

func (d *fakeDocker) Pull(_ context.Context, ref string) error {
	d.pulled = append(d.pulled, ref)
	if s, ok := d.remote[ref]; ok {
		d.images[ref] = s
		return nil
	}
	return fmt.Errorf("pull %s: not found", ref)
}

func (d *fakeDocker) RunImage(ctx context.Context, image string, argv []string, stdin io.Reader, stdout, stderr io.Writer) error {
	ref := strings.TrimPrefix(image, "sha256:")
	s, ok := d.images[ref]
	if !ok {
		return fmt.Errorf("no image %s", image)
	}
	return d.run(s, argv, stdin, stdout)
}

func (d *fakeDocker) Exec(ctx context.Context, container string, argv []string, stdin io.Reader, stdout, stderr io.Writer) error {
	d.mu.Lock()
	s, ok := d.sys[container]
	d.mu.Unlock()
	if !ok {
		return fmt.Errorf("no container %s", container)
	}
	return d.run(s, argv, stdin, stdout)
}

func stripEnv(argv []string) []string {
	if len(argv) > 0 && argv[0] == "env" {
		i := 1
		for i < len(argv) && strings.Contains(argv[i], "=") {
			i++
		}
		return argv[i:]
	}
	return argv
}

func (d *fakeDocker) run(s *fakeSys, argv []string, stdin io.Reader, stdout io.Writer) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	argv = stripEnv(argv)
	cmd := strings.Join(argv, " ")
	s.calls = append(s.calls, cmd)
	switch {
	case cmd == "sh -s":
		return json.NewEncoder(stdout).Encode(s.snapshotJSON())
	case cmd == "cat "+BaselinePath:
		if s.baseline == nil {
			return fmt.Errorf("cat: no such file")
		}
		_, err := stdout.Write(s.baseline)
		return err
	case cmd == "apt-get update":
		if s.updateFails {
			return fmt.Errorf("apt-get update: Temporary failure resolving")
		}
		s.updated = true
		s.lists = true
		return nil
	case strings.HasPrefix(cmd, "apt-cache policy "):
		for _, n := range argv[2:] {
			inst, installed := s.packages[n]
			cand, inRepo := s.repo[n]
			if !installed && !inRepo {
				continue
			}
			fmt.Fprintf(stdout, "%s:\n", n)
			if installed {
				fmt.Fprintf(stdout, "  Installed: %s\n", inst)
			} else {
				fmt.Fprintf(stdout, "  Installed: (none)\n")
			}
			if inRepo {
				fmt.Fprintf(stdout, "  Candidate: %s\n  Version table:\n", cand)
			} else {
				fmt.Fprintf(stdout, "  Candidate: %s\n  Version table:\n", inst)
			}
			if installed {
				fmt.Fprintf(stdout, " *** %s 100\n", inst)
				if !s.localOnly[n] {
					fmt.Fprintf(stdout, "        500 http://deb.debian.org/debian trixie/main arm64 Packages\n")
				}
				fmt.Fprintf(stdout, "        100 /var/lib/dpkg/status\n")
			}
		}
		return nil
	case strings.HasPrefix(cmd, "apt-get -s install -y "):
		for _, n := range argv[4:] {
			if _, ok := s.repo[n]; !ok {
				return fmt.Errorf("E: Unable to locate package %s", n)
			}
			for _, c := range s.conflicts[n] {
				if _, ok := s.packages[c]; ok {
					fmt.Fprintf(stdout, "Remv %s [%s]\n", c, s.packages[c])
				}
			}
			fmt.Fprintf(stdout, "Inst %s (%s)\n", n, s.repo[n])
		}
		return nil
	case strings.HasPrefix(cmd, "apt-get install -y "):
		for _, n := range argv[3:] {
			if _, ok := s.repo[n]; !ok {
				return fmt.Errorf("E: Unable to locate package %s", n)
			}
		}
		for _, n := range argv[3:] {
			for _, c := range s.conflicts[n] {
				delete(s.packages, c)
			}
			s.packages[n] = s.repo[n]
			s.manual[n] = true
		}
		return nil
	case strings.HasPrefix(cmd, "apt-get -s remove -y "):
		for _, n := range argv[4:] {
			fmt.Fprintf(stdout, "Remv %s [%s]\n", n, s.packages[n])
		}
		return nil
	case strings.HasPrefix(cmd, "apt-get remove -y "):
		for _, n := range argv[3:] {
			delete(s.packages, n)
			delete(s.manual, n)
		}
		return nil
	case strings.HasPrefix(cmd, "apt-mark manual "):
		s.manual[argv[2]] = true
		return nil
	case cmd == "dpkg --audit", cmd == "apt-get check", cmd == "ldconfig", cmd == "update-ca-certificates":
		return nil
	case strings.HasPrefix(cmd, "npm install -g "):
		spec := argv[len(argv)-1]
		name, ver, _ := strings.Cut(spec[1:], "@")
		name = spec[:1] + name
		vs := s.npmVersions[name]
		if len(vs) == 0 {
			return fmt.Errorf("npm ERR! 404 %s", name)
		}
		if ver == "" {
			ver = vs[len(vs)-1]
		} else if !contains(vs, ver) {
			return fmt.Errorf("npm ERR! notarget %s", spec)
		}
		s.npm[name] = ver
		return nil
	case strings.HasPrefix(cmd, "python3 -m pip install "):
		var specs []string
		for _, a := range argv[4:] {
			if !strings.HasPrefix(a, "--") {
				specs = append(specs, a)
			}
		}
		res := map[string]string{}
		for _, spec := range specs {
			name, ver, _ := strings.Cut(spec, "==")
			vs := s.pipVersions[name]
			if len(vs) == 0 {
				return fmt.Errorf("ERROR: No matching distribution found for %s", spec)
			}
			if ver == "" {
				ver = vs[len(vs)-1]
			} else if !contains(vs, ver) {
				return fmt.Errorf("ERROR: No matching distribution found for %s", spec)
			}
			res[name] = ver
		}
		for k, v := range res {
			s.pip[k] = v
		}
		return nil
	case len(argv) > 0 && argv[0] == "tar" && contains(argv, "-cf"):
		data, _ := io.ReadAll(stdin)
		tw := tar.NewWriter(stdout)
		for _, p := range strings.Split(strings.TrimRight(string(data), "\x00"), "\x00") {
			f, ok := s.files["/"+p]
			if !ok {
				return fmt.Errorf("tar: %s: Cannot stat", p)
			}
			h := &tar.Header{Name: p, Mode: 0o644}
			switch f.typ {
			case "d":
				h.Typeflag, h.Name = tar.TypeDir, p+"/"
			case "l":
				h.Typeflag, h.Linkname = tar.TypeSymlink, f.link
			default:
				h.Typeflag, h.Size = tar.TypeReg, int64(len(f.content))
			}
			if err := tw.WriteHeader(h); err != nil {
				return err
			}
			if h.Typeflag == tar.TypeReg {
				_, _ = tw.Write([]byte(f.content))
			}
		}
		return tw.Close()
	case len(argv) > 0 && argv[0] == "tar" && contains(argv, "-xpf"):
		tr := tar.NewReader(stdin)
		for {
			h, err := tr.Next()
			if err == io.EOF {
				return nil
			}
			if err != nil {
				return err
			}
			p := "/" + strings.TrimSuffix(h.Name, "/")
			switch h.Typeflag {
			case tar.TypeDir:
				s.files[p] = fakeFile{typ: "d", mode: "755"}
			case tar.TypeSymlink:
				s.files[p] = fakeFile{typ: "l", link: h.Linkname, mode: "777"}
			default:
				b, _ := io.ReadAll(tr)
				s.files[p] = fakeFile{typ: "f", content: string(b), mode: "644"}
			}
		}
	}
	return fmt.Errorf("fake docker: unsupported command %q", cmd)
}

func contains(l []string, v string) bool {
	for _, x := range l {
		if x == v {
			return true
		}
	}
	return false
}

func callsWith(s *fakeSys, prefix string) []string {
	var out []string
	for _, c := range s.calls {
		if strings.HasPrefix(c, prefix) {
			out = append(out, c)
		}
	}
	sort.Strings(out)
	return out
}
