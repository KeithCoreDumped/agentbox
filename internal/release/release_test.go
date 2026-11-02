package release

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseAndVersion(t *testing.T) {
	m, err := Parse([]byte(`{
		"schemaVersion": 1,
		"compatEpoch": 3,
		"revision": 18,
		"images": {"linux/amd64": {"digest": "sha256:aaa"}},
		"components": {"claude": {"version": "2.1.0", "path": "/usr/local/bin/claude"}},
		"migrations": [{"from": 17, "to": 18, "id": "0017_to_0018"}]
	}`))
	if err != nil {
		t.Fatal(err)
	}
	if m.Version().String() != "e3-r18" {
		t.Fatalf("version = %s", m.Version())
	}
	if m.Components["claude"].Version != "2.1.0" {
		t.Fatalf("claude = %+v", m.Components["claude"])
	}
}

func TestParseRejects(t *testing.T) {
	if _, err := Parse([]byte(`{"schemaVersion":2,"compatEpoch":1,"revision":1}`)); err == nil {
		t.Fatal("schema 2 must fail")
	}
	if _, err := Parse([]byte(`{"schemaVersion":1,"compatEpoch":0,"revision":1}`)); err == nil {
		t.Fatal("epoch 0 must fail")
	}
}

func TestEnvImageRef(t *testing.T) {
	got := EnvImageRef("ghcr.io/keithcoredumped/agentbox-base:dev")
	want := "ghcr.io/keithcoredumped/agentbox-env:dev"
	if got != want {
		t.Fatalf("got %q want %q", got, want)
	}
	if !strings.HasSuffix(EnvImageRef("ghcr.io/x/other:tag"), "-env:tag") {
		t.Fatalf("fallback = %s", EnvImageRef("ghcr.io/x/other:tag"))
	}
	for in, want := range map[string]string{
		"localhost:5000/keithcoredumped/agentbox-base:e3-local":   "localhost:5000/keithcoredumped/agentbox-env:e3-local",
		"localhost:5000/keithcoredumped/agentbox-base":            "localhost:5000/keithcoredumped/agentbox-env:latest",
		"127.0.0.1:5000/agentbox-base:e3-r1":                      "127.0.0.1:5000/agentbox-env:e3-r1",
		"ghcr.io/keithcoredumped/agentbox-base:e2-r5@sha256:abcd": "ghcr.io/keithcoredumped/agentbox-env:e2-r5",
		"ghcr.io/keithcoredumped/agentbox-base@sha256:abcd":       "ghcr.io/keithcoredumped/agentbox-env:latest",
		"localhost:5000/x/agentbox-base:e3@sha256:abcd":           "localhost:5000/x/agentbox-env:e3",
		"agentbox-base":                                "agentbox-env:latest",
		"localhost:5000/x/other:t":                     "localhost:5000/x/other-env:t",
		"agentbox-base.example:5000/x/agentbox-base:t": "agentbox-base.example:5000/x/agentbox-env:t",
	} {
		if got := EnvImageRef(in); got != want {
			t.Errorf("EnvImageRef(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestVersionFromLabels(t *testing.T) {
	v := VersionFromLabels(map[string]string{LabelEpoch: "3", LabelRevision: "18"})
	if v.String() != "e3-r18" {
		t.Fatalf("got %s", v)
	}
	u := VersionFromLabels(map[string]string{LabelEpoch: "3"})
	if u.Versioned() {
		t.Fatalf("empty revision must be unversioned: %v", u)
	}
}

func TestDigestStable(t *testing.T) {
	m := &Manifest{SchemaVersion: 1, CompatEpoch: 1, Revision: 2, Images: map[string]ImageArch{"linux/amd64": {Digest: "sha256:aaa"}}}
	a, err := Digest(m)
	if err != nil || !strings.HasPrefix(a, "sha256:") {
		t.Fatalf("digest = %s, %v", a, err)
	}
	b, _ := Digest(m)
	if a != b {
		t.Fatalf("digest changed")
	}
}

func TestBuildFirstRevisionEmptyChain(t *testing.T) {
	m, err := Build(BuildInput{
		Epoch:    1,
		Revision: 1,
		Images: map[string]ImageArch{
			"linux/amd64": {Digest: "sha256:amd"},
			"linux/arm64": {Digest: "sha256:arm"},
		},
		Components: map[string]Component{"claude": {Version: "1.0.0"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(m.Migrations) != 0 {
		t.Fatalf("r1 migrations = %+v", m.Migrations)
	}
	if m.Checksums["images/linux/amd64"] != "sha256:amd" {
		t.Fatalf("checksums = %+v", m.Checksums)
	}
}

func TestBuildFillsDefaultHopsAndRepoOverride(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "default.json"), []byte(`{"steps":[{"id":"helper","kind":"helper","helperSrc":"/src","helperDst":"/dst"}]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	epochDir := filepath.Join(dir, "e1")
	if err := os.MkdirAll(epochDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(epochDir, "0001_to_0002.json"), []byte(`{"from":1,"to":2,"id":"001_custom","steps":[{"id":"only","kind":"command","apply":["true"]}]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	m, err := Build(BuildInput{
		Epoch:          1,
		Revision:       3,
		FromRevision:   2,
		DefinitionsDir: dir,
		Images: map[string]ImageArch{
			"linux/amd64": {Digest: "sha256:amd"},
			"linux/arm64": {Digest: "sha256:arm"},
		},
		Components: map[string]Component{"claude": {Version: "2.0.0", Path: "/usr/local/bin/claude"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(m.Migrations) != 2 {
		t.Fatalf("migrations = %+v", m.Migrations)
	}
	if m.Migrations[0].ID != "001_custom" || m.Migrations[1].ID != "0002_to_0003" {
		t.Fatalf("ids = %s, %s", m.Migrations[0].ID, m.Migrations[1].ID)
	}
	if m.Checksums["migration:001_custom"] == "" || m.Checksums["migration:0002_to_0003"] == "" {
		t.Fatalf("checksums = %+v", m.Checksums)
	}
	if err := requireChain(m.Migrations, 1, 3); err != nil {
		t.Fatal(err)
	}
	if err := requireChain(m.Migrations, 2, 3); err != nil {
		t.Fatal(err)
	}
}

func TestBuildRejectsEmptyDigest(t *testing.T) {
	_, err := Build(BuildInput{
		Epoch: 1, Revision: 1,
		Images: map[string]ImageArch{"linux/amd64": {Digest: ""}},
	})
	if err == nil || !strings.Contains(err.Error(), "empty") {
		t.Fatalf("err = %v", err)
	}
}

func TestBuildRepoDefaultJSON(t *testing.T) {
	dir := filepath.Join("..", "..", "environment", "migrations")
	if _, err := os.Stat(filepath.Join(dir, "default.json")); err != nil {
		t.Skip(err)
	}
	m, err := Build(BuildInput{
		Epoch:          2,
		Revision:       2,
		FromRevision:   1,
		DefinitionsDir: dir,
		Images: map[string]ImageArch{
			"linux/amd64": {Digest: "sha256:amd"},
			"linux/arm64": {Digest: "sha256:arm"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(m.Migrations) != 1 || m.Migrations[0].From != 1 || m.Migrations[0].To != 2 {
		t.Fatalf("migrations = %+v", m.Migrations)
	}
	joined, _ := json.Marshal(m.Migrations[0])
	if len(m.Migrations[0].Steps) != 1 || m.Migrations[0].Steps[0].ID != "helper" || strings.Contains(string(joined), "npm") {
		t.Fatalf("runtime migrations must only replace helper: %s", joined)
	}
	if len(m.Components) != 0 || m.Tools["uv"].Version == "" || m.Tools["gh"].Version == "" {
		t.Fatalf("runtime tool metadata: %+v", m)
	}
	if m.Checksums["migration:"+m.Migrations[0].ID] == "" {
		t.Fatalf("checksums = %+v", m.Checksums)
	}
}

func TestBuildRejectsMissingDefault(t *testing.T) {
	_, err := Build(BuildInput{
		Epoch: 1, Revision: 2, FromRevision: 1,
		Images: map[string]ImageArch{"linux/amd64": {Digest: "sha256:x"}},
	})
	if err == nil || !strings.Contains(err.Error(), "missing migration") {
		t.Fatalf("err = %v", err)
	}
}
