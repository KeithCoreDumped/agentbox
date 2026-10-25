package tools

import (
	"debug/elf"
	"fmt"
	"strings"

	"github.com/KeithCoreDumped/agentbox/internal/version"
)

// ImageGLIBC is the runtime ABI supplied by the Debian trixie image. Update it
// when changing the image distribution. This is an ABI diagnostic, not a CLI
// version minimum and not a host tool execution probe.
const ImageGLIBC = "2.41"

// GLIBCRequirement reads GNU ELF version requirements without invoking ldd or
// executing an untrusted binary. Static ELF programs have no requirement.
func GLIBCRequirement(path string) (string, error) {
	f, err := elf.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	if f.Section(".gnu.version_r") == nil {
		return "", nil
	}
	needs, err := f.DynamicVersionNeeds()
	if err != nil {
		return "", fmt.Errorf("read ELF version requirements: %w", err)
	}
	highest := ""
	for _, library := range needs {
		for _, requirement := range library.Needs {
			v, ok := strings.CutPrefix(requirement.Dep, "GLIBC_")
			if !ok {
				continue
			}
			// GLIBC_PRIVATE and ABI capability names are not numeric versions.
			if version.Extract(v) != v || !strings.Contains(v, ".") {
				continue
			}
			if highest == "" || version.Compare(v, highest) > 0 {
				highest = v
			}
		}
	}
	return highest, nil
}

// CheckGLIBC diagnoses a native executable needing a newer glibc than the
// image. It does not prevent starting a managed session.
func CheckGLIBC(path, available string) error {
	required, err := GLIBCRequirement(path)
	if err != nil {
		return err
	}
	if required != "" && version.Compare(required, available) > 0 {
		return fmt.Errorf("requires GLIBC_%s but the image provides glibc %s", required, available)
	}
	return nil
}
