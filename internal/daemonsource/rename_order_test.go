package daemonsource

import (
	"encoding/binary"
	"fmt"
	"net"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/LXXero/xerotty/internal/clientproto"
	"github.com/LXXero/xerotty/internal/config"
	"github.com/LXXero/xerotty/internal/daemon"
	"github.com/LXXero/xerotty/internal/protocol"
	"github.com/LXXero/xerotty/internal/terminal"
)

// renameLink connects one client to a real daemon and controls when its
// renames get there.
type renameLink struct {
	t *testing.T
	d *daemon.Daemon
	// oldPeer removes what either side says about rename numbers, so each
	// sees a peer from before them.
	oldPeer bool

	mu     sync.Mutex
	cond   *sync.Cond
	hold   bool // keep renames back
	allow  int  // renames let through while hold is set
	states []protocol.TabState
	seqs   []uint64
	conns  []net.Conn
}

func newRenameLink(t *testing.T, d *daemon.Daemon, oldPeer bool) *renameLink {
	l := &renameLink{t: t, d: d, oldPeer: oldPeer}
	l.cond = sync.NewCond(&l.mu)
	t.Cleanup(func() { l.release(); l.drop() })
	return l
}

func (l *renameLink) dial() (*clientproto.Client, *protocol.Attached, error) {
	ui, client := net.Pipe()
	server, daemonEnd := net.Pipe()
	l.mu.Lock()
	l.conns = append(l.conns, client, server)
	l.mu.Unlock()
	go l.d.ServeConn(daemonEnd)
	go l.forward(server, client)
	go l.forward(client, server)
	cli := clientproto.Wrap(ui)
	if _, err := cli.Hello("rename"); err != nil {
		_ = cli.Close()
		return nil, nil, err
	}
	go cli.Run()
	if err := cli.Attach("", false); err != nil {
		_ = cli.Close()
		return nil, nil, err
	}
	select {
	case att := <-cli.Attached():
		return cli, att, nil
	case <-time.After(10 * time.Second):
		_ = cli.Close()
		return nil, nil, fmt.Errorf("not attached")
	}
}

func (l *renameLink) hub() *Hub {
	l.t.Helper()
	cli, att, err := l.dial()
	if err != nil {
		l.t.Fatal(err)
	}
	h := NewHub(cli)
	h.SeedInstance(att.InstanceID)
	h.SetRedial(l.dial)
	l.t.Cleanup(h.Stop)
	return h
}

func (l *renameLink) forward(dst, src net.Conn) {
	defer dst.Close()
	fr := protocol.NewFrameReader(src)
	for {
		mt, body, err := fr.ReadFrame()
		if err != nil {
			return
		}
		var state *protocol.TabState
		switch mt {
		case protocol.MsgHelloAck:
			if l.oldPeer {
				var m protocol.HelloAck
				_, _ = m.UnmarshalMsg(body)
				m.Caps = slices.DeleteFunc(m.Caps, func(c string) bool { return c == protocol.CapRenameSeq })
				body, _ = m.MarshalMsg(nil)
			}
		case protocol.MsgTabRename:
			var m protocol.TabRename
			_, _ = m.UnmarshalMsg(body)
			l.mu.Lock()
			l.seqs = append(l.seqs, m.Seq)
			for l.hold && l.allow == 0 {
				l.cond.Wait()
			}
			if l.hold {
				l.allow--
			}
			l.mu.Unlock()
		case protocol.MsgTabState:
			state = &protocol.TabState{}
			_, _ = state.UnmarshalMsg(body)
		}
		frame := binary.BigEndian.AppendUint32(nil, uint32(len(body)+1))
		frame = append(append(frame, byte(mt)), body...)
		if _, err := dst.Write(frame); err != nil {
			return
		}
		if state != nil {
			l.mu.Lock()
			l.states = append(l.states, *state)
			l.mu.Unlock()
		}
	}
}

func (l *renameLink) holdRenames() {
	l.mu.Lock()
	l.hold, l.allow = true, 0
	l.mu.Unlock()
}

func (l *renameLink) release() {
	l.mu.Lock()
	l.hold = false
	l.cond.Broadcast()
	l.mu.Unlock()
}

func (l *renameLink) letOneThrough() {
	l.mu.Lock()
	l.allow++
	l.cond.Broadcast()
	l.mu.Unlock()
}

func (l *renameLink) drop() {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, c := range l.conns {
		_ = c.Close()
	}
	l.conns = nil
}

func (l *renameLink) stateCount() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.states)
}

func (l *renameLink) sent(ok func(protocol.TabState) bool) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.ContainsFunc(l.states, ok)
}

func newRenameDaemon(t *testing.T) *daemon.Daemon {
	cfg := config.Default()
	d := daemon.New(&cfg, filepath.Join(t.TempDir(), "unused.sock"))
	t.Cleanup(func() { _ = d.Stop() })
	return d
}

// quietTab runs a program that prints nothing, so the daemon has no
// reason of its own to send the tab's state.
func quietTab(t *testing.T, h *Hub) *Source {
	t.Helper()
	s, err := h.NewTabIn(0, 80, 24, "", &terminal.LaunchCmd{Argv: []string{"cat"}})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func waitRename(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(15 * time.Second); !ok(); time.Sleep(2 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("never happened: %s", what)
		}
	}
}

func waitName(t *testing.T, s *Source, want string) {
	t.Helper()
	waitRename(t, fmt.Sprintf("name %q", want), func() bool { return s.Name() == want })
}

// sendState has the daemon send s a TabState for another reason than a
// rename, and waits until s has applied it.
func sendState(t *testing.T, d *daemon.Daemon, s *Source, title string) {
	t.Helper()
	d.SessionByName("default").Tab(s.TabID()).SetTitle(title)
	d.WakeTabSubscribers(s.TabID())
	waitRename(t, "title "+title, func() bool { return s.Title() == title })
}

func TestOlderTabStateKeepsTheNewName(t *testing.T) {
	for _, tc := range []struct{ name, old, new string }{
		{"set", "", "build"}, {"change", "build", "deploy"}, {"clear", "build", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := newRenameLink(t, newRenameDaemon(t), false)
			s := quietTab(t, l.hub())
			if tc.old != "" {
				s.Rename(tc.old)
				waitRename(t, "the first name is confirmed", func() bool {
					return l.sent(func(f protocol.TabState) bool { return f.Name == tc.old })
				})
			}
			l.holdRenames()
			s.Rename(tc.new)
			s.applyTabState(&protocol.TabState{ID: s.TabID(), Name: tc.old})
			if got := s.Name(); got != tc.new {
				t.Errorf("name = %q after an older state, want %q", got, tc.new)
			}
		})
	}
}

func TestRenameOrderOverTheWire(t *testing.T) {
	d := newRenameDaemon(t)
	l, other := newRenameLink(t, d, false), newRenameLink(t, d, false)
	a := quietTab(t, l.hub())
	b := other.hub().Adopt(a.TabID(), 80, 24)
	b.Rename("old")
	waitName(t, a, "old")

	// The daemon sends the old name after the rename was made here.
	l.holdRenames()
	a.Rename("new")
	sendState(t, d, a, "stale")
	if got := a.Name(); got != "new" {
		t.Fatalf("name = %q after a stale state, want new", got)
	}
	// Another client's rename that the daemon handles first is older too.
	b.Rename("older")
	waitRename(t, "the older rename was sent here", func() bool {
		return l.sent(func(f protocol.TabState) bool { return f.Name == "older" })
	})
	sendState(t, d, a, "stale 2")
	if got := a.Name(); got != "new" {
		t.Fatalf("name = %q after an older rename, want new", got)
	}
	l.release()
	waitName(t, b, "new")

	// Back to the value the stale states had: only the order differs.
	b.Rename("older")
	waitName(t, a, "older")

	// The connection is lost with a rename that never arrived.
	l.holdRenames()
	a.Rename("lost")
	l.drop()
	waitName(t, a, "older")
	b.Rename("after")
	waitName(t, a, "after")
	l.release()
	waitRename(t, "reconnected", func() bool { return !a.IsReconnecting() })
	a.Rename("again")
	waitName(t, b, "again")
	b.Rename("last")
	waitName(t, a, "last")
}

func TestQuickRenamesEndOnTheLast(t *testing.T) {
	d := newRenameDaemon(t)
	l := newRenameLink(t, d, false)
	s := quietTab(t, l.hub())
	l.holdRenames()
	names := []string{"one", "two", "", "three"}
	for _, n := range names {
		s.Rename(n)
	}
	for i, n := range names {
		l.letOneThrough()
		waitRename(t, fmt.Sprintf("the daemon answers rename %d", i+1), func() bool {
			return l.sent(func(f protocol.TabState) bool { return f.RenameSeq == uint64(i+1) && f.Name == n })
		})
		sendState(t, d, s, fmt.Sprint("after ", i))
		if got := s.Name(); got != "three" {
			t.Fatalf("name = %q after rename %d was handled, want three", got, i+1)
		}
	}
}

func TestRefusedRenameShowsTheRealName(t *testing.T) {
	for _, name := range []string{"", "mine"} {
		t.Run("from "+name, func(t *testing.T) {
			t.Parallel()
			l := newRenameLink(t, newRenameDaemon(t), false)
			h := l.hub()
			quietTab(t, h).Rename("taken")
			s := quietTab(t, h)
			if name != "" {
				s.Rename(name)
			}
			// Longer than the daemon's state tick: nothing left to send.
			for before := -1; before != l.stateCount(); time.Sleep(2 * time.Second) {
				before = l.stateCount()
			}
			l.holdRenames()
			s.Rename("taken")
			if got := s.Name(); got != "taken" {
				t.Fatalf("optimistic name = %q", got)
			}
			l.release()
			waitName(t, s, name)
		})
	}
}

// One side from before rename numbers: renames work as they did.
func TestRenameWithAnOlderPeer(t *testing.T) {
	d := newRenameDaemon(t)
	old, cur := newRenameLink(t, d, true), newRenameLink(t, d, false)
	a := quietTab(t, old.hub())
	b := cur.hub().Adopt(a.TabID(), 80, 24)
	a.Rename("from old")
	waitName(t, b, "from old")
	b.Rename("from new")
	waitName(t, a, "from new")
	a.Rename("")
	waitName(t, b, "")
	if slices.ContainsFunc(old.seqs, func(s uint64) bool { return s != 0 }) {
		t.Errorf("sent rename numbers %v to a daemon that doesn't list them", old.seqs)
	}
	if old.sent(func(f protocol.TabState) bool { return f.RenameSeq != 0 }) {
		t.Error("a client that sent no rename number got one")
	}
}

// A tab that is detached and adopted again on one connection: the
// daemon still has the number of the rename made before that.
func TestOlderTabStateAfterAdoptingAgain(t *testing.T) {
	d := newRenameDaemon(t)
	l := newRenameLink(t, d, false)
	h := l.hub()
	first := quietTab(t, h)
	first.Rename("one")
	first.Rename("old")
	waitRename(t, "the first renames are confirmed", func() bool {
		return l.sent(func(f protocol.TabState) bool { return f.RenameSeq == 2 })
	})
	first.Detach()
	s := h.Adopt(first.TabID(), 80, 24)
	if s == first {
		t.Fatal("the detached source is still in use")
	}
	l.holdRenames()
	s.Rename("new")
	sendState(t, d, s, "stale")
	if got := s.Name(); got != "new" {
		t.Errorf("name = %q after a stale state, want new", got)
	}
}
