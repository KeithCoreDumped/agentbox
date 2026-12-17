//go:build darwin || linux

package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/KeithCoreDumped/agentbox/internal/fsbaseline"
)

func TestFSDigest(t *testing.T) {
	dir := t.TempDir()
	f := filepath.Join(dir, "f")
	if err := os.WriteFile(f, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if code := fsDigest(bytes.NewReader(fsbaseline.EncodePaths([]string{f, filepath.Join(dir, "gone")})), &out); code != 0 {
		t.Fatalf("exit %d", code)
	}
	var entries []fsbaseline.Entry
	if err := json.Unmarshal(out.Bytes(), &entries); err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 || entries[0].Type != fsbaseline.TypeFile || entries[0].SHA256 == "" || entries[1].Type != fsbaseline.TypeMissing {
		t.Fatalf("entries %+v", entries)
	}
	if code := fsDigest(strings.NewReader("relative\x00"), &out); code == 0 {
		t.Fatal("relative path accepted")
	}
}
