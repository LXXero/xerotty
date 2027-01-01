package daemon

import (
	"errors"
	"time"

	"github.com/LXXero/xerotty/internal/cellconv"
	"github.com/LXXero/xerotty/internal/protocol"
	"github.com/LXXero/xerotty/internal/tabs"
	"github.com/LXXero/xerotty/internal/terminal"
)

// checkedQueueMax is the longest a conditional write may wait behind
// this connection's earlier input. It is under the client's 3 s wait,
// so a write the caller has given up on is refused, not made late.
const checkedQueueMax = 2 * time.Second

// tabByID returns the attached session's tab, or nil.
func (c *clientConn) tabByID(id uint32) *Tab {
	if c.session == nil {
		return nil
	}
	return c.session.Tab(id)
}

// handleScreenReq answers with the tab's screen read as one state.
func (c *clientConn) handleScreenReq(t *Tab, msg *protocol.ScreenReq) {
	if t == nil {
		c.send(protocol.MsgScreen, &protocol.Screen{ReqID: msg.ReqID, Error: "no such tab"})
		return
	}
	s := t.Term.Screen()
	cellconv.CapFrameLinks(s.Grid)
	c.send(protocol.MsgScreen, &protocol.Screen{
		ReqID:          msg.ReqID,
		Grid:           s.Grid,
		CursorRow:      uint16(s.CursorRow),
		CursorCol:      uint16(s.CursorCol),
		CursorVisible:  s.CursorVisible,
		InputSeq:       s.InputSeq,
		ScreenSeq:      s.ScreenSeq,
		LastInputAgeMs: tabAgeMs(time.Now(), s.LastInput),
	})
}

// handleInputChecked queues a conditional write behind this
// connection's earlier input, so keys the user sent first are counted
// before the comparison. Like other agent input it never claims the
// tab's size. A request that can't be queued is answered at once.
func (c *clientConn) handleInputChecked(msg *protocol.InputChecked) {
	t := c.tabByID(msg.ID)
	var err error
	switch {
	case t == nil:
		err = errors.New("no such tab")
	case len(msg.Bytes) == 0:
		err = errors.New("nothing to write")
	default:
		err = c.enqueueFrame(inputFrame{tab: t, bytes: msg.Bytes, paste: msg.Paste, checked: msg, received: time.Now()})
	}
	if err != nil {
		c.replyChecked(&protocol.InputCheckedReply{ReqID: msg.ReqID, Error: err.Error()})
	}
}

// holdTarget returns the comparison of msg's label and foreground
// conditions, or nil when it has neither. When they hold, labelMu stays
// held until the write is under way, so no rename or title change can
// complete in between. A foreground that can't be read matches nothing.
//
// The foreground process is the kernel's: no lock here stops the
// program from starting or exiting. It is read last, so what remains
// open is the moment between that read and the write.
func (t *Tab) holdTarget(msg *protocol.InputChecked) terminal.Target {
	if msg.Label == nil && msg.Foreground == nil {
		return nil
	}
	return func() (func(), bool) {
		t.labelMu.RLock()
		title := t.title
		fg := t.Term.ForegroundProcessName()
		// The app may have exited since LabelParts last looked.
		if tabs.StaleTitle(t.foregroundSeen, fg) {
			title = ""
		}
		if (msg.Label != nil && *msg.Label != tabs.Label("", t.name, title, fg)) ||
			(msg.Foreground != nil && (fg == "" || *msg.Foreground != fg)) {
			t.labelMu.RUnlock()
			return nil, false
		}
		return t.labelMu.RUnlock, true
	}
}

// writeChecked runs a queued conditional write on the input worker and
// answers it. A cancelled write has no client left to answer.
func (c *clientConn) writeChecked(frame inputFrame, data []byte) error {
	msg := frame.checked
	var (
		written bool
		seq     uint64
		err     error
	)
	if time.Since(frame.received) <= checkedQueueMax {
		written, seq, err = frame.tab.Term.WriteCheckedTarget(c.inputStop, msg.InputSeq, msg.ScreenSeq, frame.tab.holdTarget(msg), data)
	}
	if errors.Is(err, terminal.ErrWriteCancelled) {
		return err
	}
	reply := &protocol.InputCheckedReply{ReqID: msg.ReqID, Written: written, InputSeq: seq}
	if err != nil {
		reply.Error = err.Error()
	}
	c.replyChecked(reply)
	return err
}

// replyChecked sends without blocking the read loop or input worker.
func (c *clientConn) replyChecked(reply *protocol.InputCheckedReply) {
	go c.send(protocol.MsgInputCheckedReply, reply)
}
