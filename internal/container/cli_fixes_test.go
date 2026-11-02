//go:build darwin || linux

package container

import (
	"bytes"
	"strings"
	"testing"

	"github.com/KeithCoreDumped/agentbox/internal/envstate"
	"github.com/KeithCoreDumped/agentbox/internal/envver"
)

const testSnapshotID = "sha256:30aec76e92990123456789abcdef0123456789abcdef0123456789abcdef01"

// A tagged snapshot is listed once, by its tag; the label query that also
// finds untagged commits must not add its bare ID again.
func TestAgentboxImagesListsTaggedSnapshotOnce(t *testing.T) {
	fakeDocker(t, `#!/bin/sh
case " $* " in
  *" --no-trunc "*)
    echo `+testSnapshotID+`
    echo sha256:aaaabbbbccccddddeeeeffff00001111222233334444555566667777888899990 ;;
  *" image ls "*)
    printf 'agentbox-snapshot\t01f2031bb292\t30aec76e9299\n'
    printf 'ghcr.io/keithcoredumped/agentbox-base\te2-r5\t1cb51a5ff049\n'
    printf 'other\tlatest\t123456789abc\n' ;;
esac
`)
	refs, err := AgentboxImages()
	if err != nil {
		t.Fatal(err)
	}
	got := strings.Join(refs, " ")
	want := "agentbox-snapshot:01f2031bb292 ghcr.io/keithcoredumped/agentbox-base:e2-r5 sha256:aaaabbbbccccddddeeeeffff00001111222233334444555566667777888899990"
	if got != want {
		t.Fatalf("AgentboxImages = %q, want %q", got, want)
	}
}

// An image already removed (the snapshot goes with unmanage) is not
// reported as removed a second time.
func TestRemoveImagesSkipsImagesAlreadyGone(t *testing.T) {
	fakeDocker(t, `#!/bin/sh
case "$3" in
  agentbox-snapshot:*) echo "Error response from daemon: No such image: $3" >&2; exit 1 ;;
esac
exit 0
`)
	var out bytes.Buffer
	if errs := RemoveImages([]string{"agentbox-snapshot:01f2031bb292", "ghcr.io/keithcoredumped/agentbox-base:e2-r5", testSnapshotID}, &out); len(errs) != 0 {
		t.Fatal(errs)
	}
	want := "agentbox: removed image ghcr.io/keithcoredumped/agentbox-base:e2-r5\nagentbox: removed image 30aec76e9299\n"
	if out.String() != want {
		t.Fatalf("progress = %q, want %q", out.String(), want)
	}
}

func TestRemoveImagesErrorKeepsTag(t *testing.T) {
	fakeDocker(t, "#!/bin/sh\necho 'Error response from daemon: image is in use' >&2\nexit 1\n")
	errs := RemoveImages([]string{"ghcr.io/keithcoredumped/agentbox-base:e2-r5"}, &bytes.Buffer{})
	if len(errs) != 1 || !strings.HasPrefix(errs[0].Error(), "ghcr.io/keithcoredumped/agentbox-base:e2-r5: ") {
		t.Fatalf("errs = %v", errs)
	}
}

func TestDisplayNameOrID(t *testing.T) {
	for in, want := range map[string]string{
		"proj-01f2031bb292":               "proj-01f2031bb292",
		"a-very-long-container-name-0123": "a-very-long-container-name-0123",
		strings.Repeat("ab", 32):          "abababababab",
		testSnapshotID:                    "30aec76e9299",
		"cid123":                          "cid123",
	} {
		if got := displayNameOrID(in); got != want {
			t.Errorf("displayNameOrID(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestUnversionedTargetChanged(t *testing.T) {
	e2r5 := envver.Version{Epoch: 2, Revision: 5}
	none := envver.Version{}
	withBase := func(id string) *envstate.File { return &envstate.File{BaseImageDigest: id} }
	for _, tc := range []struct {
		name            string
		applied, target envver.Version
		st              *envstate.File
		targetID        string
		want            bool
	}{
		{"versioned applied, unversioned target differs", e2r5, none, withBase("sha256:old"), "sha256:new", true},
		{"versioned applied, no recorded base", e2r5, none, withBase(""), "sha256:new", true},
		{"versioned applied, no state", e2r5, none, nil, "sha256:new", true},
		{"same base", e2r5, none, withBase("sha256:new"), "sha256:new", false},
		{"target absent locally", e2r5, none, withBase("sha256:old"), "", false},
		{"versioned target is not this check", e2r5, envver.Version{Epoch: 3, Revision: 1}, withBase("sha256:old"), "sha256:new", false},
		{"both unversioned, base differs", none, none, withBase("sha256:old"), "sha256:new", true},
		{"both unversioned, no recorded base", none, none, withBase(""), "sha256:new", false},
	} {
		if got := UnversionedTargetChanged(tc.applied, tc.target, tc.st, tc.targetID); got != tc.want {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}
}

// A versioned workspace whose configured image is an unversioned one
// with a different ID points at `agentbox upgrade` (the cross case of
// decideUpgrade) instead of showing `e2-r5 -> unversioned` with no step.
func TestEvaluateVersionedAppliedUnversionedTargetPointsAtUpgrade(t *testing.T) {
	root, id, _ := unifiedFixture(t)
	st, err := envstate.Load(id)
	if err != nil || st == nil {
		t.Fatalf("state: %v %v", st, err)
	}
	st.CompatEpoch, st.Revision = 2, 5
	st.BaseImageDigest = "sha256:e2r5base"
	if err := envstate.Save(id, st); err != nil {
		t.Fatal(err)
	}
	a := Evaluate(root, "default", "img:tag")
	if a.Applied.String() != "e2-r5" || a.Target.Versioned() {
		t.Fatalf("applied %s target %s", a.Applied, a.Target)
	}
	if !a.Upgrade || !a.Rebuild || a.Blocked {
		t.Fatalf("assessment = %+v", a)
	}
	var hits []string
	for _, f := range a.Findings {
		if strings.Contains(f.Message, "unversioned target image") {
			hits = append(hits, f.Message)
		}
	}
	if len(hits) != 1 || !strings.Contains(hits[0], "run `agentbox upgrade`") || strings.Contains(hits[0], "grant apply") {
		t.Fatalf("findings = %+v", a.Findings)
	}

	// The same image as the applied base has nothing to upgrade.
	st.BaseImageDigest = "sha256:deadbeef"
	if err := envstate.Save(id, st); err != nil {
		t.Fatal(err)
	}
	if a := Evaluate(root, "default", "img:tag"); a.Upgrade {
		t.Fatalf("same base flagged: %+v", a.Findings)
	}
}

func TestOperationNameHidesLegacyKinds(t *testing.T) {
	for _, tc := range []struct {
		op   envstate.Operation
		want string
	}{
		{envstate.Operation{Kind: envstate.OpRecreate}, "container replacement"},
		{envstate.Operation{Kind: envstate.OpRebuild}, "container replacement"},
		{envstate.Operation{Kind: envstate.OpReplace, Command: "grant apply"}, "grant apply"},
		{envstate.Operation{Kind: envstate.OpUpgrade}, "upgrade"},
	} {
		if got := OperationName(&tc.op); got != tc.want {
			t.Errorf("OperationName(%+v) = %q, want %q", tc.op, got, tc.want)
		}
	}
}
