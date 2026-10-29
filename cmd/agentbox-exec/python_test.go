//go:build darwin || linux

package main

import (
	"strings"
	"testing"
)

func TestPythonCommandRecognition(t *testing.T) {
	for _, c := range []struct {
		args     []string
		handled  bool
		op       string
		versions string
		errText  string
	}{
		{[]string{"python", "install", "3.12"}, true, "install", "3.12", ""},
		{[]string{"python", "upgrade", "3.12", "cpython-3.13.1-linux-x86_64-gnu"}, true, "upgrade", "3.12 cpython-3.13.1-linux-x86_64-gnu", ""},
		{[]string{"python", "uninstall", "3.12"}, true, "", "", "run it on the host"},
		{[]string{"python", "install"}, true, "", "", "explicitly"},
		{[]string{"python", "install", "3.10", "3.11", "3.12", "3.13", "3.14"}, true, "", "", "at most 4"},
		{[]string{"python", "install", "--default", "3.12"}, true, "", "", "takes no options"},
		{[]string{"-q", "python", "install", "3.12"}, true, "", "", "takes no options"},
		{[]string{"python", "install", "--mirror=https://x", "3.12"}, true, "", "", "takes no options"},
		{[]string{"python", "install", "/opt/cpython.tar.gz"}, true, "", "", "unsupported Python version"},
		{[]string{"python", "install", "https://example.com/cpython.tar.gz"}, true, "", "", "unsupported Python version"},
		{[]string{"python", "list"}, false, "", "", ""},
		{[]string{"python", "find", "3.12"}, false, "", "", ""},
		{[]string{"pip", "install", "python"}, false, "", "", ""},
		{[]string{"venv", "--python", "3.12"}, false, "", "", ""},
		{[]string{"--directory", "d", "python", "install", "3.12"}, false, "", "", ""},
		{nil, false, "", "", ""},
	} {
		q, handled, err := pythonCommand(c.args)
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
		if err != nil || q.Op != c.op || strings.Join(q.Versions, " ") != c.versions {
			t.Errorf("%q: %+v %v", c.args, q, err)
		}
	}
}
