// Package prompt implements the interaction conventions shared by every
// destructive or optional step (plan 261102-cli-workspace-unit §4):
// English questions ending in "[y/N]", default N, answers read from the
// controlling terminal, and exit code 2 when there is no terminal and
// the caller did not pass --yes.
package prompt

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"strings"

	"golang.org/x/term"
)

// ExitNoTTY is the exit code when confirmation is required but there is
// no terminal and --yes was not given.
const ExitNoTTY = 2

// Interactive reports whether questions can be asked: stderr (where
// questions go) is a terminal and the controlling terminal can be opened
// for the answer. stdin is not required, so commands that read an
// archive from stdin can still ask. Tests replace it.
var Interactive = func() bool {
	if !term.IsTerminal(int(os.Stderr.Fd())) {
		return false
	}
	f, err := os.Open("/dev/tty")
	if err != nil {
		return false
	}
	f.Close()
	return true
}

// openAnswers returns the reader answers come from. Tests replace it.
var openAnswers = func() (io.ReadCloser, error) { return os.Open("/dev/tty") }

// SetAnswersForTest makes Interactive report true and feeds answers
// (one per line) to Ask. The returned function restores the defaults.
func SetAnswersForTest(answers string) (restore func()) {
	oldI, oldO := Interactive, openAnswers
	r := strings.NewReader(answers)
	Interactive = func() bool { return true }
	openAnswers = func() (io.ReadCloser, error) { return io.NopCloser(r), nil }
	return func() { Interactive, openAnswers = oldI, oldO }
}

// SetNonInteractiveForTest makes Interactive report false.
func SetNonInteractiveForTest() (restore func()) {
	old := Interactive
	Interactive = func() bool { return false }
	return func() { Interactive = old }
}

// Ask prints "question [y/N] " to w and reads one line from the
// terminal. Only y/yes (any case) is a yes; EOF, errors and anything
// else are no. Callers check Interactive first.
func Ask(w io.Writer, question string) bool {
	fmt.Fprintf(w, "%s [y/N] ", question)
	r, err := openAnswers()
	if err != nil {
		fmt.Fprintln(w)
		return false
	}
	defer r.Close()
	line, err := readLine(r)
	if err != nil && line == "" {
		fmt.Fprintln(w)
		return false
	}
	switch strings.ToLower(strings.TrimSpace(line)) {
	case "y", "yes":
		return true
	}
	return false
}

// readLine reads up to a newline byte by byte so a shared reader (tests
// feeding several answers) is not over-consumed by buffering.
func readLine(r io.Reader) (string, error) {
	if br, ok := r.(*bufio.Reader); ok {
		return br.ReadString('\n')
	}
	var b strings.Builder
	buf := make([]byte, 1)
	for {
		n, err := r.Read(buf)
		if n == 1 {
			if buf[0] == '\n' {
				return b.String(), nil
			}
			b.WriteByte(buf[0])
		}
		if err != nil {
			return b.String(), err
		}
	}
}

// Refuse reports that confirmation needs --yes: it lists the actions on
// w and returns ExitNoTTY.
func Refuse(w io.Writer, command string, actions []string) int {
	fmt.Fprintf(w, "Agentbox: %s needs confirmation and there is no terminal; rerun with --yes to proceed\n", command)
	if len(actions) > 0 {
		fmt.Fprintln(w, "Would:")
		for _, a := range actions {
			fmt.Fprintln(w, "  "+a)
		}
	}
	return ExitNoTTY
}

// Result is the outcome of Confirm.
type Result int

const (
	// Yes means proceed (answered y, or --yes).
	Yes Result = iota
	// No means the user answered N (or nothing).
	No
	// NoTTY means confirmation was impossible; the caller exits ExitNoTTY.
	NoTTY
)

// Confirm applies the §4 rules: yes proceeds without asking; with a
// terminal the question is asked; without one the actions are listed via
// Refuse. Questions and listings go to w (stderr: stdout stays for the
// command's own output).
func Confirm(w io.Writer, yes bool, command, question string, actions []string) Result {
	if yes {
		return Yes
	}
	if !Interactive() {
		Refuse(w, command, actions)
		return NoTTY
	}
	if Ask(w, question) {
		return Yes
	}
	return No
}
