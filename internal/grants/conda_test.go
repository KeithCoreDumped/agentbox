package grants

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/KeithCoreDumped/agentbox/internal/testutil"
)

func TestCondaGrant(t *testing.T) {
	old := hostOS
	t.Cleanup(func() { hostOS = old })
	hostOS = "linux"
	prefix := filepath.Join(testutil.CanonicalTempDir(t), "custom-prefix")
	exe := filepath.Join(prefix, "condabin", "conda")
	if e := os.MkdirAll(filepath.Dir(exe), 0o700); e != nil {
		t.Fatal(e)
	}
	if e := os.WriteFile(exe, []byte("#!/bin/sh\n"), 0o700); e != nil {
		t.Fatal(e)
	}
	t.Setenv("CONDA_EXE", exe)
	doc := []byte("workspace = \"" + testWorkspace + "\"\nconda = true\n")
	g, e := Parse(doc, testWorkspace)
	if e != nil || !g.Conda || g.CondaPrefix != prefix || g.Empty() || Digest(g) == EmptyDigest() {
		t.Fatalf("%+v %v", g, e)
	}
	dir := t.TempDir()
	if e = WriteSnapshot(dir, g); e != nil {
		t.Fatal(e)
	}
	snap, e := ReadSnapshot(dir)
	if e != nil || !snap.Conda {
		t.Fatalf("%+v %v", snap, e)
	}
	t.Setenv("CONDA_EXE", "")
	if g, e = parseWithConda(doc, testWorkspace, prefix); e != nil || g.CondaPrefix != prefix {
		t.Fatalf("recorded prefix must survive discovery environment changes: %v", e)
	}
	if _, e = parseWithConda(doc, testWorkspace, filepath.Join(t.TempDir(), "gone")); e == nil || !strings.Contains(e.Error(), "agentbox upgrade --rebuild") {
		t.Fatalf("missing recorded prefix must not fall back to discovery: %v", e)
	}
	hostOS = "darwin"
	if _, e = Parse(doc, testWorkspace); e == nil || !strings.Contains(e.Error(), "Linux") {
		t.Fatal(e)
	}
	for _, v := range []string{"1", "\"true\"", "[true]"} {
		if _, e = Parse([]byte("workspace = \""+testWorkspace+"\"\nconda = "+v), testWorkspace); e == nil || !strings.Contains(e.Error(), "conda") {
			t.Fatal(e)
		}
	}
	text := Template(testWorkspace, "linux")
	if strings.Index(text, "# conda = true") < 0 || strings.Index(text, "# conda = true") > strings.Index(text, "# [[mount]]") {
		t.Fatal("conda key must precede tables")
	}
	if strings.Contains(Template(testWorkspace, "darwin"), "# conda = true") {
		t.Fatal("macOS conda example")
	}
}
