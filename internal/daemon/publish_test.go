package daemon

import (
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/LXXero/xerotty/internal/config"
	"github.com/LXXero/xerotty/internal/handoff"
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

// BenchmarkCrashStatePush is one supervisor state push with one busy
// tab among many idle ones, the usual shape of a long session.
func BenchmarkCrashStatePush(b *testing.B) {
	cfg := config.Default()
	d := New(&cfg, filepath.Join(testutil.SockDir(b), "xerottyd.sock"))
	sess := d.session("default")
	var tabs []*Tab
	for i := 0; i < 20; i++ {
		tab, _, err := sess.NewTab(0, 204, 71, "", "", nil)
		if err != nil {
			b.Skipf("NewTab: %v", err)
		}
		defer sess.CloseTab(tab.ID)
		var fill strings.Builder
		for r := 0; r < 71; r++ {
			fmt.Fprintf(&fill, "\x1b[%d;1H\x1b[3%dm%s", r+1, r%8, strings.Repeat("word ", 40))
		}
		tab.Term.FeedOutput([]byte(fill.String()))
		tabs = append(tabs, tab)
	}
	busy := tabs[0].Term
	spin := []string{"|", "/", "-", "\\"}
	var buf []byte
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		busy.FeedOutput([]byte("\x1b[1;1H" + spin[i%4]))
		st := d.SnapshotState()
		var err error
		if buf, err = st.MarshalMsg(buf[:0]); err != nil {
			b.Fatal(err)
		}
	}
}

// TestCrashScreenCacheMatchesFresh: the cached crash-state screen must
// equal a fresh capture after output, after a resize and when nothing
// changed.
func TestCrashScreenCacheMatchesFresh(t *testing.T) {
	cfg := config.Default()
	d := New(&cfg, filepath.Join(testutil.SockDir(t), "xerottyd.sock"))
	sess := d.session("default")
	tab, _, err := sess.NewTab(0, 30, 6, "", "", nil)
	if err != nil {
		t.Skipf("NewTab: %v", err)
	}
	defer sess.CloseTab(tab.ID)
	check := func(step string) {
		t.Helper()
		var cached, fresh handoff.TabState
		crashEmuState(tab, &cached)
		tabEmuState(tab, &fresh)
		if !reflect.DeepEqual(cached, fresh) {
			t.Fatalf("%s: cached crash state differs from a fresh capture", step)
		}
	}
	tab.Term.FeedOutput([]byte("\x1b[H\x1b[2Jfirst"))
	check("first")
	check("unchanged")
	tab.Term.FeedOutput([]byte("\x1b[H\x1b[2Jsecond\x1b[?1h"))
	check("output")
	tab.Term.Resize(40, 8)
	check("resize")
}
