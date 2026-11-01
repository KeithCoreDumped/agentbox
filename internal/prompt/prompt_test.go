package prompt

import (
	"bytes"
	"strings"
	"testing"
)

func TestConfirm(t *testing.T) {
	var w bytes.Buffer
	if Confirm(&w, true, "x", "Q?", nil) != Yes || w.Len() != 0 {
		t.Fatalf("--yes asked: %q", w.String())
	}
	restore := SetNonInteractiveForTest()
	if got := Confirm(&w, false, "unmanage", "Q?", []string{"remove container c"}); got != NoTTY {
		t.Fatalf("no tty = %v", got)
	}
	restore()
	if !strings.Contains(w.String(), "--yes") || !strings.Contains(w.String(), "remove container c") {
		t.Fatalf("refusal = %q", w.String())
	}
	restore = SetAnswersForTest("y\n\nYES\nnope\n")
	defer restore()
	want := []Result{Yes, No, Yes, No, No}
	for i, r := range want {
		w.Reset()
		if got := Confirm(&w, false, "x", "Remove?", nil); got != r {
			t.Fatalf("answer %d = %v, want %v", i, got, r)
		}
		if !strings.HasPrefix(w.String(), "Remove? [y/N] ") {
			t.Fatalf("question = %q", w.String())
		}
	}
}
