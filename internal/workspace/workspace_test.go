package workspace

import "testing"

func TestIDStableAndProfileScoped(t *testing.T) {
	a := ID("/Users/alice/src/demo-app", "default")
	if len(a) != 64 {
		t.Fatalf("ID length = %d, want 64 hex chars", len(a))
	}
	if a != ID("/Users/alice/src/demo-app", "default") {
		t.Fatal("ID not deterministic")
	}
	if a == ID("/Users/alice/src/demo-app", "work") {
		t.Fatal("profile must affect ID")
	}
	if a == ID("/Users/alice/src/other", "default") {
		t.Fatal("path must affect ID")
	}
}

func TestIDNFCNormalization(t *testing.T) {
	nfc := ID("/Users/alice/src/café", "default")  // é as U+00E9
	nfd := ID("/Users/alice/src/café", "default") // e + U+0301
	if nfc != nfd {
		t.Fatal("NFC and NFD spellings must produce the same ID")
	}
}

func TestContainerName(t *testing.T) {
	got := ContainerName("/Users/alice/src/Flow Scope!", "default")
	want := "flow-scope--managed-" + ShortID("/Users/alice/src/Flow Scope!", "default")
	if got != want {
		t.Fatalf("ContainerName = %q, want %q", got, want)
	}
}

func TestSanitizeProjectTruncates(t *testing.T) {
	long := "abcdefghijklmnopqrstuvwxyz0123456789EXTRA"
	if got := SanitizeProject(long); len(got) != 32 {
		t.Fatalf("len = %d, want 32", len(got))
	}
}
