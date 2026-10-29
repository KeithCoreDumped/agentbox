//go:build darwin || linux

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// isolatePythonEnv keeps the developer's environment and files out of
// version-file discovery.
func isolatePythonEnv(t *testing.T) string {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"UV_PYTHON", "UV_WORKING_DIR", "UV_PROJECT", "UV_NO_CONFIG"} {
		t.Setenv(k, "")
	}
	t.Setenv("HOME", filepath.Join(root, "home"))
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Chdir(root)
	return root
}

func TestPythonCommandRecognition(t *testing.T) {
	isolatePythonEnv(t)
	for _, c := range []struct {
		args     []string
		handled  bool
		versions string
		errText  string
	}{
		{[]string{"python", "install", "3.12"}, true, "3.12", ""},
		{[]string{"python", "upgrade", "3.12", "cpython-3.13.1-linux-x86_64-gnu"}, true, "3.12 cpython-3.13.1-linux-x86_64-gnu", ""},
		{[]string{"python", "install", "3.10", "3.11", "3.12", "3.13", "3.14"}, true, "", "at most 4"},
		{[]string{"python", "install", "/opt/cpython.tar.gz"}, true, "", "unsupported Python version"},
		{[]string{"python", "install", "https://example.com/cpython.tar.gz"}, true, "", "unsupported Python version"},
		{[]string{"python", "install", "--", "--force"}, true, "", "unsupported Python version"},

		// Output options anywhere are accepted and not forwarded.
		{[]string{"-q", "python", "install", "3.12"}, true, "3.12", ""},
		{[]string{"-qq", "python", "-v", "install", "--no-progress", "3.12"}, true, "3.12", ""},
		{[]string{"--color", "never", "python", "install", "3.12", "--color=always", "--quiet", "--verbose", "--no-color"}, true, "3.12", ""},
		{[]string{"python", "install", "--color", "never", "3.12"}, true, "3.12", ""},
		// --directory and --project only locate a version file.
		{[]string{"--directory", "d", "python", "install", "3.12"}, true, "3.12", ""},
		{[]string{"--directory=d", "--project", "p", "python", "upgrade", "3.12"}, true, "3.12", ""},
		{[]string{"python", "install", "3.12", "--project", "p"}, true, "3.12", ""},

		// Options that change what host uv writes, its source or configuration.
		{[]string{"python", "install", "--default", "3.12"}, true, "", "refuses --default"},
		{[]string{"python", "install", "-f", "3.12"}, true, "", "refuses -f"},
		{[]string{"python", "install", "3.12", "--force"}, true, "", "refuses --force"},
		{[]string{"python", "install", "--reinstall", "3.12"}, true, "", "refuses --reinstall"},
		{[]string{"python", "install", "-qr", "3.12"}, true, "", "refuses -r"},
		{[]string{"python", "install", "-U", "3.12"}, true, "", "refuses -U"},
		{[]string{"python", "install", "-i", "/tmp/x", "3.12"}, true, "", "refuses -i"},
		{[]string{"python", "install", "--install-dir=/tmp/x", "3.12"}, true, "", "refuses --install-dir"},
		{[]string{"python", "install", "--no-bin", "3.12"}, true, "", "refuses --no-bin"},
		{[]string{"python", "install", "--mirror=https://x", "3.12"}, true, "", "download source"},
		{[]string{"python", "install", "--pypy-mirror", "https://x", "3.12"}, true, "", "refuses --pypy-mirror"},
		{[]string{"python", "upgrade", "--python-downloads-json-url", "https://x", "3.12"}, true, "", "refuses --python-downloads-json-url"},
		{[]string{"--cache-dir", "/c", "python", "install", "3.12"}, true, "", "refuses --cache-dir"},
		{[]string{"--config-file", "/c/uv.toml", "python", "install", "3.12"}, true, "", "configuration"},
		{[]string{"--offline", "python", "install", "3.12"}, true, "", "refuses --offline"},
		{[]string{"python", "--no-config", "install", "3.12"}, true, "", "refuses --no-config"},
		{[]string{"--native-tls", "python", "install", "3.12"}, true, "", "refuses --native-tls"},
		{[]string{"--allow-insecure-host", "h", "python", "install", "3.12"}, true, "", "refuses --allow-insecure-host"},
		{[]string{"--python-preference", "only-system", "python", "install", "3.12"}, true, "", "refuses --python-preference"},
		{[]string{"--preview", "python", "install", "3.12"}, true, "", "refuses --preview"},
		{[]string{"python", "install", "-n", "3.12"}, true, "", "refuses -n"},
		// Unknown options are refused, including flags given a value.
		{[]string{"python", "install", "--frobnicate", "3.12"}, true, "", "unrecognized option --frobnicate"},
		{[]string{"python", "install", "-x", "3.12"}, true, "", "unrecognized option -x"},
		{[]string{"python", "install", "--quiet=1", "3.12"}, true, "", "unrecognized option --quiet"},
		{[]string{"--frobnicate", "python", "install", "3.12"}, true, "", "unrecognized option"},
		{[]string{"python", "install", "3.12", "--color"}, true, "", "unrecognized option --color"},
		// An unknown option that may take a value still finds the subcommand.
		{[]string{"--frobnicate", "value", "python", "install", "3.12"}, true, "", "unrecognized option --frobnicate"},

		// upgrade without versions acts on every host interpreter.
		{[]string{"python", "upgrade"}, true, "", "every host interpreter"},
		{[]string{"-q", "python", "upgrade", "--directory", "d"}, true, "", "every host interpreter"},

		// uninstall is refused whatever precedes or follows it.
		{[]string{"python", "uninstall", "3.12"}, true, "", "run it on the host"},
		{[]string{"--directory", "d", "-q", "python", "uninstall", "--all"}, true, "", "run it on the host"},
		{[]string{"--frobnicate", "python", "uninstall", "3.12"}, true, "", "run it on the host"},

		// Help, other subcommands and uvx-style commands run container uv.
		{[]string{"python", "install", "--help"}, false, "", ""},
		{[]string{"python", "install", "-h"}, false, "", ""},
		{[]string{"help", "python", "install"}, false, "", ""},
		{[]string{"python", "list"}, false, "", ""},
		{[]string{"python", "find", "3.12"}, false, "", ""},
		{[]string{"python", "pin", "3.12"}, false, "", ""},
		{[]string{"--directory", "d", "python", "dir"}, false, "", ""},
		{[]string{"pip", "install", "python"}, false, "", ""},
		{[]string{"venv", "--python", "3.12"}, false, "", ""},
		{[]string{"run", "python", "install"}, false, "", ""},
		{[]string{"--frobnicate", "run", "python", "install"}, false, "", ""},
		{[]string{"tool", "run", "python", "install"}, false, "", ""},
		{[]string{"-q", "--", "python", "install", "3.12"}, true, "3.12", ""},
		{nil, false, "", ""},
	} {
		q, _, handled, err := pythonCommand(c.args)
		if handled != c.handled {
			t.Errorf("%q handled=%v", c.args, handled)
			continue
		}
		if c.errText != "" {
			if err == nil || !strings.Contains(err.Error(), c.errText) {
				t.Errorf("%q: %v", c.args, err)
			}
			continue
		}
		if !handled {
			continue
		}
		op := "install"
		if strings.Contains(strings.Join(c.args, " "), "upgrade") {
			op = "upgrade"
		}
		if err != nil || strings.Join(q.Versions, " ") != c.versions || q.Op != op {
			t.Errorf("%q: %+v %v", c.args, q, err)
		}
	}
}

func TestPythonInstallVersionFile(t *testing.T) {
	root := isolatePythonEnv(t)
	write := func(p, s string) {
		t.Helper()
		os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.WriteFile(p, []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	install := func(args ...string) ([]string, string, error) {
		t.Helper()
		q, from, handled, err := pythonCommand(append([]string{"python", "install"}, args...))
		if !handled {
			t.Fatalf("%q not handled", args)
		}
		return q.Versions, from, err
	}

	// No version file anywhere: host uv would install the latest Python.
	if _, _, err := install(); err == nil || !strings.Contains(err.Error(), "name the version") {
		t.Fatalf("no version file: %v", err)
	}

	proj := filepath.Join(root, "proj")
	write(filepath.Join(proj, ".python-version"), "# pinned\n\n  3.12  \n3.13\n")
	os.MkdirAll(filepath.Join(proj, "src", "pkg"), 0o755)
	t.Chdir(filepath.Join(proj, "src", "pkg"))
	v, from, err := install()
	if err != nil || strings.Join(v, " ") != "3.12 3.13" || from != filepath.Join(proj, ".python-version") {
		t.Fatalf("ancestor .python-version: %q %q %v", v, from, err)
	}
	// .python-versions wins within a directory; the nearest directory wins.
	write(filepath.Join(proj, ".python-versions"), "3.11\n")
	if v, from, _ = install("-q"); strings.Join(v, " ") != "3.11" || !strings.HasSuffix(from, ".python-versions") {
		t.Fatalf(".python-versions preference: %q %q", v, from)
	}
	write(filepath.Join(proj, "src", ".python-version"), "cpython-3.10.19-linux-x86_64-gnu\n")
	if v, _, _ = install(); strings.Join(v, " ") != "cpython-3.10.19-linux-x86_64-gnu" {
		t.Fatalf("nearest file: %q", v)
	}

	// --directory and --project (and UV_WORKING_DIR, UV_PROJECT) move the start.
	t.Chdir(root)
	other := filepath.Join(root, "other")
	write(filepath.Join(other, ".python-version"), "3.9\n")
	if v, _, _ = install("--directory", "proj"); strings.Join(v, " ") != "3.11" {
		t.Fatalf("--directory: %q", v)
	}
	if v, _, _ = install("--directory", "proj", "--project", "../other"); strings.Join(v, " ") != "3.9" {
		t.Fatalf("--project relative to --directory: %q", v)
	}
	if _, _, handled, err := pythonCommand([]string{"--project=" + other, "python", "install"}); !handled || err != nil {
		t.Fatal(err)
	}
	t.Setenv("UV_PROJECT", "other")
	if v, _, _ = install(); strings.Join(v, " ") != "3.9" {
		t.Fatalf("UV_PROJECT: %q", v)
	}
	t.Setenv("UV_PROJECT", "")
	t.Setenv("UV_WORKING_DIR", other)
	if v, _, _ = install(); strings.Join(v, " ") != "3.9" {
		t.Fatalf("UV_WORKING_DIR: %q", v)
	}
	t.Setenv("UV_WORKING_DIR", "")

	// Every listed version is validated; errors name the file.
	write(filepath.Join(other, ".python-version"), "3.12\n>=3.11\n")
	if _, _, err = install("--directory", other); err == nil || !strings.Contains(err.Error(), filepath.Join(other, ".python-version")) || !strings.Contains(err.Error(), "unsupported Python version") {
		t.Fatalf("invalid version in file: %v", err)
	}
	write(filepath.Join(other, ".python-version"), "3.9\n3.10\n3.11\n3.12\n3.13\n")
	if _, _, err = install("--directory", other); err == nil || !strings.Contains(err.Error(), "at most 4") {
		t.Fatalf("too many versions in file: %v", err)
	}
	write(filepath.Join(other, ".python-version"), "# none\n\n")
	if _, _, err = install("--directory", other); err == nil || !strings.Contains(err.Error(), "lists no Python version") {
		t.Fatalf("empty file: %v", err)
	}

	// UV_PYTHON takes precedence over version files, as in uv.
	t.Setenv("UV_PYTHON", "3.8")
	if v, from, _ = install("--directory", "proj"); strings.Join(v, " ") != "3.8" || from != "UV_PYTHON" {
		t.Fatalf("UV_PYTHON: %q %q", v, from)
	}
	t.Setenv("UV_PYTHON", "3.12 3.13")
	if _, _, err = install(); err == nil || !strings.Contains(err.Error(), "UV_PYTHON") {
		t.Fatalf("invalid UV_PYTHON: %v", err)
	}
	t.Setenv("UV_PYTHON", "")
	// Explicit versions ignore version files and UV_PYTHON.
	if v, from, _ = install("--directory", "proj", "3.14"); strings.Join(v, " ") != "3.14" || from != "" {
		t.Fatalf("explicit: %q %q", v, from)
	}

	// The user-level file in uv's configuration directory is the last resort.
	empty := filepath.Join(root, "empty")
	os.MkdirAll(empty, 0o755)
	t.Chdir(empty)
	write(filepath.Join(root, "home", ".config", "uv", ".python-version"), "3.12\n")
	if v, from, _ = install(); strings.Join(v, " ") != "3.12" || from != filepath.Join(root, "home", ".config", "uv", ".python-version") {
		t.Fatalf("user-level file: %q %q", v, from)
	}
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(root, "xdg"))
	write(filepath.Join(root, "xdg", "uv", ".python-versions"), "3.13\n")
	if v, _, _ = install(); strings.Join(v, " ") != "3.13" {
		t.Fatalf("XDG_CONFIG_HOME file: %q", v)
	}
	t.Setenv("UV_NO_CONFIG", "1")
	if _, _, err = install(); err == nil {
		t.Fatal("UV_NO_CONFIG must skip the user-level file")
	}
}
