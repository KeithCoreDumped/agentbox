package container

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/KeithCoreDumped/agentbox/internal/grants"
	"github.com/KeithCoreDumped/agentbox/internal/homes"
	"github.com/KeithCoreDumped/agentbox/internal/paths"
)

func TestCheckShadowNewMountHidesFiles(t *testing.T) {
	old := []LiveMount{
		{Type: "bind", Source: "/ws", Destination: "/ws"},
		{Type: "bind", Source: "/run", Destination: paths.GuestRunDir},
		{Type: "volume", Source: homes.VolumeName, Destination: "/home/a"},
	}
	g := grants.Grant{Mounts: []grants.Mount{{Path: "/opt/tools", Mode: grants.MountModeRO}}}
	exists := func(p string) (bool, error) { return p == "/opt/tools", nil }
	old = append(old, toolMounts("/home/a")...)
	cs, err := CheckShadow(old, g, "/ws", "/run", "/home/a", exists)
	if err != nil {
		t.Fatal(err)
	}
	if len(cs) != 1 || !strings.Contains(cs[0].Reason, "hide") {
		t.Fatalf("conflicts = %+v", cs)
	}
}

func TestCheckShadowUnchangedMountOK(t *testing.T) {
	old := []LiveMount{
		{Type: "bind", Source: "/ws", Destination: "/ws"},
		{Type: "bind", Source: "/run", Destination: paths.GuestRunDir},
		{Type: "volume", Source: homes.VolumeName, Destination: "/home/a"},
		{Type: "bind", Source: "/opt/tools", Destination: "/opt/tools"},
	}
	g := grants.Grant{Mounts: []grants.Mount{{Path: "/opt/tools", Mode: grants.MountModeRO}}}
	exists := func(p string) (bool, error) { return true, nil }
	old = append(old, toolMounts("/home/a")...)
	cs, err := CheckShadow(old, g, "/ws", "/run", "/home/a", exists)
	if err != nil || len(cs) != 0 {
		t.Fatalf("conflicts = %+v, %v", cs, err)
	}
}

func TestCheckShadowCoversHomeIsUnsafe(t *testing.T) {
	old := []LiveMount{{Type: "volume", Source: homes.VolumeName, Destination: "/home/a"}}
	g := grants.Grant{Mounts: []grants.Mount{{Path: "/home/a/secret", Mode: grants.MountModeRW}}}
	exists := func(string) (bool, error) { return false, nil }
	old = append(old, toolMounts("/home/a")...)
	cs, err := CheckShadow(old, g, "/ws", "/run", "/home/a", exists)
	if err != nil {
		t.Fatal(err)
	}
	if len(cs) == 0 || !isUnsafeShadow(cs[0]) {
		t.Fatalf("want unsafe HOME cover, got %+v", cs)
	}
}

func TestCheckShadowParentHidesChild(t *testing.T) {
	old := []LiveMount{
		{Type: "bind", Source: "/opt/tools/bin", Destination: "/opt/tools/bin"},
		{Type: "volume", Source: homes.VolumeName, Destination: "/home/a"},
		{Type: "bind", Source: "/ws", Destination: "/ws"},
		{Type: "bind", Source: "/run", Destination: paths.GuestRunDir},
	}
	g := grants.Grant{Mounts: []grants.Mount{{Path: "/opt/tools", Mode: grants.MountModeRO}}}
	exists := func(string) (bool, error) { return false, nil }
	old = append(old, toolMounts("/home/a")...)
	cs, err := CheckShadow(old, g, "/ws", "/run", "/home/a", exists)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, c := range cs {
		if strings.Contains(c.Reason, "parent mount") {
			found = true
		}
	}
	if !found {
		t.Fatalf("want parent overlap, got %+v", cs)
	}
}

func TestCheckShadowInspectedWorkspaceHome(t *testing.T) {
	for _, volumeName := range []string{homes.VolumeName, ""} {
		t.Run("name="+volumeName, func(t *testing.T) {
			old := liveMounts([]inspectLiveMount{
				{Type: "volume", Name: volumeName, Source: "/var/lib/docker/volumes/agentbox-homes-v1/_data", Destination: "/home/user"},
				{Type: "bind", Source: "/home/user/tools", Destination: "/home/user/tools"},
				{Type: "bind", Source: "/home/user/src/demo-app", Destination: "/home/user/src/demo-app"},
				{Type: "bind", Source: "/run/old", Destination: paths.GuestRunDir},
			}, []inspectMount{{Type: "volume", Source: homes.VolumeName, Target: "/home/user"}})
			g := grants.Grant{Mounts: []grants.Mount{{Path: "/home/user/tools", Mode: grants.MountModeRO}}}
			old = append(old, toolMounts("/home/a")...)
			old = append(old, toolMounts("/home/user")...)
			cs, err := CheckShadow(old, g, "/home/user/src/demo-app", "/run/old", "/home/user", func(string) (bool, error) { return true, nil })
			if err != nil || len(cs) != 0 {
				t.Fatalf("unchanged HOME and nested binds: conflicts = %+v, %v", cs, err)
			}
		})
	}
}

func TestCheckShadowChangedVolumeStillConflicts(t *testing.T) {
	old := liveMounts([]inspectLiveMount{
		{Type: "volume", Name: "other-home", Source: "/var/lib/docker/volumes/other-home/_data", Destination: "/home/a"},
	}, nil)
	old = append(old, toolMounts("/home/a")...)
	cs, err := CheckShadow(old, grants.Grant{}, "/ws", "/run", "/home/a", func(p string) (bool, error) { return p == "/home/a", nil })
	if err != nil || len(cs) != 1 || cs[0].OldSource != "other-home" {
		t.Fatalf("changed HOME: conflicts = %+v, %v", cs, err)
	}
}

func TestCheckShadowChangedParentPreservesRemountedChild(t *testing.T) {
	old := []LiveMount{
		{Type: "bind", Source: "/old-tools", Destination: "/opt/tools"},
		{Type: "bind", Source: "/opt/tools/bin", Destination: "/opt/tools/bin"},
	}
	g := grants.Grant{Mounts: []grants.Mount{
		{Path: "/opt/tools", Mode: grants.MountModeRO},
		{Path: "/opt/tools/bin", Mode: grants.MountModeRO},
	}}
	old = append(old, toolMounts("/home/a")...)
	cs, err := CheckShadow(old, g, "/ws", "/run", "/home/a", func(p string) (bool, error) { return p == "/opt/tools", nil })
	if err != nil || len(cs) != 1 || cs[0].Path != "/opt/tools" {
		t.Fatalf("only changed parent should conflict: %+v, %v", cs, err)
	}
}

func TestHasContentScriptIgnoresEmptyDirectories(t *testing.T) {
	r := t.TempDir()
	os.Mkdir(filepath.Join(r, "empty"), 0o755)
	os.Mkdir(filepath.Join(r, "full"), 0o755)
	os.WriteFile(filepath.Join(r, "full", "f"), nil, 0o600)
	os.WriteFile(filepath.Join(r, "file"), nil, 0o600)
	os.Symlink("missing", filepath.Join(r, "dangling"))
	for name, want := range map[string]bool{"missing": false, "empty": false, "full": true, "file": true, "dangling": true} {
		err := exec.Command("sh", "-c", hasContentScript, "sh", filepath.Join(r, name)).Run()
		if got := err == nil; got != want {
			t.Fatalf("%s: content=%v, want %v (%v)", name, got, want, err)
		}
	}
}
