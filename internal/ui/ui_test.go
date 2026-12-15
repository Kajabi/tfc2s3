package ui

import (
	"bytes"
	"strings"
	"testing"
	"time"
)

func TestNativeProgressOnlyWhereItIsKnownToWork(t *testing.T) {
	for _, tc := range []struct {
		name string
		env  map[string]string
		want bool
	}{
		{"unknown terminal", map[string]string{"TERM_PROGRAM": "Apple_Terminal"}, false},
		{"ghostty", map[string]string{"TERM_PROGRAM": "ghostty"}, true},
		{"windows terminal", map[string]string{"WT_SESSION": "abc"}, true},
		{"iTerm2 that would show a notification", map[string]string{"TERM_PROGRAM": "iTerm.app", "TERM_FEATURES": "MBT2Sc"}, false},
		{"iTerm2 with progress bars", map[string]string{"TERM_PROGRAM": "iTerm.app", "TERM_FEATURES": "MBT2ScP"}, true},
		{"iTerm2 with an unrelated P-prefixed feature", map[string]string{"TERM_PROGRAM": "iTerm.app", "TERM_FEATURES": "MBPxT2"}, false},
		{"inside tmux", map[string]string{"TERM_PROGRAM": "ghostty", "TMUX": "/tmp/tmux"}, false},
		{"inside screen", map[string]string{"WT_SESSION": "abc", "TERM": "screen-256color"}, false},
	} {
		if got := nativeProgress(func(k string) string { return tc.env[k] }); got != tc.want {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestProgressOnANonTerminalOnlyPassesLinesThrough(t *testing.T) {
	var b bytes.Buffer
	p := New(&b).Progress("Copying", 2)
	p.Start("a")
	p.Note("rate limited, retrying in 2.0s", time.Second)
	p.Finish("a", false, "  done a")
	p.Start("b")
	p.Finish("b", true, "  failed b", "    why")
	p.Stop()
	p.Stop() // stopping twice is harmless
	if got, want := b.String(), "  done a\n  failed b\n    why\n"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestProgressLine(t *testing.T) {
	p := &Progress{u: New(&bytes.Buffer{}), verb: "Copying", total: 4, done: 1, start: time.Now(), native: true}
	p.active = []string{"a", "b", "c", "d", "e"}
	line := p.render(0)
	for _, want := range []string{"Copying", "1/4", "a, b, c +2", strings.Repeat("━", barWidth/4) + strings.Repeat("─", barWidth-barWidth/4)} {
		if !strings.Contains(line, want) {
			t.Errorf("line %q is missing %q", line, want)
		}
	}
	if got := p.osc(); got != "\033]9;4;1;25\a" {
		t.Errorf("osc = %q", got)
	}
	p.fails = 1
	if got := p.osc(); got != "\033]9;4;2;25\a" {
		t.Errorf("osc after a failure = %q", got)
	}
	p.Note("rate limited, retrying in 8s", time.Minute)
	if line := p.render(0); !strings.Contains(line, "rate limited") || strings.Contains(line, "a, b") {
		t.Errorf("a note should replace the names: %q", line)
	}
}

func TestTable(t *testing.T) {
	var b bytes.Buffer
	Table(&b, []string{"NAME", "N", "TAGS"}, [][]string{
		{"network", "7", "env:prod,team:platform,tier:one,owner:someone"},
		{"dns", "128", "-"},
	}, TableOpts{Right: map[int]bool{1: true}, MaxWidth: 30})
	want := "NAME       N  TAGS\n" +
		"network    7  env:prod,team:p…\n" +
		"dns      128  -\n"
	if b.String() != want {
		t.Errorf("got:\n%s\nwant:\n%s", b.String(), want)
	}
}

func TestPluralAndDuration(t *testing.T) {
	if Plural(1, "workspace") != "1 workspace" || Plural(0, "workspace") != "0 workspaces" || Plural(4, "workspace") != "4 workspaces" {
		t.Error("Plural is wrong")
	}
	for d, want := range map[time.Duration]string{
		400 * time.Millisecond: "0.4s", 12*time.Second + 600*time.Millisecond: "13s", 185 * time.Second: "3m05s",
	} {
		if got := Duration(d); got != want {
			t.Errorf("Duration(%v) = %q, want %q", d, got, want)
		}
	}
}
