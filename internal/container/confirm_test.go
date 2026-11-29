package container

import "testing"

func TestReplacementPromptKeyIgnoresMeasuredSizes(t *testing.T) {
	a := Prompt{Kind: "save-container", Workspace: "/w", Estimate: &ReplacementEstimate{Tmp: 1, Other: 2, Snapshot: 3, Space: 4, Free: 9}}
	a.Items = a.Estimate.Items()
	b := Prompt{Kind: "save-container", Workspace: "/w", Estimate: &ReplacementEstimate{Tmp: 5e9, Other: 2, Snapshot: 3, Space: 6e9, Free: 9e9}}
	b.Items = b.Estimate.Items()
	if a.Key() != b.Key() {
		t.Fatal("a re-measured /tmp changed the key of a confirmed replacement")
	}
	other := b
	other.Workspace = "/v"
	if other.Key() == b.Key() {
		t.Fatal("keys of different workspaces collide")
	}
	accept := AcceptKeys(map[string]bool{a.Key(): true}, nil)
	if ok, err := accept(b); err != nil || !ok {
		t.Fatalf("re-measured prompt not accepted: %v %v", ok, err)
	}
}
