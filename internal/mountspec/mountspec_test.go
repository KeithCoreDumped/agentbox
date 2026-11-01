package mountspec

import (
	"encoding/csv"
	"strings"
	"testing"
)

func TestBind(t *testing.T) {
	if got := Bind("/a", "/b", true); got != "type=bind,src=/a,dst=/b,readonly" {
		t.Fatalf("Bind = %q", got)
	}
	if got := Bind("/a", "/b", false, "bind-propagation=rslave"); got != "type=bind,src=/a,dst=/b,bind-propagation=rslave" {
		t.Fatalf("Bind = %q", got)
	}
}

// Docker reads --mount with encoding/csv; every field must round-trip.
func TestFieldQuotesForDockerCSV(t *testing.T) {
	for _, p := range []string{"/srv/a,b", `/srv/q"d`, "/srv/a,\"b\",c", "/srv/plain"} {
		spec := Bind(p, p, true)
		fields, err := csv.NewReader(strings.NewReader(spec)).Read()
		if err != nil {
			t.Fatalf("%s: %v", spec, err)
		}
		want := []string{"type=bind", "src=" + p, "dst=" + p, "readonly"}
		if strings.Join(fields, "\x00") != strings.Join(want, "\x00") {
			t.Fatalf("%s parsed as %q", spec, fields)
		}
	}
	if got := Field("src", "/srv/a,b"); got != `"src=/srv/a,b"` {
		t.Fatalf("Field = %s", got)
	}
}
