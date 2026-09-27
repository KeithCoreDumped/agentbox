package envver

import "testing"

func TestStringAndParse(t *testing.T) {
	v := Version{Epoch: 3, Revision: 18}
	if v.String() != "e3-r18" {
		t.Fatalf("String = %q", v.String())
	}
	got, err := Parse("e3-r18")
	if err != nil || got != v {
		t.Fatalf("Parse = %v, %v", got, err)
	}
	u, err := Parse("unversioned")
	if err != nil || u.Versioned() {
		t.Fatalf("unversioned = %v, %v", u, err)
	}
	if (Version{}).String() != Unversioned {
		t.Fatalf("zero String = %q", (Version{}).String())
	}
}

func TestParseRejects(t *testing.T) {
	for _, s := range []string{"e3", "e3-r", "r18", "e0-r1", "e3-r0", "e-1-r2"} {
		if _, err := Parse(s); err == nil {
			t.Errorf("Parse(%q) succeeded", s)
		}
	}
}

func TestCompare(t *testing.T) {
	a := Version{Epoch: 3, Revision: 17}
	b := Version{Epoch: 3, Revision: 18}
	c := Version{Epoch: 4, Revision: 1}
	if a.Compare(b) != -1 || b.Compare(a) != 1 || a.Compare(a) != 0 {
		t.Fatal("same-epoch compare")
	}
	if b.Compare(c) != -1 || c.Compare(a) != 1 {
		t.Fatal("epoch compare")
	}
}
