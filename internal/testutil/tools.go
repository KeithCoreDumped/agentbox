// Package testutil holds helpers shared by tests in several packages.
package testutil

import (
	"os/exec"
	"strings"
	"testing"
)

// ShellTools resolves each host tool on the current PATH and returns
// shell assignments (`name='/abs/path'`, one per line) for a stub
// script that runs under a narrowed PATH. Call it before t.Setenv
// replaces PATH; the stub then invokes tools as "$name", so it does not
// depend on where a platform installs them. The test is skipped when a
// tool is missing.
func ShellTools(t testing.TB, names ...string) string {
	t.Helper()
	var b strings.Builder
	for _, name := range names {
		path, err := exec.LookPath(name)
		if err != nil {
			t.Skipf("%s not found on PATH: %v", name, err)
		}
		b.WriteString(name + "='" + strings.ReplaceAll(path, "'", `'\''`) + "'\n")
	}
	return b.String()
}
