// Package ui is how tfc2s3 talks to a person: styled status lines, a
// spinner, tables and prompts. On anything that is not a terminal it
// degrades to plain text with no escape codes.
package ui

import (
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/charmbracelet/lipgloss"
	"github.com/mattn/go-isatty"
)

// UI writes human-facing output to one stream, normally stderr, so that
// stdout stays clean for data.
type UI struct {
	out   io.Writer
	tty   bool
	style styles
	mu    sync.Mutex
}

type styles struct {
	accent, bold, dim, ok, warn, fail lipgloss.Style
	box                               lipgloss.Style
}

// New returns a UI writing to out.
func New(out io.Writer) *UI {
	r := lipgloss.NewRenderer(out)
	accent := lipgloss.AdaptiveColor{Light: "#6B3FD4", Dark: "#A98BFF"}
	return &UI{
		out: out,
		tty: IsTerminal(out),
		style: styles{
			accent: r.NewStyle().Foreground(accent).Bold(true),
			bold:   r.NewStyle().Bold(true),
			dim:    r.NewStyle().Foreground(lipgloss.AdaptiveColor{Light: "#6C6F7E", Dark: "#8B8FA3"}),
			ok:     r.NewStyle().Foreground(lipgloss.AdaptiveColor{Light: "#1A7F4B", Dark: "#4ADE80"}),
			warn:   r.NewStyle().Foreground(lipgloss.AdaptiveColor{Light: "#9A6700", Dark: "#FACC15"}),
			fail:   r.NewStyle().Foreground(lipgloss.AdaptiveColor{Light: "#C42B2B", Dark: "#F87171"}),
			box: r.NewStyle().Border(lipgloss.RoundedBorder()).BorderForeground(accent).
				Padding(0, 2).MarginLeft(2),
		},
	}
}

// IsTerminal reports whether w is a terminal.
func IsTerminal(w any) bool {
	f, ok := w.(*os.File)
	return ok && (isatty.IsTerminal(f.Fd()) || isatty.IsCygwinTerminal(f.Fd()))
}

// TTY reports whether the UI is writing to a terminal.
func (u *UI) TTY() bool { return u.tty }

// Bold, Dim and Accent style a fragment for use inside a line.
func (u *UI) Bold(s string) string   { return u.style.bold.Render(s) }
func (u *UI) Dim(s string) string    { return u.style.dim.Render(s) }
func (u *UI) Accent(s string) string { return u.style.accent.Render(s) }

func (u *UI) println(s string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	fmt.Fprintln(u.out, s)
}

// Banner opens a guided session.
func (u *UI) Banner(version string) {
	u.println("")
	u.println("  " + u.style.accent.Render("tfc2s3") + u.style.dim.Render("  Terraform Cloud → S3  ·  "+version))
	u.println("  " + u.style.dim.Render("Copy your Terraform state out of HCP Terraform, one checked file at a time."))
}

// Step announces a numbered stage of the guided flow.
func (u *UI) Step(n, total int, title string) {
	u.println("")
	u.println(fmt.Sprintf("  %s  %s", u.style.accent.Render(fmt.Sprintf("%d/%d", n, total)), u.style.bold.Render(title)))
}

// Blank prints an empty line.
func (u *UI) Blank() { u.println("") }

// OK, Warn, Fail and Info print one status line each.
func (u *UI) OK(format string, a ...any) {
	u.println("  " + u.style.ok.Render("✓") + " " + fmt.Sprintf(format, a...))
}
func (u *UI) Warn(format string, a ...any) {
	u.println("  " + u.style.warn.Render("!") + " " + fmt.Sprintf(format, a...))
}
func (u *UI) Fail(format string, a ...any) {
	u.println("  " + u.style.fail.Render("✗") + " " + fmt.Sprintf(format, a...))
}
func (u *UI) Info(format string, a ...any) {
	u.println("  " + u.style.dim.Render("·") + " " + fmt.Sprintf(format, a...))
}

// Skip prints a line for something deliberately not done.
func (u *UI) Skip(format string, a ...any) {
	u.println("  " + u.style.dim.Render("○ "+fmt.Sprintf(format, a...)))
}

// Hint prints secondary guidance under a status line.
func (u *UI) Hint(format string, a ...any) {
	for _, line := range strings.Split(fmt.Sprintf(format, a...), "\n") {
		u.println("    " + u.style.dim.Render(line))
	}
}

// Answer records the reply to a prompt, which the prompt itself erases.
func (u *UI) Answer(label, value string) {
	u.println("  " + u.style.ok.Render("✓") + " " + u.style.dim.Render(label) + "  " + value)
}

// Pair is one row of a Summary.
type Pair struct{ Key, Value string }

// Summary prints rows of aligned key/value pairs in a box.
func (u *UI) Summary(title string, pairs []Pair) {
	width := 0
	for _, p := range pairs {
		if w := lipgloss.Width(p.Key); w > width {
			width = w
		}
	}
	var b strings.Builder
	if title != "" {
		b.WriteString(u.style.bold.Render(title) + "\n")
	}
	for i, p := range pairs {
		pad := strings.Repeat(" ", width-lipgloss.Width(p.Key))
		b.WriteString(u.style.dim.Render(p.Key) + pad + "  " + p.Value)
		if i < len(pairs)-1 {
			b.WriteString("\n")
		}
	}
	u.println("")
	if !u.tty {
		for _, line := range strings.Split(b.String(), "\n") {
			u.println("  " + line)
		}
		return
	}
	u.println(u.style.box.Render(b.String()))
}

// Code prints a command for the user to copy.
func (u *UI) Code(s string) {
	u.println("    " + u.style.accent.Render("$") + " " + s)
}

// Table writes rows under headers to w with aligned columns. Headers are
// styled when w is a terminal. Columns named in right are right-aligned.
func Table(w io.Writer, headers []string, rows [][]string, right map[int]bool) {
	r := lipgloss.NewRenderer(w)
	head := r.NewStyle().Bold(true).Foreground(lipgloss.AdaptiveColor{Light: "#6C6F7E", Dark: "#8B8FA3"})
	widths := make([]int, len(headers))
	for i, h := range headers {
		widths[i] = lipgloss.Width(h)
	}
	for _, row := range rows {
		for i, c := range row {
			if w := lipgloss.Width(c); i < len(widths) && w > widths[i] {
				widths[i] = w
			}
		}
	}
	line := func(cells []string, style *lipgloss.Style) string {
		var b strings.Builder
		for i, c := range cells {
			pad := strings.Repeat(" ", widths[i]-lipgloss.Width(c))
			text := c
			if style != nil {
				text = style.Render(c)
			}
			if right[i] {
				b.WriteString(pad + text)
			} else if i == len(cells)-1 {
				b.WriteString(text)
			} else {
				b.WriteString(text + pad)
			}
			if i < len(cells)-1 {
				b.WriteString("  ")
			}
		}
		return b.String()
	}
	fmt.Fprintln(w, line(headers, &head))
	for _, row := range rows {
		fmt.Fprintln(w, line(row, nil))
	}
}

var frames = []string{"⠋", "⠙", "⠹", "⠸", "⠼", "⠴", "⠦", "⠧", "⠇", "⠏"}

// Spinner is an in-place activity line. Lines printed through Line while
// it runs appear above it.
type Spinner struct {
	u     *UI
	mu    sync.Mutex
	title string
	stop  chan struct{}
	done  chan struct{}
}

// Spin starts a spinner. On a non-terminal it prints nothing and only
// passes lines through.
func (u *UI) Spin(title string) *Spinner {
	s := &Spinner{u: u, title: title, stop: make(chan struct{}), done: make(chan struct{})}
	if !u.tty {
		close(s.done)
		return s
	}
	go func() {
		defer close(s.done)
		t := time.NewTicker(80 * time.Millisecond)
		defer t.Stop()
		for i := 0; ; i++ {
			s.mu.Lock()
			u.mu.Lock()
			fmt.Fprintf(u.out, "\r\033[K  %s %s", u.style.accent.Render(frames[i%len(frames)]), s.title)
			u.mu.Unlock()
			s.mu.Unlock()
			select {
			case <-s.stop:
				u.mu.Lock()
				fmt.Fprint(u.out, "\r\033[K")
				u.mu.Unlock()
				return
			case <-t.C:
			}
		}
	}()
	return s
}

// Title changes the spinner's text.
func (s *Spinner) Title(title string) {
	s.mu.Lock()
	s.title = title
	s.mu.Unlock()
}

// Line prints a finished line above the spinner.
func (s *Spinner) Line(line string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.u.mu.Lock()
	defer s.u.mu.Unlock()
	if s.u.tty {
		fmt.Fprint(s.u.out, "\r\033[K")
	}
	fmt.Fprintln(s.u.out, line)
}

// Stop removes the spinner.
func (s *Spinner) Stop() {
	select {
	case <-s.done:
		return
	default:
	}
	close(s.stop)
	<-s.done
}

// Do runs fn behind a spinner.
func (u *UI) Do(title string, fn func() error) error {
	s := u.Spin(title)
	defer s.Stop()
	return fn()
}

// Mark returns the status glyphs, styled, for callers that build their
// own lines.
func (u *UI) Mark(kind string) string {
	switch kind {
	case "ok":
		return u.style.ok.Render("✓")
	case "fail":
		return u.style.fail.Render("✗")
	case "warn":
		return u.style.warn.Render("!")
	default:
		return u.style.dim.Render("○")
	}
}

// Bytes formats a size for people.
func Bytes(n int) string {
	switch {
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1f kB", float64(n)/(1<<10))
	}
	return fmt.Sprintf("%d B", n)
}
