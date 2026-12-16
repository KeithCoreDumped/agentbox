package sshd

import (
	"bytes"
	"testing"
)

func TestEncodeXauth(t *testing.T) {
	entries, err := x11AuthEntries("box", "10", "MIT-MAGIC-COOKIE-1", "0a0b")
	if err != nil {
		t.Fatal(err)
	}
	got, err := encodeXauth(entries)
	if err != nil {
		t.Fatal(err)
	}
	var want []byte
	want = append(want, 0x01, 0x00, 0, 3, 'b', 'o', 'x', 0, 2, '1', '0', 0, 18)
	want = append(want, "MIT-MAGIC-COOKIE-1"...)
	want = append(want, 0, 2, 0x0a, 0x0b)
	want = append(want, 0xff, 0xff, 0, 0, 0, 2, '1', '0', 0, 18)
	want = append(want, "MIT-MAGIC-COOKIE-1"...)
	want = append(want, 0, 2, 0x0a, 0x0b)
	if !bytes.Equal(got, want) {
		t.Fatalf("got  %x\nwant %x", got, want)
	}
	if _, err := x11AuthEntries("box", "10", "MIT-MAGIC-COOKIE-1", "zz"); err == nil {
		t.Fatal("bad hex accepted")
	}
}
