package fsbaseline

import (
	"bytes"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestParseDiffAndExclude(t *testing.T) {
	out := []byte("C /etc\nC /etc/passwd\nA /tmp\nA /tmp/x\nA /tmpfile\nA /run/agentbox\nA /run/agentbox/exec\nD /opt/gone\nA /ws/sub\n")
	changes, err := ParseDiff(out)
	if err != nil {
		t.Fatal(err)
	}
	got := Exclude(changes, []string{"/tmp", "/run/agentbox", "/ws/"})
	want := []Change{{"C", "/etc"}, {"C", "/etc/passwd"}, {"A", "/tmpfile"}, {"D", "/opt/gone"}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Exclude = %v, want %v", got, want)
	}
	for _, bad := range []string{"X /etc\n", "C etc\n", "C\n"} {
		if _, err := ParseDiff([]byte(bad)); err == nil {
			t.Fatalf("ParseDiff(%q) accepted", bad)
		}
	}
}

func baseline() Baseline {
	b, err := New("cid", []Change{{"C", "/etc"}, {"C", "/etc/passwd"}, {"D", "/usr/lib/placeholder"}}, []Entry{
		{Path: "/etc", Type: TypeDir, Mode: 0o755},
		{Path: "/etc/passwd", Type: TypeFile, Mode: 0o644, Size: 3, SHA256: "aaa"},
		{Path: "/usr/lib/placeholder", Type: TypeMissing},
	})
	if err != nil {
		panic(err)
	}
	return b
}

func TestCovered(t *testing.T) {
	b := baseline()
	for _, tc := range []struct {
		name      string
		changes   []Change
		uncovered string
	}{
		{"same", []Change{{"C", "/etc"}, {"C", "/etc/passwd"}, {"D", "/usr/lib/placeholder"}}, ""},
		{"subset", []Change{{"C", "/etc"}}, ""},
		{"empty", nil, ""},
		{"new path", []Change{{"C", "/etc"}, {"A", "/etc/sudoers.d/x"}}, "/etc/sudoers.d/x"},
		{"kind changed", []Change{{"C", "/usr/lib/placeholder"}}, "/usr/lib/placeholder"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			describe, uncovered := b.Covered(tc.changes)
			if uncovered != tc.uncovered {
				t.Fatalf("uncovered = %q, want %q", uncovered, tc.uncovered)
			}
			if uncovered == "" && len(describe) != len(tc.changes) {
				t.Fatalf("describe %v", describe)
			}
		})
	}
}

func TestMatches(t *testing.T) {
	b := baseline()
	want := []string{"/etc", "/etc/passwd"}
	same := []Entry{{Path: "/etc", Type: TypeDir, Mode: 0o755}, {Path: "/etc/passwd", Type: TypeFile, Mode: 0o644, Size: 3, SHA256: "aaa"}}
	if ok, p := b.Matches(same, want); !ok {
		t.Fatalf("same entries differ at %s", p)
	}
	for name, e := range map[string]Entry{
		"hash":  {Path: "/etc/passwd", Type: TypeFile, Mode: 0o644, Size: 3, SHA256: "bbb"},
		"mode":  {Path: "/etc/passwd", Type: TypeFile, Mode: 0o600, Size: 3, SHA256: "aaa"},
		"owner": {Path: "/etc/passwd", Type: TypeFile, Mode: 0o644, UID: 1000, Size: 3, SHA256: "aaa"},
		"type":  {Path: "/etc/passwd", Type: TypeSymlink, Link: "/x"},
	} {
		got := []Entry{same[0], e}
		if ok, p := b.Matches(got, want); ok || p != "/etc/passwd" {
			t.Errorf("%s change not detected (%v %q)", name, ok, p)
		}
	}
	if ok, _ := b.Matches(same[:1], want); ok {
		t.Fatal("missing description accepted")
	}
}

func TestDescribeAndPathCodec(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "f")
	if err := os.WriteFile(file, []byte("abc"), 0o640); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "l")
	if err := os.Symlink("f", link); err != nil {
		t.Fatal(err)
	}
	paths := []string{file, link, dir, filepath.Join(dir, "missing"), filepath.Join(file, "under-file")}
	decoded, err := DecodePaths(bytes.NewReader(EncodePaths(paths)))
	if err != nil || !reflect.DeepEqual(decoded, paths) {
		t.Fatalf("codec = %v, %v", decoded, err)
	}
	if _, err := DecodePaths(bytes.NewReader([]byte("relative\x00"))); err == nil {
		t.Fatal("relative path accepted")
	}
	if _, err := DecodePaths(bytes.NewReader([]byte("/a/../b\x00"))); err == nil {
		t.Fatal("unclean path accepted")
	}
	entries, err := Describe(paths)
	if err != nil {
		t.Fatal(err)
	}
	if e := entries[0]; e.Type != TypeFile || e.Mode != 0o640 || e.Size != 3 || e.SHA256 != "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad" {
		t.Fatalf("file %+v", e)
	}
	if e := entries[1]; e.Type != TypeSymlink || e.Link != "f" {
		t.Fatalf("symlink %+v", e)
	}
	if e := entries[2]; e.Type != TypeDir {
		t.Fatalf("dir %+v", e)
	}
	if entries[3].Type != TypeMissing || entries[4].Type != TypeMissing {
		t.Fatalf("missing %+v %+v", entries[3], entries[4])
	}
}
