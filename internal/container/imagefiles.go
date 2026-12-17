package container

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// Files the image adds from image/rootfs. Containers created from an older
// image lack them; `agentbox upgrade` copies them in from the current
// image.
const (
	ProfileScript  = "/etc/profile.d/agentbox.sh"
	CUDALinkerConf = "/etc/ld.so.conf.d/zz-agentbox-cuda.conf"
)

const imageFileHint = "run `agentbox upgrade` (copies the file from the current image into the container)"

// expectedImageFiles are the image/rootfs files c depends on: the login
// profile always, the CUDA linker configuration for GPU containers.
func expectedImageFiles(c Info) []string {
	files := []string{ProfileScript}
	if GPUOn(c.GPUState()) || c.Labels[LabelCUDA] != "" {
		files = append(files, CUDALinkerConf)
	}
	return files
}

// missingImageFiles lists expected image files absent from running c.
func missingImageFiles(c Info) ([]string, error) {
	files := expectedImageFiles(c)
	argv := append([]string{"sh", "-c", `for p; do [ -e "$p" ] || printf '%s\n' "$p"; done`, "sh"}, files...)
	out, err := execOutput(c.ID, argv)
	if err != nil {
		return nil, err
	}
	var missing []string
	for _, p := range strings.Split(strings.TrimSpace(out), "\n") {
		for _, f := range files {
			if p == f {
				missing = append(missing, p)
			}
		}
	}
	return missing, nil
}

// ImageFileWarnings checks a running container for the image/rootfs files.
// It only reads; doctor reports the result and upgrade installs the files.
func ImageFileWarnings(c Info) ([]string, error) {
	missing, err := missingImageFiles(c)
	if err != nil {
		return nil, err
	}
	return imageFileWarnings(strings.Join(missing, "\n")), nil
}

func imageFileWarnings(out string) []string {
	var warnings []string
	for _, p := range strings.Split(strings.TrimSpace(out), "\n") {
		switch p {
		case ProfileScript:
			warnings = append(warnings, ProfileScript+" is missing (container created from an older image): login shells such as `bash -lc` lose the tool layer PATH; "+imageFileHint)
		case CUDALinkerConf:
			warnings = append(warnings, CUDALinkerConf+" is missing (container created from an older image): the mounted CUDA Toolkit libraries are not in the linker cache; "+imageFileHint)
		}
	}
	return warnings
}

// deliverImageFiles copies expected image files that c lacks from image
// into c as root (0644), then refreshes the linker cache when the CUDA
// configuration was added. A stopped container is started for the copy
// and stopped again.
func deliverImageFiles(c Info, image string, progress io.Writer) error {
	if !c.Running() {
		if err := Start(c.ID); err != nil {
			return fmt.Errorf("start %s to check image files: %w", c.Name, err)
		}
		defer func() { _ = Stop(c.ID) }()
	}
	missing, err := missingImageFiles(c)
	if err != nil || len(missing) == 0 {
		return err
	}
	if err := dropWriteBaseline(c); err != nil {
		return err
	}
	tmpName := "agentbox-files-" + filepath.Base(c.Name)
	if existing, err := inspectByNameOrID(tmpName); err == nil && existing != nil {
		if existing.Labels["io.agentbox.files-source"] != c.Name {
			return fmt.Errorf("image file source name %s is occupied by an unrelated container", tmpName)
		}
		_ = Remove(existing.ID)
	}
	if _, err := runScopedCreate("--name", tmpName, "--label", "io.agentbox.files-source="+c.Name, image, "true"); err != nil {
		return fmt.Errorf("image file source: %w", err)
	}
	defer func() { _ = Remove(tmpName) }()
	dir, err := os.MkdirTemp("", "agentbox-image-files-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	linker := false
	for _, p := range missing {
		host := filepath.Join(dir, filepath.Base(p))
		if _, err := runDocker("cp", tmpName+":"+p, host); err != nil {
			return fmt.Errorf("copy %s from the image: %w", p, err)
		}
		guestTmp := "/tmp/.agentbox-image-file"
		if _, err := runDocker("cp", host, c.ID+":"+guestTmp); err != nil {
			return fmt.Errorf("copy %s into %s: %w", p, c.Name, err)
		}
		script := `set -eu
mkdir -p "$(dirname "$2")"
cp "$1" "$2.agentbox-new"
chown 0:0 "$2.agentbox-new"
chmod 0644 "$2.agentbox-new"
mv -f "$2.agentbox-new" "$2"
rm -f "$1"`
		if _, err := execRoot(c.ID, []string{"sh", "-c", script, "sh", guestTmp, p}); err != nil {
			return fmt.Errorf("install %s: %w", p, err)
		}
		fmt.Fprintf(progress, "agentbox: added %s from the current image\n", p)
		if p == CUDALinkerConf {
			linker = true
		}
	}
	if linker {
		if _, err := execRoot(c.ID, []string{"ldconfig"}); err != nil {
			fmt.Fprintf(progress, "agentbox: warning: ldconfig: %v\n", err)
		}
	}
	return nil
}
