package container

import (
	"errors"
	"strings"
	"testing"

	"github.com/KeithCoreDumped/agentbox/internal/uvcache"
)

func TestPythonInstallConfigUsesHostStateOnly(t *testing.T) {
	oldUV, oldDir := hostUV, resolveUVPython
	t.Cleanup(func() { hostUV, resolveUVPython = oldUV, oldDir })
	hostUV = func() string { return "/host/bin/uv" }
	resolveUVPython = func() (string, error) { return "/h/.local/share/uv/python", nil }
	c := Info{Labels: map[string]string{uvcache.Label: "true", uvcache.PythonLabel: "/h/.local/share/uv/python"}}
	env := []string{"HTTPS_PROXY=http://proxy", "UV_PYTHON_INSTALL_DIR=/x", "UV_INDEX_URL=https://idx", "UV_PYTHON_INSTALL_MIRROR=https://m"}
	p := pythonInstallConfig(c, env)
	if p.Dir != "/h/.local/share/uv/python" || p.HostDir != p.Dir || p.UV != "/host/bin/uv" || p.Problem != "" ||
		strings.Join(p.Env, " ") != "HTTPS_PROXY=http://proxy UV_PYTHON_INSTALL_MIRROR=https://m" {
		t.Fatalf("%+v", p)
	}
	resolveUVPython = func() (string, error) { return "/opt/other", nil }
	if p = pythonInstallConfig(c, env); p.HostDir != "/opt/other" || p.Dir == p.HostDir {
		t.Fatalf("host change not registered: %+v", p)
	}
	resolveUVPython = func() (string, error) { return "", errors.New("uv failed") }
	if p = pythonInstallConfig(c, env); p.Problem != "uv failed" {
		t.Fatalf("%+v", p)
	}
	hostUV = func() string { return "" }
	if p = pythonInstallConfig(c, env); p.Problem != "host uv not found" {
		t.Fatalf("%+v", p)
	}
	// A container created before the label never resolves host state.
	resolveUVPython = func() (string, error) { t.Fatal("resolved for unlabeled container"); return "", nil }
	if p = pythonInstallConfig(Info{Labels: map[string]string{uvcache.Label: "true"}}, env); p.Dir != "" || p.UV != "" {
		t.Fatalf("%+v", p)
	}
}
