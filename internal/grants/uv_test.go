package grants

import (
	"strings"
	"testing"
)

func TestUVGrant(t *testing.T) {
	doc := []byte("workspace = \"" + testWorkspace + "\"\nuv = true\n")
	old := hostOS
	t.Cleanup(func() { hostOS = old })
	hostOS = "darwin"
	if _, e := Parse(doc, testWorkspace); e == nil || !strings.Contains(e.Error(), "only supported on Linux") {
		t.Fatalf("non-Linux uv grant: %v", e)
	}
	hostOS = "linux"
	oldUV := hostUV
	t.Cleanup(func() { hostUV = oldUV })
	// The tool layer never downloads uv: a host without uv rejects the grant.
	hostUV = func() string { return "" }
	if _, e := Parse(doc, testWorkspace); e == nil || !strings.Contains(e.Error(), "requires uv on the host PATH") {
		t.Fatalf("uv grant without host uv: %v", e)
	}
	hostUV = func() string { return "/usr/bin/uv" }
	g, e := Parse(doc, testWorkspace)
	if e != nil || !g.UV || g.Empty() || Digest(g) == EmptyDigest() {
		t.Fatalf("%+v %v", g, e)
	}
	s, e := SnapshotOf(g)
	if e != nil || !s.UV {
		t.Fatalf("%+v %v", s, e)
	}
	for _, v := range []string{"\"true\"", "1", "[]"} {
		if _, e := Parse([]byte("workspace = \""+testWorkspace+"\"\nuv = "+v), testWorkspace); e == nil || !strings.Contains(e.Error(), "uv must be a boolean") {
			t.Fatalf("%s %v", v, e)
		}
	}
	if _, e := Parse([]byte("workspace = \""+testWorkspace+"\"\n[wrong]\nuv = true"), testWorkspace); e == nil || !strings.Contains(e.Error(), "before all tables") {
		t.Fatal(e)
	}
	text := Template(testWorkspace, "linux")
	if strings.Index(text, "# uv = true") < 0 || strings.Index(text, "# uv = true") > strings.Index(text, "# [[mount]]") {
		t.Fatal("uv must precede tables")
	}
	if strings.Contains(Template(testWorkspace, "darwin"), "# uv = true") {
		t.Fatal("macOS uv example")
	}
}
