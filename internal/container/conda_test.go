package container

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/KeithCoreDumped/agentbox/internal/grants"
	"github.com/KeithCoreDumped/agentbox/internal/pkgcfg"
	"github.com/KeithCoreDumped/agentbox/internal/testutil"
)

func TestCreateArgsRevokesCondaSnapshotMetadata(t *testing.T) {
	fakeDocker(t, "#!/bin/sh\nexit 0\n")
	args, err := createArgs(createOpts{Name: "fixture", Root: "/ws", Home: "/home/test", ImageTag: "base", SnapshotID: "snapshot"})
	if err != nil {
		t.Fatal(err)
	}
	label, unset := false, false
	for i, arg := range args {
		if i+1 < len(args) && arg == "--label" && args[i+1] == pkgcfg.CondaLabel+"=" {
			label = true
		}
		if i+1 < len(args) && arg == "--env" && args[i+1] == "CONDARC" {
			unset = true
		}
	}
	if !label || !unset {
		t.Fatalf("snapshot must explicitly clear both conda label and env: %v", args)
	}
	env := withoutClearedEnv([]string{"HOME=/home/test", "CONDARC=/host/config", "PATH=/bin", "CONDARC"})
	if strings.Join(env, ";") != "HOME=/home/test;PATH=/bin" {
		t.Fatalf("host conda config leaked to Docker: %v", env)
	}
}

// Docker applies repeated --label flags in order, so the conda label from
// DockerArgs must come after the generic empty value that revokes snapshot
// metadata.
func TestCreateArgsMountsCondaAndOverridesLabel(t *testing.T) {
	fakeDocker(t, "#!/bin/sh\nexit 0\n")
	info := &pkgcfg.CondaInfo{Prefix: "/opt/conda", PkgsDirs: []string{"/data/pkgs"}, Mounts: []pkgcfg.MountIdentity{{Path: "/opt/conda"}, {Path: "/data/pkgs"}}}
	args, err := createArgs(createOpts{Name: "fixture", Root: "/ws", Home: "/home/test", ImageTag: "base", Grant: grants.Grant{Conda: true}, Conda: info})
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(args, "\x00")
	for _, want := range []string{
		"--mount\x00type=bind,src=/opt/conda,dst=/opt/conda,readonly",
		"--mount\x00type=bind,src=/data/pkgs,dst=/data/pkgs,readonly",
		"--env\x00CONDARC=/run/agentbox/ro/config/condarc",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("missing %q in %v", want, args)
		}
	}
	empty, recorded := -1, -1
	for i, arg := range args {
		if i+1 >= len(args) {
			break
		}
		if arg == "--env" && args[i+1] == "CONDARC" {
			t.Fatalf("conda container must not clear CONDARC: %v", args)
		}
		if arg == "--label" && args[i+1] == pkgcfg.CondaLabel+"=" {
			empty = i
		}
		if arg == "--label" && args[i+1] == pkgcfg.CondaLabel+"="+info.Label() {
			recorded = i
		}
	}
	if empty < 0 || recorded < empty {
		t.Fatalf("recorded conda label must follow the empty label (later --label wins): %d %d", empty, recorded)
	}
	parsed, err := pkgcfg.ParseCondaLabel(info.Label())
	if err != nil || parsed.Prefix != "/opt/conda" || len(parsed.Mounts) != 2 {
		t.Fatalf("%+v %v", parsed, err)
	}
}

func TestDetectCondaRejectsOverlapWithPlannedMounts(t *testing.T) {
	fake := func(prefix string) {
		exe := filepath.Join(prefix, "condabin", "conda")
		if err := os.MkdirAll(filepath.Dir(exe), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(exe, []byte("#!/bin/sh\necho '{\"pkgs_dirs\":[]}'\n"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	ws := testutil.CanonicalTempDir(t)
	inside := filepath.Join(ws, "env")
	outside := filepath.Join(testutil.CanonicalTempDir(t), "miniforge3")
	fake(inside)
	fake(outside)
	if _, err := detectConda(grants.Grant{Conda: true, CondaPrefix: inside}, ws, "/run/x", "/home/test"); err == nil || !strings.Contains(err.Error(), "overlaps") {
		t.Fatalf("conda prefix inside the workspace accepted: %v", err)
	}
	info, err := detectConda(grants.Grant{Conda: true, CondaPrefix: outside}, ws, "/run/x", "/home/test")
	if err != nil || info.Prefix != outside {
		t.Fatalf("%+v %v", info, err)
	}
}
