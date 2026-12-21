package sshguest

import (
	"reflect"
	"testing"
)

func TestSessionArgsRoundTrip(t *testing.T) {
	cmd := "echo 'a b'; --term x"
	for _, s := range []SessionSpec{
		{ID: "abc.ssh1"},
		{ID: "abc.ssh2", Term: "xterm-256color", Env: [][2]string{{"LANG", "C.UTF-8"}, {"X", "a=b"}}},
		{ID: "abc.ssh3", Env: [][2]string{{"E", ""}}, Command: &cmd},
	} {
		got, err := ParseSessionArgs(s.Args())
		if err != nil {
			t.Fatalf("%v: %v", s.Args(), err)
		}
		if !reflect.DeepEqual(got, s) {
			t.Fatalf("got %+v want %+v", got, s)
		}
	}
	for _, bad := range [][]string{
		nil,
		{"../x"},
		{"a", "--term"},
		{"a", "--env", "noequals"},
		{"a", "--command", "x", "--term", "t"},
		{"a", "--bogus", "v"},
	} {
		if _, err := ParseSessionArgs(bad); err == nil {
			t.Fatalf("%q accepted", bad)
		}
	}
}

func TestSessionID(t *testing.T) {
	if id := SessionID("e1f2", 3); id != "e1f2.ssh3" || !ValidID(id) {
		t.Fatalf("id %q", id)
	}
}
