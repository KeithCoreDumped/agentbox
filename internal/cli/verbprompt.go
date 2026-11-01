package cli

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"

	"golang.org/x/term"

	"github.com/KeithCoreDumped/agentbox/internal/prompt"
)

// Editor helpers for `config edit` and `grant edit`.

// verbInteractive reports whether stdin and stdout are terminals, which
// the editor needs; tests replace it.
var verbInteractive = func() bool {
	return term.IsTerminal(int(os.Stdin.Fd())) && term.IsTerminal(int(os.Stdout.Fd()))
}

// confirmVerb asks question with a [y/N] suffix on stderr (plan
// 261102-cli-workspace-unit §4). Edit has already required a terminal.
func confirmVerb(question string, stderr io.Writer) bool {
	return prompt.Ask(stderr, question)
}

// editorCommand picks $EDITOR, then $VISUAL, then vi.
func editorCommand() (string, error) {
	for _, name := range []string{"EDITOR", "VISUAL"} {
		if v := strings.TrimSpace(os.Getenv(name)); v != "" {
			return v, nil
		}
	}
	if _, err := exec.LookPath("vi"); err != nil {
		return "", errors.New("no editor: set $EDITOR or $VISUAL, or install vi")
	}
	return "vi", nil
}

// runEditor opens path in the editor attached to the terminal. The editor
// value may carry arguments (for example "code -w"), so it runs through sh.
// Tests replace it.
var runEditor = func(path string) error {
	editor, err := editorCommand()
	if err != nil {
		return err
	}
	cmd := exec.Command("/bin/sh", "-c", editor+` "$1"`, "sh", path)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("editor %s: %w", editor, err)
	}
	return nil
}

// requireTerminal refuses edit without a terminal (exit 2), pointing at the
// path command instead.
func requireTerminal(pathCmd string, stderr io.Writer) bool {
	if verbInteractive() {
		return true
	}
	fmt.Fprintf(stderr, "Agentbox: edit needs a terminal; get the file path with `%s` and edit it directly\n", pathCmd)
	return false
}

// editFile runs the editor on path. It returns the content before and
// after, and a non-zero exit code when editing could not proceed.
func editFile(path string, stderr io.Writer) (before, after []byte, code int) {
	before, err := os.ReadFile(path)
	if err != nil {
		fmt.Fprintf(stderr, "Agentbox: %v\n", err)
		return nil, nil, 1
	}
	if err := runEditor(path); err != nil {
		fmt.Fprintf(stderr, "Agentbox: %v\n", err)
		return nil, nil, 1
	}
	after, err = os.ReadFile(path)
	if err != nil {
		fmt.Fprintf(stderr, "Agentbox: %v\n", err)
		return nil, nil, 1
	}
	return before, after, 0
}
