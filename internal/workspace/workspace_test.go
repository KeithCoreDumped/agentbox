package workspace

import (
	"strings"
	"testing"
)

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
	if GenerationName("/Users/alice/src/Flow Scope!", "default", 7) != want+"-g7" {
		t.Fatalf("GenerationName = %q", GenerationName("/Users/alice/src/Flow Scope!", "default", 7))
	}
}

func TestSanitizeProjectTruncates(t *testing.T) {
	long := "abcdefghijklmnopqrstuvwxyz0123456789EXTRA"
	if got := SanitizeProject(long); len(got) != 32 {
		t.Fatalf("len = %d, want 32", len(got))
	}
}

// Docker container names must match [a-zA-Z0-9][a-zA-Z0-9_.-]*: leading
// punctuation is rejected by docker create ("Invalid container name").
func TestSanitizeProjectLeadingChar(t *testing.T) {
	for _, in := range []string{".hidden", "_priv", "--dash", ".-", ""} {
		got := SanitizeProject(in)
		if c := got[0]; !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9') {
			t.Fatalf("SanitizeProject(%q) = %q, starts with %q", in, got, c)
		}
	}
}

// The canonical root "/" has no last element; the name must still be
// valid rather than "-managed-<hash>".
func TestContainerNameRootWorkspace(t *testing.T) {
	got := ContainerName("/", "default")
	if !strings.HasPrefix(got, "ws-managed-") {
		t.Fatalf("ContainerName(/) = %q", got)
	}
}
