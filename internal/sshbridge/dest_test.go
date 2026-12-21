package sshbridge

import (
	"reflect"
	"testing"
)

func TestParseDest(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want Dest
		args []string
		str  string
	}{
		{"cistn02", Dest{Host: "cistn02"}, []string{"--", "cistn02"}, "cistn02"},
		{"db.example.com", Dest{Host: "db.example.com"}, []string{"--", "db.example.com"}, "db.example.com"},
		{"alice@db", Dest{User: "alice", Host: "db"}, []string{"-l", "alice", "--", "db"}, "alice@db"},
		{"db:2222", Dest{Host: "db", Port: "2222"}, []string{"-p", "2222", "--", "db"}, "db:2222"},
		{"alice@10.0.0.5:2222", Dest{User: "alice", Host: "10.0.0.5", Port: "2222"},
			[]string{"-l", "alice", "-p", "2222", "--", "10.0.0.5"}, "alice@10.0.0.5:2222"},
		{"[::1]:59734", Dest{Host: "::1", Port: "59734"}, []string{"-p", "59734", "--", "::1"}, "[::1]:59734"},
		{"bob@[fe80::1%en0]:22", Dest{User: "bob", Host: "fe80::1%en0", Port: "22"},
			[]string{"-l", "bob", "-p", "22", "--", "fe80::1%en0"}, "bob@[fe80::1%en0]:22"},
		{"[2001:db8::1]", Dest{Host: "2001:db8::1"}, []string{"--", "2001:db8::1"}, "2001:db8::1"},
		{"bob@::1", Dest{User: "bob", Host: "::1"}, []string{"-l", "bob", "--", "::1"}, "bob@::1"},
		{"a@b@host", Dest{User: "a@b", Host: "host"}, []string{"-l", "a@b", "--", "host"}, "a@b@host"},
		{"h:65535", Dest{Host: "h", Port: "65535"}, []string{"-p", "65535", "--", "h"}, "h:65535"},
	} {
		got, err := ParseDest(tc.in)
		if err != nil {
			t.Errorf("ParseDest(%q): %v", tc.in, err)
			continue
		}
		if got != tc.want {
			t.Errorf("ParseDest(%q) = %+v, want %+v", tc.in, got, tc.want)
		}
		if a := got.Args(); !reflect.DeepEqual(a, tc.args) {
			t.Errorf("ParseDest(%q).Args() = %q, want %q", tc.in, a, tc.args)
		}
		if s := got.String(); s != tc.str {
			t.Errorf("ParseDest(%q).String() = %q, want %q", tc.in, s, tc.str)
		}
	}
}

func TestParseDestRejects(t *testing.T) {
	for _, in := range []string{
		"", "-oProxyCommand=x", "alice@-host", "-l@host", "@host", "alice@",
		"host name", "host\tx", "host\n", "ho\x00st", "ho\x7fst",
		"host:", "host:0", "host:65536", "host:22a", "host:+22", "host:-1", "host:123456",
		"[::1", "[::1]x", "[::1]:", "[::1]:0", "[10.0.0.1]:22", "[]:22", "[host]",
		"1:2:3", "a:b:c", "alice@[::1]:99999",
	} {
		if d, err := ParseDest(in); err == nil {
			t.Errorf("ParseDest(%q) = %+v, want error", in, d)
		}
	}
}
