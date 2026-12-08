package app

import (
	"testing"

	"github.com/charmbracelet/x/ansi"

	"github.com/LXXero/xerotty/internal/terminal"
)

func TestEncodeMouse(t *testing.T) {
	sgr := terminal.MouseMode{Tracking: 1003, SGR: true}
	btn := terminal.MouseMode{Tracking: 1002, SGR: true}
	x10 := terminal.MouseMode{Tracking: 1000}
	for _, c := range []struct {
		name            string
		mm              terminal.MouseMode
		b               ansi.MouseButton
		release, motion bool
		col, row        int
		ctrl            bool
		want            string
	}{
		{"left press", sgr, ansi.MouseLeft, false, false, 4, 2, false, "\x1b[<0;5;3M"},
		{"left release", sgr, ansi.MouseLeft, true, false, 4, 2, false, "\x1b[<0;5;3m"},
		{"ctrl middle", sgr, ansi.MouseMiddle, false, false, 0, 0, true, "\x1b[<17;1;1M"},
		{"wheel up", sgr, ansi.MouseWheelUp, false, false, 9, 9, false, "\x1b[<64;10;10M"},
		{"wheel down", sgr, ansi.MouseWheelDown, false, false, 9, 9, false, "\x1b[<65;10;10M"},
		{"hover, any-event", sgr, ansi.MouseNone, false, true, 1, 1, false, "\x1b[<35;2;2M"},
		{"hover, button-event", btn, ansi.MouseNone, false, true, 1, 1, false, ""},
		{"drag, button-event", btn, ansi.MouseLeft, false, true, 1, 1, false, "\x1b[<32;2;2M"},
		{"x10 press", x10, ansi.MouseLeft, false, false, 0, 0, false, "\x1b[M !!"},
		{"x10 release", x10, ansi.MouseLeft, true, false, 0, 0, false, "\x1b[M#!!"},
		{"x10 wide", x10, ansi.MouseLeft, false, false, 100, 300, false, "\x1b[M \x85\xff"},
		{"off", terminal.MouseMode{}, ansi.MouseLeft, false, false, 0, 0, false, ""},
	} {
		got := string(encodeMouse(c.mm, c.b, c.release, c.motion, c.col, c.row, false, c.ctrl))
		if got != c.want {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
}
