package container

import "strings"

// Files the image adds from image/rootfs. Only containers created from an
// image that ships them have them: in-place migrations and snapshot rebuilds
// keep the old root filesystem, and existing containers are not migrated.
const (
	ProfileScript  = "/etc/profile.d/agentbox.sh"
	CUDALinkerConf = "/etc/ld.so.conf.d/zz-agentbox-cuda.conf"
)

const imageFileHint = "existing containers are not migrated: after `agentbox image pull`, run `agentbox reset` (new generation from the current image; discards the writable layer, keeps HOME, workspace and grant), or copy the file from image/rootfs into the container as root (see README)"

// expectedImageFiles are the image/rootfs files c depends on: the login
// profile always, the CUDA linker configuration for GPU containers.
func expectedImageFiles(c Info) []string {
	files := []string{ProfileScript}
	if c.GPUState() == GPUAll || c.Labels[LabelCUDA] != "" {
		files = append(files, CUDALinkerConf)
	}
	return files
}

// ImageFileWarnings checks a running container for the image/rootfs files.
// It only reads; doctor reports the result and never installs the files.
func ImageFileWarnings(c Info) ([]string, error) {
	files := expectedImageFiles(c)
	argv := append([]string{"sh", "-c", `for p; do [ -e "$p" ] || printf '%s\n' "$p"; done`, "sh"}, files...)
	out, err := execOutput(c.ID, argv)
	if err != nil {
		return nil, err
	}
	return imageFileWarnings(out), nil
}

func imageFileWarnings(out string) []string {
	var warnings []string
	for _, p := range strings.Split(strings.TrimSpace(out), "\n") {
		switch p {
		case ProfileScript:
			warnings = append(warnings, ProfileScript+" is missing (container created from an older image): login shells such as `bash -lc` lose the tool layer PATH; "+imageFileHint)
		case CUDALinkerConf:
			warnings = append(warnings, CUDALinkerConf+" is missing (container created from an older image): the mounted CUDA Toolkit libraries are not in the linker cache; "+imageFileHint+", then run `ldconfig` as root")
		}
	}
	return warnings
}
