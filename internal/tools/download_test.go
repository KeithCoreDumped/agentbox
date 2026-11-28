package tools

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"crypto/sha512"
	"debug/elf"
	"encoding/base64"
	"encoding/binary"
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

func minimalLinuxELF(arch string) []byte {
	b := make([]byte, 64)
	copy(b, "\x7fELF")
	b[4] = byte(elf.ELFCLASS64)
	b[5] = byte(elf.ELFDATA2LSB)
	b[6] = byte(elf.EV_CURRENT)
	b[7] = byte(elf.ELFOSABI_NONE)
	binary.LittleEndian.PutUint16(b[16:], uint16(elf.ET_EXEC))
	machine := elf.EM_X86_64
	if arch == "arm64" {
		machine = elf.EM_AARCH64
	}
	binary.LittleEndian.PutUint16(b[18:], uint16(machine))
	binary.LittleEndian.PutUint32(b[20:], uint32(elf.EV_CURRENT))
	binary.LittleEndian.PutUint16(b[52:], 64)
	return b
}

func TestAgyDownloadSelectsGlibcAssetAndInstallsAsAgy(t *testing.T) {
	for _, tc := range []struct {
		arch      string
		assetName string
	}{
		{arch: "amd64", assetName: "agy_cli_linux_x64.tar.gz"},
		{arch: "arm64", assetName: "agy_cli_linux_arm64.tar.gz"},
	} {
		t.Run(tc.arch, func(t *testing.T) {
			t.Setenv("XDG_DATA_HOME", t.TempDir())
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			elfData := minimalLinuxELF(tc.arch)
			archive := archiveFixture(t, []*tar.Header{
				{Name: "antigravity", Mode: 0644, Size: int64(len(elfData)), Typeflag: tar.TypeReg},
			}, [][]byte{elfData})
			digest := sha256.Sum256(archive)
			hexDigest := hex.EncodeToString(digest[:])
			downloadURL := "https://github.com/google-antigravity/antigravity-cli/releases/download/1.5.19/" + tc.assetName

			var gotMetaURL, gotAssetURL string
			fakeHTTP(t, func(r *http.Request) (*http.Response, error) {
				if r.URL.Host == "api.github.com" {
					gotMetaURL = r.URL.String()
					body := fmt.Sprintf(`{"assets":[`+
						`{"name":"agy_cli_linux_x64_musl.tar.gz","digest":"sha256:%s","browser_download_url":"https://github.com/google-antigravity/antigravity-cli/releases/download/1.5.19/agy_cli_linux_x64_musl.tar.gz"},`+
						`{"name":"agy_cli_linux_arm64_musl.tar.gz","digest":"sha256:%s","browser_download_url":"https://github.com/google-antigravity/antigravity-cli/releases/download/1.5.19/agy_cli_linux_arm64_musl.tar.gz"},`+
						`{"name":"agy_cli_linux_x64.tar.gz","digest":"sha256:%s","browser_download_url":"https://github.com/google-antigravity/antigravity-cli/releases/download/1.5.19/agy_cli_linux_x64.tar.gz"},`+
						`{"name":"agy_cli_linux_arm64.tar.gz","digest":"sha256:%s","browser_download_url":"https://github.com/google-antigravity/antigravity-cli/releases/download/1.5.19/agy_cli_linux_arm64.tar.gz"}`+
						`]}`, hexDigest, hexDigest, hexDigest, hexDigest)
					return response([]byte(body), 200), nil
				}
				gotAssetURL = r.URL.String()
				if gotAssetURL != downloadURL {
					t.Fatalf("unexpected asset URL %s, want %s", gotAssetURL, downloadURL)
				}
				return response(archive, 200), nil
			})

			entry, err := download("agy", "1.5.19", Options{Arch: tc.arch})
			if err != nil {
				t.Fatalf("download(agy, %s): %v", tc.arch, err)
			}
			wantMeta := "https://api.github.com/repos/google-antigravity/antigravity-cli/releases/tags/1.5.19"
			if gotMetaURL != wantMeta {
				t.Fatalf("metadata URL = %q, want %q", gotMetaURL, wantMeta)
			}
			if gotAssetURL != downloadURL {
				t.Fatalf("asset URL = %q, want %q", gotAssetURL, downloadURL)
			}
			if entry.Version != "1.5.19" || entry.Method != "download" {
				t.Fatalf("unexpected entry: %+v", entry)
			}
			if entry.Executables["agy"] != "antigravity" {
				t.Fatalf("entry.Executables = %+v, want agy->antigravity", entry.Executables)
			}
			dir := filepath.Join(paths.ToolsDir(), "agy", entry.Directory)
			link, err := os.Readlink(filepath.Join(dir, "bin", "agy"))
			if err != nil || link != filepath.Join("..", "antigravity") {
				t.Fatalf("bin/agy symlink = %q (%v), want ../antigravity", link, err)
			}
			fi, err := os.Stat(filepath.Join(dir, "bin", "agy"))
			if err != nil {
				t.Fatalf("stat bin/agy: %v", err)
			}
			if fi.Mode().Perm()&0111 == 0 {
				t.Fatalf("bin/agy target not executable: %o", fi.Mode().Perm())
			}
			if cur, ok := CurrentEntry(paths.ToolsDir(), "agy"); !ok || cur.Directory != entry.Directory {
				t.Fatalf("CurrentEntry(agy) = %+v, %v", cur, ok)
			}
		})
	}
}

func TestAgyDownloadMirrorAndDigestMismatch(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	t.Setenv("XDG_STATE_HOME", t.TempDir())

	elfData := minimalLinuxELF("arm64")
	archive := archiveFixture(t, []*tar.Header{
		{Name: "antigravity", Mode: 0755, Size: int64(len(elfData)), Typeflag: tar.TypeReg},
	}, [][]byte{elfData})
	digest := sha256.Sum256(archive)
	goodDigest := hex.EncodeToString(digest[:])

	var assetURL string
	fakeHTTP(t, func(r *http.Request) (*http.Response, error) {
		if r.URL.Host == "api.github.com" {
			if strings.HasSuffix(r.URL.Path, "/1.5.19") {
				return response([]byte(fmt.Sprintf(`{"assets":[{"name":"agy_cli_linux_arm64.tar.gz","digest":"sha256:%s","browser_download_url":"https://github.com/google-antigravity/antigravity-cli/releases/download/1.5.19/agy_cli_linux_arm64.tar.gz"}]}`, goodDigest)), 200), nil
			}
			return response([]byte(`{"assets":[{"name":"agy_cli_linux_arm64.tar.gz","digest":"sha256:`+strings.Repeat("0", 64)+`","browser_download_url":"https://github.com/google-antigravity/antigravity-cli/releases/download/1.5.20/agy_cli_linux_arm64.tar.gz"}]}`), 200), nil
		}
		assetURL = r.URL.String()
		return response(archive, 200), nil
	})

	opts := Options{
		Arch:    "arm64",
		Mirrors: map[string]string{"github": "https://mirror.invalid/gh"},
	}
	if _, err := download("agy", "1.5.19", opts); err != nil {
		t.Fatalf("mirrored download failed: %v", err)
	}
	wantMirrored := "https://mirror.invalid/gh/google-antigravity/antigravity-cli/releases/download/1.5.19/agy_cli_linux_arm64.tar.gz"
	if assetURL != wantMirrored {
		t.Fatalf("asset URL = %q, want %q", assetURL, wantMirrored)
	}

	if _, err := download("agy", "1.5.20", opts); err == nil || !strings.Contains(err.Error(), "SHA256") {
		t.Fatalf("digest mismatch accepted: %v", err)
	}
	entries, err := os.ReadDir(filepath.Join(paths.ToolsDir(), "agy"))
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range entries {
		if strings.HasPrefix(f.Name(), ".tmp-") || strings.HasPrefix(f.Name(), "1.5.20-") {
			t.Fatalf("failed download left debris: %s", f.Name())
		}
	}
}

func TestRefreshCreatesAndRemovesAgySymlink(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	t.Setenv("XDG_STATE_HOME", t.TempDir())

	hostAgy := filepath.Join(t.TempDir(), "agy")
	if err := os.WriteFile(hostAgy, []byte("#!/bin/sh\necho 1.5.19\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	elfData := minimalLinuxELF("arm64")
	archive := archiveFixture(t, []*tar.Header{
		{Name: "antigravity", Mode: 0755, Size: int64(len(elfData)), Typeflag: tar.TypeReg},
	}, [][]byte{elfData})
	digest := sha256.Sum256(archive)
	fakeHTTP(t, func(r *http.Request) (*http.Response, error) {
		if r.URL.Host == "api.github.com" {
			return response([]byte(fmt.Sprintf(`{"assets":[{"name":"agy_cli_linux_arm64.tar.gz","digest":"sha256:%s","browser_download_url":"https://github.com/google-antigravity/antigravity-cli/releases/download/1.5.19/agy_cli_linux_arm64.tar.gz"}]}`, hex.EncodeToString(digest[:]))), 200), nil
		}
		return response(archive, 200), nil
	})

	run := t.TempDir()
	opts := Options{
		GOOS: "darwin",
		Arch: "arm64",
		Resolve: func(name string) string {
			if name == "agy" {
				return hostAgy
			}
			return ""
		},
	}
	entries, err := Refresh(run, opts)
	if err != nil {
		t.Fatalf("Refresh: %v", err)
	}
	if entries["agy"].Version != "1.5.19" || entries["agy"].Directory == "" {
		t.Fatalf("unexpected agy entry: %+v", entries["agy"])
	}
	link := filepath.Join(run, "tools", "bin", "agy")
	target, err := os.Readlink(link)
	if err != nil || target != Link("agy", "agy") {
		t.Fatalf("tools/bin/agy = %q (%v), want %q", target, err, Link("agy", "agy"))
	}

	opts.Resolve = func(string) string { return "" }
	if _, err = Refresh(run, opts); err != nil {
		t.Fatalf("Refresh without agy: %v", err)
	}
	if _, err = os.Lstat(link); !os.IsNotExist(err) {
		t.Fatalf("tools/bin/agy not removed when host agy missing: %v", err)
	}
}
