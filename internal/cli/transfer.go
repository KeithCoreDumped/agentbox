package cli

import (
	"archive/tar"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/KeithCoreDumped/agentbox/internal/atomicfile"
	"github.com/KeithCoreDumped/agentbox/internal/config"
	"github.com/KeithCoreDumped/agentbox/internal/container"
	"github.com/KeithCoreDumped/agentbox/internal/grants"
	"github.com/KeithCoreDumped/agentbox/internal/homes"
	"github.com/KeithCoreDumped/agentbox/internal/paths"
	"github.com/KeithCoreDumped/agentbox/internal/prompt"
	"github.com/KeithCoreDumped/agentbox/internal/workspace"
	"golang.org/x/term"
)

// Archive layout written by `agentbox export` (plan
// 261102-cli-workspace-unit §3.6). The manifest is always the first
// entry so import can validate the target before reading any data.
//
//	agentbox-export.json
//	grant.toml                 single workspace, when it has a grant
//	home/<id>/...              single workspace: identity.json + home/
//	grants/<file>.toml         --all: every grant file
//	volume/...                 --all: the whole HOME volume
const (
	exportFormat   = "agentbox-export"
	exportVersion  = 1
	manifestName   = "agentbox-export.json"
	grantEntry     = "grant.toml"
	homePrefix     = "home/"
	grantsPrefix   = "grants/"
	volumePrefix   = "volume/"
	kindWorkspace  = "workspace"
	kindAll        = "all"
	maxGrantBytes  = 1 << 20
	maxManifestLen = 16 << 20
)

type exportManifest struct {
	Format     string           `json:"format"`
	Version    int              `json:"version"`
	Kind       string           `json:"kind"`
	Created    string           `json:"created"`
	Workspaces []exportIdentity `json:"workspaces"`
}

type exportIdentity struct {
	Workspace string `json:"workspace"`
	ID        string `json:"id"`
	Grant     string `json:"grant,omitempty"`
}

// Test hooks for the HOME helpers that run containers.
var (
	exportHome    = container.ExportHome
	importHome    = container.ImportHome
	backupVolume  = container.BackupVolume
	restoreVolume = container.RestoreVolume
)

// isTerminal reports whether a tar stream would go to or come from an
// interactive terminal instead of a file or pipe.
var isTerminal = func(v any) bool {
	f, ok := v.(*os.File)
	return ok && term.IsTerminal(int(f.Fd()))
}

// stdin is the archive source for import; tests replace it.
var stdin io.Reader = os.Stdin

func refuseTerminalOut(stdout, stderr io.Writer, example string) bool {
	if !isTerminal(stdout) {
		return false
	}
	fmt.Fprintf(stderr, "Agentbox: refusing to write a tar to the terminal; redirect stdout, e.g. `%s`\n", example)
	return true
}

func refuseTerminalIn(stderr io.Writer, example string) bool {
	if !isTerminal(stdin) {
		return false
	}
	fmt.Fprintf(stderr, "Agentbox: refusing to read a tar from the terminal; redirect stdin, e.g. `%s`\n", example)
	return true
}

// cmdExport implements `agentbox export [PATH|--id ID|--all]`.
func cmdExport(args []string, stdout, stderr io.Writer) int {
	var all bool
	path, idArg, err := parseTargetArgs(args, map[string]*bool{"--all": &all})
	if err == nil && all && (idArg != "" || (path != "" && path != ".") || len(args) > 1) {
		err = errors.New("--all cannot be combined with PATH or --id")
	}
	if err != nil {
		fmt.Fprintf(stderr, "Agentbox: export: %v\n", err)
		return 2
	}
	example := "agentbox export > workspace.tar"
	if all {
		example = "agentbox export --all > agentbox-all.tar"
	}
	if refuseTerminalOut(stdout, stderr, example) {
		return 2
	}
	cfg, err := config.Load()
	if err != nil {
		return configFailure(err, "", stderr)
	}
	src := loadSources(cfg.Image.Ref(), true)
	if src.dockerErr != nil {
		fmt.Fprintf(stderr, "Agentbox: %v\n", src.dockerErr)
		return 1
	}
	if src.homesErr != nil {
		fmt.Fprintf(stderr, "Agentbox: cannot read HOME volume: %v\n", src.homesErr)
		return 1
	}
	if all {
		return exportAll(src, cfg.Image.Ref(), stdout, stderr)
	}
	var t wsTarget
	if idArg != "" {
		t, err = src.resolveID(idArg)
	} else {
		t, err = src.resolvePath(path)
		if err == nil && !t.Managed {
			// A subdirectory names its workspace, as for status.
			if root, _, entry, merr := resolveManaged([]string{path}); merr == nil {
				t = wsTarget{ID: workspace.ID(root, entry.Profile), Root: root, Profile: entry.Profile, Managed: true}
			}
		}
	}
	if err != nil {
		fmt.Fprintf(stderr, "Agentbox: %v\n", err)
		return 1
	}
	h := src.home(t.ID)
	if h == nil || h.Error != "" || !h.Home {
		fmt.Fprintf(stderr, "Agentbox: %s has no HOME to export yet; it is created with the container\n", t.Root)
		return 1
	}
	root := t.Root
	if !t.Managed && h.Identity.Workspace != "" {
		root = h.Identity.Workspace
	}
	if err := requireStoppedHomes(t.ID, "export"); err != nil {
		fmt.Fprintf(stderr, "Agentbox: %v\n", err)
		return 1
	}
	ident := exportIdentity{Workspace: root, ID: t.ID}
	var grant []byte
	if root != "" {
		if b, err := os.ReadFile(grants.FilePath(root, t.Profile)); err == nil {
			grant, ident.Grant = b, grantEntry
		} else if !errors.Is(err, os.ErrNotExist) {
			fmt.Fprintf(stderr, "Agentbox: reading grant: %v\n", err)
			return 1
		}
	}
	tw := tar.NewWriter(stdout)
	if err := writeManifest(tw, exportManifest{Kind: kindWorkspace, Workspaces: []exportIdentity{ident}}); err != nil {
		fmt.Fprintf(stderr, "Agentbox: %v\n", err)
		return 1
	}
	if grant != nil {
		if err := writeFile(tw, grantEntry, grant); err != nil {
			fmt.Fprintf(stderr, "Agentbox: %v\n", err)
			return 1
		}
	}
	err = copyPrefixed(tw, homePrefix, func(w io.Writer) error { return exportHome(cfg.Image.Ref(), t.ID, w) })
	if err == nil {
		err = tw.Close()
	}
	if err != nil {
		// No end-of-archive marker is written, so the partial output
		// is rejected by import.
		fmt.Fprintf(stderr, "Agentbox: export failed: %v\n", err)
		return 1
	}
	fmt.Fprintf(stderr, "agentbox: exported %s (id %s)\n", root, shortID(t.ID))
	return 0
}

func exportAll(src wsSources, image string, stdout, stderr io.Writer) int {
	if err := requireStoppedHomes("", "export --all"); err != nil {
		fmt.Fprintf(stderr, "Agentbox: %v\n", err)
		return 1
	}
	files, _ := filepath.Glob(filepath.Join(paths.WorkspacesConfigDir(), "*.toml"))
	sort.Strings(files)
	byFile := map[string]exportIdentity{}
	for root, e := range src.registry {
		gp := grants.FilePath(root, e.Profile)
		byFile[gp] = exportIdentity{Workspace: root, ID: workspace.ID(root, e.Profile)}
	}
	var idents []exportIdentity
	seen := map[string]bool{}
	for _, f := range files {
		ident := byFile[f]
		ident.Grant = grantsPrefix + filepath.Base(f)
		idents = append(idents, ident)
		if ident.ID != "" {
			seen[ident.ID] = true
		}
	}
	for _, h := range src.homes {
		if seen[h.ID] || h.Error != "" {
			continue
		}
		seen[h.ID] = true
		idents = append(idents, exportIdentity{Workspace: h.Identity.Workspace, ID: h.ID})
	}
	tw := tar.NewWriter(stdout)
	if err := writeManifest(tw, exportManifest{Kind: kindAll, Workspaces: idents}); err != nil {
		fmt.Fprintf(stderr, "Agentbox: %v\n", err)
		return 1
	}
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err == nil {
			err = writeFile(tw, grantsPrefix+filepath.Base(f), b)
		}
		if err != nil {
			fmt.Fprintf(stderr, "Agentbox: %v\n", err)
			return 1
		}
	}
	volumeAbsent := false
	if _, err := container.HomeVolumeInfo(); container.IsHomeVolumeAbsent(err) {
		volumeAbsent = true
	}
	var err error
	if !volumeAbsent {
		err = copyPrefixed(tw, volumePrefix, func(w io.Writer) error { return backupVolume(image, w) })
	}
	if err == nil {
		err = tw.Close()
	}
	if err != nil {
		fmt.Fprintf(stderr, "Agentbox: export failed: %v\n", err)
		return 1
	}
	fmt.Fprintf(stderr, "agentbox: exported %d grants and %d HOME directories\n", len(files), len(src.homes))
	return 0
}

func writeManifest(tw *tar.Writer, m exportManifest) error {
	m.Format, m.Version = exportFormat, exportVersion
	m.Created = time.Now().UTC().Format(time.RFC3339)
	b, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	return writeFile(tw, manifestName, append(b, '\n'))
}

func writeFile(tw *tar.Writer, name string, data []byte) error {
	hdr := &tar.Header{Name: name, Mode: 0o600, Size: int64(len(data)), ModTime: time.Now(), Typeflag: tar.TypeReg}
	if err := tw.WriteHeader(hdr); err != nil {
		return err
	}
	_, err := tw.Write(data)
	return err
}

var errGeneratorAborted = errors.New("archive generator exited without finishing")

// copyPrefixed streams the tar produced by gen into tw under prefix.
func copyPrefixed(tw *tar.Writer, prefix string, gen func(io.Writer) error) error {
	pr, pw := io.Pipe()
	done := make(chan error, 1)
	go func() {
		// Deferred so a generator that never returns normally (a panic or
		// runtime.Goexit) still closes the pipe instead of blocking the reader.
		err := errGeneratorAborted
		defer func() {
			pw.CloseWithError(err)
			done <- err
		}()
		err = gen(pw)
	}()
	tr := tar.NewReader(pr)
	var copyErr error
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			copyErr = err
			break
		}
		name := strings.TrimPrefix(hdr.Name, "./")
		if name == "" || name == "." || name == "./" {
			continue
		}
		hdr.Name = prefix + name
		if hdr.Typeflag == tar.TypeLink {
			hdr.Linkname = prefix + strings.TrimPrefix(hdr.Linkname, "./")
		}
		if err := tw.WriteHeader(hdr); err != nil {
			copyErr = err
			break
		}
		if _, err := io.Copy(tw, tr); err != nil {
			copyErr = err
			break
		}
	}
	if copyErr != nil {
		pr.CloseWithError(copyErr)
	} else {
		// Drain so the generator sees a clean close.
		_, _ = io.Copy(io.Discard, pr)
	}
	genErr := <-done
	if genErr != nil {
		return genErr
	}
	return copyErr
}

// cmdImport implements `agentbox import [--replace] [--yes]`.
func cmdImport(args []string, stdout, stderr io.Writer) int {
	var replace, yes bool
	for _, a := range args {
		switch a {
		case "--replace":
			replace = true
		case "--yes", "-y":
			yes = true
		default:
			fmt.Fprintf(stderr, "Agentbox: usage: agentbox import [--replace] [--yes] < archive.tar\n")
			return 2
		}
	}
	if refuseTerminalIn(stderr, "agentbox import < workspace.tar") {
		return 2
	}
	cfg, err := config.Load()
	if err != nil {
		return configFailure(err, "", stderr)
	}
	tr := tar.NewReader(stdin)
	m, err := readManifest(tr)
	if err != nil {
		fmt.Fprintf(stderr, "Agentbox: %v\n", err)
		return 1
	}
	switch m.Kind {
	case kindWorkspace:
		return importWorkspace(tr, m, cfg.Image.Ref(), replace, yes, stdout, stderr)
	case kindAll:
		if replace {
			fmt.Fprintln(stderr, "Agentbox: --replace applies to single-workspace archives; an `export --all` archive never replaces existing HOMEs")
			return 2
		}
		return importAll(tr, m, cfg.Image.Ref(), stdout, stderr)
	}
	fmt.Fprintf(stderr, "Agentbox: unsupported archive kind %q\n", m.Kind)
	return 1
}

func readManifest(tr *tar.Reader) (exportManifest, error) {
	var m exportManifest
	hdr, err := tr.Next()
	if err != nil || hdr.Name != manifestName {
		return m, errors.New("not an `agentbox export` archive (no " + manifestName + " first)")
	}
	b, err := io.ReadAll(io.LimitReader(tr, maxManifestLen))
	if err != nil {
		return m, err
	}
	if err := json.Unmarshal(b, &m); err != nil {
		return m, fmt.Errorf("%s: %w", manifestName, err)
	}
	if m.Format != exportFormat || m.Version != exportVersion {
		return m, fmt.Errorf("archive format %s v%d is not supported by this CLI", m.Format, m.Version)
	}
	for _, w := range m.Workspaces {
		if w.ID != "" && !homes.ValidID(w.ID) {
			return m, fmt.Errorf("archive has an invalid workspace id")
		}
		if w.Grant != "" && w.Grant != grantEntry && (!strings.HasPrefix(w.Grant, grantsPrefix) || strings.Contains(strings.TrimPrefix(w.Grant, grantsPrefix), "/") || !strings.HasSuffix(w.Grant, ".toml")) {
			return m, fmt.Errorf("archive has an invalid grant name %q", w.Grant)
		}
	}
	return m, nil
}

// originalPath checks that an archived workspace can be restored here:
// the recorded path must be this machine's canonical spelling and give
// the recorded ID.
func originalPath(w exportIdentity) error {
	if w.Workspace == "" {
		return fmt.Errorf("archive entry %s has no workspace path", shortID(w.ID))
	}
	canonical, err := workspace.Canonicalize(w.Workspace)
	if err != nil {
		return fmt.Errorf("%s does not exist here; import only restores to the original path (create the directory first)", w.Workspace)
	}
	if canonical != w.Workspace || workspace.ID(canonical, workspace.DefaultProfile) != w.ID {
		return fmt.Errorf("archive is for %s, which is %s on this machine; import only restores to the original path", w.Workspace, canonical)
	}
	return nil
}

func importWorkspace(tr *tar.Reader, m exportManifest, image string, replace, yes bool, stdout, stderr io.Writer) int {
	if len(m.Workspaces) != 1 {
		fmt.Fprintln(stderr, "Agentbox: single-workspace archive must name exactly one workspace")
		return 1
	}
	w := m.Workspaces[0]
	if err := originalPath(w); err != nil {
		fmt.Fprintf(stderr, "Agentbox: %v\n", err)
		return 1
	}
	src := loadSources(image, true)
	if src.dockerErr != nil {
		fmt.Fprintf(stderr, "Agentbox: %v\n", src.dockerErr)
		return 1
	}
	if src.homesErr != nil {
		fmt.Fprintf(stderr, "Agentbox: cannot read HOME volume: %v\n", src.homesErr)
		return 1
	}
	_, managed := src.registry[w.Workspace]
	existing := src.home(w.ID)
	grantPath := grants.FilePath(w.Workspace, workspace.DefaultProfile)
	replaceID := ""
	if existing != nil {
		if !replace {
			fmt.Fprintf(stderr, "Agentbox: %s already has a HOME (%s); pass --replace to replace it entirely\n", w.Workspace, humanBytes(existing.Bytes))
			return 1
		}
		unlock, err := container.LockExclusive(w.ID)
		if err != nil {
			fmt.Fprintf(stderr, "Agentbox: %s has an active session; stop it before replacing HOME\n", w.Workspace)
			if res, ierr := container.InspectWorkspace(w.ID); ierr == nil {
				if s := container.ActiveSessions(res); len(s) > 0 {
					printSessions(stderr, s)
				}
			}
			return 1
		}
		defer unlock()
		if err := requireStoppedHomes(w.ID, "import --replace"); err != nil {
			fmt.Fprintf(stderr, "Agentbox: %v\n", err)
			return 1
		}
		actions := []string{"replace the entire HOME of " + w.Workspace + " (" + humanBytes(existing.Bytes) + "); files absent from the archive are removed"}
		if w.Grant != "" {
			actions = append(actions, "replace grant "+tildePath(grantPath))
		}
		fmt.Fprintf(stderr, "agentbox: %s\n", actions[0])
		switch prompt.Confirm(stderr, yes, "import --replace", "Replace HOME?", actions) {
		case prompt.NoTTY:
			return prompt.ExitNoTTY
		case prompt.No:
			fmt.Fprintln(stderr, "Agentbox: nothing imported")
			return 1
		}
		replaceID = w.ID
	}

	var grant []byte
	pr, pw := io.Pipe()
	result := make(chan error, 1)
	started := false
	start := func() {
		started = true
		go func() {
			id, err := importHome(image, pr, replaceID)
			if err == nil && id != w.ID {
				err = fmt.Errorf("archive HOME is for id %s, manifest says %s", shortID(id), shortID(w.ID))
			}
			pr.CloseWithError(err)
			result <- err
		}()
	}
	tw := tar.NewWriter(pw)
	streamErr := func() error {
		for {
			hdr, err := tr.Next()
			if err == io.EOF {
				return nil
			}
			if err != nil {
				return err
			}
			switch {
			case hdr.Name == grantEntry && w.Grant == grantEntry && !started:
				b, err := io.ReadAll(io.LimitReader(tr, maxGrantBytes+1))
				if err != nil {
					return err
				}
				if len(b) > maxGrantBytes {
					return errors.New("grant in archive is too large")
				}
				grant = b
			case strings.HasPrefix(hdr.Name, homePrefix):
				name := strings.TrimPrefix(hdr.Name, homePrefix)
				if first, _, _ := strings.Cut(name, "/"); first != w.ID {
					return fmt.Errorf("archive HOME entry %q does not belong to %s", hdr.Name, shortID(w.ID))
				}
				if !started {
					start()
				}
				hdr.Name = name
				if hdr.Typeflag == tar.TypeLink {
					hdr.Linkname = strings.TrimPrefix(hdr.Linkname, homePrefix)
				}
				if err := tw.WriteHeader(hdr); err != nil {
					return err
				}
				if _, err := io.Copy(tw, tr); err != nil {
					return err
				}
			default:
				return fmt.Errorf("unexpected archive entry %q", hdr.Name)
			}
		}
	}()
	if streamErr == nil && !started {
		streamErr = errors.New("archive contains no HOME")
	}
	if streamErr == nil {
		streamErr = tw.Close()
	}
	pw.CloseWithError(streamErr)
	var importErr error
	if started {
		importErr = <-result
	}
	if streamErr != nil || importErr != nil {
		err := importErr
		if err == nil {
			err = streamErr
		}
		fmt.Fprintf(stderr, "Agentbox: import failed: %v\n", err)
		return 1
	}
	if w.Grant == grantEntry && grant == nil {
		fmt.Fprintln(stderr, "agentbox: warning: the archive lists a grant but does not contain it")
	}
	if grant != nil {
		if err := writeGrant(grantPath, grant, replace, stderr); err != nil {
			fmt.Fprintf(stderr, "Agentbox: HOME imported, but writing the grant failed: %v\n", err)
			return 1
		}
	}
	if !managed {
		if _, err := workspace.Manage(w.Workspace, workspace.DefaultProfile); err != nil {
			fmt.Fprintf(stderr, "Agentbox: HOME imported, but registering the workspace failed: %v\n", err)
			return 1
		}
	}
	if replaceID != "" {
		fmt.Fprintf(stdout, "Replaced HOME of %s (id %s)\n", w.Workspace, shortID(w.ID))
	} else {
		fmt.Fprintf(stdout, "Imported %s (id %s)\n", w.Workspace, shortID(w.ID))
	}
	if !managed {
		fmt.Fprintln(stdout, "The workspace is managed again; the container is created on first use.")
	} else if c, err := container.Find(w.ID); err == nil && c != nil && grant != nil {
		if g, err := grants.Load(w.Workspace, workspace.DefaultProfile); err == nil && grants.Digest(g) != c.GrantsDigest() {
			fmt.Fprintln(stdout, "The imported grant differs from the container; run `agentbox grant apply` to apply it.")
		}
	}
	return 0
}

// writeGrant installs an archived grant. An existing different grant is
// only replaced with --replace; otherwise it is kept and reported.
func writeGrant(path string, data []byte, replace bool, stderr io.Writer) error {
	if cur, err := os.ReadFile(path); err == nil {
		if bytes.Equal(cur, data) {
			return nil
		}
		if !replace {
			fmt.Fprintf(stderr, "agentbox: kept the existing grant %s; the archive's grant differs (use --replace to take it)\n", tildePath(path))
			return nil
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return atomicfile.Write(path, data, 0o600)
}

func importAll(tr *tar.Reader, m exportManifest, image string, stdout, stderr io.Writer) int {
	if err := requireStoppedHomes("", "import"); err != nil {
		fmt.Fprintf(stderr, "Agentbox: %v\n", err)
		return 1
	}
	grantFor := map[string]exportIdentity{}
	for _, w := range m.Workspaces {
		if w.Grant != "" {
			grantFor[w.Grant] = w
		}
	}
	grantData := map[string][]byte{}
	pr, pw := io.Pipe()
	result := make(chan error, 1)
	started := false
	tw := tar.NewWriter(pw)
	streamErr := func() error {
		for {
			hdr, err := tr.Next()
			if err == io.EOF {
				return nil
			}
			if err != nil {
				return err
			}
			switch {
			case strings.HasPrefix(hdr.Name, grantsPrefix) && !started:
				if _, ok := grantFor[hdr.Name]; !ok {
					return fmt.Errorf("archive grant %q is not in the manifest", hdr.Name)
				}
				b, err := io.ReadAll(io.LimitReader(tr, maxGrantBytes+1))
				if err != nil {
					return err
				}
				if len(b) > maxGrantBytes {
					return errors.New("grant in archive is too large")
				}
				grantData[hdr.Name] = b
			case strings.HasPrefix(hdr.Name, volumePrefix):
				if !started {
					started = true
					go func() {
						err := restoreVolume(image, pr)
						pr.CloseWithError(err)
						result <- err
					}()
				}
				hdr.Name = "./" + strings.TrimPrefix(hdr.Name, volumePrefix)
				if hdr.Typeflag == tar.TypeLink {
					hdr.Linkname = "./" + strings.TrimPrefix(hdr.Linkname, volumePrefix)
				}
				if err := tw.WriteHeader(hdr); err != nil {
					return err
				}
				if _, err := io.Copy(tw, tr); err != nil {
					return err
				}
			default:
				return fmt.Errorf("unexpected archive entry %q", hdr.Name)
			}
		}
	}()
	if streamErr == nil {
		streamErr = tw.Close()
	}
	pw.CloseWithError(streamErr)
	var restoreErr error
	if started {
		restoreErr = <-result
	}
	if streamErr != nil || restoreErr != nil {
		err := restoreErr
		if err == nil {
			err = streamErr
		}
		fmt.Fprintf(stderr, "Agentbox: import failed: %v\n", err)
		return 1
	}
	registry, _ := workspace.Entries()
	restored, skipped := 0, 0
	for _, w := range m.Workspaces {
		if w.ID == "" || w.Workspace == "" {
			// A grant file without a registered workspace is restored as is.
			if data, ok := grantData[w.Grant]; ok {
				_ = writeGrant(filepath.Join(paths.WorkspacesConfigDir(), strings.TrimPrefix(w.Grant, grantsPrefix)), data, false, stderr)
			}
			continue
		}
		if err := originalPath(w); err != nil {
			fmt.Fprintf(stderr, "agentbox: %s (id %s) not registered: %v; its HOME shows as `home only`\n", w.Workspace, shortID(w.ID), err)
			skipped++
			continue
		}
		if data, ok := grantData[w.Grant]; ok {
			if err := writeGrant(grants.FilePath(w.Workspace, workspace.DefaultProfile), data, false, stderr); err != nil {
				fmt.Fprintf(stderr, "Agentbox: writing grant for %s: %v\n", w.Workspace, err)
				return 1
			}
		}
		if _, ok := registry[w.Workspace]; !ok {
			if _, err := workspace.Manage(w.Workspace, workspace.DefaultProfile); err != nil {
				fmt.Fprintf(stderr, "Agentbox: registering %s: %v\n", w.Workspace, err)
				return 1
			}
		}
		restored++
	}
	fmt.Fprintf(stdout, "Imported %d workspaces", restored)
	if skipped > 0 {
		fmt.Fprintf(stdout, " (%d not at their original path)", skipped)
	}
	fmt.Fprintln(stdout)
	return 0
}

// errHomeInUse refuses export or import while a container that mounts
// the HOME runs: export copies HOME only from a stopped container so the
// archive is a consistent snapshot, and import must not write under a
// running session (plan 261102-cli-workspace-unit §3.6).
type errHomeInUse struct {
	op        string
	container string
	root      string
}

func (e errHomeInUse) Error() string {
	stop := "agentbox stop"
	if e.root != "" {
		stop += " " + shellPath(e.root)
	}
	why := e.op + " writes HOME only while its container is stopped"
	if strings.HasPrefix(e.op, "export") {
		why = e.op + " reads HOME only from a stopped container so the archive is consistent"
	}
	return fmt.Sprintf("container %s is running; %s\nhint: run `%s`, then retry", e.container, why, stop)
}

// shellPath renders a path for a copyable command: ~-abbreviated when
// that needs no quoting, otherwise single-quoted.
func shellPath(p string) string {
	safe := func(s string) bool {
		for _, r := range s {
			if !(r == '/' || r == '.' || r == '_' || r == '-' || r == '+' || r == '@' || r == ':' || r == ',' || r == '=' ||
				(r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9')) {
				return false
			}
		}
		return true
	}
	if t := tildePath(p); strings.HasPrefix(t, "~") && safe(t[1:]) {
		return t
	}
	if safe(p) {
		return p
	}
	return "'" + strings.ReplaceAll(p, "'", `'\''`) + "'"
}

func requireStoppedHomes(id, op string) error {
	if id != "" {
		running, err := container.RunningHomeReferrers(id)
		if err != nil {
			return err
		}
		if len(running) > 0 {
			return errHomeInUse{op: op, container: running[0].Name, root: running[0].Workspace()}
		}
	}
	infos, err := container.List()
	if err != nil {
		return err
	}
	for _, c := range infos {
		if !c.Running() {
			continue
		}
		if (id == "" && c.HomeLayout() == homes.LayoutVersion) || (id != "" && (c.HomeID() == id || containerMountsHomeID(c, id))) {
			return errHomeInUse{op: op, container: c.Name, root: c.Workspace()}
		}
	}
	return nil
}

func containerMountsHomeID(c container.Info, id string) bool {
	for _, m := range c.HostMounts {
		if m.Type == "volume" && m.Source == homes.VolumeName && m.Subpath == homes.HomeRel(id) {
			return true
		}
	}
	return false
}
