package version

import "testing"

func TestExtract(t *testing.T) {
	cases := map[string]string{
		"2.0.5 (Claude Code)":  "2.0.5",
		"codex-cli 0.42.0":     "0.42.0",
		"v1.2.3":               "1.2.3",
		"1.2":                  "1.2",
		"claude code\n2.1.0\n": "2.1.0",
		"no version here":      "",
		"":                     "",
		"(build.7)":            "",
	}
	for in, want := range cases {
		if got := Extract(in); got != want {
			t.Errorf("Extract(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestCompare(t *testing.T) {
	cases := []struct {
		a, b string
		want int
	}{
		{"1.0.0", "1.0.0", 0},
		{"2.0", "2.0.0", 0},
		{"1.9.9", "1.10.0", -1},
		{"2.1.0", "2.0.5", 1},
		{"0.42.0", "0.42.0", 0},
		{"2.0.0-rc1", "2.0.0", 0}, // numeric prefix only
	}
	for _, c := range cases {
		if got := Compare(c.a, c.b); got != c.want {
			t.Errorf("Compare(%q,%q) = %d, want %d", c.a, c.b, got, c.want)
		}
		if got := Compare(c.b, c.a); got != -c.want {
			t.Errorf("Compare(%q,%q) = %d, want %d", c.b, c.a, got, -c.want)
		}
	}
}
