package homes

import (
	"strings"
	"testing"

	"github.com/KeithCoreDumped/agentbox/internal/workspace"
)

func TestValidID(t *testing.T) {
	id := workspace.ID("/home/alice/src/foo", "default")
	if !ValidID(id) {
		t.Fatalf("workspace.ID %q should be valid", id)
	}
	for _, s := range []string{"", "abc", id[:12], strings.ToUpper(id), id + "00"} {
		if ValidID(s) {
			t.Errorf("ValidID(%q) = true", s)
		}
	}
}

func TestIdentityRoundTrip(t *testing.T) {
	id := workspace.ID("/home/alice/src/foo", "default")
	want := NewIdentity("/home/alice/src/foo", "default", id)
	raw, err := MarshalIdentity(want)
	if err != nil {
		t.Fatal(err)
	}
	got, err := ParseIdentity(raw)
	if err != nil {
		t.Fatal(err)
	}
	if err := got.Check(want); err != nil {
		t.Fatal(err)
	}
}

func TestParseIdentityRejectsMismatch(t *testing.T) {
	if _, err := ParseIdentity([]byte(`{"schemaVersion":2,"layout":"shared-volume-subpath-v1","workspace":"/a","profile":"default","workspaceId":"` + strings.Repeat("a", 64) + `"}`)); err == nil {
		t.Fatal("want schema error")
	}
}

func TestCreateMountSpec(t *testing.T) {
	id := strings.Repeat("ab", 32)
	got := CreateMountSpec("/home/alice", id)
	want := "type=volume,src=agentbox-homes-v1,dst=/home/alice,volume-subpath=homes/" + id + "/home,volume-nocopy"
	if got != want {
		t.Fatalf("got %q", got)
	}
	if got := CreateMountSpec("/home/a,b", id); !strings.Contains(got, `,"dst=/home/a,b",`) {
		t.Fatalf("comma HOME not quoted: %q", got)
	}
}

func TestCheckVolumeLabels(t *testing.T) {
	if err := CheckVolumeLabels(VolumeLabels()); err != nil {
		t.Fatal(err)
	}
	if err := CheckVolumeLabels(nil); err == nil {
		t.Fatal("unlabeled volume must be refused")
	}
	if err := CheckVolumeLabels(map[string]string{LabelManaged: "true"}); err == nil {
		t.Fatal("partial labels must be refused")
	}
}

func TestContainerNotes(t *testing.T) {
	id := workspace.ID("/ws", "default")
	if n := ContainerNotes("", "", "", id); len(n) != 1 || n[0] != NoteLegacy {
		t.Fatalf("missing layout: %v", n)
	}
	if n := ContainerNotes(LayoutVersion, VolumeName, id, id); n != nil {
		t.Fatalf("healthy: %v", n)
	}
	if n := ContainerNotes(LayoutVersion, "other", id, id); len(n) != 1 || n[0] != NoteError {
		t.Fatalf("wrong volume: %v", n)
	}
}

func TestCheckWorkspaceMounts(t *testing.T) {
	id := workspace.ID("/ws", "default")
	home := "/home/alice"
	ok := []Mount{{
		Type:    "volume",
		Source:  VolumeName,
		Target:  home,
		Subpath: HomeRel(id),
		NoCopy:  true,
	}}
	if err := CheckWorkspaceMounts(ok, home, id); err != nil {
		t.Fatal(err)
	}
	root := []Mount{{Type: "volume", Source: VolumeName, Target: home}}
	if err := CheckWorkspaceMounts(root, home, id); err == nil {
		t.Fatal("volume root mount must fail")
	}
	copying := []Mount{{Type: "volume", Source: VolumeName, Target: home, Subpath: HomeRel(id)}}
	if err := CheckWorkspaceMounts(copying, home, id); err == nil {
		t.Fatal("mount without volume-nocopy must fail")
	}
}

func TestDockerSupportsSubpath(t *testing.T) {
	if !DockerSupportsSubpath("27.1.0") || !DockerSupportsSubpath("26.1.0") || !DockerSupportsSubpath("26.1.3-rd") {
		t.Fatal("26.1+ should be supported")
	}
	if DockerSupportsSubpath("26.0.0") || DockerSupportsSubpath("24.0.9") || DockerSupportsSubpath("") {
		t.Fatal("old versions must be rejected")
	}
}

func TestCoversCLIState(t *testing.T) {
	home := "/home/alice"
	for p, want := range map[string]bool{
		"/home/alice/.claude":                               true,
		"/home/alice/.claude/projects":                      true,
		"/home/alice/.claude.json":                          true,
		"/home/alice/.codex/packages":                       true,
		"/home/alice/.grok/downloads/x":                     true,
		"/home/alice/.gemini":                               true,
		"/home/alice/.gemini/antigravity-cli":               true,
		"/home/alice/.gemini/antigravity-cli/settings.json": true,
		"/home/alice/.gemini/other":                         false,
		"/home/alice/.local":                                true,
		"/home/alice/.local/share":                          true,
		"/home/alice/.local/share/claude":                   true,
		"/home/alice/.local/share/claude/version":           true,
		"/home":                              true,
		"/home/alice/src/foo":                false,
		"/home/alice/.local/bin":             false,
		"/home/alice/.local/share/uv/python": false,
		"/home/alice/.claude-old":            false,
		"/home/alice/.codexrc":               false,
		"/srv/data":                          false,
	} {
		if got := CoversCLIState(p, home); got != want {
			t.Errorf("CoversCLIState(%q) = %v, want %v", p, got, want)
		}
	}
}

func TestClassifyEntry(t *testing.T) {
	id := workspace.ID("/ws", "default")
	e := Entry{ID: id, Identity: NewIdentity("/ws", "default", id), Home: true}
	reg := map[string]string{"/ws": "default"}
	if k := ClassifyEntry(e, reg, true, func(string) bool { return true }); k != OrphanNone {
		t.Fatalf("referenced managed: %q", k)
	}
	if k := ClassifyEntry(e, reg, false, func(string) bool { return true }); k != OrphanNoContainer {
		t.Fatalf("no container: %q", k)
	}
	if k := ClassifyEntry(e, map[string]string{}, false, nil); k != OrphanUnmanaged {
		t.Fatalf("unmanaged: %q", k)
	}
}
