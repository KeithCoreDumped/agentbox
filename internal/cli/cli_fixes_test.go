package cli

import (
	"archive/tar"
	"bytes"
	"errors"
	"fmt"
	"io"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/KeithCoreDumped/agentbox/internal/container"
	"github.com/KeithCoreDumped/agentbox/internal/envstate"
	"github.com/KeithCoreDumped/agentbox/internal/workspace"
)

// Plan 261102-cli-workspace-unit §5: a commit hash shows 12 characters;
// a describe-style CLI version is not a hash and stays whole.
func TestShortCommit(t *testing.T) {
	for in, want := range map[string]string{
		"aeb26c465956a34046517534c8e7fa81c5f0e2da": "aeb26c465956",
		"dev":                         "dev",
		"":                            "",
		"v2.5.0-alpha.1-3-gabc1234":   "v2.5.0-alpha.1-3-gabc1234",
		"e691968":                     "e691968",
		"e691968-dirty":               "e691968-dirty",
		"AEB26C465956A34046517534C8E": "AEB26C465956",
	} {
		if got := shortCommit(in); got != want {
			t.Errorf("shortCommit(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestContainerImageShowsSnapshotTag(t *testing.T) {
	id := strings.Repeat("01f2031bb292", 5) + "abcd"
	snap := "sha256:" + strings.Repeat("ab", 32)
	labels := map[string]string{container.LabelWorkspaceID: id, container.LabelSnapshot: snap}
	for _, tc := range []struct {
		c    container.Info
		want string
	}{
		{container.Info{Image: snap, Labels: labels}, "agentbox-snapshot:01f2031bb292"},
		{container.Info{Image: "sha256:" + strings.Repeat("cd", 32), Labels: labels}, "cdcdcdcdcdcd"},
		{container.Info{Image: "ghcr.io/keithcoredumped/agentbox-base:e2-r5"}, "ghcr.io/keithcoredumped/agentbox-base:e2-r5"},
	} {
		if got := containerImage(tc.c); got != tc.want {
			t.Errorf("containerImage(%q) = %q, want %q", tc.c.Image, got, tc.want)
		}
	}
}

func TestShellPath(t *testing.T) {
	t.Setenv("HOME", "/Users/me")
	for in, want := range map[string]string{
		"/Users/me/ws/proj":   "~/ws/proj",
		"/srv/ws":             "/srv/ws",
		"/Users/me/my proj":   "'/Users/me/my proj'",
		"/tmp/it's":           `'/tmp/it'\''s'`,
		"/Users/me/a$b/c":     "'/Users/me/a$b/c'",
		"/Users/me":           "~",
		"/Users/meet/ws/proj": "/Users/meet/ws/proj",
	} {
		if got := shellPath(in); got != want {
			t.Errorf("shellPath(%q) = %q, want %q", in, got, want)
		}
	}
}

// export refuses while the container runs (consistent HOME snapshot)
// and names the command that stops it.
func TestExportRefusesRunningContainerNamingStop(t *testing.T) {
	root, id := unitEnv(t)
	d := newUnitDocker(t)
	fakeHomes(t, homeEntry(root, id, 10))
	name := workspace.ContainerName(root, workspace.DefaultProfile)
	d.set(t, "ps", "cid1\n")
	d.set(t, "inspect", fmt.Sprintf(`[{"Id":"cid1","Name":"/%s","State":{"Status":"running"},"Config":{"Labels":{"agentbox.managed":"true","agentbox.schema":"2","agentbox.workspace-id":%q,"agentbox.workspace":%q,"agentbox.profile":"default","agentbox.home-layout":"shared-volume-subpath-v1","agentbox.home-id":%q}}}]`, name, id, root, id))
	oldE := exportHome
	t.Cleanup(func() { exportHome = oldE })
	exportHome = func(string, string, io.Writer) error {
		// Runs on copyPrefixed's generator goroutine, where t.Fatal is not allowed.
		t.Error("HOME exported from a running container")
		return errors.New("HOME exported from a running container")
	}
	var out, errb bytes.Buffer
	if code := Run([]string{"export", root}, &out, &errb); code != 1 {
		t.Fatalf("export exit %d: %s", code, errb.String())
	}
	want := fmt.Sprintf("Agentbox: container %s is running; export reads HOME only from a stopped container so the archive is consistent\nhint: run `agentbox stop %s`, then retry\n", name, shellPath(root))
	if errb.String() != want || out.Len() != 0 {
		t.Fatalf("stderr:\n%s\nwant:\n%s", errb.String(), want)
	}
}

// copyPrefixed returns, with an error, whether the archive generator
// fails early, exits its goroutine without returning, or the archive
// writer fails mid-stream; none of them may leave the reader blocked.
func TestCopyPrefixedNeverBlocksOnGenerator(t *testing.T) {
	entry := func(w io.Writer) error {
		tw := tar.NewWriter(w)
		if err := tw.WriteHeader(&tar.Header{Name: "./f", Mode: 0o600, Size: 4, Typeflag: tar.TypeReg}); err != nil {
			return err
		}
		_, err := tw.Write([]byte("data"))
		return err
	}
	for name, tc := range map[string]struct {
		gen func(io.Writer) error
		out io.Writer
	}{
		"fails after a partial entry": {func(w io.Writer) error {
			if err := entry(w); err != nil {
				return err
			}
			return errors.New("helper exited 1")
		}, io.Discard},
		"exits without returning": {func(w io.Writer) error {
			_ = entry(w)
			runtime.Goexit()
			return nil
		}, io.Discard},
		"archive writer fails": {func(w io.Writer) error {
			for {
				if err := entry(w); err != nil {
					return err
				}
			}
		}, failingWriter{}},
	} {
		t.Run(name, func(t *testing.T) {
			done := make(chan error, 1)
			go func() { done <- copyPrefixed(tar.NewWriter(tc.out), homePrefix, tc.gen) }()
			select {
			case err := <-done:
				if err == nil {
					t.Fatal("copyPrefixed succeeded")
				}
			case <-time.After(10 * time.Second):
				t.Fatal("copyPrefixed blocked on the generator")
			}
		})
	}
}

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, errors.New("stdout closed") }

// A versioned workspace whose configured image is unversioned and
// differs from the applied base shows `upgrade available` in list.
func TestListNotesUnversionedTargetChange(t *testing.T) {
	root, id := unitEnv(t)
	d := newUnitDocker(t)
	fakeHomes(t, homeEntry(root, id, 10))
	withContainer(t, d, root, id)
	st, err := envstate.Load(id)
	if err != nil || st == nil {
		t.Fatalf("state %v %v", st, err)
	}
	st.CompatEpoch, st.Revision, st.BaseImageDigest = 2, 5, "sha256:e2r5base"
	if err := envstate.Save(id, st); err != nil {
		t.Fatal(err)
	}
	d.set(t, "imageid", "sha256:unversionedlocal\n")
	var out, errb bytes.Buffer
	if code := Run([]string{"list"}, &out, &errb); code != 0 {
		t.Fatalf("list %d: %s", code, errb.String())
	}
	rows := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(rows) != 2 || !strings.Contains(rows[1], "e2-r5") || strings.Count(rows[1], "upgrade available") != 1 {
		t.Fatalf("list:\n%s", out.String())
	}

	// The configured image is the applied base: nothing to note.
	d.set(t, "imageid", "sha256:e2r5base\n")
	out.Reset()
	if code := Run([]string{"list"}, &out, &errb); code != 0 || strings.Contains(out.String(), "upgrade available") {
		t.Fatalf("list %d:\n%s", code, out.String())
	}
}

func TestUsageSaysExportNeedsStoppedContainer(t *testing.T) {
	if !strings.Contains(usage, "write a workspace archive (or every HOME) to stdout;\n                                         the container must be stopped") {
		t.Fatalf("usage:\n%s", usage)
	}
}
