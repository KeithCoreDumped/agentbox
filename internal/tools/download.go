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
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/KeithCoreDumped/agentbox/internal/fslock"
	"github.com/KeithCoreDumped/agentbox/internal/paths"
	"github.com/KeithCoreDumped/agentbox/internal/release"
	"github.com/andybalholm/brotli"
)

// BundledTools is the release-pinned fallback. Published manifests may replace
// these entries with another explicitly pinned URL and checksum per platform.
var BundledTools = release.DefaultTools()

// get fetches one response body. Without a total timeout the transfer runs
// until it completes, fails or ctx is cancelled; p reports progress and stalls.
func get(ctx context.Context, location string, limit int64, p *progress, what string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", location, nil)
	if err != nil {
		return nil, err
	}
	t := p.begin(location, what)
	defer t.stop()
	// http.DefaultTransport observes the standard proxy environment variables.
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ErrInterrupted
		}
		return nil, &networkError{"tool download request to " + host(location) + " failed (check network, proxy and mirrors)"}
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("tool download HTTP %d from %s", resp.StatusCode, host(location))
	}
	t.total.Store(resp.ContentLength)
	b, err := io.ReadAll(io.LimitReader(t.wrap(resp.Body), limit+1))
	if err != nil {
		if ctx.Err() != nil {
			return nil, ErrInterrupted
		}
		return nil, &networkError{"tool download from " + host(location) + " was cut off (check network, proxy and mirrors)"}
	}
	if int64(len(b)) > limit {
		return nil, errors.New("tool response exceeds size limit")
	}
	return b, nil
}
func mirror(location, kind string, o Options) string {
	base := o.Mirrors[kind]
	if base == "" {
		return location
	}
	if kind == "github" && strings.HasPrefix(location, "https://github.com/") {
		return strings.TrimRight(base, "/") + "/" + strings.TrimPrefix(location, "https://github.com/")
	}
	return location
}

// errDeferred is an Offline download: the version is not published yet.
var errDeferred = errors.New("not downloaded yet; the next managed invocation downloads it")

// download fetches, verifies and publishes a Linux artifact on non-Linux
// hosts. It sets no total time limit: the user decides from the progress
// output whether to wait. Ctrl-C (or a cancelled Options.Context) stops it;
// the staging directory is removed and the tool lock released.
func download(name, ver string, o Options) (e Entry, err error) {
	parent := o.Context
	if parent == nil {
		parent = context.Background()
	}
	ctx, stop := signal.NotifyContext(parent, os.Interrupt, syscall.SIGTERM)
	defer stop()
	var location, checksum, integrity string
	daily := name == "uv" || name == "gh"
	if daily {
		t := BundledTools[name]
		if o.Manifest != nil {
			if v, ok := o.Manifest.Tools[name]; ok {
				t = v
			}
		}
		ver = t.Version
		a, ok := t.Artifacts["linux/"+o.Arch]
		if !ok {
			return e, fmt.Errorf("no %s artifact for linux/%s", name, o.Arch)
		}
		location = a.URL
		checksum = a.SHA256
	}
	if !safeVersion(ver) {
		return e, fmt.Errorf("invalid %s download version", name)
	}
	// Version+architecture identifies downloads; source layouts are immutable.
	sum := sha256.Sum256([]byte(name + ":" + ver + ":" + o.Arch + ":" + location + ":" + checksum))
	identity := hex.EncodeToString(sum[:])[:20]
	dir := ver + "-" + identity
	root := filepath.Join(paths.ToolsDir(), name)
	p := newProgress(o.Progress, name, ver)
	// Registered first, so it runs after the staging cleanup and unlock.
	defer func() {
		if errors.Is(err, ErrInterrupted) {
			p.printf("%s download interrupted; nothing was published, the next invocation retries", p.label())
		}
	}()
	if err := os.MkdirAll(root, 0o755); err != nil {
		return e, err
	}
	var unlock func() error
	if o.Offline {
		var held bool
		if unlock, held, err = fslock.TryLock(filepath.Join(root, ".lock")); err != nil {
			return e, err
		} else if !held {
			return e, errDeferred
		}
	} else if unlock, err = waitLock(ctx, filepath.Join(root, ".lock"), p); err != nil {
		return e, err
	}
	defer unlock()
	if old, ok := loadVersion(paths.ToolsDir(), name, dir, identity); ok {
		old.Warning, err = activate(paths.ToolsDir(), name, dir)
		return old, err
	}
	if o.Offline {
		return e, errDeferred
	}
	tmp, err := os.MkdirTemp(root, ".tmp-")
	if err != nil {
		return e, err
	}
	defer os.RemoveAll(tmp)
	started := time.Now()
	exes := map[string]string{name: name}
	if !daily {
		switch name {
		case "claude":
			base := o.Mirrors["claude"]
			if base == "" {
				base = "https://downloads.claude.ai/claude-code-releases"
			}
			base = strings.TrimRight(base, "/") + "/" + ver
			b, err := get(ctx, base+"/manifest.json", 4<<20, p, "release manifest")
			if err != nil {
				return e, err
			}
			var m struct {
				Platforms map[string]struct {
					Checksum string `json:"checksum"`
				} `json:"platforms"`
			}
			if err = json.Unmarshal(b, &m); err != nil {
				return e, err
			}
			a := "x64"
			if o.Arch == "arm64" {
				a = "arm64"
			}
			platform := "linux-" + a
			checksum = m.Platforms[platform].Checksum
			location = base + "/" + platform + "/claude"
		case "codex":
			triple := "x86_64-unknown-linux-musl"
			if o.Arch == "arm64" {
				triple = "aarch64-unknown-linux-musl"
			}
			// GitHub's release API exposes the uploader's SHA256 digest per asset.
			b, err := get(ctx, "https://api.github.com/repos/openai/codex/releases/tags/rust-v"+ver, 8<<20, p, "release metadata")
			if err != nil {
				return e, err
			}
			var m struct {
				Assets []struct {
					Name, Digest string
					URL          string `json:"browser_download_url"`
				} `json:"assets"`
			}
			if err = json.Unmarshal(b, &m); err != nil {
				return e, err
			}

			// Full packages preserve companion executables and resources; older
			// releases published only a single-binary archive.
			for _, wanted := range []string{"codex-package-" + triple + ".tar.gz", "codex-" + triple + ".tar.gz"} {
				for _, a := range m.Assets {
					if a.Name == wanted {
						location = a.URL
						checksum = strings.TrimPrefix(a.Digest, "sha256:")
						break
					}
				}
				if location != "" {
					break
				}
			}

		case "agy":
			a := "x64"
			if o.Arch == "arm64" {
				a = "arm64"
			}
			// GitHub's release API exposes the uploader's SHA256 digest per asset.
			// Use the glibc build (not _musl) for the Debian trixie image.
			b, err := get(ctx, "https://api.github.com/repos/google-antigravity/antigravity-cli/releases/tags/"+ver, 8<<20, p, "release metadata")
			if err != nil {
				return e, err
			}
			var m struct {
				Assets []struct {
					Name, Digest string
					URL          string `json:"browser_download_url"`
				} `json:"assets"`
			}
			if err = json.Unmarshal(b, &m); err != nil {
				return e, err
			}
			wanted := "agy_cli_linux_" + a + ".tar.gz"
			for _, asset := range m.Assets {
				if asset.Name == wanted {
					location = asset.URL
					checksum = strings.TrimPrefix(asset.Digest, "sha256:")
					break
				}
			}

		case "grok":
			a := "x64"
			if o.Arch == "arm64" {
				a = "arm64"
			}
			pkg := "@xai-official/grok-linux-" + a
			// Only the explicit mirror; host npm configuration is not consulted.
			registry := o.Mirrors["npm"]
			if registry == "" {
				registry = "https://registry.npmjs.org"
			}
			b, err := get(ctx, strings.TrimRight(registry, "/")+"/"+url.PathEscape(pkg)+"/"+ver, 4<<20, p, "package metadata")
			if err != nil {
				return e, err
			}
			var m struct {
				Dist struct{ Tarball, Integrity string } `json:"dist"`
			}
			if err = json.Unmarshal(b, &m); err != nil {
				return e, err
			}
			location = m.Dist.Tarball
			integrity = m.Dist.Integrity
		default:
			return e, fmt.Errorf("no download channel for %s", name)
		}
	}
	if location == "" {
		return e, fmt.Errorf("official %s artifact not found", name)
	}
	if checksum == "" && integrity == "" {
		return e, errors.New("official tool artifact has no integrity checksum")
	}
	b, err := get(ctx, mirror(location, "github", o), 768<<20, p, "Linux "+o.Arch+" artifact")
	if err != nil {
		return e, err
	}
	if checksum != "" {
		expected, err := hex.DecodeString(checksum)
		sum := sha256.Sum256(b)
		if err != nil || len(expected) != 32 || !equal(expected, sum[:]) {
			return e, errors.New("tool SHA256 mismatch")
		}
	}
	if integrity != "" {
		if !verifyIntegrity(b, integrity) {
			return e, errors.New("npm tool integrity mismatch")
		}
	}
	if name == "claude" {
		err = writeFileSync(filepath.Join(tmp, name), b, 0755)
	} else {
		err = unpack(b, tmp)
	}
	if err != nil {
		return e, err
	}
	// Normalize official archive roots without depending on a top-level name.
	if name == "grok" {
		if err = decodeGrok(tmp); err != nil {
			return e, err
		}
	}
	if name == "agy" {
		exes["agy"] = "antigravity"
	}
	if name == "uv" {
		exes["uvx"] = "uvx"
	}
	r, err := os.OpenRoot(tmp)
	if err != nil {
		return e, err
	}
	defer r.Close()
	for command, binName := range exes {
		p, err := findExecutable(tmp, binName)
		if err != nil {
			return e, err
		}
		rel, _ := filepath.Rel(tmp, p)
		exes[command] = filepath.ToSlash(rel)
		// findExecutable only returns regular files; os.Root keeps the
		// mode change inside the staging tree regardless.
		if err = r.Chmod(rel, 0o755); err != nil {
			return e, err
		}
		if err = CheckELF(p, o.Arch); err != nil {
			return e, err
		}
	}
	e = Entry{Source: Source{Name: name, Version: ver, Identity: identity, Root: metadataURL(location), Executables: exes}, Directory: dir, Method: "download"}
	if err = publish(paths.ToolsDir(), tmp, &e); err != nil {
		return e, err
	}
	p.printf("downloaded %s (%s in %s); checksum verified and published", p.label(), size(int64(len(b))), time.Since(started).Round(time.Second))
	return e, nil
}

// decodeGrok expands the npm package's Brotli-compressed binary in pure Go.
func decodeGrok(tmp string) error {
	src := filepath.Join(tmp, "package", "bin", "grok.br")
	fi, err := os.Lstat(src)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if !fi.Mode().IsRegular() {
		return errors.New("official grok artifact is not a regular file")
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(filepath.Join(tmp, "grok"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o755)
	if err != nil {
		return err
	}
	n, err := io.Copy(out, io.LimitReader(brotli.NewReader(in), 2<<30+1))
	if err == nil && n > 2<<30 {
		err = errors.New("decoded grok artifact exceeds size limit")
	}
	if err == nil {
		err = out.Sync()
	}
	if err = errors.Join(err, out.Close()); err != nil {
		return fmt.Errorf("decode official grok Brotli artifact: %w", err)
	}
	return nil
}

func metadataURL(location string) string {
	u, e := url.Parse(location)
	if e != nil {
		return "download"
	}
	u.User = nil
	u.RawQuery = ""
	u.Fragment = ""
	return u.String()
}
func equal(a, b []byte) bool {
	if len(a) != len(b) {
		return false
	}
	var d byte
	for i := range a {
		d |= a[i] ^ b[i]
	}
	return d == 0
}
func verifyIntegrity(data []byte, integrity string) bool {
	for _, field := range strings.Fields(integrity) {
		alg, v, ok := strings.Cut(field, "-")
		if !ok {
			continue
		}
		want, err := base64.StdEncoding.DecodeString(v)
		if err != nil {
			continue
		}
		switch alg {
		case "sha512":
			sum := sha512.Sum512(data)
			if equal(want, sum[:]) {
				return true
			}
		case "sha256":
			sum := sha256.Sum256(data)
			if equal(want, sum[:]) {
				return true
			}
		}
	}
	return false
}
func unpack(data []byte, dst string) error {
	gz, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return err
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	root, err := os.OpenRoot(dst)
	if err != nil {
		return err
	}
	defer root.Close()
	var total int64
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		name := path.Clean(h.Name)
		if name == "." {
			continue
		}
		if path.IsAbs(name) || name == ".." || strings.HasPrefix(name, "../") {
			return errors.New("unsafe tool archive path")
		}
		target := filepath.FromSlash(name)
		// A lexical check is not enough once a symlink exists: p -> . makes
		// p/p/../.. escape. Entries may never be created below a symlink.
		if err = noSymlinkParent(root, name); err != nil {
			return err
		}
		total += h.Size
		if total > 2<<30 {
			return errors.New("tool archive exceeds size limit")
		}
		switch h.Typeflag {
		case tar.TypeDir:
			err = root.MkdirAll(target, 0755)
		case tar.TypeReg, tar.TypeRegA:
			if err = root.MkdirAll(filepath.Dir(target), 0755); err == nil {
				var f *os.File
				f, err = root.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY, os.FileMode(h.Mode)&0777)
				if err == nil {
					_, err = io.Copy(f, tr)
					if err == nil {
						err = f.Sync()
					}
					err = errors.Join(err, f.Close())
				}
			}
		case tar.TypeSymlink, tar.TypeLink:
			link := path.Clean(h.Linkname)
			unsafe := path.IsAbs(link) || link == ".." || strings.HasPrefix(link, "../") || strings.Contains(h.Linkname, "\\")
			if h.Typeflag == tar.TypeSymlink {
				unsafe = !safeSymlinkTarget(name, h.Linkname)
			}
			if unsafe {
				return errors.New("unsafe tool archive link")
			}
			if err = root.MkdirAll(filepath.Dir(target), 0o755); err == nil {
				if h.Typeflag == tar.TypeSymlink {
					err = root.Symlink(h.Linkname, target)
				} else {
					// Link does not follow a final symlink, so a hardlink to an
					// in-tree symlink would copy its target into a new directory.
					var fi os.FileInfo
					if fi, err = root.Lstat(filepath.FromSlash(link)); err == nil && !fi.Mode().IsRegular() {
						return errors.New("tool archive hardlink to a non-regular file")
					}
					if err == nil {
						err = root.Link(filepath.FromSlash(link), target)
					}
				}
			}
		default:
			return errors.New("tool archive contains unsupported special files")
		}
		if err != nil {
			return err
		}
	}
}

// noSymlinkParent rejects an archive entry whose parent path already contains
// a symlink, so later entries and host-side operations stay in real directories.
func noSymlinkParent(root *os.Root, name string) error {
	parts := strings.Split(name, "/")
	for i := 1; i < len(parts); i++ {
		fi, err := root.Lstat(filepath.FromSlash(strings.Join(parts[:i], "/")))
		if os.IsNotExist(err) {
			return nil
		}
		if err != nil {
			return err
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			return errors.New("tool archive entry traverses a symlink")
		}
	}
	return nil
}

// safeSymlinkTarget accepts relative targets whose ".." components all lead
// and do not climb above the archive root. Because no entry lives below a
// symlink, each link's real parent matches its lexical parent.
func safeSymlinkTarget(name, link string) bool {
	if link == "" || path.IsAbs(link) || strings.Contains(link, "\\") {
		return false
	}
	up, leading := 0, true
	for _, part := range strings.Split(link, "/") {
		switch {
		case part == "..":
			if !leading {
				return false
			}
			up++
		case part == "" || part == ".":
		default:
			leading = false
		}
	}
	depth := strings.Count(name, "/")
	return up <= depth
}

func findExecutable(root, name string) (string, error) {
	var found string
	err := filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.Type().IsRegular() && d.Name() == name {
			if found != "" {
				return fmt.Errorf("multiple %s binaries in archive", name)
			}
			found = p
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	if found == "" {
		return "", fmt.Errorf("%s not found in official archive", name)
	}
	return found, nil
}
