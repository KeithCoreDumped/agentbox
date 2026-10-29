package grants

import (
	"fmt"
	"strings"
	"testing"
)

func TestShmGrant(t *testing.T) {
	for _, tc := range []struct {
		value string
		want  int64
	}{{"64m", 64 << 20}, {"128m", 128 << 20}, {"1g", 1 << 30}} {
		g, e := Parse([]byte(fmt.Sprintf("workspace=%q\nshm_size=%q", testWorkspace, tc.value)), testWorkspace)
		if e != nil || g.ShmSize != tc.want {
			t.Fatalf("%s: %+v %v", tc.value, g, e)
		}
		s, e := SnapshotOf(g)
		if e != nil || s.ShmSize != tc.want {
			t.Fatal(s, e)
		}
		dir := t.TempDir()
		if e := WriteSnapshot(dir, g); e != nil {
			t.Fatal(e)
		}
		saved, e := ReadSnapshot(dir)
		if e != nil || saved.ShmSize != tc.want {
			t.Fatal(saved, e)
		}
		if Digest(g) == EmptyDigest() || g.Empty() {
			t.Fatal("explicit shm ignored")
		}
	}
	for _, v := range []string{"", "1.5g", "64", "1t", "0g", "63m", "-1g", "999999999999999999999g"} {
		if _, e := parseShmSize(v, "darwin"); e == nil {
			t.Errorf("accepted %q", v)
		}
	}
	if _, e := parseShmSize("999999999g", "linux"); e == nil {
		t.Fatal("accepted above MemTotal")
	}
	if _, e := parseShmSize("999999999g", "darwin"); e != nil {
		t.Fatal(e)
	}
	for _, value := range []string{"true", "64", "[]"} {
		_, e := Parse([]byte(fmt.Sprintf("workspace=%q\nshm_size=%s", testWorkspace, value)), testWorkspace)
		if e == nil || !strings.Contains(e.Error(), "shm_size") {
			t.Fatalf("type %s: %v", value, e)
		}
	}
	a := Grant{ShmSize: 64 << 20}
	b := Grant{ShmSize: 128 << 20}
	if Digest(a) == Digest(b) {
		t.Fatal("digest unchanged")
	}
	if defaultSize := (Grant{GPU: true}).EffectiveShmSize(); defaultSize != 2<<30 {
		t.Fatal(defaultSize)
	}
	_, e := Parse([]byte(fmt.Sprintf("workspace=%q\n[[mount]]\npath=\"/tmp\"\nshm_size=\"1g\"", testWorkspace)), testWorkspace)
	if e == nil || !strings.Contains(e.Error(), "before all tables") {
		t.Fatal(e)
	}
}
