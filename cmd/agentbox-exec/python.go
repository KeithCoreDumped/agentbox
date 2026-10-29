//go:build darwin || linux

package main

import (
	"errors"
	"fmt"
	"strings"

	"github.com/KeithCoreDumped/agentbox/internal/linkagent"
)

// pythonCommand recognizes `uv python install|upgrade|uninstall` in a uv = true
// container. The subcommand is the first two non-option arguments; any option,
// before or after it, is refused rather than forwarded. Other commands, and
// forms whose leading option takes a value (`uv --directory d python ...`), are
// not recognized and run container uv against the read-only directory.
func pythonCommand(args []string) (q linkagent.PythonRequest, handled bool, err error) {
	var words []string
	options := false
	for _, a := range args {
		if strings.HasPrefix(a, "-") {
			options = true
		} else {
			words = append(words, a)
		}
	}
	if len(words) < 2 || words[0] != "python" {
		return q, false, nil
	}
	switch words[1] {
	case "install", "upgrade":
	case "uninstall":
		return q, true, errors.New("`uv python uninstall` is refused in the container: interpreters belong to the host and host venvs may use them; run it on the host")
	default:
		return q, false, nil
	}
	if options {
		return q, true, fmt.Errorf("`uv python %s` runs on the host and takes no options; run `uv python %s <version>...`", words[1], words[1])
	}
	q = linkagent.PythonRequest{Op: words[1], Versions: words[2:]}
	return q, true, linkagent.ValidatePythonRequest(q)
}
