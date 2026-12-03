// Package flatten rewrites a `docker save` archive of a committed
// workspace container so the image is its base plus exactly one layer
// (docs/design/upgrade-and-migration.md §7.1).
//
// The archive is read once as a stream. Base layer blobs whose names are
// one of the known base diff IDs are only walked for their tar headers;
// every other layer blob is walked, hashed and has its file contents
// spooled to a temp file. After the stream, manifest.json and the image
// config order the layers; all layers above the base are folded into
// one with OCI layer changeset semantics:
//
//   - an entry of a higher layer replaces the same path of a lower one; a
//     directory over a directory keeps the lower children, a
//     non-directory over a directory drops them;
//   - a whiteout `.wh.<name>` removes the path and everything below it;
//     the whiteout itself is kept only when its target exists in the
//     base, because overlayfs shows a whiteout without a lower target as
//     an entry that readdir lists but lstat cannot find;
//   - an opaque marker `.wh..wh..opq` clears the lower children of its
//     directory and is kept only when the base has that directory;
//   - a directory created over a lower whiteout or non-directory is not
//     marked opaque by overlayfs (lookups stopped at the lower entry);
//     once that entry is merged away the base directory would show
//     through, so the merged directory gets a synthesized opaque marker;
//   - hard links share one inode; when a link's original target is
//     replaced or deleted later, the surviving members keep the old
//     content and the first of them in output order carries it.
//
// Mode, ownership, names, xattrs (PAX SCHILY.xattr.*, including
// security.capability), symlinks, devices, fifos, empty directories,
// long and non-UTF-8 names are preserved. Sparse input files are read
// dense and written as ordinary files, as Docker's own diff writer does.
//
// The merged layer is deterministic: entries are written depth first
// with byte-sorted names, each directory before its children and its
// opaque marker right after it; access and change times are dropped and
// synthesized whiteouts and markers take their directory's mtime. The
// same input therefore always yields the same diff ID.
package flatten

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path"
	"strings"
	"time"

	"github.com/klauspost/compress/zstd"
)

// Options controls Flatten.
type Options struct {
	// BaseDiffIDs are the "sha256:<hex>" diff IDs of the base image, in
	// order; the saved image's rootfs.diff_ids must start with these.
	BaseDiffIDs []string
	// RepoTag, e.g. "agentbox-snapshot:3c9e1a7f02bd", is written into
	// manifest.json RepoTags.
	RepoTag string
	// Labels are merged into config.config.Labels (overriding).
	Labels map[string]string
	// CreatedBy is the history created_by of the merged layer.
	CreatedBy string
	// IncludeBase writes the base layer blobs too. Without it they are
	// only listed in manifest.json, which the classic image store accepts
	// when it already has those layers; stores that reject missing layers
	// (containerd) need the full archive. With IncludeBase an OCI
	// index.json is written as well.
	IncludeBase bool
	// TempDir holds spool files; "" is os.TempDir().
	TempDir    string
	ExcludeTmp bool
	Merging    func() io.Writer
}

// Result describes the image Flatten wrote.
type Result struct {
	DiffID         string // sha256:<hex> of the merged layer (uncompressed tar)
	ImageID        string // sha256:<hex> of the new config JSON
	ManifestDigest string // OCI manifest digest, when IncludeBase is set
	BaseLayers     int
	MergedLayers   int // upper layers folded into one
	Entries        int
	Whiteouts      int
	Opaques        int
}

const maxJSONBlob = 64 << 20

type blob struct {
	json     []byte
	layer    *layer
	diffID   string
	size     int64
	raw      string   // uncompressed base layer tar, IncludeBase only
	spool    *os.File // uncompressed spool when a digest is unknown until decoding
	trusted  bool     // named by its diff ID and only header-walked
	parseErr error
}

type countWriter struct{ n int64 }

func (c *countWriter) Write(p []byte) (int, error) { c.n += int64(len(p)); return len(p), nil }

type saveManifest struct {
	Config   string
	RepoTags []string
	Layers   []string
}

// Flatten reads a `docker save` archive (stream) of one image and writes
// a `docker load` archive in which the image is base + exactly one layer.
func Flatten(save io.Reader, out io.Writer, opts Options) (Result, error) {
	var res Result
	baseSet := map[string]bool{}
	for _, d := range opts.BaseDiffIDs {
		baseSet[d] = true
	}
	sp, err := newSpool(opts.TempDir)
	if err != nil {
		return res, err
	}
	defer sp.close()
	blobs := map[string]*blob{}
	links := map[string]string{}
	defer func() {
		for _, b := range blobs {
			if b.spool != nil {
				b.spool.Close()
				os.Remove(b.spool.Name())
			} else if b.raw != "" {
				os.Remove(b.raw)
			}
		}
	}()

	tr := tar.NewReader(save)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return res, fmt.Errorf("reading saved image: %w", err)
		}
		name := cleanPath(h.Name)
		switch h.Typeflag {
		case tar.TypeSymlink:
			target := h.Linkname
			if !strings.HasPrefix(target, "/") {
				target = path.Join(path.Dir(name), target)
			}
			links[name] = cleanPath(target)
			continue
		case tar.TypeLink:
			links[name] = cleanPath(h.Linkname)
			continue
		case tar.TypeReg, '\x00':
		default:
			continue
		}
		if _, duplicate := blobs[name]; duplicate {
			return res, fmt.Errorf("duplicate archive member %s", name)
		}
		b, err := readBlob(name, h.Size, tr, baseSet, sp, opts)
		if err != nil {
			return res, err
		}
		blobs[name] = b
	}

	resolve := func(name string) *blob {
		name = cleanPath(name)
		for i := 0; i < 16; i++ {
			if b, ok := blobs[name]; ok {
				return b
			}
			next, ok := links[name]
			if !ok {
				return nil
			}
			name = next
		}
		return nil
	}
	mb := resolve("manifest.json")
	if mb == nil || mb.json == nil {
		return res, fmt.Errorf("saved image has no manifest.json")
	}
	var manifests []saveManifest
	if err := json.Unmarshal(mb.json, &manifests); err != nil {
		return res, fmt.Errorf("parsing manifest.json: %w", err)
	}
	if len(manifests) != 1 {
		return res, fmt.Errorf("saved archive holds %d images, want 1", len(manifests))
	}
	m := manifests[0]
	cb := resolve(m.Config)
	if cb == nil || cb.json == nil {
		return res, fmt.Errorf("image config %s missing from archive", m.Config)
	}
	var cfg map[string]json.RawMessage
	if err := json.Unmarshal(cb.json, &cfg); err != nil {
		return res, fmt.Errorf("parsing image config: %w", err)
	}
	var rootfs struct {
		DiffIDs []string `json:"diff_ids"`
	}
	if err := json.Unmarshal(cfg["rootfs"], &rootfs); err != nil {
		return res, fmt.Errorf("parsing image rootfs: %w", err)
	}
	if len(rootfs.DiffIDs) != len(m.Layers) {
		return res, fmt.Errorf("config lists %d diff IDs, manifest %d layers", len(rootfs.DiffIDs), len(m.Layers))
	}
	nb := len(opts.BaseDiffIDs)
	if len(rootfs.DiffIDs) < nb {
		return res, fmt.Errorf("image has %d layers, fewer than the %d base layers", len(rootfs.DiffIDs), nb)
	}
	for i, d := range opts.BaseDiffIDs {
		if rootfs.DiffIDs[i] != d {
			return res, fmt.Errorf("image layer %d is %s, not base layer %s", i, rootfs.DiffIDs[i], d)
		}
	}
	layers := make([]*blob, len(m.Layers))
	for i, p := range m.Layers {
		b := resolve(p)
		switch {
		case b == nil:
			return res, fmt.Errorf("layer %s missing from archive", p)
		case b.layer == nil:
			return res, fmt.Errorf("layer %s is not a tar archive: %v", p, b.parseErr)
		case b.diffID != rootfs.DiffIDs[i]:
			return res, fmt.Errorf("layer %s has diff ID %s, config says %s", p, b.diffID, rootfs.DiffIDs[i])
		}
		layers[i] = b
	}
	if len(layers) == nb {
		return res, fmt.Errorf("image has no layers above the base")
	}
	var bl, ul []*layer
	for _, b := range layers[:nb] {
		bl = append(bl, b.layer)
	}
	for i, b := range layers[nb:] {
		if b.trusted && (len(b.layer.entries) > 0 || len(b.layer.whiteouts) > 0 || len(b.layer.opaques) > 0) {
			return res, fmt.Errorf("upper layer %s is identical to a base layer; its content was not kept", m.Layers[nb+i])
		}
		ul = append(ul, b.layer)
	}

	merged, err := os.CreateTemp(opts.TempDir, "agentbox-flatten-layer-*")
	if err != nil {
		return res, err
	}
	defer func() { merged.Close(); os.Remove(merged.Name()) }()
	mw := bufio.NewWriterSize(merged, 1<<20)
	var mergeOut io.Writer = mw
	if opts.Merging != nil {
		mergeOut = io.MultiWriter(mw, opts.Merging())
	}
	diffID, stats, err := mergeParsedWithOptions(bl, ul, mergeOut, opts.ExcludeTmp)
	if err != nil {
		return res, err
	}
	if err := mw.Flush(); err != nil {
		return res, err
	}
	mergedSize, err := merged.Seek(0, io.SeekCurrent)
	if err != nil {
		return res, err
	}

	diffIDs := append(append([]string{}, opts.BaseDiffIDs...), diffID)
	cfgBytes, err := rewriteConfig(cfg, diffIDs, nb, opts)
	if err != nil {
		return res, err
	}
	sum := sha256.Sum256(cfgBytes)
	imageID := "sha256:" + hex.EncodeToString(sum[:])

	tw := tar.NewWriter(out)
	blobName := func(d string) string { return "blobs/sha256/" + strings.TrimPrefix(d, "sha256:") }
	if err := writeMember(tw, blobName(imageID), int64(len(cfgBytes)), bytes.NewReader(cfgBytes)); err != nil {
		return res, err
	}
	if err := writeMember(tw, blobName(diffID), mergedSize, io.NewSectionReader(merged, 0, mergedSize)); err != nil {
		return res, err
	}
	sizes := map[string]int64{diffID: mergedSize}
	written := map[string]bool{diffID: true}
	for i, b := range layers[:nb] {
		d := rootfs.DiffIDs[i]
		sizes[d] = b.size
		if !opts.IncludeBase || written[d] {
			continue
		}
		written[d] = true
		f, err := os.Open(b.raw)
		if err != nil {
			return res, fmt.Errorf("base layer %s: %w", d, err)
		}
		err = writeMember(tw, blobName(d), b.size, f)
		f.Close()
		if err != nil {
			return res, err
		}
	}
	var layerPaths []string
	for _, d := range diffIDs {
		layerPaths = append(layerPaths, blobName(d))
	}
	var tags []string
	if opts.RepoTag != "" {
		tags = []string{opts.RepoTag}
	}
	man, err := json.Marshal([]saveManifest{{Config: blobName(imageID), RepoTags: tags, Layers: layerPaths}})
	if err != nil {
		return res, err
	}
	if err := writeMember(tw, "manifest.json", int64(len(man)), bytes.NewReader(man)); err != nil {
		return res, err
	}
	var manifestDigest string
	if opts.IncludeBase {
		var err error
		manifestDigest, err = writeOCIIndex(tw, imageID, len(cfgBytes), diffIDs, sizes, opts.RepoTag, blobName)
		if err != nil {
			return res, err
		}
	}
	if err := tw.Close(); err != nil {
		return res, err
	}
	return Result{
		DiffID: diffID, ImageID: imageID, ManifestDigest: manifestDigest, BaseLayers: nb, MergedLayers: len(ul),
		Entries: stats.Entries, Whiteouts: stats.Whiteouts, Opaques: stats.Opaques,
	}, nil
}

func looksJSON(head []byte) bool {
	for _, c := range head {
		switch c {
		case ' ', '\t', '\r', '\n':
			continue
		case '{', '[':
			return true
		default:
			return false
		}
	}
	return false
}

// readBlob classifies and consumes one regular member of the saved
// archive: small JSON documents are kept, everything else is a layer.
func readBlob(name string, size int64, r io.Reader, baseSet map[string]bool, sp *spool, opts Options) (*blob, error) {
	br := bufio.NewReaderSize(r, 1<<16)
	n := size
	if n > 512 {
		n = 512
	}
	head, err := br.Peek(int(n))
	if err != nil && err != io.EOF {
		return nil, fmt.Errorf("reading %s: %w", name, err)
	}
	gz := len(head) >= 2 && head[0] == 0x1f && head[1] == 0x8b
	zs := len(head) >= 4 && bytes.Equal(head[:4], []byte{0x28, 0xb5, 0x2f, 0xfd})
	isTar := len(head) >= 262 && string(head[257:262]) == "ustar"
	if !gz && !zs && !isTar && looksJSON(head) && size <= maxJSONBlob {
		data, err := io.ReadAll(br)
		return &blob{json: data}, err
	}
	var lr io.Reader = br
	if gz {
		zr, err := gzip.NewReader(br)
		if err != nil {
			return nil, fmt.Errorf("decompressing %s: %w", name, err)
		}
		defer zr.Close()
		lr = zr
	} else if zs {
		zr, err := zstd.NewReader(br, zstd.WithDecoderConcurrency(1))
		if err != nil {
			return nil, fmt.Errorf("decompressing %s: %w", name, err)
		}
		defer zr.Close()
		lr = zr
	}
	b := &blob{}
	hexName, isBlob := strings.CutPrefix(name, "blobs/sha256/")
	b.trusted = isBlob && !gz && !zs && len(hexName) == 64 && baseSet["sha256:"+hexName]
	count := &countWriter{}
	hasher := sha256.New()
	ws := []io.Writer{count}
	if !b.trusted {
		ws = append(ws, hasher)
	}
	var raw *os.File
	retained := false
	if opts.IncludeBase && (b.trusted || !isBlob || gz || zs || len(hexName) != 64) {
		name := "agentbox-flatten-data-*"
		if b.trusted {
			name = "agentbox-flatten-raw-*"
		}
		raw, err = os.CreateTemp(opts.TempDir, name)
		if err != nil {
			return nil, err
		}
		defer func() {
			if !retained {
				raw.Close()
				os.Remove(raw.Name())
			}
		}()
		ws = append(ws, raw)
	}
	tee := io.TeeReader(lr, io.MultiWriter(ws...))
	var lsp *spool
	if !b.trusted {
		lsp = sp
	}
	l, err := parseLayerWithSpool(tee, lsp, raw, count)
	if err != nil {
		// Not a layer (for example the legacy VERSION file). It is an
		// error only if the manifest references it as a layer.
		_, derr := io.Copy(io.Discard, br)
		return &blob{parseErr: err}, derr
	}
	// tar.Reader stops at the end-of-archive marker; the diff ID covers
	// the whole stream including trailing padding.
	if _, err := io.Copy(io.Discard, tee); err != nil {
		return nil, fmt.Errorf("layer %s: %w", name, err)
	}
	if _, err := io.Copy(io.Discard, br); err != nil {
		return nil, err
	}
	b.layer = l
	b.size = count.n
	if b.trusted {
		b.diffID = "sha256:" + hexName
	} else {
		b.diffID = "sha256:" + hex.EncodeToString(hasher.Sum(nil))
	}
	if raw != nil {
		b.spool = raw
		if baseSet[b.diffID] {
			b.raw = raw.Name()
		}
		retained = true
	}
	return b, nil
}

func writeMember(tw *tar.Writer, name string, size int64, r io.Reader) error {
	if err := tw.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: name, Size: size, Mode: 0o644, ModTime: time.Unix(0, 0)}); err != nil {
		return err
	}
	n, err := io.Copy(tw, r)
	if err == nil && n != size {
		err = fmt.Errorf("%s: wrote %d of %d bytes", name, n, size)
	}
	return err
}

// rewriteConfig sets rootfs to the base layers plus the merged layer and
// keeps the history entries that describe the base, then appends one
// entry for the merged layer. Unknown fields are preserved.
func rewriteConfig(cfg map[string]json.RawMessage, diffIDs []string, nb int, opts Options) ([]byte, error) {
	var rootfs map[string]json.RawMessage
	if err := json.Unmarshal(cfg["rootfs"], &rootfs); err != nil {
		return nil, err
	}
	ids, _ := json.Marshal(diffIDs)
	rootfs["diff_ids"] = ids
	if _, ok := rootfs["type"]; !ok {
		rootfs["type"] = json.RawMessage(`"layers"`)
	}
	raw, err := json.Marshal(rootfs)
	if err != nil {
		return nil, err
	}
	cfg["rootfs"] = raw

	var hist []map[string]json.RawMessage
	if h, ok := cfg["history"]; ok && string(h) != "null" {
		if err := json.Unmarshal(h, &hist); err != nil {
			return nil, fmt.Errorf("parsing image history: %w", err)
		}
	}
	hist = baseHistory(hist, nb)
	entry := map[string]json.RawMessage{}
	if c, ok := cfg["created"]; ok {
		entry["created"] = c
	}
	if opts.CreatedBy != "" {
		cb, _ := json.Marshal(opts.CreatedBy)
		entry["created_by"] = cb
	}
	hist = append(hist, entry)
	if raw, err = json.Marshal(hist); err != nil {
		return nil, err
	}
	cfg["history"] = raw

	if len(opts.Labels) > 0 {
		var cc map[string]json.RawMessage
		if c, ok := cfg["config"]; ok && string(c) != "null" {
			if err := json.Unmarshal(c, &cc); err != nil {
				return nil, fmt.Errorf("parsing image config.config: %w", err)
			}
		}
		if cc == nil {
			cc = map[string]json.RawMessage{}
		}
		labels := map[string]string{}
		if l, ok := cc["Labels"]; ok && string(l) != "null" {
			if err := json.Unmarshal(l, &labels); err != nil {
				return nil, fmt.Errorf("parsing image labels: %w", err)
			}
		}
		for k, v := range opts.Labels {
			labels[k] = v
		}
		if cc["Labels"], err = json.Marshal(labels); err != nil {
			return nil, err
		}
		if cfg["config"], err = json.Marshal(cc); err != nil {
			return nil, err
		}
	}
	return json.Marshal(cfg)
}

// baseHistory returns the entries up to and including the nb-th entry
// that created a layer, plus the empty-layer entries that follow it.
func baseHistory(hist []map[string]json.RawMessage, nb int) []map[string]json.RawMessage {
	count := 0
	for i, h := range hist {
		var empty bool
		if e, ok := h["empty_layer"]; ok {
			_ = json.Unmarshal(e, &empty)
		}
		if empty {
			continue
		}
		if count == nb {
			return hist[:i]
		}
		count++
	}
	return hist
}

type descriptor struct {
	MediaType   string            `json:"mediaType"`
	Digest      string            `json:"digest"`
	Size        int64             `json:"size"`
	Annotations map[string]string `json:"annotations,omitempty"`
}

// writeOCIIndex adds oci-layout, index.json and an OCI manifest so a
// containerd image store can import the complete archive.
func writeOCIIndex(tw *tar.Writer, imageID string, cfgSize int, diffIDs []string, sizes map[string]int64, tag string, blobName func(string) string) (string, error) {
	var layers []descriptor
	for _, d := range diffIDs {
		layers = append(layers, descriptor{MediaType: "application/vnd.oci.image.layer.v1.tar", Digest: d, Size: sizes[d]})
	}
	man, err := json.Marshal(map[string]any{
		"schemaVersion": 2,
		"mediaType":     "application/vnd.oci.image.manifest.v1+json",
		"config":        descriptor{MediaType: "application/vnd.oci.image.config.v1+json", Digest: imageID, Size: int64(cfgSize)},
		"layers":        layers,
	})
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(man)
	manDigest := "sha256:" + hex.EncodeToString(sum[:])
	if err := writeMember(tw, blobName(manDigest), int64(len(man)), bytes.NewReader(man)); err != nil {
		return "", err
	}
	desc := descriptor{MediaType: "application/vnd.oci.image.manifest.v1+json", Digest: manDigest, Size: int64(len(man))}
	if tag != "" {
		ref := tag
		if i := strings.LastIndexByte(ref, ':'); i > strings.LastIndexByte(ref, '/') {
			desc.Annotations = map[string]string{
				"io.containerd.image.name":          normalizeRef(ref),
				"org.opencontainers.image.ref.name": ref[i+1:],
			}
		}
	}
	index, err := json.Marshal(map[string]any{
		"schemaVersion": 2,
		"mediaType":     "application/vnd.oci.image.index.v1+json",
		"manifests":     []descriptor{desc},
	})
	if err != nil {
		return "", err
	}
	layout := []byte(`{"imageLayoutVersion":"1.0.0"}`)
	if err := writeMember(tw, "oci-layout", int64(len(layout)), bytes.NewReader(layout)); err != nil {
		return "", err
	}
	if err := writeMember(tw, "index.json", int64(len(index)), bytes.NewReader(index)); err != nil {
		return "", err
	}
	return manDigest, nil
}

// normalizeRef expands a short reference the way Docker does:
// "name:tag" is docker.io/library/name:tag.
func normalizeRef(ref string) string {
	first, rest, ok := strings.Cut(ref, "/")
	if !ok {
		return "docker.io/library/" + ref
	}
	if strings.ContainsAny(first, ".:") || first == "localhost" {
		return ref
	}
	return "docker.io/" + first + "/" + rest
}
