package flatten

import (
	"archive/tar"
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path"
	"sort"
	"strings"
	"time"
)

const (
	whiteoutPrefix = ".wh."
	whiteoutMeta   = ".wh..wh."
	opaqueMarker   = ".wh..wh..opq"
)

// Stats counts the headers written to a merged layer.
type Stats struct {
	// Entries counts ordinary entries (directories, files, links,
	// devices, fifos), excluding whiteouts and opaque markers.
	Entries int
	// Whiteouts counts `.wh.<name>` entries kept because their target
	// exists in the base.
	Whiteouts int
	// Opaques counts `.wh..wh..opq` markers kept or synthesized.
	Opaques int
}

// dataRef locates one regular file's content in a spool.
type dataRef struct {
	off, size int64
	ok        bool
	source    *os.File
}

// rec is one ordinary entry of a parsed layer.
type rec struct {
	path string
	hdr  *tar.Header
	data dataRef
}

// layer is a parsed layer changeset. Whiteouts and opaque markers are
// kept apart from entries because they apply to the layers below only.
type layer struct {
	entries   []rec
	whiteouts []string
	opaques   []string
	sp        *spool
}

// spool is an append-only temp file holding regular-file contents of
// upper layers, so their tar streams can be consumed once.
type spool struct {
	f   *os.File
	w   *bufio.Writer
	off int64
	buf []byte
}

// onlyWriter hides ReadFrom so io.CopyBuffer uses the shared buffer
// instead of allocating one per file.
type onlyWriter struct{ io.Writer }

func newSpool(dir string) (*spool, error) {
	f, err := os.CreateTemp(dir, "agentbox-flatten-data-*")
	if err != nil {
		return nil, err
	}
	return &spool{f: f, w: bufio.NewWriterSize(f, 1<<20)}, nil
}

func (s *spool) add(r io.Reader) (dataRef, error) {
	if s.buf == nil {
		s.buf = make([]byte, 32<<10)
	}
	n, err := io.CopyBuffer(onlyWriter{s.w}, r, s.buf)
	ref := dataRef{off: s.off, size: n, ok: true}
	s.off += n
	return ref, err
}

func (s *spool) reader(d dataRef) (io.Reader, error) {
	if d.source != nil {
		return io.NewSectionReader(d.source, d.off, d.size), nil
	}
	if err := s.w.Flush(); err != nil {
		return nil, err
	}
	return io.NewSectionReader(s.f, d.off, d.size), nil
}

func (s *spool) close() {
	if s == nil {
		return
	}
	s.f.Close()
	os.Remove(s.f.Name())
}

// cleanPath turns a tar member name into a relative, slash-separated
// path without "." or ".." elements; "" is the layer root.
func cleanPath(name string) string {
	p := path.Clean("/" + name)
	return strings.TrimPrefix(p, "/")
}

func splitPath(p string) []string {
	if p == "" {
		return nil
	}
	return strings.Split(p, "/")
}

func joinPath(dir, name string) string {
	if dir == "" {
		return name
	}
	return dir + "/" + name
}

// filterPAX keeps vendor records such as SCHILY.xattr.* (including
// security.capability) and drops standard keys, which tar.Writer derives
// from Header fields, and GNU sparse bookkeeping (output is dense).
func filterPAX(in map[string]string) map[string]string {
	var out map[string]string
	for k, v := range in {
		if !strings.Contains(k, ".") || strings.HasPrefix(k, "GNU.sparse.") {
			continue
		}
		if strings.HasPrefix(k, "SCHILY.") && !strings.HasPrefix(k, "SCHILY.xattr.") {
			continue
		}
		if out == nil {
			out = map[string]string{}
		}
		out[k] = v
	}
	return out
}

// normalizeHeader copies h for re-emission. Sparse files arrive dense
// from tar.Reader (holes read as zeros) and are written as ordinary
// regular files, as Docker's own diff writer does. Access and change
// times are dropped so the output depends only on the content.
func normalizeHeader(h *tar.Header, p string) *tar.Header {
	n := *h
	n.Name = p
	n.Format = tar.FormatUnknown
	n.AccessTime, n.ChangeTime = time.Time{}, time.Time{}
	n.Xattrs = nil //nolint:staticcheck // PAXRecords carries the same records
	n.PAXRecords = filterPAX(h.PAXRecords)
	switch n.Typeflag {
	case '\x00', tar.TypeGNUSparse:
		n.Typeflag = tar.TypeReg
	}
	switch n.Typeflag {
	case tar.TypeLink:
		n.Linkname = cleanPath(n.Linkname)
	case tar.TypeReg:
	default:
		n.Size = 0
	}
	if n.ModTime.Nanosecond() != 0 {
		// Only PAX keeps sub-second times; unspecified formats round.
		n.Format = tar.FormatPAX
	}
	return &n
}

// parseLayer reads one uncompressed layer tar. With sp nil, contents are
// not kept (base layers are only walked for their paths).
func parseLayer(r io.Reader, sp *spool) (*layer, error) {
	return parseLayerWithSpool(r, sp, nil, nil)
}

func parseLayerWithSpool(r io.Reader, sp *spool, archive *os.File, offset *countWriter) (*layer, error) {
	l := &layer{sp: sp}
	tr := tar.NewReader(r)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return l, nil
		}
		if err != nil {
			return nil, fmt.Errorf("reading layer: %w", err)
		}
		p := cleanPath(h.Name)
		if p == "" {
			continue // the layer root carries no changes we can apply
		}
		dir, base := path.Split(p)
		dir = strings.TrimSuffix(dir, "/")
		switch {
		case base == opaqueMarker:
			l.opaques = append(l.opaques, dir)
		case strings.HasPrefix(base, whiteoutMeta):
			// aufs bookkeeping (.wh..wh.plnk etc.): no meaning for overlay
		case strings.HasPrefix(base, whiteoutPrefix):
			l.whiteouts = append(l.whiteouts, joinPath(dir, base[len(whiteoutPrefix):]))
		default:
			if sp == nil && h.Typeflag != tar.TypeDir {
				// Base layers: only the path and its kind matter.
				l.entries = append(l.entries, rec{path: p, hdr: &tar.Header{Typeflag: h.Typeflag}})
				continue
			}
			hh := normalizeHeader(h, p)
			var d dataRef
			if hh.Typeflag == tar.TypeReg && sp != nil {
				if archive != nil && !sparseTarHeader(h) {
					// tar.Reader consumes these bytes on the next Next call.
					// They already belong to the uncompressed archive spool.
					d = dataRef{off: offset.n, size: h.Size, ok: true, source: archive}
				} else if d, err = sp.add(tr); err != nil {
					return nil, fmt.Errorf("spooling %q: %w", p, err)
				}
				hh.Size = d.size
			}
			l.entries = append(l.entries, rec{path: p, hdr: hh, data: d})
		}
	}
}

func sparseTarHeader(h *tar.Header) bool {
	if h.Typeflag == tar.TypeGNUSparse {
		return true
	}
	for key := range h.PAXRecords {
		if strings.HasPrefix(key, "GNU.sparse.") {
			return true
		}
	}
	return false
}

// bnode is one path of the base view; only directories keep a header
// (used to emit implicit parent directories).
type bnode struct {
	children map[string]*bnode
	dir      bool
	hdr      *tar.Header
}

type baseView struct{ root *bnode }

func newBaseView() *baseView { return &baseView{root: &bnode{dir: true}} }

func (b *baseView) lookup(p string) *bnode {
	n := b.root
	for _, c := range splitPath(p) {
		if !n.dir {
			return nil
		}
		if n = n.children[c]; n == nil {
			return nil
		}
	}
	return n
}

func (b *baseView) exists(p string) bool { return b.lookup(p) != nil }

func (b *baseView) isDir(p string) bool {
	n := b.lookup(p)
	return n != nil && n.dir
}

// apply stacks one base layer onto the view with OCI semantics: the
// layer's opaque markers and whiteouts hide the layers below, then its
// entries are added.
func (b *baseView) apply(l *layer) {
	for _, d := range l.opaques {
		if n := b.lookup(d); n != nil && n.dir {
			n.children = nil
		}
	}
	for _, w := range l.whiteouts {
		dir, name := path.Split(w)
		if parent := b.lookup(strings.TrimSuffix(dir, "/")); parent != nil && parent.dir {
			delete(parent.children, name)
		}
	}
	for _, e := range l.entries {
		comps := splitPath(e.path)
		n := b.root
		for _, c := range comps[:len(comps)-1] {
			ch := n.children[c]
			if ch == nil || !ch.dir {
				ch = &bnode{dir: true}
				if n.children == nil {
					n.children = map[string]*bnode{}
				}
				n.children[c] = ch
			}
			n = ch
		}
		leaf := comps[len(comps)-1]
		if n.children == nil {
			n.children = map[string]*bnode{}
		}
		if e.hdr.Typeflag == tar.TypeDir {
			if ex := n.children[leaf]; ex != nil && ex.dir {
				ex.hdr = e.hdr
				continue
			}
			n.children[leaf] = &bnode{dir: true, hdr: e.hdr}
			continue
		}
		n.children[leaf] = &bnode{}
	}
}

type kind uint8

const (
	kImplicit kind = iota // directory without a header of its own
	kDir
	kWhiteout
	kFile // any non-directory
)

func dirKind(k kind) bool { return k == kImplicit || k == kDir }

// node is one path of the accumulated upper layer. Deleting a subtree
// drops one map entry, so whiteouts and opaque markers cost O(1)
// regardless of how many entries they remove.
type node struct {
	children map[string]*node
	kind     kind
	// opaque: content of the base below this directory is hidden.
	opaque bool
	hdr    *tar.Header // kDir
	ino    *inode      // kFile
	emits  bool
}

// inode is one non-directory object; hard links share it. The first
// member in output order carries the content, later members link to it.
type inode struct {
	hdr   *tar.Header
	data  dataRef
	sp    *spool
	raw   bool // a hard link whose target is outside the upper layers
	first string
}

type tree struct{ root *node }

func newTree() *tree { return &tree{root: &node{kind: kImplicit}} }

func (n *node) child(name string) *node {
	if n.children == nil {
		return nil
	}
	return n.children[name]
}

func (n *node) set(name string, c *node) {
	if n.children == nil {
		n.children = map[string]*node{}
	}
	n.children[name] = c
}

func (t *tree) lookup(p string) *node {
	n := t.root
	for _, c := range splitPath(p) {
		if !dirKind(n.kind) {
			return nil
		}
		if n = n.child(c); n == nil {
			return nil
		}
	}
	return n
}

// parentOf walks to p's parent, creating missing directories as
// implicit. When an ancestor is a whiteout or non-directory, p cannot
// exist in the lower view: with force the ancestor becomes an implicit
// directory that hides the base (opaque), otherwise ok is false.
func (t *tree) parentOf(p string, force bool) (parent *node, name string, ok bool) {
	comps := splitPath(p)
	n := t.root
	for _, c := range comps[:len(comps)-1] {
		ch := n.child(c)
		switch {
		case ch == nil:
			ch = &node{kind: kImplicit}
			n.set(c, ch)
		case !dirKind(ch.kind):
			if !force {
				return nil, "", false
			}
			ch = &node{kind: kImplicit, opaque: true}
			n.set(c, ch)
		}
		n = ch
	}
	return n, comps[len(comps)-1], true
}

// fold applies upper layer l onto the accumulated layer t.
func (t *tree) fold(l *layer) {
	// Hard links refer to an earlier entry of the same layer or, when
	// the target was not copied up, to a file of the layers below.
	inos := make([]*inode, len(l.entries))
	byPath := map[string]*inode{}
	for i := range l.entries {
		e := &l.entries[i]
		switch e.hdr.Typeflag {
		case tar.TypeDir:
			delete(byPath, e.path)
			continue
		case tar.TypeLink:
			ino := byPath[e.hdr.Linkname]
			if ino == nil {
				if n := t.lookup(e.hdr.Linkname); n != nil && n.kind == kFile {
					ino = n.ino
				}
			}
			if ino == nil {
				ino = &inode{hdr: e.hdr, raw: true}
			}
			inos[i] = ino
		default:
			inos[i] = &inode{hdr: e.hdr, data: e.data, sp: l.sp}
		}
		byPath[e.path] = inos[i]
	}

	for _, d := range l.opaques {
		if d == "" {
			t.root.children = nil
			t.root.opaque = true
			continue
		}
		parent, name, ok := t.parentOf(d, false)
		if !ok {
			continue // nothing below to hide; recreated ancestors hide the base
		}
		n := parent.child(name)
		if n == nil || !dirKind(n.kind) {
			n = &node{kind: kImplicit}
			parent.set(name, n)
		}
		n.children = nil
		n.opaque = true
	}
	for _, w := range l.whiteouts {
		parent, name, ok := t.parentOf(w, false)
		if !ok {
			continue
		}
		parent.set(name, &node{kind: kWhiteout})
	}

	// Parents first, so a directory recreated over a whiteout is seen
	// before its children; stable to keep later duplicates winning.
	order := make([]int, len(l.entries))
	for i := range order {
		order[i] = i
	}
	sort.SliceStable(order, func(a, b int) bool {
		return strings.Count(l.entries[order[a]].path, "/") < strings.Count(l.entries[order[b]].path, "/")
	})
	for _, i := range order {
		e := l.entries[i]
		parent, name, _ := t.parentOf(e.path, true)
		ex := parent.child(name)
		if e.hdr.Typeflag == tar.TypeDir {
			if ex != nil && dirKind(ex.kind) {
				ex.kind = kDir
				ex.hdr = e.hdr
				continue
			}
			// Overlay does not mark a directory opaque when it is created
			// over a lower whiteout or non-directory; once that lower entry
			// is merged away the base directory would show through, so
			// the merged directory must hide it.
			parent.set(name, &node{kind: kDir, hdr: e.hdr, opaque: ex != nil})
			continue
		}
		parent.set(name, &node{kind: kFile, ino: inos[i]})
	}
}

// markEmits decides, bottom-up, which nodes produce output: whiteouts
// only when the base has their target, implicit directories only when
// something below them is written or they hide a base directory.
func (t *tree) markEmits(n *node, p string, base *baseView) bool {
	any := false
	for name, c := range n.children {
		cp := joinPath(p, name)
		switch c.kind {
		case kWhiteout:
			c.emits = base.exists(cp)
		case kFile, kDir:
			t.markEmits(c, cp, base)
			c.emits = true
		case kImplicit:
			below := t.markEmits(c, cp, base)
			c.emits = below || (c.opaque && base.isDir(cp))
		}
		any = any || c.emits
	}
	return any
}

type layerWriter struct {
	tw    *tar.Writer
	base  *baseView
	stats Stats
	buf   []byte
}

func sortedNames(n *node) []string {
	names := make([]string, 0, len(n.children))
	for name := range n.children {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

func marker(name string, mod time.Time) *tar.Header {
	return &tar.Header{Typeflag: tar.TypeReg, Name: name, ModTime: mod}
}

func (w *layerWriter) writeDir(n *node, p string, mod time.Time) error {
	for _, name := range sortedNames(n) {
		c := n.children[name]
		if !c.emits {
			continue
		}
		cp := joinPath(p, name)
		switch c.kind {
		case kWhiteout:
			if err := w.tw.WriteHeader(marker(joinPath(p, whiteoutPrefix+name), mod)); err != nil {
				return err
			}
			w.stats.Whiteouts++
		case kFile:
			if err := w.writeFile(c.ino, cp); err != nil {
				return err
			}
		default:
			h := w.dirHeader(c, cp)
			if err := w.tw.WriteHeader(h); err != nil {
				return fmt.Errorf("writing %q: %w", cp, err)
			}
			w.stats.Entries++
			if c.opaque && w.base.isDir(cp) {
				if err := w.tw.WriteHeader(marker(cp+"/"+opaqueMarker, h.ModTime)); err != nil {
					return err
				}
				w.stats.Opaques++
			}
			if err := w.writeDir(c, cp, h.ModTime); err != nil {
				return err
			}
		}
	}
	return nil
}

func (w *layerWriter) dirHeader(c *node, p string) *tar.Header {
	src := c.hdr
	if src == nil {
		if b := w.base.lookup(p); b != nil && b.dir {
			src = b.hdr
		}
	}
	var h tar.Header
	if src != nil {
		h = *src
	} else {
		h = tar.Header{Mode: 0o755, ModTime: time.Unix(0, 0)}
	}
	h.Typeflag = tar.TypeDir
	h.Name = p + "/"
	h.Size = 0
	return &h
}

func (w *layerWriter) writeFile(ino *inode, p string) error {
	h := *ino.hdr
	h.Name = p
	switch {
	case ino.raw:
	case ino.first != "":
		h.Typeflag = tar.TypeLink
		h.Linkname = ino.first
		h.Size = 0
	default:
		ino.first = p
	}
	if h.Typeflag != tar.TypeReg || ino.raw {
		if err := w.tw.WriteHeader(&h); err != nil {
			return fmt.Errorf("writing %q: %w", p, err)
		}
		w.stats.Entries++
		return nil
	}
	if !ino.data.ok {
		if h.Size > 0 {
			return fmt.Errorf("content of %q was not read", p)
		}
		h.Size = 0
	} else {
		h.Size = ino.data.size
	}
	if err := w.tw.WriteHeader(&h); err != nil {
		return fmt.Errorf("writing %q: %w", p, err)
	}
	w.stats.Entries++
	if h.Size == 0 {
		return nil
	}
	r, err := ino.sp.reader(ino.data)
	if err != nil {
		return err
	}
	if w.buf == nil {
		w.buf = make([]byte, 32<<10)
	}
	if _, err := io.CopyBuffer(onlyWriter{w.tw}, r, w.buf); err != nil {
		return fmt.Errorf("copying %q: %w", p, err)
	}
	return nil
}

// mergeParsed folds uppers (lowest first) onto each other relative to
// the base and writes the single resulting layer to out.
func mergeParsed(base, uppers []*layer, out io.Writer) (string, Stats, error) {
	return mergeParsedWithOptions(base, uppers, out, false)
}

func mergeParsedWithOptions(base, uppers []*layer, out io.Writer, excludeTmp bool) (string, Stats, error) {
	bv := newBaseView()
	for _, l := range base {
		bv.apply(l)
	}
	t := newTree()
	for _, l := range uppers {
		t.fold(l)
	}
	if excludeTmp {
		if tmp := t.root.child("tmp"); tmp != nil && dirKind(tmp.kind) {
			var whiteouts map[string]*node
			if baseTmp := bv.lookup("tmp"); baseTmp != nil {
				whiteouts = make(map[string]*node, len(baseTmp.children))
				for name, child := range tmp.children {
					if child.kind == kWhiteout && baseTmp.children[name] != nil {
						whiteouts[name] = child
					}
				}
			}
			tmp.children = whiteouts
		}
	}
	t.markEmits(t.root, "", bv)
	h := sha256.New()
	tw := tar.NewWriter(io.MultiWriter(out, h))
	w := &layerWriter{tw: tw, base: bv}
	if t.root.opaque && len(bv.root.children) > 0 {
		if err := tw.WriteHeader(marker(opaqueMarker, time.Unix(0, 0))); err != nil {
			return "", Stats{}, err
		}
		w.stats.Opaques++
	}
	if err := w.writeDir(t.root, "", time.Unix(0, 0)); err != nil {
		return "", Stats{}, err
	}
	if err := tw.Close(); err != nil {
		return "", Stats{}, err
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil)), w.stats, nil
}

// MergeLayers is the pure merge core: base layers are only header-walked;
// uppers (in order, lowest first) are folded into one layer written to
// out as an uncompressed tar. It returns the layer's diff ID.
func MergeLayers(base []io.Reader, uppers []io.Reader, out io.Writer) (string, Stats, error) {
	sp, err := newSpool("")
	if err != nil {
		return "", Stats{}, err
	}
	defer sp.close()
	var bl, ul []*layer
	for i, r := range base {
		l, err := parseLayer(r, nil)
		if err != nil {
			return "", Stats{}, fmt.Errorf("base layer %d: %w", i, err)
		}
		bl = append(bl, l)
	}
	for i, r := range uppers {
		l, err := parseLayer(r, sp)
		if err != nil {
			return "", Stats{}, fmt.Errorf("upper layer %d: %w", i, err)
		}
		ul = append(ul, l)
	}
	if len(ul) == 0 {
		return "", Stats{}, fmt.Errorf("no upper layers to merge")
	}
	return mergeParsed(bl, ul, out)
}
