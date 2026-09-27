package container

import (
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
	cs, err := CheckShadow(old, g, "/ws", "/run", "/home/a", exists)
	if err != nil || len(cs) != 0 {
		t.Fatalf("conflicts = %+v, %v", cs, err)
	}
}

func TestCheckShadowCoversHomeIsUnsafe(t *testing.T) {
	old := []LiveMount{{Type: "volume", Source: homes.VolumeName, Destination: "/home/a"}}
	g := grants.Grant{Mounts: []grants.Mount{{Path: "/home/a/secret", Mode: grants.MountModeRW}}}
	exists := func(string) (bool, error) { return false, nil }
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
