package app

import (
	"sync"
	"time"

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
	out      *mouseQueue
}

// Mouse reports to an in-process tab are written by this process, so,
// like keystrokes and pastes, they can fill the input buffer of an app
// that stopped reading, and the next keystroke then blocks the render
// thread. That risk predates mouse reporting and is not handled here;
// daemon tabs do not have it (the daemon writes the PTY, and drops
// mouse motion under backlog).

type mouseWrite struct {
	src terminal.Source
	b   []byte
}

// mouseQueue holds reports for a window's writer goroutine. Presses and
// releases are always kept, so an app never sees one without the
// other; motion and wheel reports are dropped once mouseQueueLen are
// waiting for a slow app, rather than stalling the render thread.
type mouseQueue struct {
	mu     sync.Mutex
	items  []mouseWrite
	wake   chan struct{}
	closed bool
	done   chan struct{} // closed when the writer exits
}

const mouseQueueLen = 256

func newMouseQueue() *mouseQueue {
	q := &mouseQueue{wake: make(chan struct{}, 1), done: make(chan struct{})}
	go q.run()
	return q
}

func (q *mouseQueue) push(m mouseWrite, droppable bool) {
	q.mu.Lock()
	if q.closed || (droppable && len(q.items) >= mouseQueueLen) {
		q.mu.Unlock()
		return
	}
	q.items = append(q.items, m)
	q.mu.Unlock()
	select {
	case q.wake <- struct{}{}:
	default:
	}
}

func (q *mouseQueue) run() {
	defer close(q.done)
	for range q.wake {
		for {
			q.mu.Lock()
			if len(q.items) == 0 {
				done := q.closed
				q.mu.Unlock()
				if done {
					return
				}
				break
			}
			m := q.items[0]
			q.items = q.items[1:]
			q.mu.Unlock()
			_, _ = m.src.Write(m.b)
			q.mu.Lock()
			done := q.closed && len(q.items) == 0
			q.mu.Unlock()
			if done {
				return
			}
		}
	}
}

// close stops the writer once the window is gone. Reports already
// queued (a release among them) are still written first.
func (q *mouseQueue) close() {
	q.mu.Lock()
	q.closed = true
	q.mu.Unlock()
	select {
	case q.wake <- struct{}{}:
	default:
	}
}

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
// that stops reading cannot stall the render thread on mouse input.
// droppable marks motion and wheel reports, which may be lost under
// backlog; presses and releases never are.
func (w *Window) sendMouse(src terminal.Source, b []byte, droppable bool) {
	if src == nil || len(b) == 0 {
		return
	}
	st := &w.mouseRep
	if st.out == nil {
		st.out = newMouseQueue()
	}
	st.out.push(mouseWrite{src, b}, droppable)
}

// reportMouse sends this frame's button and motion events to the
// active tab's app when it has mouse tracking on, and reports whether
// it took the mouse (so selection and middle-click paste stand down).
// col and row are the cell under the pointer, clamped to the grid;
// inTerminal is whether the pointer is over this window's terminal
// area with nothing on top.
func (w *Window) reportMouse(tab *tabs.Tab, col, row int, inTerminal, sampleOnly bool) bool {
	st := &w.mouseRep
	alt := imgui.IsKeyDown(imgui.ModAlt)
	ctrl := imgui.IsKeyDown(imgui.ModCtrl)

	// Button state is sampled every frame, reporting or not, so a
	// button held while Shift, a local selection or another tab had
	// the mouse never turns into a fresh press later.
	var pressed [2]bool
	for i, b := range reportButtons {
		down := imgui.IsMouseDown(b.imgui)
		pressed[i] = down && !st.down[i]
		if !down && st.down[i] && st.sent[i] {
			w.sendMouse(st.src, encodeMouse(st.src.MouseMode(), b.ansi, true, false, col, row, alt, ctrl), false)
			st.sent[i] = false
			st.col, st.row = col, row
		}
		st.down[i] = down
	}
	if sampleOnly {
		return false
	}
	if st.sent[0] || st.sent[1] {
		// A gesture is in progress: it stays with the app that saw
		// its first press, wherever the pointer is. Another button
		// pressed meanwhile goes there too.
		mm := st.src.MouseMode()
		for i, b := range reportButtons {
			if pressed[i] && !st.sent[i] && !(i == 0 && ctrl && w.linkUnder(tab, col, row)) {
				w.sendMouse(st.src, encodeMouse(mm, b.ansi, false, false, col, row, alt, ctrl), false)
				st.sent[i] = true
				st.col, st.row = col, row
			}
		}
		held := ansi.MouseLeft
		if !st.sent[0] {
			held = ansi.MouseMiddle
		}
		if col != st.col || row != st.row {
			w.sendMouse(st.src, encodeMouse(mm, held, false, true, col, row, alt, ctrl), true)
			st.col, st.row = col, row
		}
		return true
	}
	st.src = nil

	mm := tab.Terminal.MouseMode()
	if mm.Tracking == 0 || imgui.IsKeyDown(imgui.ModShift) || !inTerminal {
		return false
	}
	if pressed[0] && w.doubleClickOpensLink(tab, col, row) {
		// The second click of a double-click on a link opens it
		// (links.double_click), as Ctrl+click does: the caller's
		// double-click path handles it. The first click already
		// reached the app.
		return false
	}
	for i, b := range reportButtons {
		if !pressed[i] {
			continue
		}
		if i == 0 && ctrl && w.linkUnder(tab, col, row) {
			continue // Ctrl+click opens the link instead
		}
		w.sendMouse(tab.Terminal, encodeMouse(mm, b.ansi, false, false, col, row, alt, ctrl), false)
		st.sent[i] = true
		st.src = tab.Terminal
		st.col, st.row = col, row
	}
	if col != st.col || row != st.row {
		w.sendMouse(tab.Terminal, encodeMouse(mm, ansi.MouseNone, false, true, col, row, alt, ctrl), true)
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

// doubleClickOpensLink reports whether this frame's left press is
// the second click of a double-click on a link that
// links.double_click opens.
func (w *Window) doubleClickOpensLink(tab *tabs.Tab, col, row int) bool {
	if !w.app.cfg.Links.Enabled || !w.app.cfg.Links.DoubleClick || !imgui.IsMouseDoubleClicked(imgui.MouseButtonLeft) {
		return false
	}
	scrollOff := 0
	if s, ok := w.scroll[tab.ID]; ok {
		scrollOff = s.Offset
	}
	return detectLinkAt(tab.Terminal, col, row, scrollOff) != nil
}

// reportWheel sends wheel motion to the active tab's app as button 4/5
// events when it has mouse tracking on, and reports whether it took
// the wheel. With tracking on the wheel is taken even when the pointer
// is over a dialog, the scrollbar or the search overlay, and then
// nothing is sent: the app owns the wheel, so the alternate-scroll
// arrow keys must not reach it either. Fractional motion (trackpads)
// is accumulated so each whole notch is one event.
func (w *Window) reportWheel(tab *tabs.Tab, wheel float32) bool {
	mm := tab.Terminal.MouseMode()
	if mm.Tracking == 0 || imgui.IsKeyDown(imgui.ModShift) {
		w.mouseRep.wheelAcc = 0
		return false
	}
	mousePos := imgui.MousePos()
	if !w.wheelOverTerminal(tab, mousePos) {
		return true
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
		w.sendMouse(tab.Terminal, encodeMouse(mm, btn, false, false, col, row, alt, ctrl), true)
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

// endMouseReporting is called when the window closes: it sends the
// release of any gesture still in progress (the app that saw the press
// may live on in another window or GUI) and lets the writer finish
// what is queued, then stop.
func (w *Window) endMouseReporting() {
	st := &w.mouseRep
	for i, b := range reportButtons {
		if st.sent[i] {
			w.sendMouse(st.src, encodeMouse(st.src.MouseMode(), b.ansi, true, false, st.col, st.row, false, false), false)
			st.sent[i] = false
		}
	}
	if st.out != nil {
		st.out.close()
		// Give the writer a moment to deliver what is queued (the
		// release above among it) before the caller detaches the
		// tabs, after which a daemon tab discards writes. A writer
		// stuck on an app that stopped reading is not waited for.
		select {
		case <-st.out.done:
		case <-time.After(mouseDrainWait):
		}
		st.out = nil
	}
}

// mouseDrainWait bounds how long closing a window waits for its
// queued mouse reports to be written.
const mouseDrainWait = 200 * time.Millisecond
