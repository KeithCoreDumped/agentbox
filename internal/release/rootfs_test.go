package release

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// image/rootfs reaches containers only through the image, so both image
// builds must copy it (existing containers are not migrated).
func TestImageBuildsCopyRootfs(t *testing.T) {
	repo := filepath.Join("..", "..")
	for _, f := range []string{"etc/profile.d/agentbox.sh", "etc/ld.so.conf.d/zz-agentbox-cuda.conf"} {
		if fi, err := os.Stat(filepath.Join(repo, "image", "rootfs", f)); err != nil || !fi.Mode().IsRegular() {
			t.Errorf("image/rootfs/%s: %v", f, err)
		}
	}
	for file, wants := range map[string][]string{
		"image/Dockerfile":          {"COPY image/rootfs/ /"},
		"image/build-validation.sh": {`cp -R image/rootfs "$staging_dir/rootfs"`, "COPY rootfs/ /"},
	} {
		b, err := os.ReadFile(filepath.Join(repo, file))
		if err != nil {
			t.Fatal(err)
		}
		for _, want := range wants {
			if !strings.Contains(string(b), want) {
				t.Errorf("%s does not contain %q", file, want)
			}
		}
	}
}
