package daemonsource

import (
	"errors"
	"fmt"
	"time"

	uv "github.com/charmbracelet/ultraviolet"

	"github.com/LXXero/xerotty/internal/clientproto"
	"github.com/LXXero/xerotty/internal/protocol"
)

// checkedTimeout bounds a live screen read and a conditional write.
const checkedTimeout = 3 * time.Second

// ErrNoCheckedInput means the tab's daemon can't compare and write in
// one step. Nothing was sent to it.
var ErrNoCheckedInput = errors.New("this tab's daemon cannot check the tab and write in one step (update xerotty on its host), or is not connected; nothing was written")

// LiveScreen is a tab's screen read from its daemon as one state, with
// the counters CheckedWrite compares.
type LiveScreen struct {
	Grid                 [][]uv.Cell
	CursorRow, CursorCol int
	CursorVisible        bool
	InputSeq, ScreenSeq  uint64
}

// deliver hands a correlated reply to its waiter; a reply whose waiter
// has given up is dropped.
func deliver[T any](h *Hub, pending map[uint64]chan T, reqID uint64, reply T) {
	h.createMu.Lock()
	waiter, ok := pending[reqID]
	delete(pending, reqID)
	h.createMu.Unlock()
	if ok {
		waiter <- reply // cap 1, one reply per request
	}
}

// request sends one correlated request and waits for its reply.
func request[T any](h *Hub, pending map[uint64]chan T, send func(cli *clientproto.Client, reqID uint64) error) (T, error) {
	var none T
	cli := h.client()
	if cli == nil || !cli.CheckedInput() {
		return none, ErrNoCheckedInput
	}
	reqID := h.nextReqID.Add(1)
	waiter := make(chan T, 1)
	h.createMu.Lock()
	pending[reqID] = waiter
	h.createMu.Unlock()
	defer func() {
		h.createMu.Lock()
		delete(pending, reqID)
		h.createMu.Unlock()
	}()
	if err := send(cli, reqID); err != nil {
		return none, fmt.Errorf("daemonsource: %w", err)
	}
	timer := time.NewTimer(checkedTimeout)
	defer timer.Stop()
	select {
	case reply := <-waiter:
		return reply, nil
	case <-timer.C:
		return none, errors.New("daemonsource: the daemon did not answer in time")
	case <-cli.Closed():
		return none, errors.New("daemonsource: connection closed")
	case <-h.stopCh:
		return none, errors.New("daemonsource: hub stopped")
	}
}

// LiveScreen reads the tab's screen from its daemon. It also refreshes
// LastInput, whose mirror otherwise lags by up to a second: a caller
// that reads the screen and then the input age must not miss a key
// that InputSeq already counts and the grid doesn't show yet.
func (s *Source) LiveScreen() (*LiveScreen, error) {
	if s.closed.Load() || s.reconnecting.Load() {
		return nil, ErrNoCheckedInput
	}
	f, err := request(s.hub, s.hub.pendingScreens, func(cli *clientproto.Client, reqID uint64) error {
		return cli.SendScreenReq(s.tabID, reqID)
	})
	if err != nil {
		return nil, err
	}
	if f.Error != "" {
		return nil, errors.New(f.Error)
	}
	s.anchorInputAge(f.LastInputAgeMs)
	grid := make([][]uv.Cell, len(f.Grid))
	for r, row := range f.Grid {
		grid[r] = make([]uv.Cell, len(row))
		for c := range row {
			grid[r][c] = uvCellFromProto(row[c])
		}
	}
	return &LiveScreen{
		Grid: grid, CursorRow: int(f.CursorRow), CursorCol: int(f.CursorCol), CursorVisible: f.CursorVisible,
		InputSeq: f.InputSeq, ScreenSeq: f.ScreenSeq,
	}, nil
}

// CheckedWrite writes agent input only if the tab still has both
// counters of a LiveScreen; the daemon compares and writes in one
// step. written=false with a nil error means nothing was written. An
// error other than ErrNoCheckedInput can leave the outcome unknown.
// seq is the input counter after the write.
func (s *Source) CheckedWrite(p []byte, paste bool, inputSeq, screenSeq uint64) (written bool, seq uint64, err error) {
	if s.closed.Load() || s.reconnecting.Load() {
		return false, 0, ErrNoCheckedInput
	}
	f, err := request(s.hub, s.hub.pendingChecked, func(cli *clientproto.Client, reqID uint64) error {
		return cli.SendInputChecked(&protocol.InputChecked{
			ID: s.tabID, ReqID: reqID, Bytes: p, Paste: paste, InputSeq: inputSeq, ScreenSeq: screenSeq,
		})
	})
	if err != nil {
		return false, 0, err
	}
	if f.Error != "" {
		return false, 0, errors.New(f.Error)
	}
	return f.Written, f.InputSeq, nil
}
