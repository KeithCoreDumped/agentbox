package container

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/KeithCoreDumped/agentbox/internal/envstate"
	"github.com/KeithCoreDumped/agentbox/internal/grants"
	"github.com/KeithCoreDumped/agentbox/internal/homes"
	"github.com/KeithCoreDumped/agentbox/internal/paths"
)

func TestSharedMemoryContract(t *testing.T) {
	n := int64(2 << 30)
	g := grants.Grant{GPU: true}
	for _, mode := range []string{"private", "shareable", "host", "container:other", "none"} {
		c := Info{ShmSize: &n, IpcMode: mode}
		err := validateSharedMemory(c, g)
		if (err == nil) != (mode == "private" || mode == "shareable") {
			t.Fatalf("%s: %v", mode, err)
		}
		if mode == "private" {
			c.HostMounts = []homes.Mount{{Target: "/dev/shm"}}
			if validateSharedMemory(c, g) != nil || len(c.SharedMemoryWarnings(g)) != 1 {
				t.Fatal("mount contract")
			}
		}
	}
	small := int64(64 << 20)
	c := Info{ShmSize: &small, IpcMode: "private"}
	if validateSharedMemory(c, g) == nil || len(c.SharedMemoryWarnings(g)) == 0 {
		t.Fatal("missing mismatch")
	}
	if len(c.SharedMemoryWarnings(grants.Grant{})) != 0 {
		t.Fatal("daemon default warned")
	}
	if w := (Info{}).SharedMemoryWarnings(g); len(w) == 0 || !strings.Contains(w[0], "unknown") {
		t.Fatal(w)
	}
}

func TestShmLifecycle(t *testing.T) {
	root, _, c := gpuFixture(t)
	if c.ShmSize == nil || *c.ShmSize != 2<<30 || c.IpcMode != "private" {
		t.Fatal(c.SharedMemory())
	}
	for _, tc := range []struct {
		grant string
		want  int64
	}{{"gpu=true\nshm_size=\"128m\"", 128 << 20}, {"gpu=true", 2 << 30}, {"gpu=false", 64 << 20}, {"gpu=false\nshm_size=\"256m\"", 256 << 20}} {
		if err := os.WriteFile(grants.FilePath(root, "default"), []byte(fmt.Sprintf("workspace=%q\n%s\n", root, tc.grant)), 0600); err != nil {
			t.Fatal(err)
		}
		if a := Evaluate(root, "default", "img:tag"); !a.Recreate {
			t.Fatalf("grant %q did not request rebuild: %+v", tc.grant, a)
		}
		next, err := Upgrade(root, "default", "img:tag", UpgradeOptions{}, io.Discard)
		if err != nil {
			t.Fatal(err)
		}
		if next.ShmSize == nil || *next.ShmSize != tc.want {
			t.Fatal(next.SharedMemory())
		}
	}
	// Candidate validation also rejects a limit that differs from the grant.
	c, err := Find(c.WorkspaceID())
	if err != nil {
		t.Fatal(err)
	}
	g, _ := grants.Load(root, "default")
	o, err := newCreateOpts(root, "default", c.WorkspaceID(), "img:tag", c.Labels[LabelImageDigest], c.Name, c.Generation(), c.Version(), "snapshot", c.SnapshotImage(), g)
	if err != nil {
		t.Fatal(err)
	}
	o.BaseImage = c.Labels[LabelImage]
	o.BaseDigest = c.Labels[LabelImageDigest]
	o.RunDir = paths.RunDir(c.Name)
	small := int64(64 << 20)
	c.ShmSize = &small
	if err := validateCandidate(*c, o); !isShmError(err) {
		t.Fatalf("expected shared memory error, got %v", err)
	}
}
func TestShmInspect(t *testing.T) {
	cs, e := decodeContainerInspect([]byte(`[{"HostConfig":{"ShmSize":134217728,"IpcMode":"shareable"}},{}]`))
	if e != nil {
		t.Fatal(e)
	}
	if cs[0].ShmSize == nil || *cs[0].ShmSize != 128<<20 || cs[0].IpcMode != "shareable" || cs[1].ShmSize != nil {
		t.Fatal(cs)
	}
}

func TestShmCandidateCleanupRetry(t *testing.T) {
	for _, tc := range []struct {
		mode string
		size int64
	}{{"host", 2 << 30}, {"container:other", 2 << 30}, {"none", 2 << 30}, {"private", 64 << 20}} {
		t.Run(fmt.Sprintf("%s-%d", tc.mode, tc.size), func(t *testing.T) {
			root, id, c := gpuFixture(t)
			g, _ := grants.Load(root, "default")
			o, e := newCreateOpts(root, "default", id, "img:tag", c.Labels[LabelImageDigest], c.Name, c.Generation(), c.Version(), "snapshot", c.SnapshotImage(), g)
			if e != nil {
				t.Fatal(e)
			}
			o.BaseImage = c.Labels[LabelImage]
			o.BaseDigest = c.Labels[LabelImageDigest]
			o.RunDir = paths.RunDir(c.Name)
			file := filepath.Join(filepath.Dir(dockerBin), "json", c.ID)
			data, e := os.ReadFile(file)
			if e != nil {
				t.Fatal(e)
			}
			var doc []map[string]any
			if e = json.Unmarshal(data, &doc); e != nil {
				t.Fatal(e)
			}
			doc[0]["HostConfig"].(map[string]any)["IpcMode"] = tc.mode
			doc[0]["HostConfig"].(map[string]any)["ShmSize"] = tc.size
			data, _ = json.Marshal(doc)
			if e = os.WriteFile(file, data, 0600); e != nil {
				t.Fatal(e)
			}
			if a := Evaluate(root, "default", "img:tag"); a.Recreate {
				t.Fatal("shared memory drift requested automatic recreation")
			}
			st, e := envstate.Load(id)
			if e != nil {
				t.Fatal(e)
			}
			st.Operation = &envstate.Operation{CandidateID: c.ID, CandidateName: c.Name}
			if _, e = ensureCandidate(st, o, io.Discard); !isShmError(e) {
				t.Fatal(e)
			}
			if st.Operation.CandidateID != "" {
				t.Fatal("candidate ID retained")
			}
			saved, e := envstate.Load(id)
			if e != nil || saved.Operation.CandidateID != "" {
				t.Fatal("cleared ID not persisted", e)
			}
			if _, e = os.Stat(file); !os.IsNotExist(e) {
				t.Fatal("candidate not removed", e)
			}
			next, e := ensureCandidate(st, o, io.Discard)
			if e != nil {
				t.Fatal(e)
			}
			if next.ID == c.ID || next.IpcMode != "private" {
				t.Fatal(next)
			}

		})
	}
}
