package app

import (
	"github.com/AllenDang/cimgui-go/imgui"
	"github.com/charmbracelet/x/ansi"

	"github.com/LXXero/xerotty/internal/tabs"
	"github.com/LXXero/xerotty/internal/terminal"
)

// Mouse reporting: when the app in a tab turns on mouse tracking
// (DECSET 9, 1000, 1002 or 1003), clicks, drags, motion and the wheel
// over the terminal are sent to it as xterm mouse events (SGR when it
// set 1006, else the X10 byte encoding) instead of selecting text,
// pasting or scrolling. That is what full-screen apps such as Claude
// Code's fullscreen mode, tmux, vim and htop expect. As in xterm,
// kitty and ghostty, holding Shift bypasses reporting so text can
// still be selected. The right button stays with xerotty's context
// menu, and Ctrl+click on a link still opens it.

// mouseReportState is one window's reporting state across frames.
type mouseReportState struct {
	down     [2]bool // left, middle: last frame's state
	sent     [2]bool // a press was reported and its release is owed
	col, row int     // cell of the last reported event
	wheelAcc float32 // fractional wheel motion not yet reported
}

var reportButtons = [2]struct {
	imgui imgui.MouseButton
	ansi  ansi.MouseButton
}{
	{imgui.MouseButtonLeft, ansi.MouseLeft},
	{imgui.MouseButtonMiddle, ansi.MouseMiddle},
}

// encodeMouse returns the report for one event, or "" when the mode
// does not report it. release marks a button release; motion a move.
func encodeMouse(mm terminal.MouseMode, btn ansi.MouseButton, release, motion bool, col, row int, alt, ctrl bool) string {
	if mm.Tracking == 0 {
		return ""
	}
	if mm.Tracking == 9 {
		// X10 reports presses only, without modifiers.
		if release || motion {
			return ""
		}
		alt, ctrl = false, false
	}
	if motion && mm.Tracking != 1003 && !(mm.Tracking == 1002 && btn != ansi.MouseNone) {
		return ""
	}
	if col < 0 {
		col = 0
	}
	if row < 0 {
		row = 0
	}
	if mm.SGR {
		return ansi.MouseSgr(ansi.EncodeMouseButton(btn, motion, false, alt, ctrl), col, row, release)
	}
	if release {
		btn = ansi.MouseNone // X10 encoding has no per-button release
	}
	// The byte encoding cannot carry a position past 222.
	if col > 222 {
		col = 222
	}
	if row > 222 {
		row = 222
	}
	return ansi.MouseX10(ansi.EncodeMouseButton(btn, motion, false, alt, ctrl), col, row)
}

// reportMouse sends this frame's button and motion events to the
// active tab's app when it has mouse tracking on, and reports whether
// it took the mouse (so selection and middle-click paste stand down).
// col and row are the cell under the pointer, clamped to the grid;
// inTerminal is whether the pointer is over this window's terminal
// area with nothing on top.
func (w *Window) reportMouse(tab *tabs.Tab, col, row int, inTerminal bool) bool {
	st := &w.mouseRep
	mm := tab.Terminal.MouseMode()
	owed := st.sent[0] || st.sent[1]
	if mm.Tracking == 0 || (imgui.IsKeyDown(imgui.ModShift) && !owed) {
		*st = mouseReportState{}
		return false
	}
	alt := imgui.IsKeyDown(imgui.ModAlt)
	ctrl := imgui.IsKeyDown(imgui.ModCtrl)
	send := func(s string) {
		if s != "" {
			_, _ = tab.Terminal.Write([]byte(s))
		}
	}
	linkClick := ctrl && w.hoveredLink != nil && w.app.cfg.Links.Enabled && w.app.cfg.Links.CtrlClick

	var held ansi.MouseButton = ansi.MouseNone
	for i, b := range reportButtons {
		down := imgui.IsMouseDown(b.imgui)
		switch {
		case down && !st.down[i]:
			if inTerminal && !linkClick {
				send(encodeMouse(mm, b.ansi, false, false, col, row, alt, ctrl))
				st.sent[i] = true
				st.col, st.row = col, row
			}
		case !down && st.down[i]:
			if st.sent[i] {
				send(encodeMouse(mm, b.ansi, true, false, col, row, alt, ctrl))
				st.sent[i] = false
				st.col, st.row = col, row
			}
		}
		st.down[i] = down
		if down && st.sent[i] && held == ansi.MouseNone {
			held = b.ansi
		}
	}
	if (col != st.col || row != st.row) && (inTerminal || held != ansi.MouseNone) {
		send(encodeMouse(mm, held, false, true, col, row, alt, ctrl))
		st.col, st.row = col, row
	}
	// Over the terminal the app owns the mouse; elsewhere (tab bar,
	// scrollbar) only while one of its presses is still held.
	return inTerminal || st.sent[0] || st.sent[1]
}

// reportWheel sends wheel motion to the active tab's app as button 4/5
// events when it has mouse tracking on, and reports whether it did.
// Fractional motion (trackpads) is accumulated so each whole notch is
// one event.
func (w *Window) reportWheel(tab *tabs.Tab, wheel float32) bool {
	mm := tab.Terminal.MouseMode()
	if mm.Tracking == 0 || imgui.IsKeyDown(imgui.ModShift) {
		w.mouseRep.wheelAcc = 0
		return false
	}
	st := &w.mouseRep
	st.wheelAcc += wheel
	n := int(st.wheelAcc)
	st.wheelAcc -= float32(n)
	btn := ansi.MouseWheelUp
	if n < 0 {
		btn, n = ansi.MouseWheelDown, -n
	}
	mousePos := imgui.MousePos()
	col := int((mousePos.X - w.renderer.OffsetX) / w.cellW)
	row := int((mousePos.Y - w.renderer.OffsetY) / w.cellH)
	cols, rows := w.gridSize()
	col = min(max(col, 0), cols-1)
	row = min(max(row, 0), rows-1)
	alt := imgui.IsKeyDown(imgui.ModAlt)
	ctrl := imgui.IsKeyDown(imgui.ModCtrl)
	for i := 0; i < n; i++ {
		if s := encodeMouse(mm, btn, false, false, col, row, alt, ctrl); s != "" {
			_, _ = tab.Terminal.Write([]byte(s))
		}
	}
	return true
}
