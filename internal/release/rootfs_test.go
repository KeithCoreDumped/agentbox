package release

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Image rootfs files reach existing containers only through a migration hop,
// so the hop must write and verify the same bytes the image ships.
func TestRepoMigrationInstallsImageRootfs(t *testing.T) {
	rootfs := filepath.Join("..", "..", "image", "rootfs")
	dir := filepath.Join("..", "..", "environment", "migrations")
	m, err := Build(BuildInput{
		Epoch: 2, Revision: 4, FromRevision: 3, DefinitionsDir: dir,
		Images: map[string]ImageArch{"linux/amd64": {Digest: "sha256:amd"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	hop := m.Migrations[len(m.Migrations)-1]
	if hop.From != 3 || hop.To != 4 || len(hop.Steps) == 0 || hop.Steps[0].Kind != "helper" {
		t.Fatalf("hop = %+v", hop)
	}
	steps := map[string]Step{}
	for _, s := range hop.Steps[1:] {
		if s.Kind != "command" || len(s.Verify) == 0 {
			t.Fatalf("step %+v", s)
		}
		steps[s.Verify[len(s.Verify)-1]] = s
	}
	n := 0
	err = filepath.WalkDir(rootfs, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		n++
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		guest := "/" + filepath.ToSlash(strings.TrimPrefix(path, rootfs+string(filepath.Separator)))
		s, ok := steps[guest]
		if !ok {
			t.Errorf("no migration step installs %s", guest)
			return nil
		}
		body := "<<'AGENTBOX_EOF'\n" + string(data) + "AGENTBOX_EOF\n"
		if !strings.Contains(strings.Join(s.Apply, " "), body) || !strings.Contains(strings.Join(s.Verify, " "), body) {
			t.Errorf("%s: migration content differs from image/rootfs", guest)
		}
		if !strings.Contains(strings.Join(s.Apply, " "), "mv -f \"$tmp\" "+guest) {
			t.Errorf("%s: migration does not replace the file atomically", guest)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if n == 0 || n != len(steps) {
		t.Fatalf("rootfs files %d, migration steps %d", n, len(steps))
	}
}
