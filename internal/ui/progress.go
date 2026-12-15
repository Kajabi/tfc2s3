package ui

import (
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/charmbracelet/x/ansi"
)

const barWidth = 24

// Progress is an in-place progress line for a known number of items: a
// bar, a count, what is being worked on right now, and the time so far.
// Lines for finished items are printed above it. On a terminal that
// supports it, the terminal's own progress indicator (tab or taskbar) is
// driven too.
type Progress struct {
	u     *UI
	mu    sync.Mutex
	verb  string
	total int
	done  int
	fails int
	// active is what is in flight, oldest first.
	active    []string
	note      string
	noteUntil time.Time
	start     time.Time
	native    bool
	lastOSC   string
	stop      chan struct{}
	finished  chan struct{}
}

// Progress starts a progress line for total items. On a non-terminal it
// draws nothing and only passes finished lines through.
func (u *UI) Progress(verb string, total int) *Progress {
	p := &Progress{
		u: u, verb: verb, total: total, start: time.Now(),
		native: u.tty && nativeProgress(os.Getenv),
		stop:   make(chan struct{}), finished: make(chan struct{}),
	}
	if !u.tty {
		close(p.finished)
		return p
	}
	go func() {
		defer close(p.finished)
		t := time.NewTicker(80 * time.Millisecond)
		defer t.Stop()
		for i := 0; ; i++ {
			p.mu.Lock()
			line, osc := p.render(i), p.osc()
			u.mu.Lock()
			if osc != p.lastOSC {
				fmt.Fprint(u.out, osc)
				p.lastOSC = osc
			}
			fmt.Fprint(u.out, "\r\033[K"+line)
			u.mu.Unlock()
			p.mu.Unlock()
			select {
			case <-p.stop:
				u.mu.Lock()
				fmt.Fprint(u.out, "\r\033[K")
				if p.native {
					fmt.Fprint(u.out, "\033]9;4;0;\a")
				}
				u.mu.Unlock()
				return
			case <-t.C:
			}
		}
	}()
	return p
}

// render draws the line for animation frame i. The caller holds p.mu.
func (p *Progress) render(i int) string {
	filled := 0
	if p.total > 0 {
		filled = barWidth * p.done / p.total
	}
	bar := p.u.style.accent.Render(strings.Repeat("━", filled)) +
		p.u.style.dim.Render(strings.Repeat("─", barWidth-filled))
	line := fmt.Sprintf("  %s %s  %s  %d/%d", p.u.style.accent.Render(frames[i%len(frames)]), p.verb, bar, p.done, p.total)

	switch {
	case p.note != "" && time.Now().Before(p.noteUntil):
		line += "  " + p.u.style.warn.Render(p.note)
	case len(p.active) > 0:
		shown := p.active
		more := ""
		if len(shown) > 3 {
			more = fmt.Sprintf(" +%d", len(shown)-3)
			shown = shown[:3]
		}
		line += "  " + p.u.style.dim.Render(strings.Join(shown, ", ")+more)
	}
	line += p.u.style.dim.Render("  ·  " + Duration(time.Since(p.start)))

	// A line that wraps cannot be redrawn in place.
	if w := Width(p.u.out); w > 0 {
		line = ansi.Truncate(line, w-1, "…")
	}
	return line
}

// osc is the escape sequence that sets the terminal's own progress
// indicator, or "" when the terminal has none. The caller holds p.mu.
func (p *Progress) osc() string {
	if !p.native || p.total == 0 {
		return ""
	}
	state := 1 // normal
	if p.fails > 0 {
		state = 2 // error
	}
	return fmt.Sprintf("\033]9;4;%d;%d\a", state, 100*p.done/p.total)
}

// Start records that work on an item began.
func (p *Progress) Start(name string) {
	p.mu.Lock()
	p.active = append(p.active, name)
	p.mu.Unlock()
}

// Finish records that an item is done and prints its lines above the
// progress line.
func (p *Progress) Finish(name string, failed bool, lines ...string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for i, a := range p.active {
		if a == name {
			p.active = append(p.active[:i], p.active[i+1:]...)
			break
		}
	}
	p.done++
	if failed {
		p.fails++
	}
	p.u.mu.Lock()
	defer p.u.mu.Unlock()
	if p.u.tty {
		fmt.Fprint(p.u.out, "\r\033[K")
	}
	for _, l := range lines {
		fmt.Fprintln(p.u.out, l)
	}
}

// Note shows a passing remark in place of the in-flight names for d, for
// example that a rate limit is being waited out.
func (p *Progress) Note(text string, d time.Duration) {
	p.mu.Lock()
	p.note, p.noteUntil = text, time.Now().Add(d)
	p.mu.Unlock()
}

// Stop removes the progress line and returns the time it ran for.
func (p *Progress) Stop() time.Duration {
	select {
	case <-p.finished:
	default:
		close(p.stop)
		<-p.finished
	}
	return time.Since(p.start)
}

// nativeProgress reports whether the terminal draws its own progress
// indicator for the ConEmu "OSC 9;4" sequence. It answers yes only for
// terminals known to: elsewhere the sequence can be misread, most notably
// by older iTerm2, which shows OSC 9 as a desktop notification.
func nativeProgress(getenv func(string) string) bool {
	if getenv("TMUX") != "" || strings.HasPrefix(getenv("TERM"), "screen") {
		return false // multiplexers do not pass it through reliably
	}
	if getenv("WT_SESSION") != "" || getenv("ConEmuPID") != "" {
		return true // Windows Terminal, ConEmu
	}
	switch getenv("TERM_PROGRAM") {
	case "ghostty":
		return true
	case "iTerm.app":
		// iTerm2 advertises support as feature "P" in TERM_FEATURES.
		return hasTermFeature(getenv("TERM_FEATURES"), "P")
	}
	return false
}

// hasTermFeature reports whether an iTerm2 TERM_FEATURES string lists a
// feature. Features are an upper-case letter followed by any lower-case
// letters and digits, run together: "MBT2ScP" is M, B, T2, Sc and P.
func hasTermFeature(features, want string) bool {
	start := -1
	for i := 0; i <= len(features); i++ {
		if i == len(features) || (features[i] >= 'A' && features[i] <= 'Z') {
			if start >= 0 && strings.TrimRight(features[start:i], "0123456789") == want {
				return true
			}
			start = i
		}
	}
	return false
}
