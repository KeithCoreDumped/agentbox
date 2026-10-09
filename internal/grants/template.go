package grants

import (
	"fmt"
	"github.com/KeithCoreDumped/agentbox/internal/atomicfile"
	"os"
	"runtime"
	"time"
)

// Template is a zero-resource grant with examples for user edits.
func Template(canonical, goos string) string {
	if goos == "" {
		goos = runtime.GOOS
	}
	s := fmt.Sprintf("# Agentbox workspace grants. Edit before the first managed session.\n# Mounts are read-only unless mode = \"rw\". Changes require agentbox upgrade.\nworkspace = %q\n\n# Starting approval mode for managed sessions, read on every session (no\n# recreate). \"full\" (default): Claude bypassPermissions, Codex\n# approval_policy=never, Grok always-approve. \"ask\": each CLI's own default.\n# CLI flags such as --permission-mode still override it.\n# permission = \"full\"\n\n# [[mount]]\n# path = \"/absolute/shared/data\"\n# mode = \"ro\"\n", canonical)
	if goos == "linux" {
		s += "\n# [[device]]\n# path = \"/dev/ttyUSB0\"\n"
	}
	s += "\n# Network: omitted/default = Docker bridge; proxy = shared TUN sidecar.\n# network = \"proxy\"  # requires [proxy] in config.toml; apply with agentbox upgrade\n"
	return s
}

type FileSummary struct {
	Path     string
	Modified time.Time
	Grant    Grant
	Digest   string
	Err      error
}

func Summary(path, canonical string) FileSummary {
	s := FileSummary{Path: path}
	fi, err := os.Stat(path)
	if err != nil {
		s.Err = err
		return s
	}
	s.Modified = fi.ModTime()
	data, err := os.ReadFile(path)
	if err != nil {
		s.Err = err
		return s
	}
	s.Grant, s.Err = Parse(data, canonical)
	if s.Err == nil {
		s.Digest = Digest(s.Grant)
	}
	return s
}

// Init creates the grant once and never overwrites user edits.
func Init(canonical, profile string) (string, bool, error) {
	path := FilePath(canonical, profile)
	err := atomicfile.Create(path, []byte(Template(canonical, runtime.GOOS)), 0o600)
	if os.IsExist(err) {
		return path, false, nil
	}
	if err != nil {
		return path, false, err
	}
	return path, true, err
}
