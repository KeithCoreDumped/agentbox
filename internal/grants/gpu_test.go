package grants

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestGPUParse(t *testing.T) {
	old := hostOS
	t.Cleanup(func() { hostOS = old })
	for _, osName := range []string{"linux", "darwin", "windows"} {
		hostOS = osName
		for _, value := range []string{"", "gpu = false\n", "gpu = true\n"} {
			g, err := Parse([]byte("workspace = \""+testWorkspace+"\"\n"+value), testWorkspace)
			enabled := strings.Contains(value, "true")
			if enabled && osName != "linux" {
				if err == nil || !strings.Contains(err.Error(), "Linux") {
					t.Fatalf("%s %s: %v", osName, value, err)
				}
			} else if err != nil || g.GPU != enabled || g.Empty() == enabled {
				t.Fatalf("%s %s: %+v, %v", osName, value, g, err)
			}
		}
	}
	hostOS = "linux"
	// The injection method moved to config.toml; alpha grants get a pointer.
	for _, value := range []string{`"toolkit"`, `"cdi"`} {
		_, err := Parse([]byte("workspace = \""+testWorkspace+"\"\ngpu = "+value+"\n"), testWorkspace)
		if err == nil || !strings.Contains(err.Error(), "[gpu] inject") {
			t.Fatalf("%s: %v", value, err)
		}
	}
	hostOS = "linux"
	for _, value := range []string{"1", "\"true\"", "\"all\"", "\"\"", "[true]", "{}"} {
		_, err := Parse([]byte("workspace = \""+testWorkspace+"\"\ngpu = "+value), testWorkspace)
		if err == nil || !strings.Contains(err.Error(), "gpu") {
			t.Fatalf("%s: %v", value, err)
		}
	}
	for _, table := range []string{"mount", "device"} {
		_, err := Parse([]byte("workspace = \""+testWorkspace+"\"\n[["+table+"]]\npath=\"/unused\"\ngpu=true"), testWorkspace)
		if err == nil || !strings.Contains(err.Error(), "移到所有表之前") {
			t.Fatalf("%s: %v", table, err)
		}
	}
}

func TestGPUDigestCompatibilityGolden(t *testing.T) {
	for _, tc := range []struct {
		g    Grant
		want string
	}{
		{Grant{}, "2d27fbdf4e8ca207afbfa388ca9172fbcc6c70e534af2476b3b704f87debadcf"},
		{Grant{Network: "proxy"}, "ddd15497d4b16409d51a84c1024689db9d07a7bd2a1a370853ec14e6d8b74758"},
		{Grant{Mounts: []Mount{{Path: "/data/b", Mode: "rw"}, {Path: "/data/a", Mode: "ro"}}, Devices: []Device{{Path: "/dev/ttyUSB0", GID: 20}}}, "a03156569567f91f7cb9950968f1d4768118457c35f48c9086dc00e9332ac7c3"},
		{Grant{Network: "proxy", GPU: true}, "7bba3b6e3ebf4bbd8f8ec8d4b3fec47365e1529348da10d6bb97abddb3c87f39"},
	} {
		if got := Digest(tc.g); got != tc.want {
			t.Errorf("Digest(%+v)=%s, want %s", tc.g, got, tc.want)
		}
		if tc.g.GPU {
			// The host injection method never enters the digest.
			cdi := tc.g
			cdi.GPUCDI = true
			if Digest(cdi) != tc.want {
				t.Fatal("CDI changed digest")
			}
		}
		if !tc.g.GPU {
			enabled := tc.g
			enabled.GPU = true
			if Digest(enabled) == tc.want {
				t.Fatal("enabled GPU did not change digest")
			}
		}
	}
}

func TestGPUSnapshotCompatibility(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, SnapshotName), []byte(`{"digest":"old","mounts":[]}`), 0600); err != nil {
		t.Fatal(err)
	}
	s, err := ReadSnapshot(dir)
	if err != nil || s.GPU {
		t.Fatalf("old snapshot: %+v, %v", s, err)
	}
	for _, enabled := range []bool{false, true} {
		if err := WriteSnapshot(dir, Grant{GPU: enabled}); err != nil {
			t.Fatal(err)
		}
		data, err := os.ReadFile(filepath.Join(dir, SnapshotName))
		if err != nil {
			t.Fatal(err)
		}
		var raw map[string]any
		if err := json.Unmarshal(data, &raw); err != nil {
			t.Fatal(err)
		}
		if raw["gpu"] != enabled {
			t.Fatalf("snapshot GPU not recorded: %s", data)
		}
		s, err = ReadSnapshot(dir)
		if err != nil || s.GPU != enabled {
			t.Fatalf("roundtrip: %+v, %v", s, err)
		}
	}
}

func TestGPUTemplateAndSummary(t *testing.T) {
	text := Template(testWorkspace, "linux")
	if strings.Index(text, "# gpu = true") < 0 || strings.Index(text, "# gpu = true") > strings.Index(text, "# [[mount]]") {
		t.Fatal("GPU example must precede tables")
	}
	if strings.Contains(Template(testWorkspace, "darwin"), "# gpu = true") {
		t.Fatal("non-Linux GPU example")
	}
	old := hostOS
	hostOS = "linux"
	t.Cleanup(func() { hostOS = old })
	path := filepath.Join(t.TempDir(), "grant.toml")
	if err := os.WriteFile(path, []byte("workspace = \""+testWorkspace+"\"\ngpu = true\n"), 0600); err != nil {
		t.Fatal(err)
	}
	s := Summary(path, testWorkspace)
	if s.Err != nil || !s.Grant.GPU || s.Digest != Digest(Grant{GPU: true}) {
		t.Fatalf("summary: %+v", s)
	}
}

func TestNVIDIADevicePathsRejectedBeforeStat(t *testing.T) {
	for _, path := range []string{"/dev/nvidia0", "/dev/nvidiactl", "/dev/nvidia-uvm", "/dev/nvidia-caps/nvidia-cap1"} {
		_, err := validateDevice(deviceTOML{Path: path})
		if err == nil || !strings.Contains(err.Error(), "remove its [[device]]") || !strings.Contains(err.Error(), "gpu = true before all tables") {
			t.Fatalf("%s: %v", path, err)
		}
	}
}

func TestLoadNetworkSkipsResourceChecks(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	if network, err := LoadNetwork(testWorkspace, "default"); err != nil || network != "" {
		t.Fatalf("missing file: %q, %v", network, err)
	}
	path := FilePath(testWorkspace, "default")
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	for _, network := range []string{"default", "proxy"} {
		doc := "workspace = \"" + testWorkspace + "\"\nnetwork = \"" + network + "\"\n[[mount]]\npath = \"/nonexistent/agentbox-gone\"\n"
		if err := os.WriteFile(path, []byte(doc), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := Load(testWorkspace, "default"); err == nil {
			t.Fatal("Load accepted missing mount")
		}
		if got, err := LoadNetwork(testWorkspace, "default"); err != nil || got != network {
			t.Fatalf("network %q, %v", got, err)
		}
	}
	for _, body := range []string{"network = \"unknown\"\n", "[[mount]]\nnetwork = \"proxy\"\n"} {
		if err := os.WriteFile(path, []byte("workspace = \""+testWorkspace+"\"\n"+body), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadNetwork(testWorkspace, "default"); err == nil {
			t.Fatal("invalid network accepted")
		}
	}
}

func TestGPULoadReadsInjectFromConfig(t *testing.T) {
	t.Cleanup(SetHostOSForTest("linux"))
	ws := t.TempDir()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", "")
	path := FilePath(ws, "default")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		gpu, inject string
		cdi         bool
		fail        bool
	}{{"true", "cdi", true, false}, {"true", "toolkit", false, false}, {"false", "cdi", false, false}, {"true", "bogus", false, true}} {
		restore := SetGPUInjectForTest(tc.inject)
		if err := os.WriteFile(path, []byte("workspace = \""+ws+"\"\ngpu = "+tc.gpu+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		g, err := Load(ws, "default")
		restore()
		if tc.fail != (err != nil) || err == nil && g.GPUCDI != tc.cdi {
			t.Fatalf("%+v: %+v, %v", tc, g, err)
		}
	}
}
