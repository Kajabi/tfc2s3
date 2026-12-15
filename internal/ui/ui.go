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
	"github.com/charmbracelet/x/ansi"
	"github.com/charmbracelet/x/term"
	"github.com/mattn/go-isatty"
	"github.com/muesli/termenv"
)

// UI writes human-facing output to one stream, normally stderr, so that
// stdout stays clean for data.
type UI struct {
	out   io.Writer
	r     *lipgloss.Renderer
	tty   bool
	style styles
	mu    sync.Mutex
	// spinner is the spinner on screen, if any, so that Notice can reach it.
	spinner *Spinner
}

type styles struct {
	accent, bold, dim, ok, warn, fail lipgloss.Style
	box                               lipgloss.Style
}

// New returns a UI writing to out.
func New(out io.Writer) *UI {
	r := Renderer(out)
	accent := lipgloss.AdaptiveColor{Light: "#6B3FD4", Dark: "#A98BFF"}
	if plain {
		lipgloss.SetColorProfile(termenv.Ascii)
	}
	return &UI{
		out: out,
		r:   r,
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

// plain is set once color has been turned off for the whole process.
var plain = os.Getenv("NO_COLOR") != ""

// Renderer returns a lipgloss renderer for w that honors NO_COLOR and
// NoColor.
func Renderer(w io.Writer) *lipgloss.Renderer {
	r := lipgloss.NewRenderer(w)
	if plain {
		r.SetColorProfile(termenv.Ascii)
	}
	return r
}

// NoColor turns color and text styling off everywhere, prompts included.
// Layout, glyphs and animation are unaffected.
func (u *UI) NoColor() {
	plain = true
	u.r.SetColorProfile(termenv.Ascii)
	lipgloss.SetColorProfile(termenv.Ascii)
}

// Width is the width of the terminal w writes to, or 0 when w is not a
// terminal or its size is unknown.
func Width(w any) int {
	f, ok := w.(*os.File)
	if !ok || !IsTerminal(f) {
		return 0
	}
	cols, _, err := term.GetSize(f.Fd())
	if err != nil || cols <= 0 {
		return 0
	}
	return cols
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
func (u *UI) Yellow(s string) string { return u.style.warn.Render(s) }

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

// Rows prints aligned key/value lines, each behind mark.
func (u *UI) Rows(mark string, pairs []Pair) {
	width := 0
	for _, p := range pairs {
		width = max(width, lipgloss.Width(p.Key))
	}
	for _, p := range pairs {
		u.println("  " + mark + " " + u.style.bold.Render(p.Key) + strings.Repeat(" ", width-lipgloss.Width(p.Key)) + "  " + p.Value)
	}
}

// Block prints lines of code or configuration, indented, to copy.
func (u *UI) Block(text string) {
	for _, line := range strings.Split(text, "\n") {
		u.println("      " + u.style.accent.Render(line))
	}
}

// Code prints a command for the user to copy.
func (u *UI) Code(s string) {
	u.println("    " + u.style.accent.Render("$") + " " + s)
}

// TableOpts adjust how Table draws.
type TableOpts struct {
	// Right names the columns to right-align.
	Right map[int]bool
	// Warn, when set, picks the cells to draw in the warning color.
	Warn func(col int, cell string) bool
	// MaxWidth shortens the last column so that lines fit in this many
	// cells. Zero means no limit.
	MaxWidth int
}

// Table writes rows under headers to w with aligned columns. When w is a
// terminal, headers are styled and placeholder cells ("-") are dimmed.
func Table(w io.Writer, headers []string, rows [][]string, opts TableOpts) {
	r := Renderer(w)
	gray := lipgloss.AdaptiveColor{Light: "#6C6F7E", Dark: "#8B8FA3"}
	head := r.NewStyle().Bold(true).Foreground(gray)
	dim := r.NewStyle().Foreground(gray)
	warn := r.NewStyle().Foreground(lipgloss.AdaptiveColor{Light: "#9A6700", Dark: "#FACC15"})

	last := len(headers) - 1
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
	// Room left for the last column once the others are drawn.
	room := 0
	if opts.MaxWidth > 0 && last > 0 {
		used := 2 * last
		for _, w := range widths[:last] {
			used += w
		}
		if room = opts.MaxWidth - used; room < 12 {
			room = 0 // too narrow to help: let the terminal wrap
		}
	}
	line := func(cells []string, header bool) string {
		var b strings.Builder
		for i, c := range cells {
			if i == last && room > 0 {
				c = ansi.Truncate(c, room, "…")
			}
			pad := ""
			if i < len(widths) {
				pad = strings.Repeat(" ", max(0, widths[i]-lipgloss.Width(c)))
			}
			text := c
			switch {
			case header:
				text = head.Render(c)
			case c == "-":
				text = dim.Render(c)
			case opts.Warn != nil && opts.Warn(i, c):
				text = warn.Render(c)
			}
			if opts.Right[i] {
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
	fmt.Fprintln(w, line(headers, true))
	for _, row := range rows {
		fmt.Fprintln(w, line(row, false))
	}
}

var frames = []string{"⠋", "⠙", "⠹", "⠸", "⠼", "⠴", "⠦", "⠧", "⠇", "⠏"}

// Spinner is an in-place activity line. Lines printed through Line while
// it runs appear above it.
type Spinner struct {
	u     *UI
	mu    sync.Mutex
	title string
	// note is a passing remark shown after the title until noteUntil.
	note      string
	noteUntil time.Time
	stop      chan struct{}
	done      chan struct{}
}

// Spin starts a spinner. On a non-terminal it prints nothing and only
// passes lines through.
func (u *UI) Spin(title string) *Spinner {
	s := &Spinner{u: u, title: title, stop: make(chan struct{}), done: make(chan struct{})}
	if !u.tty {
		close(s.done)
		return s
	}
	u.mu.Lock()
	u.spinner = s
	u.mu.Unlock()
	go func() {
		defer close(s.done)
		t := time.NewTicker(80 * time.Millisecond)
		defer t.Stop()
		for i := 0; ; i++ {
			s.mu.Lock()
			line := fmt.Sprintf("  %s %s", u.style.accent.Render(frames[i%len(frames)]), s.title)
			if s.note != "" && time.Now().Before(s.noteUntil) {
				line += "  " + u.style.warn.Render(s.note)
			}
			u.mu.Lock()
			fmt.Fprint(u.out, "\r\033[K"+line)
			u.mu.Unlock()
			s.mu.Unlock()
			select {
			case <-s.stop:
				u.mu.Lock()
				fmt.Fprint(u.out, "\r\033[K")
				if u.spinner == s {
					u.spinner = nil
				}
				u.mu.Unlock()
				return
			case <-t.C:
			}
		}
	}()
	return s
}

// Notice shows a passing remark beside the spinner on screen for d, for
// example that a rate limit is being waited out. Without a spinner it
// does nothing.
func (u *UI) Notice(text string, d time.Duration) {
	u.mu.Lock()
	s := u.spinner
	u.mu.Unlock()
	if s == nil {
		return
	}
	s.mu.Lock()
	s.note, s.noteUntil = text, time.Now().Add(d)
	s.mu.Unlock()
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

// Plural returns "1 thing" or "n things".
func Plural(n int, thing string) string {
	if n == 1 {
		return "1 " + thing
	}
	return fmt.Sprintf("%d %ss", n, thing)
}

// Duration formats an elapsed time for people: 0.4s, 12s, 3m05s.
func Duration(d time.Duration) string {
	switch {
	case d < 10*time.Second:
		return fmt.Sprintf("%.1fs", d.Seconds())
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()+0.5))
	}
	d = d.Round(time.Second)
	return fmt.Sprintf("%dm%02ds", int(d.Minutes()), int(d.Seconds())%60)
}
