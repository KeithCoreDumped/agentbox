package linkagent

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPythonRequestValidation(t *testing.T) {
	for _, v := range []string{"3.12", "3.12.13", "cpython-3.12", "cpython-3.12.13", "cpython-3.12.13-linux-x86_64-gnu", "cpython-3.13.1+freethreaded-linux-aarch64-gnu", "3.9"} {
		if !ValidPythonVersion(v) {
			t.Errorf("rejected %q", v)
		}
	}
	for _, v := range []string{"", "3", "2.7", "python3.12", "pypy-3.10", "3.12.13a1", "-3.12", "--force", "--install-dir=/tmp", "/opt/python", "./3.12", "../3.12",
		"https://example.com/cpython.tar.gz", "file:///x", "3.12 3.13", "3.12\n", "cpython-3.12.13-linux-x86_64-gnu/../x", "cpython-3.12.13-macos-aarch64-none"} {
		if ValidPythonVersion(v) {
			t.Errorf("accepted %q", v)
		}
	}
	ok := PythonRequest{Op: "install", Versions: []string{"3.12"}}
	if err := ValidatePythonRequest(ok); err != nil {
		t.Fatal(err)
	}
	for _, q := range []PythonRequest{
		{Op: "uninstall", Versions: []string{"3.12"}},
		{Op: "find", Versions: []string{"3.12"}},
		{Op: "install"},
		{Op: "upgrade", Versions: []string{}},
		{Op: "install", Versions: []string{"3.10", "3.11", "3.12", "3.13", "3.14"}},
		{Op: "install", Versions: []string{"3.12", "--default"}},
	} {
		if ValidatePythonRequest(q) == nil {
			t.Errorf("accepted %+v", q)
		}
	}
	if ValidatePythonRequest(PythonRequest{Op: "upgrade", Versions: []string{"3.10", "3.11", "3.12", "3.13"}}) != nil {
		t.Error("four versions rejected")
	}
}

func TestPythonEnvWhitelist(t *testing.T) {
	env := PythonEnv([]string{"HTTPS_PROXY=http://proxy:3128", "no_proxy=localhost", "UV_PYTHON_INSTALL_MIRROR=https://mirror/x", "UV_PYTHON_INSTALL_DIR=/elsewhere",
		"UV_INDEX_URL=https://idx", "UV_PYTHON=3.8", "PATH=/host/bin:/usr/bin", "HOME=/h", "SSL_CERT_FILE=/h/ca.pem", "LD_PRELOAD=/x.so", "HTTP_PROXY=", "XDG_CONFIG_HOME=/h/.config", "ALL_PROXY=a\nb"})
	want := []string{"HOME=/h", "HTTPS_PROXY=http://proxy:3128", "PATH=/host/bin:/usr/bin", "SSL_CERT_FILE=/h/ca.pem", "UV_PYTHON_INSTALL_MIRROR=https://mirror/x", "XDG_CONFIG_HOME=/h/.config", "no_proxy=localhost"}
	if strings.Join(env, "|") != strings.Join(want, "|") {
		t.Fatalf("got %q", env)
	}
	// The agent's own environment is never used; only registered values are.
	t.Setenv("HTTP_PROXY", "http://agent-start-env")
	t.Setenv("UV_PYTHON", "3.8")
	t.Setenv("HOME", "/agent-home")
	got := strings.Join(installEnv(PythonConfig{Dir: "/py", Env: append(env, "LD_PRELOAD=/x.so")}), "\n")
	if strings.Contains(got, "agent-start-env") || strings.Contains(got, "UV_PYTHON=") || strings.Contains(got, "LD_PRELOAD") || strings.Contains(got, "/elsewhere") || strings.Contains(got, "/agent-home") ||
		!strings.Contains(got, "UV_PYTHON_INSTALL_DIR=/py") || !strings.Contains(got, "HTTPS_PROXY=http://proxy:3128") || !strings.Contains(got, "PATH=/host/bin:/usr/bin") || !strings.Contains(got, "HOME=/h\n") {
		t.Fatalf("install env:\n%s", got)
	}
	if !strings.HasSuffix(got, "UV_PYTHON_INSTALL_DIR=/py") {
		t.Fatal("install dir is not the label path")
	}
	// Without registered HOME and PATH: the agent user's home and a fixed PATH.
	got = strings.Join(installEnv(PythonConfig{Dir: "/py"}), "\n")
	if got != "PATH=/usr/local/bin:/usr/bin:/bin\nHOME=/agent-home\nUV_PYTHON_INSTALL_DIR=/py" {
		t.Fatalf("fallback install env:\n%s", got)
	}
}

func TestPythonAdmission(t *testing.T) {
	dir := t.TempDir()
	uv := filepath.Join(dir, "uv")
	os.WriteFile(uv, nil, 0o755)
	py := filepath.Join(dir, "python")
	os.Mkdir(py, 0o755)
	good := PythonConfig{Dir: py, HostDir: py, UV: uv}
	if err := CheckPythonConfig(good); err != nil {
		t.Fatal(err)
	}
	for name, p := range map[string]PythonConfig{
		"no label":     {HostDir: py, UV: uv},
		"changed host": {Dir: py, HostDir: "/other", UV: uv},
		"problem":      {Dir: py, HostDir: py, UV: uv, Problem: "host uv not found"},
		"relative uv":  {Dir: py, HostDir: py, UV: "uv"},
		"missing dir":  {Dir: py + "-gone", HostDir: py + "-gone", UV: uv},
	} {
		err := CheckPythonConfig(p)
		if err == nil {
			t.Errorf("%s admitted", name)
		} else if name == "no label" || name == "changed host" || name == "missing dir" {
			if !strings.Contains(err.Error(), "agentbox upgrade --rebuild") {
				t.Errorf("%s: %v", name, err)
			}
		}
	}
}
