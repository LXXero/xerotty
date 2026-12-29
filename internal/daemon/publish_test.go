package daemon

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/LXXero/xerotty/internal/config"
	"github.com/LXXero/xerotty/internal/protocol"
	"github.com/LXXero/xerotty/internal/testutil"
)

// BenchmarkPublishSpinner is the common busy case: a full screen of
// text where one cell changes between publishes (an agent's spinner).
// Run with -benchmem; bytes/op is the number that matters.
func BenchmarkPublishSpinner(b *testing.B) {
	cfg := config.Default()
	d := New(&cfg, filepath.Join(testutil.SockDir(b), "xerottyd.sock"))
	sess := d.session("default")
	tab, _, err := sess.NewTab(0, 204, 71, "", "", nil)
	if err != nil {
		b.Skipf("NewTab: %v", err)
	}
	defer sess.CloseTab(tab.ID)

	write := func(s string) {
		tab.Term.Emu.Write([]byte(s))
	}
	var fill strings.Builder
	fill.WriteString("\x1b[H")
	for r := 0; r < 71; r++ {
		fmt.Fprintf(&fill, "\x1b[%d;1H\x1b[3%dm%s", r+1, r%8, strings.Repeat("word ", 40))
	}
	write(fill.String())

	c := &clientConn{daemon: d, session: sess, outCh: make(chan outFrame, 64), outDone: make(chan struct{})}
	done := make(chan struct{})
	go func() {
		for {
			select {
			case <-c.outCh:
			case <-done:
				return
			}
		}
	}()
	defer close(done)
	sub := &tabSub{cancel: make(chan struct{}), wake: make(chan struct{}, 1)}
	sub.lastScrollbackLen.Store(int64(tab.Term.ScrollbackLen()))
	c.sendCellsAndCursor(tab, sub)

	spin := []string{"|", "/", "-", "\\"}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		write("\x1b[1;1H" + spin[i%4])
		c.sendCellsAndCursor(tab, sub)
	}
}

// TestQueuedCellFullNotReused: publishes reuse spare grids, but the
// grid inside a CellFull still waiting in the queue must never be one
// of them, or the client would receive later cells in its first paint.
func TestQueuedCellFullNotReused(t *testing.T) {
	cfg := config.Default()
	d := New(&cfg, filepath.Join(testutil.SockDir(t), "xerottyd.sock"))
	sess := d.session("default")
	tab, _, err := sess.NewTab(0, 20, 5, "", "", nil)
	if err != nil {
		t.Skipf("NewTab: %v", err)
	}
	defer sess.CloseTab(tab.ID)
	c := &clientConn{daemon: d, session: sess, outCh: make(chan outFrame, 64), outDone: make(chan struct{})}
	sub := &tabSub{cancel: make(chan struct{}), wake: make(chan struct{}, 1)}
	sub.lastScrollbackLen.Store(int64(tab.Term.ScrollbackLen()))

	tab.Term.Emu.Write([]byte("\x1b[H\x1b[2JA"))
	c.sendCellsAndCursor(tab, sub)
	var full *protocol.CellFull
	for len(c.outCh) > 0 {
		if f, ok := (<-c.outCh).body.(*protocol.CellFull); ok {
			full = f
		}
	}
	if full == nil {
		t.Fatal("no CellFull queued")
	}
	for _, s := range []string{"B", "C", "D"} {
		tab.Term.Emu.Write([]byte("\x1b[H" + s))
		c.sendCellsAndCursor(tab, sub)
	}
	if got := full.Grid[0][0].Content; got != "A" {
		t.Fatalf("queued CellFull cell = %q, want A", got)
	}
}
