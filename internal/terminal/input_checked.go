package terminal

import (
	"errors"
	"sync"
	"time"

	"github.com/LXXero/xerotty/internal/protocol"
)

// MaxCheckedWrite is the largest WriteChecked payload. It is one
// inputWriteChunk, so an abandoned write holds no more than WriteCancel's.
const MaxCheckedWrite = inputWriteChunk

// ErrCheckedWriteTooLarge is returned by WriteChecked for a payload
// over MaxCheckedWrite. Nothing is written.
var ErrCheckedWriteTooLarge = errors.New("terminal: checked write is larger than 16 KiB")

// targetHoldMax is the longest a checked write keeps its target held
// once its write(2) has been issued. A program that has stopped
// reading can block that write for ever, and the PTY reader may be
// waiting to change the title; by then the write is under way, so
// letting the change through no longer puts it before the write.
const targetHoldMax = 100 * time.Millisecond

// Target compares the caller's own conditions on the tab and, when
// they hold, keeps them from changing until release is called. It runs
// with publishMu held, so it must not take it. release is called once,
// possibly from another goroutine.
type Target func() (release func(), ok bool)

// Screen is the visible grid with the counters that date it.
type Screen struct {
	Grid                 [][]protocol.Cell
	CursorRow, CursorCol int
	CursorVisible        bool
	InputSeq, ScreenSeq  uint64
	LastInput            time.Time
}

// InputSeq goes up with every input write, from a person or an agent.
// The emulator's own replies to the program (device reports, OSC 52)
// don't count: nobody typed them.
func (t *Terminal) InputSeq() uint64 { return t.seqBase + t.inputSeq.Load() }

// ScreenSeq goes up with every batch of program output and every
// resize, so an equal value means an identical screen.
func (t *Terminal) ScreenSeq() uint64 { return t.seqBase + t.renderGen.Load() }

// Screen reads the grid, the cursor and both counters as one state.
// Input is counted before it reaches the program, so InputSeq can
// include a key the grid doesn't show yet; LastInput is read after it
// and tells the caller how recent that key is.
func (t *Terminal) Screen() Screen {
	t.publishMu.Lock()
	defer t.publishMu.Unlock()
	s := Screen{InputSeq: t.InputSeq(), ScreenSeq: t.ScreenSeq(), LastInput: t.LastInput()}
	s.Grid = t.viewportWireLocked(nil)
	pos := t.Emu.CursorPosition()
	s.CursorRow, s.CursorCol, s.CursorVisible = pos.Y, pos.X, t.CursorVisible()
	return s
}

// WriteChecked writes p only if both counters still have the values
// the caller read with the screen. A caller that decides from a screen
// can't close the gap before its write by reading again; here the
// comparison and the write are one step. It holds the write slot from
// the comparison until p is written, and input counts itself before it
// waits for the slot, so a key pressed before the comparison stops the
// write and a later one reaches the program after p. It also refuses
// while another input write is unfinished: WriteCancel frees the slot
// between chunks, and p must not land inside one.
//
// seq is the input counter after this write: any other value read
// later means someone else has written too.
func (t *Terminal) WriteChecked(cancel <-chan struct{}, inputSeq, screenSeq uint64, p []byte) (written bool, seq uint64, err error) {
	return t.WriteCheckedTarget(cancel, inputSeq, screenSeq, nil, p)
}

// WriteCheckedTarget is WriteChecked with the caller's target compared
// in the same step, last before the write. nil means counters only.
func (t *Terminal) WriteCheckedTarget(cancel <-chan struct{}, inputSeq, screenSeq uint64, target Target, p []byte) (written bool, seq uint64, err error) {
	if len(p) > MaxCheckedWrite {
		return false, 0, ErrCheckedWriteTooLarge
	}
	slot := t.writeSlot()
	select {
	case <-cancel:
		return false, 0, ErrWriteCancelled
	default:
	}
	// Never wait: a stalled write can hold the slot for as long as the
	// program is stopped, long after the caller gave up.
	select {
	case slot <- struct{}{}:
	default:
		return false, 0, nil
	}
	// publishMu: output already in the emulator must be counted.
	t.publishMu.Lock()
	release := func() {}
	same := t.inputPending.Load() == 0 && t.ScreenSeq() == screenSeq && t.InputSeq() == inputSeq
	if same && target != nil {
		var held func()
		if held, same = target(); same {
			release = sync.OnceFunc(held)
		}
	}
	// The swap also catches a key counted while target ran.
	if same && !t.inputSeq.CompareAndSwap(inputSeq-t.seqBase, inputSeq-t.seqBase+1) {
		release()
		same = false
	}
	if same {
		// Before Unlock, so Screen never pairs this count with an older time.
		t.lastInputAt.Store(time.Now().UnixNano())
	}
	t.publishMu.Unlock()
	if !same {
		<-slot
		return false, 0, nil
	}
	buf := append([]byte(nil), p...)
	done := make(chan error, 1)
	go func() {
		// Released here and not by the caller, which can be cancelled
		// before this goroutine reaches the write.
		held := time.AfterFunc(targetHoldMax, release)
		_, werr := t.ptmx.Write(buf)
		held.Stop()
		release()
		<-slot
		done <- werr
	}()
	select {
	case <-cancel:
		return false, 0, ErrWriteCancelled
	case err = <-done:
		return err == nil, inputSeq + 1, err
	}
}
