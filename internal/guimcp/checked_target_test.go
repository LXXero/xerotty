package guimcp_test

import (
	"bufio"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/LXXero/xerotty/internal/clientproto"
	"github.com/LXXero/xerotty/internal/config"
	"github.com/LXXero/xerotty/internal/daemon"
	"github.com/LXXero/xerotty/internal/daemonsource"
	"github.com/LXXero/xerotty/internal/guimcp"
	"github.com/LXXero/xerotty/internal/protocol"
	"github.com/LXXero/xerotty/internal/terminal"
)

var sendTools = []struct{ name, field string }{{"send_paste", "text"}, {"send_input", "bytes"}}

// relay stands between the GUI and its daemon. It can hide the
// checked-target capability, which makes a real daemon look like one
// that lists only checked-input, and it reports each conditional write
// it has passed on.
type relay struct {
	d          *daemon.Daemon
	hideTarget atomic.Bool
	checked    chan struct{}

	mu    sync.Mutex
	conns []net.Conn
}

// dial connects a client to the daemon through the relay.
func (r *relay) dial() net.Conn {
	gui, client := net.Pipe()
	server, daemonEnd := net.Pipe()
	r.mu.Lock()
	r.conns = append(r.conns, client, server)
	r.mu.Unlock()
	go r.d.ServeConn(daemonEnd)
	go r.forward(server, client)
	go r.forward(client, server)
	return gui
}

// drop cuts every connection, as a lost network would.
func (r *relay) drop() {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, c := range r.conns {
		_ = c.Close()
	}
	r.conns = nil
}

func (r *relay) forward(dst, src net.Conn) {
	defer dst.Close()
	fr := protocol.NewFrameReader(src)
	for {
		mt, body, err := fr.ReadFrame()
		if err != nil {
			return
		}
		if mt == protocol.MsgHelloAck && r.hideTarget.Load() {
			var ack protocol.HelloAck
			if _, err := ack.UnmarshalMsg(body); err != nil {
				return
			}
			ack.Caps = slices.DeleteFunc(ack.Caps, func(c string) bool { return c == protocol.CapCheckedTarget })
			body, _ = ack.MarshalMsg(nil)
		}
		frame := binary.BigEndian.AppendUint32(nil, uint32(len(body)+1))
		frame = append(append(frame, byte(mt)), body...)
		if _, err := dst.Write(frame); err != nil {
			return
		}
		if mt == protocol.MsgInputChecked {
			r.checked <- struct{}{}
		}
	}
}

// hostBackend serves one real Source as a tab of the given host, listed
// the way the app lists it.
type hostBackend struct {
	fakeBackend
	host string
	src  *daemonsource.Source
}

func (b *hostBackend) id() string { return guimcp.MakeNSID(b.host, b.src.TabID()) }

func (b *hostBackend) SourceFor(id string) (*daemonsource.Source, bool) { return b.src, id == b.id() }

func (b *hostBackend) ListTabs() []guimcp.TabRef {
	return []guimcp.TabRef{{
		NSID: b.id(), Host: b.host, Name: b.src.Name(), Title: b.src.Title(), Foreground: b.src.ForegroundProcessName(),
	}}
}

type targetTab struct {
	t      *testing.T
	d      *daemon.Daemon
	hub    *daemonsource.Hub
	relay  *relay
	b      *hostBackend
	server *guimcp.Server
	dir    string
	mcp    *mcpConn
	calls  int
}

// recorder is a shell script that keeps every byte typed into the tab
// in the file "typed", with nothing shown on the screen. Its foreground
// process is sh until the file "go" exists and cat from then on.
const recorder = `stty raw -echo; : > typed; echo ready; while [ ! -e go ]; do sleep 0.02; done; exec cat > typed`

func newTargetTab(t *testing.T, host string, hideTarget bool, argv ...string) *targetTab {
	t.Helper()
	cfg := config.Default()
	r := &relay{d: daemon.New(&cfg, filepath.Join(t.TempDir(), "unused.sock")), checked: make(chan struct{}, 16)}
	t.Cleanup(func() { r.drop(); _ = r.d.Stop() })
	r.hideTarget.Store(hideTarget)
	dialHub := func() (*clientproto.Client, *protocol.Attached, error) {
		cli := clientproto.Wrap(r.dial())
		if _, err := cli.Hello("gui"); err != nil {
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
		case <-time.After(5 * time.Second):
			_ = cli.Close()
			return nil, nil, fmt.Errorf("not attached")
		}
	}
	cli, _, err := dialHub()
	if err != nil {
		t.Fatal(err)
	}
	hub := daemonsource.NewHub(cli)
	hub.SetRedial(dialHub)
	t.Cleanup(hub.Stop)

	dir := t.TempDir()
	if len(argv) == 0 {
		argv = []string{"sh", "-c", recorder}
	}
	src, err := hub.NewTabIn(0, 80, 24, dir, &terminal.LaunchCmd{Argv: argv})
	if err != nil {
		t.Fatal(err)
	}
	b := &hostBackend{host: host, src: src}
	tab := &targetTab{t: t, d: r.d, hub: hub, relay: r, b: b, dir: dir}
	tab.server = guimcp.New(b, filepath.Join(t.TempDir(), "unused.sock"))
	tab.mcp = tab.dialMCP()
	return tab
}

// dialMCP opens a connection to the GUI's MCP server.
func (tab *targetTab) dialMCP() *mcpConn { return dialServer(tab.t, tab.server) }

func dialServer(t *testing.T, server *guimcp.Server) *mcpConn {
	agent, end := net.Pipe()
	t.Cleanup(func() { _ = agent.Close() })
	go server.ServeConn(end)
	return &mcpConn{conn: agent, br: bufio.NewReader(agent)}
}

func newRecorderTab(t *testing.T, host string, hideTarget bool) *targetTab {
	tab := newTargetTab(t, host, hideTarget)
	eventually(t, "the program is ready", func() bool {
		return strings.Contains(string(tab.call("get_screen", nil)), "ready") && tab.listed().Foreground == "sh"
	})
	return tab
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !ok(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("never happened: %s", what)
		}
	}
}

func (tab *targetTab) try(tool string, args map[string]any) (json.RawMessage, int) {
	tab.t.Helper()
	all := map[string]any{"tab_id": tab.b.id()}
	for k, v := range args {
		all[k] = v
	}
	if tool == "list_tabs" {
		all = nil
	}
	tab.calls++
	res, rerr := tab.mcp.call(tab.t, tab.calls, tool, all)
	if rerr != nil {
		return nil, rerr.Code
	}
	return res, 0
}

func (tab *targetTab) call(tool string, args map[string]any) json.RawMessage {
	tab.t.Helper()
	res, code := tab.try(tool, args)
	if code != 0 {
		tab.t.Fatalf("%s %v: error %d", tool, args, code)
	}
	return res
}

type listedTab struct{ Label, Foreground string }

func (tab *targetTab) listed() listedTab {
	tab.t.Helper()
	var out []listedTab
	if err := json.Unmarshal(tab.call("list_tabs", nil), &out); err != nil || len(out) != 1 {
		tab.t.Fatalf("list_tabs: %v, %d tabs", err, len(out))
	}
	return out[0]
}

type targetScreen struct {
	InputSeq      *uint64 `json:"input_seq"`
	ScreenSeq     *uint64 `json:"screen_seq"`
	CheckedTarget any     `json:"checked_target"`
	IfLabel       any     `json:"if_label"`
	IfForeground  any     `json:"if_foreground"`
}

func (tab *targetTab) screen() targetScreen {
	tab.t.Helper()
	var s targetScreen
	if err := json.Unmarshal(tab.call("get_screen", nil), &s); err != nil {
		tab.t.Fatal(err)
	}
	if s.InputSeq == nil || s.ScreenSeq == nil {
		tab.t.Fatal("get_screen has no counters")
	}
	return s
}

// conditions are all four, as an agent takes them from its two reads.
func (tab *targetTab) conditions() map[string]any {
	tab.t.Helper()
	s, l := tab.screen(), tab.listed()
	return map[string]any{
		"if_input_seq": *s.InputSeq, "if_screen_seq": *s.ScreenSeq, "if_label": l.Label, "if_foreground": l.Foreground,
	}
}

func with(args map[string]any, k string, v any) map[string]any {
	out := map[string]any{k: v}
	for key, val := range args {
		if key != k {
			out[key] = val
		}
	}
	return out
}

func (tab *targetTab) wantSameCounters(cond map[string]any) {
	tab.t.Helper()
	if s := tab.screen(); *s.InputSeq != cond["if_input_seq"] || *s.ScreenSeq != cond["if_screen_seq"] {
		tab.t.Fatalf("counters moved to %d, %d from %v: this test must refuse for another reason", *s.InputSeq, *s.ScreenSeq, cond)
	}
}

// wantTyped ends the recording and compares all the program ever read.
func (tab *targetTab) wantTyped(want string) {
	tab.t.Helper()
	if err := os.WriteFile(filepath.Join(tab.dir, "go"), nil, 0o600); err != nil {
		tab.t.Fatal(err)
	}
	tab.call("send_input", map[string]any{"bytes": "END"})
	var got string
	eventually(tab.t, "END is recorded", func() bool {
		b, _ := os.ReadFile(filepath.Join(tab.dir, "typed"))
		got = string(b)
		return strings.HasSuffix(got, "END")
	})
	if got != want+"END" {
		tab.t.Errorf("the program read %q, want %q", got, want+"END")
	}
}

func (tab *targetTab) rename(name string) {
	tab.t.Helper()
	if !tab.d.RenameTab(tab.d.SessionByName("default"), tab.b.src.TabID(), name) {
		tab.t.Fatal("rename failed")
	}
}

// switchForeground makes the program replace itself: sh becomes cat,
// with no input and no output.
func (tab *targetTab) switchForeground() {
	tab.t.Helper()
	if err := os.WriteFile(filepath.Join(tab.dir, "go"), nil, 0o600); err != nil {
		tab.t.Fatal(err)
	}
	term := tab.d.SessionByName("default").Tab(tab.b.src.TabID()).Term
	eventually(tab.t, "cat is in the foreground", func() bool { return term.ForegroundProcessName() == "cat" })
}

const refused = `{"written":false}`

func (tab *targetTab) wantRefused(tool, field string, cond map[string]any) {
	tab.t.Helper()
	if got := string(tab.call(tool, with(cond, field, "report"))); got != refused {
		tab.t.Errorf("%s = %s, want %s", tool, got, refused)
	}
}

func (tab *targetTab) wantWritten(tool, field, text string, cond map[string]any) {
	tab.t.Helper()
	res := tab.call(tool, with(cond, field, text))
	var got struct {
		Written  bool
		InputSeq uint64 `json:"input_seq"`
	}
	if err := json.Unmarshal(res, &got); err != nil || !got.Written || got.InputSeq != cond["if_input_seq"].(uint64)+1 {
		tab.t.Fatalf("%s = %s, want one write after %v", tool, res, cond["if_input_seq"])
	}
	if now := *tab.screen().InputSeq; now != got.InputSeq {
		tab.t.Errorf("%s returned input_seq %d, get_screen says %d", tool, got.InputSeq, now)
	}
}

func TestCheckedTargetWritesOnce(t *testing.T) {
	for _, name := range []string{"", "build: main"} {
		t.Run("name "+name, func(t *testing.T) {
			t.Parallel()
			tab := newRecorderTab(t, "local", false)
			if name != "" {
				tab.rename(name)
				eventually(t, "the name is listed", func() bool { return tab.listed().Label == name })
			}
			s := tab.screen()
			if s.CheckedTarget != true || s.IfLabel != true || s.IfForeground != true {
				t.Errorf("get_screen flags = %v, %v, %v; want all true", s.CheckedTarget, s.IfLabel, s.IfForeground)
			}
			want := ""
			for _, tool := range sendTools {
				tab.wantWritten(tool.name, tool.field, tool.name+";", tab.conditions())
				want += tool.name + ";"
			}
			tab.wantTyped(want)
		})
	}
}

// Each change leaves both counters as they were, so only the daemon's
// comparison of the label or foreground can stop the write.
func TestCheckedTargetRefusesAChange(t *testing.T) {
	for _, tc := range []struct {
		name   string
		drop   string // the condition not under test
		change func(*targetTab)
	}{
		{"rename", "if_foreground", func(tab *targetTab) { tab.rename("deploy") }},
		{"foreground", "if_label", (*targetTab).switchForeground},
		{"foreground in an unnamed tab's label", "if_foreground", (*targetTab).switchForeground},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			tab := newRecorderTab(t, "local", false)
			cond := tab.conditions()
			delete(cond, tc.drop)
			tc.change(tab)
			tab.wantSameCounters(cond)
			for _, tool := range sendTools {
				tab.wantRefused(tool.name, tool.field, cond)
			}
			tab.wantSameCounters(cond)
			tab.wantTyped("")
		})
	}
}

// The change comes after the daemon has queued the request, behind
// input for another tab whose program isn't reading.
func TestCheckedTargetComparesAtTheWrite(t *testing.T) {
	for _, tc := range []struct {
		name   string
		drop   string
		change func(*targetTab)
	}{
		{"unchanged", "", nil},
		{"rename", "if_foreground", func(tab *targetTab) { tab.rename("deploy") }},
		{"foreground", "if_label", (*targetTab).switchForeground},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			tab := newRecorderTab(t, "local", false)
			busyDir := t.TempDir()
			busy, err := tab.hub.NewTabIn(0, 80, 24, busyDir, &terminal.LaunchCmd{Argv: []string{"sh", "-c", recorder}})
			if err != nil {
				t.Fatal(err)
			}
			busyTerm := tab.d.SessionByName("default").Tab(busy.TabID()).Term
			eventually(t, "the second program is ready", func() bool {
				_, err := os.Stat(filepath.Join(busyDir, "typed"))
				return err == nil
			})
			cond := tab.conditions()
			delete(cond, tc.drop)
			before := busyTerm.InputSeq()
			if _, err := busy.AgentWrite(make([]byte, 1<<20)); err != nil {
				t.Fatal(err)
			}
			eventually(t, "the input worker is busy", func() bool { return busyTerm.InputSeq() > before })

			sender := tab.dialMCP()
			reply := make(chan string, 1)
			go func() {
				res, _ := sender.call(t, 1, "send_input", with(with(cond, "bytes", "report"), "tab_id", tab.b.id()))
				reply <- string(res)
			}()
			select {
			case <-tab.relay.checked:
			case <-time.After(5 * time.Second):
				t.Fatal("the request never left the GUI")
			}
			// The daemon reads one connection in order: once it answers
			// this, it has queued the request before it.
			tab.wantSameCounters(cond)
			select {
			case got := <-reply:
				t.Fatalf("answered %s before the queue moved", got)
			default:
			}
			if tc.change != nil {
				tc.change(tab)
				tab.wantSameCounters(cond)
			}
			if err := os.WriteFile(filepath.Join(busyDir, "go"), nil, 0o600); err != nil {
				t.Fatal(err)
			}
			got := <-reply
			if tc.change == nil {
				if !strings.Contains(got, `"written":true`) {
					t.Errorf("reply %s, want it written", got)
				}
				tab.wantTyped("report")
				return
			}
			if got != refused {
				t.Errorf("reply %s, want %s", got, refused)
			}
			tab.wantTyped("")
		})
	}
}

func TestCheckedTargetOnACountersOnlyDaemon(t *testing.T) {
	t.Parallel()
	tab := newRecorderTab(t, "local", true)
	if s := tab.screen(); s.CheckedTarget != nil || s.IfLabel != nil || s.IfForeground != nil {
		t.Errorf("get_screen flags = %v, %v, %v; want none", s.CheckedTarget, s.IfLabel, s.IfForeground)
	}
	cond := tab.conditions()
	for _, tool := range sendTools {
		for _, drop := range []string{"if_label", "if_foreground", ""} {
			args := with(cond, tool.field, "report")
			delete(args, drop)
			if res, code := tab.try(tool.name, args); code == 0 {
				t.Errorf("%s without %q = %s, want an error", tool.name, drop, res)
			}
		}
	}
	select {
	case <-tab.relay.checked:
		t.Error("the daemon was sent a condition it can't compare")
	default:
	}
	tab.wantSameCounters(cond)
	want := ""
	for _, tool := range sendTools {
		cond := tab.conditions()
		delete(cond, "if_label")
		delete(cond, "if_foreground")
		tab.wantWritten(tool.name, tool.field, tool.name+";", cond)
		want += tool.name + ";"
	}
	tab.wantTyped(want)
}

// The daemon behind a tab can be replaced by a newer or older one.
func TestCheckedTargetIsReadAgainAfterAReconnect(t *testing.T) {
	t.Parallel()
	tab := newRecorderTab(t, "local", true)
	for _, hide := range []bool{false, true} {
		old := tab.hub.Client()
		tab.relay.hideTarget.Store(hide)
		tab.relay.drop()
		eventually(t, "the GUI reconnects", func() bool {
			return tab.hub.Client() != old && strings.Contains(string(tab.call("get_screen", nil)), "input_seq")
		})
		if got := tab.screen().CheckedTarget == true; got == hide {
			t.Errorf("capability hidden %v: checked_target = %v", hide, got)
		}
		cond := tab.conditions()
		if hide {
			if res, code := tab.try("send_input", with(cond, "bytes", "report")); code == 0 {
				t.Errorf("after the downgrade: %s, want an error", res)
			}
		} else {
			tab.wantWritten("send_input", "bytes", "upgraded", cond)
		}
	}
	tab.wantTyped("upgraded")
}

func TestAnyConditionKeyIsConditional(t *testing.T) {
	t.Parallel()
	tab := newRecorderTab(t, "local", false)
	cond := tab.conditions()
	for _, tool := range sendTools {
		for key := range cond {
			bad := map[string]map[string]any{
				"alone":      {key: cond[key]},
				"null alone": {key: nil},
				"null":       with(cond, key, nil),
				"wrong type": with(cond, key, []int{1}),
			}
			if key == "if_label" || key == "if_foreground" {
				bad["number"] = with(cond, key, 7)
			} else {
				bad["string"] = with(cond, key, "7")
				bad["missing"] = with(cond, "text", nil)
				delete(bad["missing"], "text")
				delete(bad["missing"], key)
			}
			for name, args := range bad {
				if res, code := tab.try(tool.name, with(args, tool.field, "report")); code != -32602 {
					t.Errorf("%s, %s %s: reply %s, code %d; want -32602", tool.name, key, name, res, code)
				}
			}
		}
	}
	tab.wantSameCounters(cond)
	want := ""
	for _, tool := range sendTools {
		if got := string(tab.call(tool.name, map[string]any{tool.field: tool.name + ";"})); got != `{"ok":true}` {
			t.Errorf("%s without conditions = %s", tool.name, got)
		}
		want += tool.name + ";"
	}
	tab.wantTyped(want)
}

func TestCheckedTargetOnARemoteTab(t *testing.T) {
	t.Parallel()
	tab := newRecorderTab(t, "me@kh:2222", false)
	cond := tab.conditions()
	if cond["if_label"] != "me@kh:2222: sh" {
		t.Fatalf("label %q", cond["if_label"])
	}
	for _, label := range []string{"sh", "kh: sh", "me@kh:2222:sh", "local: sh", "me@kh:2222: me@kh:2222: sh", ""} {
		for _, tool := range sendTools {
			tab.wantRefused(tool.name, tool.field, with(cond, "if_label", label))
		}
	}
	tab.wantSameCounters(cond)
	want := ""
	for _, tool := range sendTools {
		tab.wantWritten(tool.name, tool.field, tool.name+";", tab.conditions())
		want += tool.name + ";"
	}
	tab.wantTyped(want)
}

// The app's title is stale once the shell is back. The GUI's label and
// the daemon's must drop it alike.
func TestCheckedTargetAfterAnAppExits(t *testing.T) {
	for _, host := range []string{"local", "kh"} {
		t.Run(host, func(t *testing.T) {
			t.Parallel()
			prefix := ""
			if host != "local" {
				prefix = host + ": "
			}
			tab := newTargetTab(t, host, false, "env", "-u", "PROMPT_COMMAND", "-u", "BASH_ENV", "PS1=$ ", "bash", "--norc", "--noprofile", "-i")
			app := "#!/bin/sh\nprintf '\\033]0;My App\\007'\nread line\n"
			if err := os.WriteFile(filepath.Join(tab.dir, "titleapp"), []byte(app), 0o700); err != nil {
				t.Fatal(err)
			}
			eventually(t, "the shell is ready", func() bool { return tab.listed().Foreground == "bash" })
			tab.call("send_input", map[string]any{"bytes": "./titleapp\r"})
			eventually(t, "the app's title is listed", func() bool {
				return tab.listed() == listedTab{prefix + "My App", "titleapp"}
			})
			inApp := tab.conditions()
			tab.wantWritten("send_input", "bytes", "\r", inApp)
			eventually(t, "the title is dropped", func() bool {
				return tab.listed() == listedTab{prefix + "bash", "bash"}
			})

			// The old label no longer matches, with current counters.
			cond := tab.conditions()
			tab.wantRefused("send_input", "bytes", with(cond, "if_label", inApp["if_label"]))
			tab.wantSameCounters(cond)
			tab.wantWritten("send_paste", "text", "echo wri''tten > out", cond)
			tab.call("send_input", map[string]any{"bytes": "\r"})
			eventually(t, "the command ran", func() bool {
				b, _ := os.ReadFile(filepath.Join(tab.dir, "out"))
				return string(b) == "written\n"
			})
		})
	}
}

func TestCheckedTargetStillComparesCounters(t *testing.T) {
	t.Parallel()
	tab := newRecorderTab(t, "local", false)
	term := tab.d.SessionByName("default").Tab(tab.b.src.TabID()).Term
	typed := ""
	for _, move := range []struct {
		name string
		do   func()
	}{
		{"input", func() { term.Write([]byte("k")); typed += "k" }},
		{"screen", func() { term.FeedOutput([]byte("k")) }},
	} {
		cond := tab.conditions()
		move.do()
		now := tab.screen()
		if (*now.InputSeq != cond["if_input_seq"]) != (move.name == "input") || (*now.ScreenSeq != cond["if_screen_seq"]) != (move.name == "screen") {
			t.Fatalf("%s: moved the wrong counter: %v to %d, %d", move.name, cond, *now.InputSeq, *now.ScreenSeq)
		}
		if l := tab.listed(); l.Label != cond["if_label"] || l.Foreground != cond["if_foreground"] {
			t.Fatalf("%s: the target changed to %+v", move.name, l)
		}
		for _, tool := range sendTools {
			tab.wantRefused(tool.name, tool.field, cond)
		}
	}
	tab.wantTyped(typed)
}

func TestCheckedTargetIsInTheToolCatalog(t *testing.T) {
	c := dialServer(t, guimcp.New(&fakeBackend{}, "unused.sock"))
	res, _ := c.call(t, 1, "tools/list", nil)
	var list struct {
		Tools []struct {
			Name, Description string
			InputSchema       struct {
				Properties map[string]struct{ Type string }
			}
		}
	}
	if err := json.Unmarshal(res, &list); err != nil {
		t.Fatal(err)
	}
	for _, tool := range list.Tools {
		switch tool.Name {
		case "get_screen":
			for _, f := range []string{"checked_target", "if_label", "if_foreground"} {
				if !strings.Contains(tool.Description, f) {
					t.Errorf("get_screen's description lacks %s", f)
				}
			}
		case "send_input", "send_paste":
			for f, typ := range map[string]string{"if_input_seq": "integer", "if_screen_seq": "integer", "if_label": "string", "if_foreground": "string"} {
				if got := tool.InputSchema.Properties[f].Type; got != typ {
					t.Errorf("%s: %s has type %q, want %q", tool.Name, f, got, typ)
				}
			}
		}
	}
}
