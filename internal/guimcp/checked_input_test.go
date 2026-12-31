package guimcp_test

import (
	"encoding/json"
	"net"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/LXXero/xerotty/internal/clientproto"
	"github.com/LXXero/xerotty/internal/config"
	"github.com/LXXero/xerotty/internal/daemon"
	"github.com/LXXero/xerotty/internal/daemonsource"
	"github.com/LXXero/xerotty/internal/protocol"
	"github.com/LXXero/xerotty/internal/terminal"
	"github.com/LXXero/xerotty/internal/testutil"
)

// sourceBackend serves one real Source under every tab id.
type sourceBackend struct {
	fakeBackend
	src *daemonsource.Source
}

func (b *sourceBackend) SourceFor(string) (*daemonsource.Source, bool) { return b.src, true }

func attachHub(t *testing.T, sock, name string) *daemonsource.Hub {
	t.Helper()
	cli, err := clientproto.Dial(sock)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { _ = cli.Close() })
	if _, err := cli.Hello(name); err != nil {
		t.Fatalf("hello: %v", err)
	}
	go cli.Run()
	if err := cli.Attach("", false); err != nil {
		t.Fatalf("attach: %v", err)
	}
	<-cli.Attached()
	hub := daemonsource.NewHub(cli)
	t.Cleanup(hub.Stop)
	return hub
}

type screenReply struct {
	Cols, Rows int
	Lines      []string
	Cursor     struct{ Row, Col int }
	InputSeq   *uint64 `json:"input_seq"`
	ScreenSeq  *uint64 `json:"screen_seq"`
}

type checkedTab struct {
	t       *testing.T
	mcp     *mcpConn
	src     *daemonsource.Source // the GUI's own view of the tab
	other   *daemonsource.Source // the same tab from another machine
	request int
}

// newCheckedTab runs cat in a tab of a private daemon, behind a GUI
// MCP server, with a second client attached.
func newCheckedTab(t *testing.T) *checkedTab {
	t.Helper()
	sock := filepath.Join(testutil.SockDir(t), "xerottyd.sock")
	cfg := config.Default()
	d := daemon.New(&cfg, sock)
	done := make(chan error, 1)
	go func() { done <- d.Run() }()
	t.Cleanup(func() { _ = d.Stop(); <-done })
	time.Sleep(50 * time.Millisecond)

	src, err := attachHub(t, sock, "gui").NewTabIn(0, 80, 24, "", &terminal.LaunchCmd{Argv: []string{"cat"}})
	if err != nil {
		t.Fatalf("new tab: %v", err)
	}
	other := attachHub(t, sock, "laptop").Adopt(src.TabID(), 80, 24)
	mcp, closeMCP := dial(t, startServer(t, &sourceBackend{src: src}))
	t.Cleanup(closeMCP)
	tab := &checkedTab{t: t, mcp: mcp, src: src, other: other}
	// Settle: a second client's resize can still arrive.
	last := tab.screen()
	for quiet := 0; quiet < 10; {
		time.Sleep(20 * time.Millisecond)
		now := tab.screen()
		if *now.ScreenSeq == *last.ScreenSeq {
			quiet++
		} else {
			quiet = 0
		}
		last = now
	}
	return tab
}

func (c *checkedTab) screen() screenReply {
	c.t.Helper()
	c.request++
	res, rerr := c.mcp.call(c.t, c.request, "get_screen", map[string]any{"tab_id": "local:1"})
	if rerr != nil {
		c.t.Fatalf("get_screen: %+v", rerr)
	}
	var s screenReply
	if err := json.Unmarshal(res, &s); err != nil {
		c.t.Fatal(err)
	}
	if s.InputSeq == nil || s.ScreenSeq == nil {
		c.t.Fatalf("get_screen has no counters: %s", res)
	}
	return s
}

func (c *checkedTab) waitFor(want string) screenReply {
	c.t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if s := c.screen(); strings.Contains(strings.Join(s.Lines, "\n"), want) {
			return s
		}
	}
	c.t.Fatalf("%q never appeared", want)
	return screenReply{}
}

// send makes a checked send_paste or send_input and returns the raw
// reply: its exact shape is what callers match on.
func (c *checkedTab) send(tool, field, text string, s screenReply) string {
	c.t.Helper()
	c.request++
	res, rerr := c.mcp.call(c.t, c.request, tool, map[string]any{
		"tab_id": "local:1", field: text, "if_input_seq": *s.InputSeq, "if_screen_seq": *s.ScreenSeq,
	})
	if rerr != nil {
		c.t.Fatalf("%s: %+v", tool, rerr)
	}
	return string(res)
}

func TestCheckedSendWritesToAnUnchangedTab(t *testing.T) {
	tab := newCheckedTab(t)
	s := tab.screen()
	if s.Cols != 80 || s.Rows != 24 {
		t.Errorf("screen is %dx%d, want 80x24", s.Cols, s.Rows)
	}
	for _, step := range []struct{ tool, field, text, shows string }{
		{"send_paste", "text", "report", "report"},
		{"send_input", "bytes", "\r", "report\nreport"},
	} {
		reply := tab.send(step.tool, step.field, step.text, s)
		var got struct {
			Written  bool
			InputSeq uint64 `json:"input_seq"`
		}
		if err := json.Unmarshal([]byte(reply), &got); err != nil || !got.Written || got.InputSeq != *s.InputSeq+1 {
			t.Fatalf("%s = %s, want written with input_seq %d", step.tool, reply, *s.InputSeq+1)
		}
		s = tab.waitFor(step.shows)
		if *s.InputSeq != got.InputSeq {
			t.Errorf("%s: get_screen input_seq %d, reply said %d", step.tool, *s.InputSeq, got.InputSeq)
		}
	}
	if s.Cursor.Row != 2 || s.Cursor.Col != 0 {
		t.Errorf("cursor %+v, want row 2 col 0", s.Cursor)
	}
}

// Someone types after the agent read the screen: their text stays
// alone, whichever machine they type on.
func TestCheckedSendRefusesAfterAKey(t *testing.T) {
	for _, tool := range []struct{ name, field string }{{"send_paste", "text"}, {"send_input", "bytes"}} {
		for _, from := range []string{"this GUI", "another machine"} {
			t.Run(tool.name+" "+from, func(t *testing.T) {
				tab := newCheckedTab(t)
				s := tab.screen()
				if from == "this GUI" {
					// Not waited for: the key can still be queued in
					// the daemon when the checked write arrives.
					_, _ = tab.src.Write([]byte("draft"))
				} else {
					_, _ = tab.other.Write([]byte("draft"))
					tab.waitFor("draft")
				}
				if reply := tab.send(tool.name, tool.field, "report", s); reply != `{"written":false}` {
					t.Fatalf("reply %s, want {\"written\":false}", reply)
				}
				_, _ = tab.src.Write([]byte("END"))
				if got := tab.waitFor("END").Lines[0]; strings.TrimSpace(got) != "draftEND" {
					t.Errorf("line is %q, want the draft alone", got)
				}
			})
		}
	}
}

// get_screen also refreshes the input age list_tabs reports, so a key
// from another machine is never both counted and reported as old.
func TestGetScreenRefreshesInputAge(t *testing.T) {
	tab := newCheckedTab(t)
	time.Sleep(300 * time.Millisecond)
	before := *tab.screen().InputSeq
	pressed := time.Now()
	_, _ = tab.other.Write([]byte("k"))
	for *tab.screen().InputSeq == before {
		if time.Since(pressed) > 5*time.Second {
			t.Fatal("the key was never counted")
		}
	}
	// 5 ms: ages travel in whole milliseconds.
	if last := tab.src.LastInput(); last.Before(pressed.Add(-5 * time.Millisecond)) {
		t.Errorf("last input is %v before the key", pressed.Sub(last))
	}
}

func TestCheckedSendNeedsBothCounters(t *testing.T) {
	tab := newCheckedTab(t)
	seq := *tab.screen().InputSeq
	for _, only := range []string{"if_input_seq", "if_screen_seq"} {
		_, rerr := tab.mcp.call(t, 900, "send_paste", map[string]any{"tab_id": "local:1", "text": "report", only: seq})
		if rerr == nil || rerr.Code != -32602 {
			t.Errorf("%s alone: error %+v, want -32602", only, rerr)
		}
	}
	for _, tool := range []string{"send_paste", "send_input"} {
		field := map[string]string{"send_paste": "text", "send_input": "bytes"}[tool]
		_, rerr := tab.mcp.call(t, 901, tool, map[string]any{"tab_id": "local:1", field: "report", "if_input_seq": nil, "if_screen_seq": nil})
		if rerr == nil || rerr.Code != -32602 {
			t.Errorf("%s with null counters: error %+v, want -32602", tool, rerr)
		}
	}
	if got := *tab.screen().InputSeq; got != seq {
		t.Errorf("input counter moved from %d to %d", seq, got)
	}
}

// A daemon without the capability closes the connection on an unknown
// message. It must get none, and never an unchecked write instead.
func TestCheckedSendOnAnOlderDaemon(t *testing.T) {
	a, b := net.Pipe()
	defer b.Close()
	unexpected := make(chan protocol.MsgType, 16)
	go func() {
		fr := protocol.NewFrameReader(b)
		if _, _, err := fr.ReadFrame(); err != nil {
			return
		}
		_ = protocol.WriteFrame(b, protocol.MsgHelloAck, &protocol.HelloAck{ServerVersion: protocol.ProtocolVersion})
		for {
			mt, _, err := fr.ReadFrame()
			if err != nil {
				return
			}
			switch mt {
			case protocol.MsgScreenReq, protocol.MsgInputChecked, protocol.MsgInputBytes, protocol.MsgInputPaste:
				unexpected <- mt
			}
		}
	}()
	cli := clientproto.Wrap(a)
	defer cli.Close()
	if _, err := cli.Hello("gui"); err != nil {
		t.Fatalf("hello: %v", err)
	}
	go cli.Run()
	hub := daemonsource.NewHub(cli)
	defer hub.Stop()
	mcp, closeMCP := dial(t, startServer(t, &sourceBackend{src: hub.Adopt(7, 80, 24)}))
	defer closeMCP()

	res, rerr := mcp.call(t, 1, "get_screen", map[string]any{"tab_id": "local:7"})
	if rerr != nil {
		t.Fatalf("get_screen: %+v", rerr)
	}
	if strings.Contains(string(res), "_seq") || !strings.Contains(string(res), `"cols":80`) {
		t.Errorf("get_screen = %s, want the mirrored screen without counters", res)
	}
	if _, rerr = mcp.call(t, 2, "send_paste", map[string]any{"tab_id": "local:7", "text": "report", "if_input_seq": 1, "if_screen_seq": 1}); rerr == nil {
		t.Error("a checked send to an older daemon did not fail")
	}
	select {
	case mt := <-unexpected:
		t.Errorf("the older daemon was sent message type %v", mt)
	case <-time.After(200 * time.Millisecond):
	}
}
