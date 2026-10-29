package tools

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/KeithCoreDumped/agentbox/internal/paths"
	"github.com/KeithCoreDumped/agentbox/internal/release"
)

type fixtureTransport func(*http.Request) (*http.Response, error)

func (f fixtureTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
func fakeHTTP(t *testing.T, fn fixtureTransport) {
	t.Helper()
	old := http.DefaultClient
	http.DefaultClient = &http.Client{Transport: fn}
	t.Cleanup(func() { http.DefaultClient = old })
}
func response(body []byte, status int) *http.Response {
	return &http.Response{StatusCode: status, Body: io.NopCloser(bytes.NewReader(body)), Header: make(http.Header)}
}
func archiveFixture(t *testing.T, headers []*tar.Header, data [][]byte) []byte {
	t.Helper()
	var b bytes.Buffer
	gz := gzip.NewWriter(&b)
	tw := tar.NewWriter(gz)
	for i, h := range headers {
		if e := tw.WriteHeader(h); e != nil {
			t.Fatal(e)
		}
		if len(data) > i {
			if _, e := tw.Write(data[i]); e != nil {
				t.Fatal(e)
			}
		}
	}
	if e := tw.Close(); e != nil {
		t.Fatal(e)
	}
	if e := gz.Close(); e != nil {
		t.Fatal(e)
	}
	return b.Bytes()
}

func TestDownloadIntegrityAndAtomicCache(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("fixture uses local Linux ELF")
	}
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	exe, e := os.Executable()
	if e != nil {
		t.Fatal(e)
	}
	elf, e := os.ReadFile(exe)
	if e != nil {
		t.Fatal(e)
	}
	raw := archiveFixture(t, []*tar.Header{{Name: "bundle/uv", Mode: 0755, Size: int64(len(elf)), Typeflag: tar.TypeReg}, {Name: "bundle/uvx", Mode: 0755, Size: int64(len(elf)), Typeflag: tar.TypeReg}}, [][]byte{elf, elf})
	sum := sha256.Sum256(raw)
	calls := 0
	fakeHTTP(t, func(r *http.Request) (*http.Response, error) {
		calls++
		if r.URL.String() != "https://fixture.invalid/uv.tar.gz" {
			t.Fatalf("unexpected URL %s", r.URL)
		}
		return response(raw, 200), nil
	})
	tool := release.Tool{Version: "1.2.3", Artifacts: map[string]release.ToolArtifact{"linux/" + runtime.GOARCH: {URL: "https://fixture.invalid/uv.tar.gz", SHA256: hex.EncodeToString(sum[:])}}}
	opts := Options{Arch: runtime.GOARCH, Manifest: &release.Manifest{Tools: map[string]release.Tool{"uv": tool}}}
	entry, e := download("uv", "", opts)
	if e != nil {
		t.Fatal(e)
	}
	if entry.Version != "1.2.3" || entry.Method != "download" || entry.Executables["uvx"] == "" {
		t.Fatal(entry)
	}
	if _, e = download("uv", "", opts); e != nil || calls != 1 {
		t.Fatalf("download cache missed: calls=%d err=%v", calls, e)
	}
	bad := tool
	bad.Version = "1.2.4"
	bad.Artifacts = map[string]release.ToolArtifact{"linux/" + runtime.GOARCH: {URL: "https://fixture.invalid/uv.tar.gz", SHA256: strings.Repeat("0", 64)}}
	opts.Manifest.Tools["uv"] = bad
	if _, e = download("uv", "", opts); e == nil || !strings.Contains(e.Error(), "SHA256") {
		t.Fatalf("checksum mismatch accepted: %v", e)
	}
	entries, e := os.ReadDir(filepath.Join(paths.ToolsDir(), "uv"))
	if e != nil {
		t.Fatal(e)
	}
	for _, f := range entries {
		if strings.HasPrefix(f.Name(), ".tmp-") || strings.HasPrefix(f.Name(), "1.2.4-") {
			t.Fatalf("partial download published: %s", f.Name())
		}
	}
}

func TestArchiveRejectsTraversalAndLinks(t *testing.T) {
	for _, h := range []*tar.Header{{Name: "../escape", Mode: 0755, Size: 1, Typeflag: tar.TypeReg}, {Name: "/absolute", Mode: 0755, Size: 1, Typeflag: tar.TypeReg}, {Name: "link", Typeflag: tar.TypeSymlink, Linkname: "../escape"}, {Name: "hard", Typeflag: tar.TypeLink, Linkname: "../escape"}, {Name: "fifo", Typeflag: tar.TypeFifo}} {
		t.Run(h.Name, func(t *testing.T) {
			data := []byte{}
			if h.Size > 0 {
				data = []byte("x")
			}
			raw := archiveFixture(t, []*tar.Header{h}, [][]byte{data})
			if e := unpack(raw, t.TempDir()); e == nil {
				t.Fatalf("unsafe tar entry accepted: %+v", h)
			}
		})
	}
}

func TestArchiveRejectsHardlinkToSymlink(t *testing.T) {
	// a/b/s -> ../.. stays inside the root from a/b, but a hardlink of that
	// symlink at the root would point two levels above the staging root.
	raw := archiveFixture(t, []*tar.Header{
		{Name: "a/b/s", Typeflag: tar.TypeSymlink, Linkname: "../.."},
		{Name: "t", Typeflag: tar.TypeLink, Linkname: "a/b/s"},
	}, nil)
	dst := t.TempDir()
	if err := unpack(raw, dst); err == nil {
		t.Fatal("hardlink to symlink accepted")
	}
	if _, err := os.Lstat(filepath.Join(dst, "t")); !os.IsNotExist(err) {
		t.Fatalf("hardlink created: %v", err)
	}
}

func TestNpmIntegrityAndHTTPFailures(t *testing.T) {
	b := []byte("artifact")
	a := sha512.Sum512(b)
	z := sha256.Sum256(b)
	if !verifyIntegrity(b, "sha512-"+base64.StdEncoding.EncodeToString(a[:])) || !verifyIntegrity(b, "sha256-"+base64.StdEncoding.EncodeToString(z[:])) {
		t.Fatal("valid npm checksum rejected")
	}
	for _, s := range []string{"sha512-bad", "sha1-" + base64.StdEncoding.EncodeToString(z[:]), "garbage"} {
		if verifyIntegrity(b, s) {
			t.Fatal("invalid npm checksum accepted")
		}
	}
	fakeHTTP(t, func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case "/limit":
			return response([]byte("12345"), 200), nil
		case "/missing":
			return response(nil, 404), nil
		default:
			return nil, fmt.Errorf("sensitive URL with user:password")
		}
	})
	if _, e := get(context.Background(), "https://fixture.invalid/limit", 4, nil, "test"); e == nil || !strings.Contains(e.Error(), "size limit") {
		t.Fatal(e)
	}
	if _, e := get(context.Background(), "https://fixture.invalid/missing", 4, nil, "test"); e == nil || !strings.Contains(e.Error(), "404") {
		t.Fatal(e)
	}
	if _, e := get(context.Background(), "https://fixture.invalid/fail", 4, nil, "test"); e == nil || strings.Contains(e.Error(), "password") {
		t.Fatal(e)
	}
}

func TestCodexDownloadPrefersFullPackageAndPreservesResources(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux fixture")
	}
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	exe, e := os.Executable()
	if e != nil {
		t.Fatal(e)
	}
	data, e := os.ReadFile(exe)
	if e != nil {
		t.Fatal(e)
	}
	archive := archiveFixture(t, []*tar.Header{
		{Name: "bundle/bin/codex", Mode: 0755, Size: int64(len(data)), Typeflag: tar.TypeReg},
		{Name: "bundle/bin/codex-code-mode-host", Mode: 0755, Size: int64(len(data)), Typeflag: tar.TypeReg},
		{Name: "bundle/codex-resources/prompt.md", Mode: 0644, Size: 8, Typeflag: tar.TypeReg},
		{Name: "bundle/codex-path/helper", Typeflag: tar.TypeSymlink, Linkname: "../bin/codex-code-mode-host"},
		{Name: "bundle/codex-path/hard-helper", Typeflag: tar.TypeLink, Linkname: "bundle/bin/codex-code-mode-host"},
	}, [][]byte{data, data, []byte("resource"), nil, nil})
	digest := sha256.Sum256(archive)
	triple := "x86_64-unknown-linux-musl"
	if runtime.GOARCH == "arm64" {
		triple = "aarch64-unknown-linux-musl"
	}
	fakeHTTP(t, func(r *http.Request) (*http.Response, error) {
		if strings.Contains(r.URL.Path, "/releases/tags/") {
			return response([]byte(fmt.Sprintf(`{"assets":[{"name":"codex-%s.tar.gz","digest":"sha256:%s","browser_download_url":"https://fixture.invalid/single.tar.gz"},{"name":"codex-package-%s.tar.gz","digest":"sha256:%s","browser_download_url":"https://fixture.invalid/package.tar.gz"}]}`, triple, hex.EncodeToString(digest[:]), triple, hex.EncodeToString(digest[:]))), 200), nil
		}
		if r.URL.Path == "/package.tar.gz" {
			return response(archive, 200), nil
		}
		t.Fatalf("unexpected single-binary request %s", r.URL)
		return nil, nil
	})
	entry, e := download("codex", "1.2.3", Options{Arch: runtime.GOARCH})
	if e != nil {
		t.Fatal(e)
	}
	root := filepath.Join(paths.ToolsDir(), "codex", entry.Directory, "bundle")
	if b, e := os.ReadFile(filepath.Join(root, "codex-resources", "prompt.md")); e != nil || string(b) != "resource" {
		t.Fatalf("resources missing: %s %v", b, e)
	}
	target, e := os.Stat(filepath.Join(root, "bin", "codex-code-mode-host"))
	if e != nil {
		t.Fatal(e)
	}
	for _, name := range []string{"helper", "hard-helper"} {
		info, e := os.Stat(filepath.Join(root, "codex-path", name))
		if e != nil || !os.SameFile(target, info) {
			t.Fatalf("package %s link lost: %v", name, e)
		}
	}
}
