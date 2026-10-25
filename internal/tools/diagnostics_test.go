package tools

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestGLIBCRequirementReadsVersionNeeds(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux compiler fixture")
	}
	cc, err := exec.LookPath("cc")
	if err != nil {
		t.Skip("cc unavailable")
	}
	root := t.TempDir()
	source := filepath.Join(root, "main.c")
	exe := filepath.Join(root, "native")
	if err := os.WriteFile(source, []byte("#include <stdio.h>\nint main(void){puts(\"fixture\");return 0;}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command(cc, source, "-o", exe).CombinedOutput(); err != nil {
		t.Fatalf("compiler: %s %v", out, err)
	}
	required, err := GLIBCRequirement(exe)
	if err != nil {
		t.Fatal(err)
	}
	if required == "" {
		t.Skip("compiler uses non-glibc libc")
	}
	if err := CheckGLIBC(exe, "1.0"); err == nil {
		t.Fatal("accepted unavailable glibc")
	}
	if err := CheckGLIBC(exe, "99.0"); err != nil {
		t.Fatal(err)
	}
	// Mutating only the version string table demonstrates that diagnostics use
	// .gnu.version_r, rather than a host ldd result or a successful execution.
	raw, err := os.ReadFile(exe)
	if err != nil {
		t.Fatal(err)
	}
	needle := []byte("GLIBC_" + required)
	replacement := []byte("GLIBC_9." + strings.Repeat("9", len(required)-2))
	if len(needle) != len(replacement) {
		t.Fatal("fixture replacement length")
	}
	raw = bytes.ReplaceAll(raw, needle, replacement)
	if err := os.WriteFile(exe, raw, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := CheckGLIBC(exe, ImageGLIBC); err == nil {
		t.Fatal("accepted future glibc symbol requirement")
	}
}
