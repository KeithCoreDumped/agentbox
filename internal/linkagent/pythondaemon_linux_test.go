//go:build linux

package linkagent

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDaemonPythonInstallAdmissionUpdateAndAudit(t *testing.T) {
	daemonState(t)
	r, root := fixture(t)
	r.reg.ContainerName = "python-fixture"
	py := filepath.Join(root, "python")
	os.Mkdir(py, 0o755)
	uv := filepath.Join(root, "uv")
	write(t, uv, "#!/bin/sh\necho \"run $* into $UV_PYTHON_INSTALL_DIR proxy=$HTTPS_PROXY\"\necho progress >&2\n[ \"$3\" = 3.12 ] || exit 4\n", 0o755)
	r.reg.Python = PythonConfig{Dir: py, HostDir: py, UV: uv, Env: []string{"HTTPS_PROXY=http://user:proxy-secret@p1"}}
	if e := Ensure(r.reg); e != nil {
		t.Fatal(e)
	}
	sock := filepath.Join(r.reg.RunDir, SocketName)
	link, e := Dial(sock)
	if e != nil {
		t.Fatal(e)
	}
	defer link.Close()
	install := func(q PythonRequest) (int, string, string) {
		t.Helper()
		var out, errb strings.Builder
		code, e := InstallPython(sock, q, &out, &errb)
		if e != nil {
			t.Fatal(e)
		}
		return code, out.String(), errb.String()
	}
	code, out, errs := install(PythonRequest{Op: "install", Versions: []string{"3.12"}})
	if code != 0 || out != "run python install 3.12 into "+py+" proxy=http://user:proxy-secret@p1\n" || !strings.Contains(errs, "progress\n") {
		t.Fatalf("%d %q %q", code, out, errs)
	}
	// Each managed call re-registers the host environment in place; link
	// streams of running uv sessions survive.
	r.reg.Python.Env = []string{"HTTPS_PROXY=http://p2"}
	if e = Ensure(r.reg); e != nil {
		t.Fatal(e)
	}
	if e = link.Ping(); e != nil {
		t.Fatal("python update replaced the endpoint", e)
	}
	if _, out, _ = install(PythonRequest{Op: "upgrade", Versions: []string{"3.12"}}); !strings.Contains(out, "proxy=http://p2") {
		t.Fatal(out)
	}
	if code, _, _ = install(PythonRequest{Op: "install", Versions: []string{"3.13"}}); code != 4 {
		t.Fatal("exit code not forwarded", code)
	}
	if code, _, errs = install(PythonRequest{Op: "install", Versions: []string{"--force"}}); code == 0 || !strings.Contains(errs, "unsupported Python version") {
		t.Fatal(code, errs)
	}
	r.reg.Python.HostDir = filepath.Join(root, "elsewhere")
	if e = Ensure(r.reg); e != nil {
		t.Fatal(e)
	}
	if code, out, errs = install(PythonRequest{Op: "install", Versions: []string{"3.12"}}); code == 0 || out != "" || !strings.Contains(errs, "agentbox upgrade --rebuild") {
		t.Fatal("changed host directory admitted", code, out, errs)
	}
	// Doctor's registration carries no Python settings and still matches.
	diag := r.reg
	diag.Python = PythonConfig{}
	notes, e := Inspect(diag)
	if e != nil {
		t.Fatal(e)
	}
	failures := 0
	for _, n := range notes {
		if strings.HasPrefix(n, "recent interpreter install failure: ") {
			failures++
		}
	}
	if failures != 3 {
		t.Fatalf("want 3 audited failures: %q", notes)
	}
	b, _ := os.ReadFile(logPath())
	if strings.Count(string(b), "python-install") != 5 || !strings.Contains(string(b), `container="python-fixture" python-install op="install" versions=["3.12"] exit=0 `) {
		t.Fatalf("audit log:\n%s", b)
	}
	// Registered values can hold proxy credentials; the agent never logs them.
	if strings.Contains(string(b), "proxy-secret") {
		t.Fatalf("audit log leaks registered environment:\n%s", b)
	}
}
