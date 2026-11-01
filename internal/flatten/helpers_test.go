package flatten

import (
	"archive/tar"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"path"
	"sort"
	"strings"
	"testing"
	"time"
)

// ent describes one tar member for test layers.
type ent struct {
	name   string
	typ    byte
	mode   int64
	body   string
	link   string
	uid    int
	gid    int
	xattrs map[string]string
	mtime  int64
	major  int64
	minor  int64
	raw    []byte // a hand-made header+data block sequence, written verbatim
}

func dir(name string) ent { return ent{name: name, typ: tar.TypeDir, mode: 0o755, mtime: 1000} }
func file(name, body string) ent {
	return ent{name: name, typ: tar.TypeReg, mode: 0o644, body: body, mtime: 2000}
}
func wh(p string) ent {
	d, b := path.Split(p)
	return ent{name: d + whiteoutPrefix + b, typ: tar.TypeReg}
}
func opq(d string) ent { return ent{name: d + "/" + opaqueMarker, typ: tar.TypeReg} }
func sym(name, to string) ent {
	return ent{name: name, typ: tar.TypeSymlink, link: to, mode: 0o777, mtime: 3000}
}
func hl(name, to string) ent {
	return ent{name: name, typ: tar.TypeLink, link: to, mode: 0o644, mtime: 2000}
}
func fifo(name string) ent { return ent{name: name, typ: tar.TypeFifo, mode: 0o600, mtime: 4000} }
func chr(name string, ma, mi int64) ent {
	return ent{name: name, typ: tar.TypeChar, mode: 0o666, major: ma, minor: mi, mtime: 5000}
}
func blk(name string, ma, mi int64) ent {
	return ent{name: name, typ: tar.TypeBlock, mode: 0o660, major: ma, minor: mi, mtime: 5000}
}

func (e ent) with(f func(*ent)) ent { f(&e); return e }

func mkTar(t testing.TB, ents ...ent) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, e := range ents {
		if e.raw != nil {
			if err := tw.Flush(); err != nil {
				t.Fatal(err)
			}
			buf.Write(e.raw)
			continue
		}
		name := e.name
		if e.typ == tar.TypeDir && !strings.HasSuffix(name, "/") {
			name += "/"
		}
		h := &tar.Header{Typeflag: e.typ, Name: name, Mode: e.mode, Linkname: e.link, Uid: e.uid, Gid: e.gid,
			ModTime: time.Unix(e.mtime, 0), Devmajor: e.major, Devminor: e.minor}
		if e.typ == tar.TypeReg {
			h.Size = int64(len(e.body))
		}
		if len(e.xattrs) > 0 {
			h.PAXRecords = map[string]string{}
			for k, v := range e.xattrs {
				h.PAXRecords["SCHILY.xattr."+k] = v
			}
		}
		if err := tw.WriteHeader(h); err != nil {
			t.Fatalf("header %q: %v", e.name, err)
		}
		if e.typ == tar.TypeReg && e.body != "" {
			if _, err := io.WriteString(tw, e.body); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// vino is the metadata and content of one object in the reference view.
type vino struct {
	typ          byte
	mode         int64
	uid, gid     int
	uname, gname string
	link         string
	major, minor int64
	xattrs       string
	sum          string
	mtime        int64
}

type view map[string]*vino

func meta(h *tar.Header, content []byte) *vino {
	var xs []string
	for k, v := range h.PAXRecords {
		if strings.HasPrefix(k, "SCHILY.xattr.") {
			xs = append(xs, k+"="+v)
		}
	}
	sort.Strings(xs)
	typ := h.Typeflag
	if typ == '\x00' || typ == tar.TypeGNUSparse {
		typ = tar.TypeReg
	}
	v := &vino{typ: typ, mode: h.Mode, uid: h.Uid, gid: h.Gid, uname: h.Uname, gname: h.Gname,
		major: h.Devmajor, minor: h.Devminor, xattrs: strings.Join(xs, ","), mtime: h.ModTime.Unix()}
	if typ == tar.TypeSymlink {
		v.link = h.Linkname
	}
	if typ == tar.TypeReg {
		s := sha256.Sum256(content)
		v.sum = hex.EncodeToString(s[:8])
	}
	return v
}

func (v view) delSubtree(p string) {
	if p == "" {
		for k := range v {
			delete(v, k)
		}
		return
	}
	delete(v, p)
	for k := range v {
		if strings.HasPrefix(k, p+"/") {
			delete(v, k)
		}
	}
}

func (v view) delChildren(p string) {
	for k := range v {
		if p == "" || strings.HasPrefix(k, p+"/") {
			delete(v, k)
		}
	}
}

// apply is an independent reference implementation of applying one OCI
// layer changeset: the layer's whiteouts and opaque markers act on the
// layers below, then its entries are added in archive order.
func (v view) apply(t testing.TB, data []byte) {
	t.Helper()
	type item struct {
		p   string
		h   *tar.Header
		buf []byte
	}
	var items []item
	var whs, opqs []string
	tr := tar.NewReader(bytes.NewReader(data))
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("reference apply: %v", err)
		}
		p := strings.TrimPrefix(path.Clean("/"+h.Name), "/")
		if p == "" {
			continue
		}
		d, b := path.Split(p)
		d = strings.TrimSuffix(d, "/")
		switch {
		case b == opaqueMarker:
			opqs = append(opqs, d)
		case strings.HasPrefix(b, whiteoutMeta):
		case strings.HasPrefix(b, whiteoutPrefix):
			whs = append(whs, strings.TrimPrefix(d+"/"+b[4:], "/"))
		default:
			buf, _ := io.ReadAll(tr)
			items = append(items, item{p, h, buf})
		}
	}
	for _, d := range opqs {
		if ino, ok := v[d]; d == "" || (ok && ino.typ == tar.TypeDir) {
			v.delChildren(d)
		}
	}
	for _, w := range whs {
		v.delSubtree(w)
	}
	for _, it := range items {
		comps := strings.Split(it.p, "/")
		for i := 1; i < len(comps); i++ {
			a := strings.Join(comps[:i], "/")
			if ino, ok := v[a]; !ok || ino.typ != tar.TypeDir {
				v.delSubtree(a)
				v[a] = &vino{typ: tar.TypeDir, mode: 0o755}
			}
		}
		switch it.h.Typeflag {
		case tar.TypeDir:
			if ino, ok := v[it.p]; ok && ino.typ == tar.TypeDir {
				v[it.p] = meta(it.h, nil)
				continue
			}
			v.delSubtree(it.p)
			v[it.p] = meta(it.h, nil)
		case tar.TypeLink:
			target := strings.TrimPrefix(path.Clean("/"+it.h.Linkname), "/")
			ino, ok := v[target]
			if !ok || ino.typ == tar.TypeDir {
				t.Fatalf("reference apply: link %s to missing %s", it.p, target)
			}
			v.delSubtree(it.p)
			v[it.p] = ino
		default:
			v.delSubtree(it.p)
			v[it.p] = meta(it.h, it.buf)
		}
	}
}

func viewOf(t testing.TB, layers ...[]byte) view {
	t.Helper()
	v := view{}
	for _, l := range layers {
		v.apply(t, l)
	}
	return v
}

// dump renders a view canonically, including hard-link groups.
func (v view) dump() string {
	var lines []string
	groups := map[*vino][]string{}
	for p, ino := range v {
		lines = append(lines, fmt.Sprintf("%q %c %o %d:%d %s:%s link=%q dev=%d,%d x=[%s] sum=%s mtime=%d",
			p, ino.typ, ino.mode, ino.uid, ino.gid, ino.uname, ino.gname, ino.link, ino.major, ino.minor, ino.xattrs, ino.sum, ino.mtime))
		if ino.typ != tar.TypeDir {
			groups[ino] = append(groups[ino], p)
		}
	}
	for _, g := range groups {
		if len(g) > 1 {
			sort.Strings(g)
			lines = append(lines, "hardlinks "+fmt.Sprintf("%q", g))
		}
	}
	sort.Strings(lines)
	return strings.Join(lines, "\n")
}

func diffDumps(a, b string) string {
	al, bl := strings.Split(a, "\n"), strings.Split(b, "\n")
	am, bm := map[string]bool{}, map[string]bool{}
	for _, l := range al {
		am[l] = true
	}
	for _, l := range bl {
		bm[l] = true
	}
	var out []string
	for _, l := range al {
		if !bm[l] {
			out = append(out, "- "+l)
		}
	}
	for _, l := range bl {
		if !am[l] {
			out = append(out, "+ "+l)
		}
	}
	return strings.Join(out, "\n")
}

func readers(ls [][]byte) []io.Reader {
	var rs []io.Reader
	for _, l := range ls {
		rs = append(rs, bytes.NewReader(l))
	}
	return rs
}

// mergeT merges uppers over base and returns the merged layer.
func mergeT(t testing.TB, base, uppers [][]byte) ([]byte, string, Stats) {
	t.Helper()
	var out bytes.Buffer
	id, st, err := MergeLayers(readers(base), readers(uppers), &out)
	if err != nil {
		t.Fatalf("MergeLayers: %v", err)
	}
	sum := sha256.Sum256(out.Bytes())
	if id != "sha256:"+hex.EncodeToString(sum[:]) {
		t.Fatalf("diff ID %s does not match output", id)
	}
	return out.Bytes(), id, st
}

// checkMerged verifies view equivalence and the merged layer's
// invariants: no residual whiteouts or opaque markers, unique paths,
// hard links pointing backwards.
func checkMerged(t testing.TB, base, uppers [][]byte, merged []byte) {
	t.Helper()
	want := viewOf(t, append(append([][]byte{}, base...), uppers...)...).dump()
	got := viewOf(t, append(append([][]byte{}, base...), merged)...).dump()
	if want != got {
		t.Fatalf("view mismatch (- layered, + merged):\n%s", diffDumps(want, got))
	}
	bv := viewOf(t, base...)
	seen := map[string]bool{}
	tr := tar.NewReader(bytes.NewReader(merged))
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		p := strings.TrimPrefix(path.Clean("/"+h.Name), "/")
		if seen[p] {
			t.Fatalf("duplicate path %q in merged layer", p)
		}
		seen[p] = true
		if !h.AccessTime.IsZero() || !h.ChangeTime.IsZero() {
			t.Fatalf("%q keeps atime/ctime", p)
		}
		d, b := path.Split(p)
		d = strings.TrimSuffix(d, "/")
		switch {
		case b == opaqueMarker:
			if ino, ok := bv[d]; !ok || ino.typ != tar.TypeDir {
				t.Fatalf("opaque marker in %q, which is not a base directory", d)
			}
			if !seen[d] {
				t.Fatalf("opaque marker before its directory %q", d)
			}
		case strings.HasPrefix(b, whiteoutPrefix):
			target := strings.TrimPrefix(d+"/"+b[4:], "/")
			if _, ok := bv[target]; !ok {
				t.Fatalf("residual whiteout %q: target not in base", p)
			}
		case h.Typeflag == tar.TypeLink:
			target := strings.TrimPrefix(path.Clean("/"+h.Linkname), "/")
			if _, inBase := bv[target]; !seen[target] && !inBase {
				t.Fatalf("hard link %q points forward to %q", p, target)
			}
		}
	}
}

// names lists the member names of a tar.
func names(t testing.TB, data []byte) []string {
	t.Helper()
	var out []string
	tr := tar.NewReader(bytes.NewReader(data))
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return out
		}
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, h.Name)
	}
}

func has(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}
