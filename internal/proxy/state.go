package proxy

import (
	"encoding/json"
	"fmt"
	"github.com/KeithCoreDumped/agentbox/internal/atomicfile"
	"io"
	"os"
	"path/filepath"
	"regexp"
)

var digestPattern = regexp.MustCompile(`^[a-f0-9]{64}$`)
var componentPattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,127}$`)

type Active struct {
	Digest string
	Status string
}
type Snapshot struct {
	Digest   string
	Config   Config
	Image    string
	Platform string
	Topology string
}

func WriteJSON(path string, v any) error {
	data, e := json.Marshal(v)
	if e != nil {
		return e
	}
	if fi, e := os.Lstat(path); e == nil && (!fi.Mode().IsRegular() || fi.Mode()&os.ModeSymlink != 0) {
		return fmt.Errorf("refusing non-regular proxy state file")
	}
	return atomicfile.Write(path, data, 0600)
}
func ReadJSON(path string, v any) error {
	fi, e := os.Lstat(path)
	if e != nil {
		return e
	}
	if !fi.Mode().IsRegular() || fi.Mode().Perm()&0077 != 0 || fi.Size() > 1<<20 {
		return fmt.Errorf("unsafe proxy state file")
	}
	f, e := os.Open(path)
	if e != nil {
		return e
	}
	defer f.Close()
	opened, e := f.Stat()
	if e != nil || !os.SameFile(fi, opened) {
		return fmt.Errorf("proxy state file changed")
	}
	return json.NewDecoder(io.LimitReader(f, 1<<20)).Decode(v)
}
func LoadActive(root string) (Active, Snapshot, error) {
	var a Active
	var s Snapshot
	if e := ReadJSON(filepath.Join(root, "active.json"), &a); e != nil {
		return a, s, e
	}
	if !digestPattern.MatchString(a.Digest) {
		return a, s, fmt.Errorf("invalid active proxy digest")
	}
	e := ReadJSON(filepath.Join(root, "active", a.Digest, "snapshot.json"), &s)
	if e == nil && s.Digest != a.Digest {
		e = fmt.Errorf("proxy snapshot digest mismatch")
	}
	return a, s, e
}
