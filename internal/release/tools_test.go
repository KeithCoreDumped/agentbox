package release

import (
	"encoding/json"
	"testing"
)

func TestPinnedToolsSharedAndValidated(t *testing.T) {
	tools := DefaultTools()
	if e := ValidateTools(tools); e != nil {
		t.Fatal(e)
	}
	for _, name := range []string{"uv", "gh"} {
		tool, ok := tools[name]
		if !ok || tool.Version == "" {
			t.Fatal(name)
		}
		for _, arch := range []string{"linux/amd64", "linux/arm64"} {
			if len(tool.Artifacts[arch].SHA256) != 64 {
				t.Fatalf("%s %s", name, arch)
			}
		}
	}
	delete(tools, "uv")
	if DefaultTools()["uv"].Version == "" {
		t.Fatal("default map shared mutable state")
	}
	tools = DefaultTools()
	tool := tools["uv"]
	a := tool.Artifacts["linux/amd64"]
	a.SHA256 = "bad"
	tool.Artifacts["linux/amd64"] = a
	tools["uv"] = tool
	if ValidateTools(tools) == nil {
		t.Fatal("invalid checksum accepted")
	}
}

func TestBuildIncludesPinnedToolsAndChecksums(t *testing.T) {
	m, e := Build(BuildInput{Epoch: 2, Revision: 1, Images: map[string]ImageArch{"linux/amd64": {Digest: "sha256:fixture"}}})
	if e != nil {
		t.Fatal(e)
	}
	b, e := json.Marshal(m)
	if e != nil {
		t.Fatal(e)
	}
	parsed, e := Parse(b)
	if e != nil {
		t.Fatal(e)
	}
	if parsed.Tools["uv"].Version != DefaultTools()["uv"].Version || parsed.Tools["gh"].Version != DefaultTools()["gh"].Version || m.Checksums["tool:uv"] == "" {
		t.Fatalf("missing release tools: %s", b)
	}
}

func TestPinnedToolURLMatchesEmbeddedTable(t *testing.T) {
	for name, tool := range DefaultTools() {
		for platform, a := range tool.Artifacts {
			u, e := PinnedToolURL(name, tool.Version, platform)
			if e != nil || u != a.URL {
				t.Fatalf("%s %s: %s %v, pinned %s", name, platform, u, e, a.URL)
			}
		}
	}
	if _, e := PinnedToolURL("uv", "1.0", "linux/riscv64"); e == nil {
		t.Fatal("unknown platform accepted")
	}
}
