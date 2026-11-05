package flatten

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"
)

func digest(b []byte) string {
	s := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(s[:])
}

func gz(t testing.TB, b []byte) []byte {
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	zw.Write(b)
	zw.Close()
	return buf.Bytes()
}

type saveOpts struct {
	legacy        bool
	manifestFirst bool
	gzipUpper     map[int]bool
	diffOverride  map[int]string
	zstdLayers    map[int]bool
	corruptZstd   bool
}

type member struct {
	name string
	data []byte
	link string
}

// mkSave builds a `docker save` archive for an image whose layers are
// the given uncompressed tars.
func mkSave(t testing.TB, layers [][]byte, o saveOpts) ([]byte, []string) {
	t.Helper()
	var diffIDs []string
	for i, l := range layers {
		d := digest(l)
		if v, ok := o.diffOverride[i]; ok {
			d = v
		}
		diffIDs = append(diffIDs, d)
	}
	var hist []map[string]any
	for i := range layers {
		hist = append(hist, map[string]any{"created": "2026-11-01T00:00:00Z", "created_by": fmt.Sprintf("layer %d", i)})
		hist = append(hist, map[string]any{"created_by": fmt.Sprintf("ENV %d", i), "empty_layer": true})
	}
	cfg, _ := json.Marshal(map[string]any{
		"architecture": "arm64", "os": "linux", "created": "2026-11-02T00:00:00Z",
		"config":  map[string]any{"Env": []string{"PATH=/usr/bin"}, "Labels": map[string]string{"keep": "1", "over": "old"}},
		"rootfs":  map[string]any{"type": "layers", "diff_ids": diffIDs},
		"history": hist,
		"unknown": map[string]int{"x": 1},
	})
	var members []member
	var paths []string
	seen := map[string]bool{}
	cfgName := "blobs/sha256/" + strings.TrimPrefix(digest(cfg), "sha256:")
	if o.legacy {
		cfgName = strings.TrimPrefix(digest(cfg), "sha256:") + ".json"
		members = append(members, member{name: "VERSION", data: []byte("1.0")})
	}
	members = append(members, member{name: cfgName, data: cfg})
	for i, l := range layers {
		data := l
		if o.gzipUpper[i] {
			data = gz(t, l)
		}
		if o.zstdLayers[i] {
			zw, err := zstd.NewWriter(nil, zstd.WithEncoderConcurrency(1), zstd.WithEncoderCRC(true))
			if err != nil {
				t.Fatal(err)
			}
			data = zw.EncodeAll(l, nil)
			zw.Close()
			if o.corruptZstd {
				data = data[:len(data)-2]
			}
		}
		var name string
		if o.legacy {
			id := fmt.Sprintf("%064x", i+1)
			name = id + "/layer.tar"
			if prev := firstSame(layers, i); prev >= 0 {
				members = append(members, member{name: name, link: "../" + fmt.Sprintf("%064x", prev+1) + "/layer.tar"})
			} else {
				members = append(members, member{name: id + "/json", data: []byte(`{"id":"x"}`)}, member{name: name, data: data})
			}
		} else {
			name = "blobs/sha256/" + strings.TrimPrefix(digest(data), "sha256:")
			if !seen[name] {
				seen[name] = true
				members = append(members, member{name: name, data: data})
			}
		}
		paths = append(paths, name)
	}
	man, _ := json.Marshal([]saveManifest{{Config: cfgName, RepoTags: []string{"x:latest"}, Layers: paths}})
	mm := member{name: "manifest.json", data: man}
	if o.manifestFirst {
		members = append([]member{mm}, members...)
	} else {
		members = append(members, mm)
	}
	if !o.legacy {
		members = append(members, member{name: "oci-layout", data: []byte(`{"imageLayoutVersion":"1.0.0"}`)},
			member{name: "index.json", data: []byte(`{"schemaVersion":2,"manifests":[]}`)})
	}
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	tw.WriteHeader(&tar.Header{Typeflag: tar.TypeDir, Name: "blobs/", Mode: 0o755})
	for _, m := range members {
		if m.link != "" {
			tw.WriteHeader(&tar.Header{Typeflag: tar.TypeSymlink, Name: m.name, Linkname: m.link})
			continue
		}
		tw.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: m.name, Size: int64(len(m.data)), Mode: 0o644, ModTime: time.Unix(1, 0)})
		tw.Write(m.data)
	}
	tw.Close()
	return buf.Bytes(), diffIDs
}

func firstSame(layers [][]byte, i int) int {
	for j := 0; j < i; j++ {
		if bytes.Equal(layers[j], layers[i]) {
			return j
		}
	}
	return -1
}

func untar(t testing.TB, data []byte) (map[string][]byte, []string) {
	t.Helper()
	out := map[string][]byte{}
	var order []string
	tr := tar.NewReader(bytes.NewReader(data))
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return out, order
		}
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(tr)
		out[h.Name] = b
		order = append(order, h.Name)
	}
}

type fixture struct {
	base, uppers [][]byte
}

func newFixture(t testing.TB) fixture {
	b1 := mkTar(t, dir("etc"), file("etc/issue", "Debian"), dir("usr"), dir("usr/share"), dir("usr/share/doc"), file("usr/share/doc/a", "a"))
	b2 := mkTar(t, dir("usr"), dir("usr/bin"), file("usr/bin/tool", "tool"), dir("etc"), wh("etc/issue"))
	s := mkTar(t, dir("usr"), dir("usr/share"), wh("usr/share/doc"), dir("data"), file("data/big", "big"), file("data/h1", "1"), hl("data/h2", "data/h1"))
	u := mkTar(t, dir("usr"), dir("usr/share"), dir("usr/share/doc"), file("usr/share/doc/new", "n"), dir("data"), wh("data/big"), file("data/h1", "2"))
	return fixture{base: [][]byte{b1, b2}, uppers: [][]byte{s, u}}
}

func (f fixture) all() [][]byte { return append(append([][]byte{}, f.base...), f.uppers...) }

func runFlatten(t testing.TB, save []byte, opts Options) (Result, map[string][]byte, []string) {
	t.Helper()
	var out bytes.Buffer
	res, err := Flatten(bytes.NewReader(save), &out, opts)
	if err != nil {
		t.Fatalf("Flatten: %v", err)
	}
	m, order := untar(t, out.Bytes())
	return res, m, order
}

func checkArchive(t *testing.T, f fixture, baseIDs []string, res Result, files map[string][]byte, includeBase bool) {
	t.Helper()
	var man []saveManifest
	if err := json.Unmarshal(files["manifest.json"], &man); err != nil || len(man) != 1 {
		t.Fatalf("manifest.json: %v %s", err, files["manifest.json"])
	}
	m := man[0]
	cfg := files[m.Config]
	if cfg == nil || digest(cfg) != res.ImageID || m.Config != "blobs/sha256/"+strings.TrimPrefix(res.ImageID, "sha256:") {
		t.Fatalf("config %s missing or not named by its digest %s", m.Config, res.ImageID)
	}
	if len(m.RepoTags) != 1 || m.RepoTags[0] != "agentbox-snapshot:3c9e1a7f02bd" {
		t.Fatalf("RepoTags %q", m.RepoTags)
	}
	wantLayers := []string{}
	for _, d := range append(append([]string{}, baseIDs...), res.DiffID) {
		wantLayers = append(wantLayers, "blobs/sha256/"+strings.TrimPrefix(d, "sha256:"))
	}
	if strings.Join(m.Layers, ",") != strings.Join(wantLayers, ",") {
		t.Fatalf("layers %q, want %q", m.Layers, wantLayers)
	}
	merged := files[wantLayers[len(wantLayers)-1]]
	if merged == nil || digest(merged) != res.DiffID {
		t.Fatal("merged layer blob missing or not matching its diff ID")
	}
	for i, p := range wantLayers[:len(baseIDs)] {
		got, ok := files[p]
		if includeBase != ok {
			t.Fatalf("base blob %s present=%v, IncludeBase=%v", p, ok, includeBase)
		}
		if ok && !bytes.Equal(got, f.base[i]) {
			t.Fatalf("base blob %s content differs", p)
		}
	}
	_, hasIndex := files["index.json"]
	if hasIndex != includeBase {
		t.Fatalf("index.json present=%v", hasIndex)
	}
	if includeBase {
		var index struct {
			Manifests []descriptor `json:"manifests"`
		}
		if err := json.Unmarshal(files["index.json"], &index); err != nil {
			t.Fatal(err)
		}
		if len(index.Manifests) != 1 || index.Manifests[0].Digest != res.ManifestDigest {
			t.Fatalf("manifest digest not recorded: %+v", index)
		}
		blob := files["blobs/sha256/"+strings.TrimPrefix(res.ManifestDigest, "sha256:")]
		if len(blob) == 0 || digest(blob) != res.ManifestDigest {
			t.Fatal("manifest digest does not match archive")
		}
	} else if res.ManifestDigest != "" {
		t.Fatal("manifest digest without OCI index")
	}
	var c struct {
		Created string `json:"created"`
		Config  struct {
			Env    []string
			Labels map[string]string
		} `json:"config"`
		RootFS struct {
			Type    string   `json:"type"`
			DiffIDs []string `json:"diff_ids"`
		} `json:"rootfs"`
		History []struct {
			CreatedBy  string `json:"created_by"`
			Created    string `json:"created"`
			EmptyLayer bool   `json:"empty_layer"`
		} `json:"history"`
		Unknown map[string]int `json:"unknown"`
	}
	if err := json.Unmarshal(cfg, &c); err != nil {
		t.Fatal(err)
	}
	if c.RootFS.Type != "layers" || len(c.RootFS.DiffIDs) != len(baseIDs)+1 || c.RootFS.DiffIDs[len(baseIDs)] != res.DiffID {
		t.Fatalf("rootfs %+v", c.RootFS)
	}
	nonEmpty := 0
	for _, h := range c.History {
		if !h.EmptyLayer {
			nonEmpty++
		}
	}
	last := c.History[len(c.History)-1]
	if nonEmpty != len(c.RootFS.DiffIDs) || last.CreatedBy != "agentbox flatten" || last.Created != c.Created {
		t.Fatalf("history %+v", c.History)
	}
	if c.History[len(c.History)-2].CreatedBy != fmt.Sprintf("ENV %d", len(baseIDs)-1) {
		t.Fatalf("base history not kept through its trailing empty layers: %+v", c.History)
	}
	if c.Config.Labels["keep"] != "1" || c.Config.Labels["over"] != "new" || c.Config.Labels["added"] != "yes" || len(c.Config.Env) != 1 || c.Unknown["x"] != 1 {
		t.Fatalf("config not preserved/merged: %s", cfg)
	}
	checkMerged(t, f.base, f.uppers, merged)
	if res.BaseLayers != len(baseIDs) || res.MergedLayers != len(f.uppers) {
		t.Fatalf("result %+v", res)
	}
}

func testOpts(baseIDs []string, include bool) Options {
	return Options{BaseDiffIDs: baseIDs, RepoTag: "agentbox-snapshot:3c9e1a7f02bd", CreatedBy: "agentbox flatten",
		Labels: map[string]string{"over": "new", "added": "yes"}, IncludeBase: include, TempDir: ""}
}

func TestFlattenLayouts(t *testing.T) {
	f := newFixture(t)
	for _, c := range []struct {
		name    string
		o       saveOpts
		include bool
	}{
		{"oci manifest last", saveOpts{}, false},
		{"oci manifest first", saveOpts{manifestFirst: true}, false},
		{"oci include base", saveOpts{}, true},
		{"oci gzip uppers", saveOpts{gzipUpper: map[int]bool{2: true, 3: true}}, false},
		{"oci gzip base (not trusted, still verified)", saveOpts{gzipUpper: map[int]bool{0: true}}, true},
		{"oci zstd uppers", saveOpts{zstdLayers: map[int]bool{2: true, 3: true}}, false},
		{"oci zstd base and uppers", saveOpts{zstdLayers: map[int]bool{0: true, 1: true, 2: true, 3: true}}, true},
		{"oci zstd base without inclusion", saveOpts{zstdLayers: map[int]bool{0: true, 1: true}}, false},
		{"legacy layout", saveOpts{legacy: true}, false},
		{"legacy layout include base", saveOpts{legacy: true, manifestFirst: true}, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			save, ids := mkSave(t, f.all(), c.o)
			res, files, _ := runFlatten(t, save, testOpts(ids[:2], c.include))
			checkArchive(t, f, ids[:2], res, files, c.include)
		})
	}
}

func TestFlattenDeterministic(t *testing.T) {
	f := newFixture(t)
	save, ids := mkSave(t, f.all(), saveOpts{})
	var a, b bytes.Buffer
	ra, err := Flatten(bytes.NewReader(save), &a, testOpts(ids[:2], false))
	if err != nil {
		t.Fatal(err)
	}
	rb, err := Flatten(bytes.NewReader(save), &b, testOpts(ids[:2], false))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(a.Bytes(), b.Bytes()) || ra != rb {
		t.Fatal("Flatten is not deterministic")
	}
	// Flattening the flattened image with one more layer keeps base + 1.
	files, _ := untar(t, a.Bytes())
	merged := files["blobs/sha256/"+strings.TrimPrefix(ra.DiffID, "sha256:")]
	u3 := mkTar(t, dir("etc"), file("etc/issue", "back"))
	save2, ids2 := mkSave(t, [][]byte{f.base[0], f.base[1], merged, u3}, saveOpts{})
	res2, files2, _ := runFlatten(t, save2, testOpts(ids2[:2], false))
	checkArchive(t, fixture{base: f.base, uppers: [][]byte{merged, u3}}, ids2[:2], res2, files2, false)
	merged2 := files2["blobs/sha256/"+strings.TrimPrefix(res2.DiffID, "sha256:")]
	checkMerged(t, f.base, [][]byte{f.uppers[0], f.uppers[1], u3}, merged2)
}

func TestFlattenDuplicateEmptyLayers(t *testing.T) {
	f := newFixture(t)
	empty := mkTar(t)
	layers := [][]byte{f.base[0], f.base[1], f.uppers[0], empty, f.uppers[1], empty}
	save, ids := mkSave(t, layers, saveOpts{})
	res, files, _ := runFlatten(t, save, testOpts(ids[:2], false))
	if res.MergedLayers != 4 {
		t.Fatalf("merged %d layers", res.MergedLayers)
	}
	checkArchive(t, fixture{base: f.base, uppers: layers[2:]}, ids[:2], res, files, false)
}

func TestFlattenErrors(t *testing.T) {
	f := newFixture(t)
	save, ids := mkSave(t, f.all(), saveOpts{})
	wrong := []string{ids[1], ids[0]}
	for _, c := range []struct {
		name string
		save []byte
		ids  []string
		want string
	}{
		{"wrong base prefix", save, wrong, "not base layer"},
		{"no upper layers", func() []byte { s, _ := mkSave(t, f.base, saveOpts{}); return s }(), ids[:2], "no layers above the base"},
		{"diff ID mismatch", func() []byte {
			s, _ := mkSave(t, f.all(), saveOpts{diffOverride: map[int]string{3: digest([]byte("other"))}})
			return s
		}(), ids[:2], "diff ID"},
		{"truncated zstd layer", func() []byte {
			s, _ := mkSave(t, f.all(), saveOpts{zstdLayers: map[int]bool{3: true}, corruptZstd: true})
			return s
		}(), ids[:2], "EOF"},
		{"zstd diff ID mismatch", func() []byte {
			s, _ := mkSave(t, f.all(), saveOpts{zstdLayers: map[int]bool{0: true}, diffOverride: map[int]string{0: digest([]byte("other"))}})
			return s
		}(), []string{digest([]byte("other")), ids[1]}, "diff ID"},
		{"no manifest", mkTar(t, file("x", "y")), ids[:2], "manifest.json"},
		{"upper identical to a base layer", func() []byte {
			s, _ := mkSave(t, [][]byte{f.base[0], f.base[1], f.base[0]}, saveOpts{})
			return s
		}(), ids[:2], "identical to a base layer"},
	} {
		t.Run(c.name, func(t *testing.T) {
			_, err := Flatten(bytes.NewReader(c.save), io.Discard, testOpts(c.ids, false))
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("err = %v, want %q", err, c.want)
			}
		})
	}
}

func TestNormalizeRef(t *testing.T) {
	for in, want := range map[string]string{
		"agentbox-snapshot:abc": "docker.io/library/agentbox-snapshot:abc",
		"user/x:1":               "docker.io/user/x:1",
		"ghcr.io/user/x:1":       "ghcr.io/user/x:1",
		"localhost/x:1":         "localhost/x:1",
		"localhost:5000/x:1":    "localhost:5000/x:1",
	} {
		if got := normalizeRef(in); got != want {
			t.Errorf("normalizeRef(%q) = %q, want %q", in, got, want)
		}
	}
}
