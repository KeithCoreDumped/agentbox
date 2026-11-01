package workspace

import (
	"regexp"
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
	want := "flow-scope--" + ShortID("/Users/alice/src/Flow Scope!", "default")
	if got != want {
		t.Fatalf("ContainerName = %q, want %q", got, want)
	}
	if got := CandidateName("/Users/alice/src/Flow Scope!", "default"); got != want+"-new" {
		t.Fatalf("CandidateName = %q", got)
	}
	if got := LegacyContainerName("/Users/alice/src/Flow Scope!", "default"); got != "flow-scope--managed-"+ShortID("/Users/alice/src/Flow Scope!", "default") {
		t.Fatalf("LegacyContainerName = %q", got)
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
// valid rather than "-<hash>".
func TestContainerNameRootWorkspace(t *testing.T) {
	got := ContainerName("/", "default")
	if !strings.HasPrefix(got, "ws-") || strings.Contains(got, "managed") {
		t.Fatalf("ContainerName(/) = %q", got)
	}
}

func TestHostname(t *testing.T) {
	label := regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
	long := "/src/" + strings.Repeat("a", 40)
	for _, tc := range []struct{ root, profile, want string }{
		{"/src/demo-app", "default", "managed-demo-app"},
		{"/src/Flow Scope!", "default", "managed-flow-scope"},
		{"/src/my_workspace", "default", "managed-my-workspace"},
		{"/src/my_proj.v2", "default", "managed-my-proj-v2"},
		{"/src/a--__..b", "default", "managed-a-b"},
		{"/src/proj-", "default", "managed-proj"},
		{"/src/_-.", "default", "managed-ws"},
		{"/", "default", "managed-ws"},
		{"/src/proj", "Work_Box", "managed-proj-work-box"},
		{"/src/proj", "", "managed-proj-ws"},
		{long, "default", "managed-" + strings.Repeat("a", 32)},
		{long, strings.Repeat("b", 21) + "-c", "managed-" + strings.Repeat("a", 32) + "-" + strings.Repeat("b", 21)},
	} {
		got := Hostname(tc.root, tc.profile)
		if got != tc.want {
			t.Errorf("Hostname(%q, %q) = %q, want %q", tc.root, tc.profile, got, tc.want)
		}
		if !label.MatchString(got) {
			t.Errorf("Hostname(%q, %q) = %q is not an RFC 1123 label", tc.root, tc.profile, got)
		}
	}
}
