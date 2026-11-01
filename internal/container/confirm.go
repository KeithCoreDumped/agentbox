package container

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"strings"
)

// Prompt is one y/N confirmation a maintenance command needs before it
// acts (plan 261102-container-replacement §2.2). Summary and Items
// describe what will happen; Question is asked with "[y/N]" appended.
type Prompt struct {
	// Kind classifies the prompt: "shadow", "components", "cross-epoch",
	// "old-containers" or "reset".
	Kind      string
	Workspace string
	Summary   string
	Items     []string
	Question  string
}

// Key identifies a prompt so an `--all` run can confirm a summary once and
// recognise the same prompt when each workspace is executed.
func (p Prompt) Key() string {
	return p.Kind + "\x00" + p.Workspace + "\x00" + p.Summary + "\x00" + strings.Join(p.Items, "\x00")
}

// Text renders the prompt without the trailing question.
func (p Prompt) Text() string {
	var b strings.Builder
	b.WriteString(p.Summary)
	b.WriteByte('\n')
	for _, it := range p.Items {
		b.WriteString("  ")
		b.WriteString(it)
		b.WriteByte('\n')
	}
	return b.String()
}

// ConfirmFunc asks the user one prompt and reports the answer.
type ConfirmFunc func(Prompt) (bool, error)

// Options are shared by ApplyGrant, Upgrade and Reset.
type Options struct {
	// Yes accepts every confirmation (--yes).
	Yes bool
	// Confirm asks interactively. nil means non-interactive: any needed
	// confirmation fails with *ConfirmationRequiredError (exit 2).
	Confirm ConfirmFunc
}

// ErrDeclined is returned when the user answers no; nothing was changed
// by the step that asked.
var ErrDeclined = errors.New("cancelled; nothing was changed")

// ConfirmationRequiredError reports a confirmation that could not be asked
// because there is no terminal and --yes was not given. The CLI exits 2
// and prints Prompt.
type ConfirmationRequiredError struct {
	Prompt Prompt
}

func (e *ConfirmationRequiredError) Error() string {
	return strings.TrimRight(e.Prompt.Text(), "\n") + "\nconfirmation required: rerun in a terminal or pass --yes"
}

func (o Options) confirm(p Prompt) error {
	if o.Yes {
		return nil
	}
	if o.Confirm == nil {
		return &ConfirmationRequiredError{Prompt: p}
	}
	ok, err := o.Confirm(p)
	if err != nil {
		return err
	}
	if !ok {
		return ErrDeclined
	}
	return nil
}

// PromptConfirm returns a ConfirmFunc that writes the prompt to out and
// reads one answer line from in. Only "y" and "yes" (any case) accept;
// EOF and anything else decline.
func PromptConfirm(in io.Reader, out io.Writer) ConfirmFunc {
	r := bufio.NewReader(in)
	return func(p Prompt) (bool, error) {
		fmt.Fprint(out, p.Text())
		fmt.Fprintf(out, "%s [y/N] ", p.Question)
		line, err := r.ReadString('\n')
		if err != nil && line == "" {
			fmt.Fprintln(out)
			return false, nil
		}
		switch strings.ToLower(strings.TrimSpace(line)) {
		case "y", "yes":
			return true, nil
		}
		return false, nil
	}
}

// AcceptKeys returns a ConfirmFunc that accepts prompts whose Key is in
// keys (already confirmed in an `--all` summary) and defers every other
// prompt to next (nil: non-interactive).
func AcceptKeys(keys map[string]bool, next ConfirmFunc) ConfirmFunc {
	return func(p Prompt) (bool, error) {
		if keys[p.Key()] {
			return true, nil
		}
		if next == nil {
			return false, &ConfirmationRequiredError{Prompt: p}
		}
		return next(p)
	}
}
