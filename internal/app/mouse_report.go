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
	down [2]bool // left, middle: last frame's state, sampled every frame
	sent [2]bool // a press was reported to src and its release is owed
	// src is the tab a gesture in progress was reported to. Its drag
	// and release go there even if the active tab changes meanwhile,
	// so the app that saw the press always sees the release.
	src      terminal.Source
	col, row int     // cell of the last reported event
	wheelAcc float32 // fractional wheel motion not yet reported
	out      chan mouseWrite
}

type mouseWrite struct {
	src terminal.Source
	b   []byte
}

// mouseQueueLen bounds the reports waiting for a slow app. Past it new
// reports are dropped rather than stalling the render thread.
const mouseQueueLen = 256

var reportButtons = [2]struct {
	imgui imgui.MouseButton
	ansi  ansi.MouseButton
}{
	{imgui.MouseButtonLeft, ansi.MouseLeft},
	{imgui.MouseButtonMiddle, ansi.MouseMiddle},
}

// encodeMouse returns the report for one event, or nil when the mode
// does not report it. release marks a button release; motion a move.
func encodeMouse(mm terminal.MouseMode, btn ansi.MouseButton, release, motion bool, col, row int, alt, ctrl bool) []byte {
	if mm.Tracking == 0 {
		return nil
	}
	if mm.Tracking == 9 {
		// X10 reports presses only, without modifiers.
		if release || motion {
			return nil
		}
		alt, ctrl = false, false
	}
	if motion && mm.Tracking != 1003 && !(mm.Tracking == 1002 && btn != ansi.MouseNone) {
		return nil
	}
	col, row = max(col, 0), max(row, 0)
	if mm.SGR {
		return []byte(ansi.MouseSgr(ansi.EncodeMouseButton(btn, motion, false, alt, ctrl), col, row, release))
	}
	if release {
		btn = ansi.MouseNone // the byte encoding has no per-button release
	}
	// Each value is one byte offset by 32 (positions are also 1-based),
	// so a position past 222 cannot be sent; xterm clamps the same way.
	// Built as bytes: ansi.MouseX10 converts each value to a string,
	// which UTF-8-encodes positions of 96 and up into two bytes.
	col, row = min(col, 222), min(row, 222)
	b := ansi.EncodeMouseButton(btn, motion, false, alt, ctrl)
	return []byte{0x1b, '[', 'M', b + 32, byte(col) + 33, byte(row) + 33}
}

// sendMouse queues a report for src without blocking. A writer
// goroutine per window feeds the queue to the PTY or daemon, so an app
// that stops reading cannot freeze the GUI while the pointer moves.
func (w *Window) sendMouse(src terminal.Source, b []byte) {
	if src == nil || len(b) == 0 {
		return
	}
	st := &w.mouseRep
	if st.out == nil {
		st.out = make(chan mouseWrite, mouseQueueLen)
		out := st.out
		go func() {
			for m := range out {
				_, _ = m.src.Write(m.b)
			}
		}()
	}
	select {
	case st.out <- mouseWrite{src, b}:
	default:
	}
}

// reportMouse sends this frame's button and motion events to the
// active tab's app when it has mouse tracking on, and reports whether
// it took the mouse (so selection and middle-click paste stand down).
// col and row are the cell under the pointer, clamped to the grid;
// inTerminal is whether the pointer is over this window's terminal
// area with nothing on top.
func (w *Window) reportMouse(tab *tabs.Tab, col, row int, inTerminal bool) bool {
	st := &w.mouseRep
	alt := imgui.IsKeyDown(imgui.ModAlt)
	ctrl := imgui.IsKeyDown(imgui.ModCtrl)

	// Button state is sampled every frame, reporting or not, so a
	// button held while Shift or another tab had the mouse never
	// turns into a fresh press later.
	var pressed [2]bool
	for i, b := range reportButtons {
		down := imgui.IsMouseDown(b.imgui)
		pressed[i] = down && !st.down[i]
		if !down && st.down[i] && st.sent[i] {
			w.sendMouse(st.src, encodeMouse(st.src.MouseMode(), b.ansi, true, false, col, row, alt, ctrl))
			st.sent[i] = false
			st.col, st.row = col, row
		}
		st.down[i] = down
	}
	if st.sent[0] || st.sent[1] {
		// A gesture is in progress: its drag goes to the app that
		// saw the press, wherever the pointer is.
		held := ansi.MouseLeft
		if !st.sent[0] {
			held = ansi.MouseMiddle
		}
		if col != st.col || row != st.row {
			w.sendMouse(st.src, encodeMouse(st.src.MouseMode(), held, false, true, col, row, alt, ctrl))
			st.col, st.row = col, row
		}
		return true
	}
	st.src = nil

	mm := tab.Terminal.MouseMode()
	if mm.Tracking == 0 || imgui.IsKeyDown(imgui.ModShift) {
		return false
	}
	if !inTerminal {
		return false
	}
	for i, b := range reportButtons {
		if !pressed[i] {
			continue
		}
		if i == 0 && ctrl && w.linkUnder(tab, col, row) {
			continue // Ctrl+click opens the link instead
		}
		w.sendMouse(tab.Terminal, encodeMouse(mm, b.ansi, false, false, col, row, alt, ctrl))
		st.sent[i] = true
		st.src = tab.Terminal
		st.col, st.row = col, row
	}
	if col != st.col || row != st.row {
		w.sendMouse(tab.Terminal, encodeMouse(mm, ansi.MouseNone, false, true, col, row, alt, ctrl))
		st.col, st.row = col, row
	}
	return true
}

// linkUnder reports whether Ctrl+click at (col, row) opens a link,
// read for this frame's position rather than the previous frame's
// hover.
func (w *Window) linkUnder(tab *tabs.Tab, col, row int) bool {
	if !w.app.cfg.Links.Enabled || !w.app.cfg.Links.CtrlClick {
		return false
	}
	scrollOff := 0
	if s, ok := w.scroll[tab.ID]; ok {
		scrollOff = s.Offset
	}
	return detectLinkAt(tab.Terminal, col, row, scrollOff) != nil
}

// reportWheel sends wheel motion to the active tab's app as button 4/5
// events when it has mouse tracking on and the pointer is over the
// terminal area, and reports whether it did. Fractional motion
// (trackpads) is accumulated so each whole notch is one event.
func (w *Window) reportWheel(tab *tabs.Tab, wheel float32) bool {
	mm := tab.Terminal.MouseMode()
	if mm.Tracking == 0 || imgui.IsKeyDown(imgui.ModShift) {
		w.mouseRep.wheelAcc = 0
		return false
	}
	mousePos := imgui.MousePos()
	if !w.wheelOverTerminal(tab, mousePos) {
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
	col := int((mousePos.X - w.renderer.OffsetX) / w.cellW)
	row := int((mousePos.Y - w.renderer.OffsetY) / w.cellH)
	cols, rows := w.gridSize()
	col = min(max(col, 0), cols-1)
	row = min(max(row, 0), rows-1)
	alt := imgui.IsKeyDown(imgui.ModAlt)
	ctrl := imgui.IsKeyDown(imgui.ModCtrl)
	for i := 0; i < n; i++ {
		w.sendMouse(tab.Terminal, encodeMouse(mm, btn, false, false, col, row, alt, ctrl))
	}
	return true
}

// wheelOverTerminal is the terminal-area test handleMouseSelection
// uses, without its input-focus check (the wheel goes to the window
// under the pointer): nothing on top of the wrapper, and not over the
// tab bar, scrollbar or search overlay.
func (w *Window) wheelOverTerminal(tab *tabs.Tab, mousePos imgui.Vec2) bool {
	wmX := mousePos.X - w.contentOriginX
	wmY := mousePos.Y - w.contentOriginY
	barW := float32(w.app.cfg.Scrollbar.Width)
	onSearch := w.getScroll(tab.ID).Searching &&
		wmX >= float32(w.width)-w.searchOverlayW && wmY <= w.tabBarH+65
	return imgui.IsWindowHovered() && wmY >= w.tabBarH && wmX < float32(w.width)-barW && !onSearch && !w.sbDragging
}
