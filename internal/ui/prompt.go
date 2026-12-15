package ui

import (
	"errors"
	"io"
	"os"

	"github.com/charmbracelet/huh"
	"github.com/charmbracelet/x/term"
)

// ErrAborted is returned when the user cancels a prompt (Ctrl-C or Esc).
var ErrAborted = errors.New("cancelled")

// Option is one choice of a Select or MultiSelect.
type Option struct {
	Label string
	Value string
}

// Prompter asks the user questions. The terminal implementation comes
// from NewPrompter; tests supply a scripted one.
type Prompter interface {
	Input(title, description, placeholder, initial string, validate func(string) error) (string, error)
	Secret(title, description string, validate func(string) error) (string, error)
	Select(title, description string, options []Option, initial string) (string, error)
	MultiSelect(title, description string, options []Option) ([]string, error)
	Confirm(title, description string, initial bool) (bool, error)
}

type terminal struct {
	in         io.Reader
	out        io.Writer
	accessible bool
}

// NewPrompter returns a Prompter that reads from in and draws on out.
// With TERM=dumb or ACCESSIBLE set it falls back to plain line-by-line
// questions that work with screen readers and without cursor control.
func NewPrompter(in io.Reader, out io.Writer) Prompter {
	return &terminal{
		in:         in,
		out:        out,
		accessible: os.Getenv("ACCESSIBLE") != "" || os.Getenv("TERM") == "dumb",
	}
}

func (t *terminal) run(field huh.Field) error {
	err := huh.NewForm(huh.NewGroup(field)).
		WithTheme(huh.ThemeCharm()).
		WithWidth(t.width()).
		WithAccessible(t.accessible).
		WithInput(t.in).
		WithOutput(t.out).
		Run()
	if errors.Is(err, huh.ErrUserAborted) {
		return ErrAborted
	}
	return err
}

// width picks a form width from the terminal, within sane bounds. A
// terminal that reports no size (some CI shells and multiplexers) gets 80
// columns rather than a zero-width form.
func (t *terminal) width() int {
	w := 80
	if f, ok := t.out.(*os.File); ok {
		if cols, _, err := term.GetSize(f.Fd()); err == nil && cols > 0 {
			w = cols - 2
		}
	}
	switch {
	case w < 40:
		return 40
	case w > 100:
		return 100
	}
	return w
}

func (t *terminal) Input(title, description, placeholder, initial string, validate func(string) error) (string, error) {
	v := initial
	f := huh.NewInput().Title(title).Description(description).Placeholder(placeholder).Value(&v)
	if validate != nil {
		f = f.Validate(validate)
	}
	return v, t.run(f)
}

func (t *terminal) Secret(title, description string, validate func(string) error) (string, error) {
	var v string
	f := huh.NewInput().Title(title).Description(description).EchoMode(huh.EchoModePassword).Value(&v)
	if validate != nil {
		f = f.Validate(validate)
	}
	return v, t.run(f)
}

func huhOptions(options []Option) []huh.Option[string] {
	out := make([]huh.Option[string], len(options))
	for i, o := range options {
		out[i] = huh.NewOption(o.Label, o.Value)
	}
	return out
}

func height(n int) int {
	if n > 12 {
		return 14
	}
	return n + 2
}

func (t *terminal) Select(title, description string, options []Option, initial string) (string, error) {
	v := initial
	f := huh.NewSelect[string]().Title(title).Description(description).
		Options(huhOptions(options)...).Value(&v)
	if len(options) > 12 {
		f = f.Height(height(len(options)))
	}
	return v, t.run(f)
}

func (t *terminal) MultiSelect(title, description string, options []Option) ([]string, error) {
	var v []string
	f := huh.NewMultiSelect[string]().Title(title).Description(description).
		Options(huhOptions(options)...).Filterable(true).Value(&v).
		Validate(func(sel []string) error {
			if len(sel) == 0 {
				return errors.New("choose at least one (space to select)")
			}
			return nil
		})
	if len(options) > 12 {
		f = f.Height(height(len(options)))
	}
	return v, t.run(f)
}

func (t *terminal) Confirm(title, description string, initial bool) (bool, error) {
	v := initial
	f := huh.NewConfirm().Title(title).Description(description).Value(&v)
	return v, t.run(f)
}
