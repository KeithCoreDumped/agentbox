package flatten

import (
	"archive/tar"
	"bytes"
	"fmt"
	"io"
	"math/rand"
	"os"
	"runtime"
	"strings"
	"testing"
	"time"
)

func baseLayer(t testing.TB) []byte {
	return mkTar(t,
		dir("etc"), file("etc/issue", "Debian\n"), file("etc/hosts", "127.0.0.1 localhost\n"),
		dir("usr"), dir("usr/bin"), file("usr/bin/tool", "#!tool\n").with(func(e *ent) { e.mode = 0o755 }),
		dir("usr/share"), dir("usr/share/doc"), file("usr/share/doc/a", "a"), file("usr/share/doc/b", "b"),
		dir("opt"), dir("opt/base"), file("opt/base/x", "x"),
		dir("bin"), file("bin/ping", "ping"), dir("lib"), file("lib/libz", "libz"),
		dir("var"), dir("var/log"), file("var/log/dpkg.log", "log"),
		dir("srv"), dir("srv/www"), file("srv/www/index", "index"),
	)
}

type mergeCase struct {
	name   string
	base   [][]byte
	uppers [][]byte
	want   []string // member names that must appear in the merged layer
	absent []string // member names that must not appear
}

func runCases(t *testing.T, cases []mergeCase) {
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			merged, _, _ := mergeT(t, c.base, c.uppers)
			checkMerged(t, c.base, c.uppers, merged)
			ns := names(t, merged)
			for _, w := range c.want {
				if !has(ns, w) {
					t.Errorf("merged layer lacks %q; has %q", w, ns)
				}
			}
			for _, a := range c.absent {
				if has(ns, a) {
					t.Errorf("merged layer has %q", a)
				}
			}
		})
	}
}

func TestMergeCases(t *testing.T) {
	b := [][]byte{baseLayer(t)}
	runCases(t, []mergeCase{
		{name: "whiteout of S-only file is dropped", base: b,
			uppers: [][]byte{mkTar(t, dir("data"), file("data/big", "big")), mkTar(t, dir("data"), wh("data/big"))},
			absent: []string{"data/.wh.big", "data/big"}},
		{name: "whiteout of S-only directory is dropped", base: b,
			uppers: [][]byte{mkTar(t, dir("data"), dir("data/d"), file("data/d/1", "1")), mkTar(t, wh("data"))},
			absent: []string{".wh.data", "data/"}},
		{name: "whiteout of base file is kept", base: b,
			uppers: [][]byte{mkTar(t, dir("etc"), wh("etc/issue"))}, want: []string{"etc/.wh.issue"}},
		{name: "whiteout of base file modified in S is kept", base: b,
			uppers: [][]byte{mkTar(t, dir("etc"), file("etc/issue", "new")), mkTar(t, dir("etc"), wh("etc/issue"))},
			want:   []string{"etc/.wh.issue"}, absent: []string{"etc/issue"}},
		{name: "opaque on base dir is kept", base: b,
			uppers: [][]byte{mkTar(t, dir("opt"), dir("opt/base"), opq("opt/base"), file("opt/base/y", "y"))},
			want:   []string{"opt/base/" + opaqueMarker}},
		{name: "opaque on S-only dir is dropped", base: b,
			uppers: [][]byte{mkTar(t, dir("data"), file("data/a", "a")), mkTar(t, dir("data"), opq("data"), file("data/b", "b"))},
			absent: []string{"data/" + opaqueMarker, "data/a"}, want: []string{"data/b"}},
		{name: "opaque clears S children of base dir", base: b,
			uppers: [][]byte{mkTar(t, dir("opt"), dir("opt/base"), file("opt/base/s", "s")), mkTar(t, dir("opt"), dir("opt/base"), opq("opt/base"), file("opt/base/u", "u"))},
			want:   []string{"opt/base/" + opaqueMarker, "opt/base/u"}, absent: []string{"opt/base/s"}},
		{name: "dir recreated over S whiteout gets synthesized opaque", base: b,
			uppers: [][]byte{mkTar(t, dir("usr"), dir("usr/share"), wh("usr/share/doc")), mkTar(t, dir("usr"), dir("usr/share"), dir("usr/share/doc"), file("usr/share/doc/new", "n"))},
			want:   []string{"usr/share/doc/" + opaqueMarker, "usr/share/doc/new"}, absent: []string{"usr/share/.wh.doc"}},
		{name: "dir over S file where base had dir gets opaque", base: b,
			uppers: [][]byte{mkTar(t, dir("opt"), file("opt/base", "file now")), mkTar(t, dir("opt"), dir("opt/base"), file("opt/base/z", "z"))},
			want:   []string{"opt/base/" + opaqueMarker}},
		{name: "dir over S whiteout where base had no dir: no opaque", base: b,
			uppers: [][]byte{mkTar(t, dir("data"), dir("data/d")), mkTar(t, dir("data"), wh("data/d")), mkTar(t, dir("data"), dir("data/d"), file("data/d/f", "f"))},
			absent: []string{"data/d/" + opaqueMarker}},
		{name: "whiteout and dir in the same layer", base: b,
			uppers: [][]byte{mkTar(t, dir("usr"), dir("usr/share"), wh("usr/share/doc"), dir("usr/share/doc"), file("usr/share/doc/c", "c"))},
			want:   []string{"usr/share/doc/" + opaqueMarker}},
		{name: "file to dir and dir to file swaps", base: b,
			uppers: [][]byte{
				mkTar(t, dir("etc"), dir("etc/hosts"), file("etc/hosts/inner", "i"), dir("var"), file("var/log", "now a file")),
				mkTar(t, dir("etc"), file("etc/hosts", "file again"), dir("var"), dir("var/log"), file("var/log/x", "x")),
			},
			want: []string{"var/log/" + opaqueMarker}},
		{name: "children before parent in archive order", base: b,
			uppers: [][]byte{mkTar(t, file("usr/share/doc/new", "n"), dir("usr/share/doc"), dir("usr/share"), dir("usr"))}},
		{name: "hardlink break keeps old content", base: b,
			uppers: [][]byte{
				mkTar(t, dir("data"), file("data/h1", "one"), hl("data/h2", "data/h1")),
				mkTar(t, dir("data"), file("data/h1", "rewritten")),
			}},
		{name: "hardlink target deleted", base: b,
			uppers: [][]byte{
				mkTar(t, dir("data"), file("data/a", "same"), hl("data/b", "data/a"), hl("data/c", "data/a")),
				mkTar(t, dir("data"), wh("data/a")),
			}},
		{name: "hardlink in U to S file not copied up", base: b,
			uppers: [][]byte{mkTar(t, dir("data"), file("data/s", "s")), mkTar(t, dir("data"), hl("data/l", "data/s"))}},
		{name: "hardlink to copied-up base file", base: b,
			uppers: [][]byte{mkTar(t, dir("lib"), file("lib/libz", "libz"), dir("data"), hl("data/libz", "lib/libz"))}},
		{name: "hardlink chain within a layer", base: b,
			uppers: [][]byte{mkTar(t, dir("data"), file("data/a", "a"), hl("data/b", "data/a"), hl("data/c", "data/b"))}},
		{name: "symlinks, dangling too", base: b,
			uppers: [][]byte{mkTar(t, dir("data"), sym("data/hosts", "../etc/hosts"), sym("data/dangling", "/nonexistent"))}},
		{name: "fifo, char and block devices", base: b,
			uppers: [][]byte{mkTar(t, dir("dev"), fifo("dev/fifo"), chr("dev/null", 1, 3), blk("dev/loop9", 7, 9))}},
		{name: "empty directory", base: b, uppers: [][]byte{mkTar(t, dir("data"), dir("data/empty"))}, want: []string{"data/empty/"}},
		{name: "xattrs including security.capability", base: b,
			uppers: [][]byte{mkTar(t, dir("bin"), file("bin/ping", "ping").with(func(e *ent) {
				e.xattrs = map[string]string{"security.capability": "\x01\x00\x00\x02\x00\x20\x00\x00", "user.foo": "bar"}
			}))}},
		{name: "suid and chown", base: b,
			uppers: [][]byte{mkTar(t, dir("data"), file("data/suid", "s").with(func(e *ent) { e.mode = 0o4755 }),
				file("data/owned", "o").with(func(e *ent) { e.uid, e.gid = 1000, 1000 }), dir("usr"), dir("usr/bin"),
				file("usr/bin/tool", "#!tool\n").with(func(e *ent) { e.mode = 0o700 }))}},
		{name: "empty upper layer", base: b, uppers: [][]byte{mkTar(t)}},
		{name: "empty base", base: nil, uppers: [][]byte{mkTar(t, dir("a"), file("a/b", "b")), mkTar(t, dir("a"), wh("a/b"))},
			absent: []string{"a/.wh.b"}},
		{name: "four upper layers (legacy chain)", base: b, uppers: [][]byte{
			mkTar(t, dir("data"), file("data/1", "1")),
			mkTar(t, dir("data"), file("data/2", "2"), dir("etc"), wh("etc/issue")),
			mkTar(t, dir("data"), wh("data/1"), dir("etc"), file("etc/issue", "back")),
			mkTar(t, dir("usr"), dir("usr/share"), opq("usr/share"), file("usr/share/only", "o")),
		}, want: []string{"usr/share/" + opaqueMarker, "etc/issue"}, absent: []string{"data/1", "data/.wh.1", "etc/.wh.issue"}},
		{name: "aufs metadata whiteouts are ignored", base: b,
			uppers: [][]byte{mkTar(t, dir("data"), ent{name: ".wh..wh.plnk", typ: tar.TypeReg}, file("data/a", "a"))},
			absent: []string{".wh..wh.plnk"}},
	})
}

func TestBaseWithWhiteoutsAndOpaques(t *testing.T) {
	base := [][]byte{
		mkTar(t, dir("a"), file("a/x", "x"), file("a/y", "y"), dir("b"), file("b/z", "z"), dir("c"), file("c/k", "k")),
		mkTar(t, dir("a"), wh("a/x"), dir("b"), opq("b"), file("b/w", "w"), wh("c")),
	}
	runCases(t, []mergeCase{
		{name: "whiteouts relative to the effective base view", base: base,
			uppers: [][]byte{mkTar(t, dir("a"), wh("a/x"), wh("a/y"), dir("b"), wh("b/z"), wh("b/w"), wh("c"))},
			want:   []string{"a/.wh.y", "b/.wh.w"}, absent: []string{"a/.wh.x", "b/.wh.z", ".wh.c"}},
		{name: "opaque on base dir hidden by base whiteout is dropped", base: base,
			uppers: [][]byte{mkTar(t, dir("c"), opq("c"), file("c/n", "n"))},
			absent: []string{"c/" + opaqueMarker}},
		{name: "recreated dir over S whiteout of base-opaqued dir", base: base,
			uppers: [][]byte{mkTar(t, wh("b")), mkTar(t, dir("b"), file("b/new", "n"))},
			want:   []string{"b/" + opaqueMarker}},
	})
}

func TestEdgeNames(t *testing.T) {
	b := [][]byte{baseLayer(t)}
	long := "data"
	ents := []ent{dir("data")}
	for i := 0; i < 6; i++ {
		long += "/" + strings.Repeat(fmt.Sprintf("%c", 'a'+i), 60)
		ents = append(ents, dir(long))
	}
	ents = append(ents, file(long+"/"+strings.Repeat("f", 120), "deep"))
	ents = append(ents, file("data/\xff\xfe-not-utf8.bin", "bytes"), dir("data/\xc3\x28dir"), file("data/\xc3\x28dir/x", "x"))
	ents = append(ents, hl("data/link-to-long", long+"/"+strings.Repeat("f", 120)))
	upper := mkTar(t, ents...)
	merged, _, _ := mergeT(t, b, [][]byte{upper, mkTar(t, dir("data"), wh("data/\xc3\x28dir"))})
	checkMerged(t, b, [][]byte{upper, mkTar(t, dir("data"), wh("data/\xc3\x28dir"))}, merged)
	ns := names(t, merged)
	if !has(ns, "data/\xff\xfe-not-utf8.bin") {
		t.Fatalf("non-UTF-8 name lost: %q", ns)
	}
	if !has(ns, long+"/"+strings.Repeat("f", 120)) {
		t.Fatalf("long path lost")
	}
}

// gnuSparse builds an old-GNU sparse member: realSize bytes, data only
// at offset.
func gnuSparse(t testing.TB, name string, offset int64, data string, realSize int64) []byte {
	var hdr [512]byte
	copy(hdr[0:], name)
	octal := func(b []byte, v int64) { copy(b, fmt.Sprintf("%0*o", len(b)-1, v)) }
	octal(hdr[100:108], 0o644)
	octal(hdr[108:116], 0)
	octal(hdr[116:124], 0)
	octal(hdr[124:136], int64(len(data)))
	octal(hdr[136:148], 2000)
	hdr[156] = 'S'
	copy(hdr[257:], "ustar  \x00")
	octal(hdr[386:398], offset)
	octal(hdr[398:410], int64(len(data)))
	octal(hdr[483:495], realSize)
	for i := 148; i < 156; i++ {
		hdr[i] = ' '
	}
	var sum int64
	for _, c := range hdr {
		sum += int64(c)
	}
	copy(hdr[148:], fmt.Sprintf("%06o\x00 ", sum))
	block := make([]byte, (len(data)+511)/512*512)
	copy(block, data)
	return append(hdr[:], block...)
}

func TestSparseInputIsWrittenDense(t *testing.T) {
	b := [][]byte{baseLayer(t)}
	upper := mkTar(t, dir("data"), ent{raw: gnuSparse(t, "data/sparse", 4096, "hello", 8192)}, file("data/after", "after"))
	merged, _, _ := mergeT(t, b, [][]byte{upper})
	checkMerged(t, b, [][]byte{upper}, merged)
	tr := tar.NewReader(bytes.NewReader(merged))
	for {
		h, err := tr.Next()
		if err != nil {
			t.Fatalf("sparse file missing: %v", err)
		}
		if h.Name != "data/sparse" {
			continue
		}
		body, _ := io.ReadAll(tr)
		if h.Typeflag != tar.TypeReg || len(body) != 8192 || string(body[4096:4101]) != "hello" || body[0] != 0 || body[8191] != 0 {
			t.Fatalf("sparse file: type %c len %d", h.Typeflag, len(body))
		}
		return
	}
}

// The prototype's three rounds (docs/validation/261102-cli-redesign-local
// §1), expressed as the layers overlay would produce.
func TestPrototypeRounds(t *testing.T) {
	base := [][]byte{baseLayer(t)}
	big := strings.Repeat("B", 1<<16)
	r1 := mkTar(t,
		dir("data"), file("data/big", big), dir("data/dir1"), file("data/dir1/f", "f"),
		dir("etc"), file("etc/hosts", "modified\n"), wh("etc/issue"),
		dir("usr"), dir("usr/share"), wh("usr/share/doc"),
		dir("opt"), dir("opt/base"), opq("opt/base"), file("opt/base/y", "y"),
		file("data/h1", "one"), hl("data/h2", "data/h1"),
		dir("lib"), file("lib/libz", "libz"), hl("data/libz", "lib/libz"),
		dir("bin"), file("bin/ping", "ping").with(func(e *ent) { e.xattrs = map[string]string{"security.capability": "\x01\x00\x00\x02"} }),
		sym("data/sym", "../etc/hosts"), sym("data/dangling", "/nonexistent"),
		file("data/suid", "s").with(func(e *ent) { e.mode = 0o4755 }),
		file("data/owned", "o").with(func(e *ent) { e.uid, e.gid = 1000, 1000 }),
		dir("usr/bin"), file("usr/bin/tool", "#!tool\n").with(func(e *ent) { e.mode = 0o700 }),
		dir("data/empty"), fifo("data/fifo"),
		file("data/xa", "x").with(func(e *ent) { e.xattrs = map[string]string{"user.foo": "bar"} }),
		dir("data/sw"), file("data/sw/inner", "i"),
	)
	s1, _, _ := mergeT(t, base, [][]byte{r1})
	checkMerged(t, base, [][]byte{r1}, s1)

	r2 := mkTar(t,
		dir("data"), wh("data/big"), wh("data/dir1"),
		file("data/h1", "rewritten"),
		dir("etc"), file("etc/issue", "recreated\n"),
		dir("opt"), dir("opt/base"), opq("opt/base"), file("opt/base/z", "z"),
		dir("usr"), dir("usr/share"), opq("usr/share"), file("usr/share/new", "n"),
		dir("usr/share/doc"), file("usr/share/doc/again", "again"),
		file("data/sw", "dir became file"),
		dir("etc/hosts"), file("etc/hosts/inner", "file became dir"),
		file("data/suid", "s").with(func(e *ent) { e.mode = 0o4755 }), hl("data/h3", "data/suid"),
		dir("var"), file("var/log", "base dir became file"),
		dir("srv"), wh("srv/www"),
	)
	s2, _, _ := mergeT(t, base, [][]byte{s1, r2})
	checkMerged(t, base, [][]byte{r1, r2}, s2)
	if ns := names(t, s2); has(ns, "data/big") || has(ns, "data/.wh.big") || has(ns, "data/.wh.dir1") {
		t.Fatalf("deleted S data or residual whiteouts remain: %q", ns)
	}
	if direct, _, _ := mergeT(t, base, [][]byte{r1, r2}); viewOf(t, base[0], direct).dump() != viewOf(t, base[0], s2).dump() {
		t.Fatal("merging r1+r2 at once differs from merging the flattened S1 with r2")
	}

	r3 := mkTar(t,
		dir("usr"), dir("usr/bin"), wh("usr/bin/tool"),
		dir("data"), dir("data/empty"), opq("data/empty"), file("data/empty/now", "n"),
		dir("srv"), dir("srv/www"), file("srv/www/rebuilt", "r"),
		dir("lib"), file("lib/libz", "libz").with(func(e *ent) {
			e.uid = 1000
			e.xattrs = map[string]string{"security.capability": "\x01\x00\x00\x02"}
		}),
	)
	s3, _, _ := mergeT(t, base, [][]byte{s2, r3})
	checkMerged(t, base, [][]byte{r1, r2, r3}, s3)
	ns := names(t, s3)
	// usr/share/doc needs no marker of its own: usr/share is opaque.
	for _, w := range []string{"srv/www/" + opaqueMarker, "usr/bin/.wh.tool", "usr/share/" + opaqueMarker} {
		if !has(ns, w) {
			t.Errorf("round 3 lacks %q", w)
		}
	}
	if has(ns, "data/empty/"+opaqueMarker) {
		t.Errorf("opaque marker kept on S-only directory")
	}
}

func TestDeterministic(t *testing.T) {
	base := [][]byte{baseLayer(t)}
	u := [][]byte{
		mkTar(t, dir("data"), file("data/b", "b"), file("data/a", "a"), hl("data/c", "data/a"), dir("etc"), wh("etc/issue")),
		mkTar(t, dir("usr"), dir("usr/share"), wh("usr/share/doc"), dir("data"), file("data/a", "new")),
		mkTar(t, dir("usr"), dir("usr/share"), dir("usr/share/doc")),
	}
	a, ida, _ := mergeT(t, base, u)
	for i := 0; i < 5; i++ {
		b, idb, _ := mergeT(t, base, u)
		if !bytes.Equal(a, b) || ida != idb {
			t.Fatal("merge output is not deterministic")
		}
	}
	// Synthesized markers take the directory's mtime.
	tr := tar.NewReader(bytes.NewReader(a))
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if strings.HasSuffix(h.Name, opaqueMarker) && h.ModTime.Unix() != 1000 {
			t.Fatalf("%s mtime %v", h.Name, h.ModTime)
		}
	}
}

// randomLayer generates a valid layer over the current layered view
// cur: random adds, replacements, dir/file swaps, whiteouts, opaque
// markers and hard links (to entries of the same layer or to upper-layer
// files the layer does not touch).
func randomLayer(t testing.TB, r *rand.Rand, cur view, upperFiles map[string]bool, allowLinks bool) []byte {
	parts := []string{"a", "b", "c", "d"}
	randPath := func() string {
		n := 1 + r.Intn(3)
		var cs []string
		for i := 0; i < n; i++ {
			cs = append(cs, parts[r.Intn(len(parts))])
		}
		return strings.Join(cs, "/")
	}
	entries := map[string]ent{}
	var order []string
	touched := map[string]bool{}
	add := func(e ent) bool {
		comps := strings.Split(e.name, "/")
		for i := 1; i < len(comps); i++ {
			a := strings.Join(comps[:i], "/")
			if ex, ok := entries[a]; ok && ex.typ != tar.TypeDir {
				return false
			}
		}
		if _, ok := entries[e.name]; ok {
			return false
		}
		for i := 1; i < len(comps); i++ {
			a := strings.Join(comps[:i], "/")
			if _, ok := entries[a]; !ok {
				d := dir(a)
				d.mtime = int64(r.Intn(3))
				entries[a] = d
				order = append(order, a)
			}
		}
		entries[e.name] = e
		order = append(order, e.name)
		touched[e.name] = true
		return true
	}
	var whs, opqs []string
	n := 1 + r.Intn(6)
	for i := 0; i < n; i++ {
		p := randPath()
		switch k := r.Intn(10); {
		case k < 3:
			e := file(p, fmt.Sprintf("c%d", r.Intn(4)))
			e.mode = []int64{0o644, 0o755, 0o4755}[r.Intn(3)]
			e.uid = r.Intn(2) * 1000
			if r.Intn(4) == 0 {
				e.xattrs = map[string]string{"user.k": fmt.Sprint(r.Intn(2))}
			}
			add(e)
		case k < 5:
			d := dir(p)
			d.mtime = int64(r.Intn(3))
			d.mode = []int64{0o755, 0o700}[r.Intn(2)]
			if add(d) && r.Intn(2) == 0 {
				opqs = append(opqs, p)
			}
		case k < 6:
			if r.Intn(2) == 0 {
				add(sym(p, randPath()))
			} else {
				add(fifo(p))
			}
		default:
			whs = append(whs, p)
			touched[p] = true
		}
	}
	// Whiteouts must sit in a directory, so their parents are entries.
	var whEnts []ent
	for _, w := range whs {
		if _, ok := entries[w]; ok {
			continue
		}
		comps := strings.Split(w, "/")
		okParents := true
		for i := 1; i < len(comps); i++ {
			if ex, ok := entries[strings.Join(comps[:i], "/")]; ok && ex.typ != tar.TypeDir {
				okParents = false
			}
		}
		if !okParents {
			continue
		}
		for i := 1; i < len(comps); i++ {
			a := strings.Join(comps[:i], "/")
			if _, ok := entries[a]; !ok {
				entries[a] = dir(a)
				order = append(order, a)
			}
		}
		whEnts = append(whEnts, wh(w))
	}
	var links []ent
	if allowLinks {
		// Links to files written earlier in this layer.
		for _, p := range order {
			if e := entries[p]; e.typ == tar.TypeReg && r.Intn(3) == 0 {
				links = append(links, hl(p+fmt.Sprintf(".l%d", r.Intn(2)), p))
			}
		}
		// Links to upper-layer files this layer leaves untouched.
		for p := range entries {
			touched[p] = true
		}
		for p := range upperFiles {
			if r.Intn(4) != 0 {
				continue
			}
			ino, ok := cur[p]
			if !ok || ino.typ != tar.TypeReg {
				continue
			}
			safe := true
			for q := range touched {
				if q == p || strings.HasPrefix(p, q+"/") {
					safe = false
				}
			}
			for _, d := range opqs {
				if strings.HasPrefix(p, d+"/") {
					safe = false
				}
			}
			if safe {
				links = append(links, hl("l"+fmt.Sprint(r.Intn(100)), p))
			}
		}
	}
	var ents []ent
	for _, p := range order {
		ents = append(ents, entries[p])
	}
	ents = append(ents, whEnts...)
	for _, d := range opqs {
		ents = append(ents, opq(d))
	}
	for _, l := range links {
		if _, ok := entries[l.name]; ok {
			continue
		}
		clash := false
		for q := range entries {
			if strings.HasPrefix(q, l.name+"/") || strings.HasPrefix(l.name, q+"/") && entries[q].typ != tar.TypeDir {
				clash = true
			}
		}
		if clash {
			continue
		}
		comps := strings.Split(l.name, "/")
		for i := 1; i < len(comps); i++ {
			a := strings.Join(comps[:i], "/")
			if _, ok := entries[a]; !ok {
				entries[a] = dir(a)
				ents = append(ents, dir(a))
			}
		}
		entries[l.name] = l
		ents = append(ents, l)
	}
	return mkTar(t, ents...)
}

func TestRandomizedFolds(t *testing.T) {
	iterations := 1500
	if testing.Short() {
		iterations = 200
	}
	var total Stats
	links, multi := 0, 0
	defer func() {
		t.Logf("%d seeds: %d multi-layer folds, kept whiteouts %d, opaque markers %d, hard links %d",
			iterations, multi, total.Whiteouts, total.Opaques, links)
		if !t.Failed() && (total.Whiteouts == 0 || total.Opaques == 0 || links == 0 || multi == 0) {
			t.Error("randomized cases did not exercise whiteouts, opaques, links and multi-layer folds")
		}
	}()
	for seed := 0; seed < iterations; seed++ {
		r := rand.New(rand.NewSource(int64(seed)))
		var base [][]byte
		cur := view{}
		for i := 0; i < 1+r.Intn(2); i++ {
			l := randomLayer(t, r, cur, nil, false)
			base = append(base, l)
			cur.apply(t, l)
		}
		var uppers [][]byte
		upperFiles := map[string]bool{}
		for i := 0; i < 1+r.Intn(4); i++ {
			l := randomLayer(t, r, cur, upperFiles, true)
			uppers = append(uppers, l)
			cur.apply(t, l)
			for _, n := range names(t, l) {
				p := strings.TrimSuffix(n, "/")
				if ino, ok := cur[p]; ok && ino.typ == tar.TypeReg {
					upperFiles[p] = true
				}
			}
		}
		var out bytes.Buffer
		_, st, err := MergeLayers(readers(base), readers(uppers), &out)
		if err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
		total.Whiteouts += st.Whiteouts
		total.Opaques += st.Opaques
		if len(uppers) > 1 {
			multi++
		}
		for _, l := range uppers {
			tr := tar.NewReader(bytes.NewReader(l))
			for h, err := tr.Next(); err == nil; h, err = tr.Next() {
				if h.Typeflag == tar.TypeLink {
					links++
				}
			}
		}
		func() {
			defer func() {
				if t.Failed() {
					t.Logf("seed %d failed", seed)
				}
			}()
			checkMerged(t, base, uppers, out.Bytes())
		}()
		if t.Failed() {
			return
		}
		// Folding pairwise (flatten after every layer) must agree.
		acc := [][]byte{uppers[0]}
		for _, u := range uppers[1:] {
			m, _, _ := mergeT(t, base, append(acc, u))
			acc = [][]byte{m}
		}
		if len(uppers) > 1 {
			checkMerged(t, base, uppers, acc[0])
		}
	}
}

func TestMergeLayersErrors(t *testing.T) {
	if _, _, err := MergeLayers(nil, nil, io.Discard); err == nil {
		t.Fatal("no uppers accepted")
	}
	if _, _, err := MergeLayers(nil, []io.Reader{strings.NewReader("not a tar at all, definitely not")}, io.Discard); err == nil {
		t.Fatal("garbage layer accepted")
	}
}

// TestScale measures a 100k-file base with a 50k-entry subtree delete.
// Run with FLATTEN_SCALE=1 go test -run TestScale -v ./internal/flatten.
func TestScale(t *testing.T) {
	if os.Getenv("FLATTEN_SCALE") != "1" {
		t.Skip("set FLATTEN_SCALE=1")
	}
	var base []ent
	for i := 0; i < 100; i++ {
		d := fmt.Sprintf("d%03d", i)
		base = append(base, dir(d))
		for j := 0; j < 10; j++ {
			e := fmt.Sprintf("%s/e%02d", d, j)
			base = append(base, dir(e))
			for k := 0; k < 100; k++ {
				base = append(base, file(fmt.Sprintf("%s/f%03d", e, k), "base-content-0123"))
			}
		}
	}
	baseTar := mkTar(t, base...)
	var u1 []ent
	u1 = append(u1, dir("big"))
	for i := 0; i < 50; i++ {
		d := fmt.Sprintf("big/s%02d", i)
		u1 = append(u1, dir(d))
		for k := 0; k < 1000; k++ {
			u1 = append(u1, file(fmt.Sprintf("%s/f%04d", d, k), "upper-one-content"))
		}
	}
	for i := 0; i < 100; i++ {
		d := fmt.Sprintf("d%03d", i)
		u1 = append(u1, dir(d), dir(d+"/e00"))
		for k := 0; k < 50; k++ {
			u1 = append(u1, file(fmt.Sprintf("%s/e00/f%03d", d, k), "modified-in-s"))
		}
	}
	var u2 []ent
	u2 = append(u2, wh("big"))
	for i := 0; i < 100; i++ {
		d := fmt.Sprintf("d%03d", i)
		u2 = append(u2, dir(d), dir(d+"/e01"))
		for k := 0; k < 50; k++ {
			u2 = append(u2, file(fmt.Sprintf("%s/e01/f%03d", d, k), "modified-in-u"))
		}
		if i%10 == 0 {
			u2 = append(u2, dir(d+"/e02"), opq(d+"/e02"), file(d+"/e02/only", "o"))
		}
	}
	uppers := [][]byte{mkTar(t, u1...), mkTar(t, u2...)}

	runtime.GC()
	var before runtime.MemStats
	runtime.ReadMemStats(&before)
	var peak uint64
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			var m runtime.MemStats
			runtime.ReadMemStats(&m)
			if m.HeapInuse > peak {
				peak = m.HeapInuse
			}
			select {
			case <-stop:
				return
			case <-time.After(20 * time.Millisecond):
			}
		}
	}()
	start := time.Now()
	n, err := countingMerge([][]byte{baseTar}, uppers)
	elapsed := time.Since(start)
	close(stop)
	<-done
	if err != nil {
		t.Fatal(err)
	}
	var after runtime.MemStats
	runtime.ReadMemStats(&after)
	t.Logf("base %d entries (%d bytes tar), uppers %d+%d entries; merged %d bytes", len(base), len(baseTar), len(u1), len(u2), n)
	t.Logf("merge took %s; TotalAlloc %.1f MiB; peak HeapInuse %.1f MiB (baseline %.1f MiB, includes the in-memory test tars)",
		elapsed, float64(after.TotalAlloc-before.TotalAlloc)/(1<<20), float64(peak)/(1<<20), float64(before.HeapInuse)/(1<<20))
	if elapsed > time.Minute {
		t.Fatalf("merge too slow: %s", elapsed)
	}
}

func countingMerge(base, uppers [][]byte) (int64, error) {
	c := &countWriter{}
	_, _, err := MergeLayers(readers(base), readers(uppers), c)
	return c.n, err
}
