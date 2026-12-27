package guimcp_test

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/LXXero/xerotty/internal/daemonsource"
	"github.com/LXXero/xerotty/internal/guimcp"
	"github.com/LXXero/xerotty/internal/tabevents"
	"github.com/LXXero/xerotty/internal/testutil"
)

// fakeBackend is a guimcp.Backend that doesn't need the GUI or a
// real daemon. It returns a fixed tab list and records writes so
// tests can assert send_input / send_paste routing. SourceFor
// returns nil for resolution misses (matching the real "tab not
// found" path) and a sentinel for hits — but since guimcp calls
// real *daemonsource.Source methods on the result, we can only
// safely exercise the resolve-MISS path + the read paths that go
// through ListTabs. send_input/send_paste resolution is tested via
// the NSID round-trip + a not-found assertion.
//
// To exercise the WRITE path against a real Source without a
// daemon, we'd need a live hub; that's covered by the daemonsource
// integration tests. Here we focus on guimcp's own logic:
// JSON-RPC framing, MCP envelope, list_tabs field mapping,
// namespaced-ID parsing, and not-found handling.
type fakeBackend struct {
	tabs    []guimcp.TabRef
	created []string
	cwds    []string
	closed  []string
	renamed []string

	// Event hosts: one ring per host namespace (events_test.go).
	evMu  sync.Mutex
	rings map[string]*tabevents.Ring
	// deaf hosts answer non-blocking reads but never wake a blocking
	// one (it ends only when its context does).
	deaf map[string]bool

	// Hosts attached through AttachHost, in call order; attachErr
	// makes AttachHost fail.
	attached  []string
	attachErr error
}

func (f *fakeBackend) AttachHost(_ context.Context, host string) (bool, error) {
	if f.attachErr != nil {
		return false, f.attachErr
	}
	f.evMu.Lock()
	defer f.evMu.Unlock()
	already := slices.Contains(f.attached, host)
	if !already {
		f.attached = append(f.attached, host)
	}
	return already, nil
}

func (f *fakeBackend) ListHosts(context.Context) ([]guimcp.HostRef, error) {
	return []guimcp.HostRef{
		{Name: "local", Attached: true},
		{Name: "xhtpc", KnownFrom: []string{"ssh_config"}},
	}, nil
}

func (f *fakeBackend) EventHosts() []string {
	f.evMu.Lock()
	defer f.evMu.Unlock()
	var out []string
	for h := range f.rings {
		out = append(out, h)
	}
	return append(out, f.attached...)
}

func (f *fakeBackend) WaitEvents(ctx context.Context, host string, q tabevents.Query) (tabevents.Result, error) {
	f.evMu.Lock()
	r, deaf := f.rings[host], f.deaf[host]
	f.evMu.Unlock()
	if r == nil {
		return tabevents.Result{}, fmt.Errorf("no daemon hub for host %q", host)
	}
	if deaf && q.Timeout > 0 {
		<-ctx.Done()
		return tabevents.Result{}, ctx.Err()
	}
	return r.Read(ctx, q), nil
}

func (f *fakeBackend) ListTabs() []guimcp.TabRef { return f.tabs }

func (f *fakeBackend) CreateTab(host, name string, cols, rows int, cwd string) (string, bool, error) {
	if host == "" {
		host = "local"
	}
	f.cwds = append(f.cwds, cwd)
	f.created = append(f.created, host+"/"+name)
	// Second create under the same name reports reuse, mirroring the
	// daemon's find-or-create semantics.
	reused := false
	for _, prev := range f.created[:len(f.created)-1] {
		if prev == host+"/"+name && name != "" {
			reused = true
		}
	}
	return host + ":99", reused, nil
}

func (f *fakeBackend) CloseTab(nsID string) error {
	f.closed = append(f.closed, nsID)
	return nil
}
func (f *fakeBackend) RenameTab(nsID, name string) error {
	f.renamed = append(f.renamed, nsID+"="+name)
	return nil
}
func (f *fakeBackend) SourceFor(nsID string) (*daemonsource.Source, bool) {
	// No real Source available without a daemon — report miss.
	// Tests that need a hit go through the daemonsource integration
	// suite. This still exercises guimcp's not-found branch + the
	// fact that it parses + looks up the namespaced ID.
	return nil, false
}

func dial(t *testing.T, path string) (*mcpConn, func()) {
	t.Helper()
	conn, err := net.Dial("unix", path)
	if err != nil {
		t.Fatalf("dial %s: %v", path, err)
	}
	return &mcpConn{conn: conn, br: bufio.NewReader(conn)}, func() { conn.Close() }
}

type mcpConn struct {
	conn net.Conn
	br   *bufio.Reader
}

func (c *mcpConn) call(t *testing.T, id int, method string, params any) (json.RawMessage, *struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}) {
	t.Helper()
	req := map[string]any{"jsonrpc": "2.0", "id": id, "method": method}
	if params != nil {
		req["params"] = params
	}
	enc, _ := json.Marshal(req)
	if _, err := fmt.Fprintln(c.conn, string(enc)); err != nil {
		t.Fatalf("send: %v", err)
	}
	line, err := c.br.ReadBytes('\n')
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	var resp struct {
		Result json.RawMessage `json:"result"`
		Error  *struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(line, &resp); err != nil {
		t.Fatalf("decode %s: %v", line, err)
	}
	return resp.Result, resp.Error
}

func startServer(t *testing.T, b guimcp.Backend) string {
	t.Helper()
	sock := filepath.Join(testutil.SockDir(t), "gui.mcp.sock")
	srv := guimcp.New(b, sock)
	done := make(chan error, 1)
	go func() { done <- srv.Run() }()
	t.Cleanup(func() { _ = srv.Stop(); <-done })
	// Wait for bind.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if c, err := net.Dial("unix", sock); err == nil {
			c.Close()
			return sock
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("server never bound")
	return ""
}

func TestGUIMCPInitializeAndToolsList(t *testing.T) {
	sock := startServer(t, &fakeBackend{})
	c, closeC := dial(t, sock)
	defer closeC()

	res, rerr := c.call(t, 1, "initialize", map[string]any{"protocolVersion": "2025-06-18"})
	if rerr != nil {
		t.Fatalf("initialize error: %+v", rerr)
	}
	var initOut struct {
		ServerInfo struct {
			Name string `json:"name"`
		} `json:"serverInfo"`
		Capabilities map[string]any `json:"capabilities"`
	}
	json.Unmarshal(res, &initOut)
	if initOut.ServerInfo.Name != "xerotty-gui" {
		t.Errorf("server name %q, want xerotty-gui", initOut.ServerInfo.Name)
	}
	if _, ok := initOut.Capabilities["tools"]; !ok {
		t.Errorf("no tools capability advertised")
	}

	res, _ = c.call(t, 2, "tools/list", nil)
	var tl struct {
		Tools []struct {
			Name string `json:"name"`
		} `json:"tools"`
	}
	json.Unmarshal(res, &tl)
	have := map[string]bool{}
	for _, tool := range tl.Tools {
		have[tool.Name] = true
	}
	for _, want := range []string{"list_tabs", "get_screen", "get_scrollback", "send_input", "send_paste"} {
		if !have[want] {
			t.Errorf("tools/list missing %q", want)
		}
	}
}

func TestGUIMCPListTabsAggregatesAndNamespaces(t *testing.T) {
	b := &fakeBackend{tabs: []guimcp.TabRef{
		{NSID: "local:1", Host: "local", Title: "bash", Cols: 80, Rows: 24, CWD: "/home/x", Foreground: "bash", Closed: false, ExitCode: -1, Focused: true},
		{NSID: "kh:3", Host: "kh", Title: "vim", Cols: 120, Rows: 40, CWD: "/srv", Foreground: "vim", Closed: false, ExitCode: -1, Focused: false},
		{NSID: "kh:7", Host: "kh", Title: "", Cols: 80, Rows: 24, CWD: "", Foreground: "", Closed: true, ExitCode: 0, Focused: false},
	}}
	sock := startServer(t, b)
	c, closeC := dial(t, sock)
	defer closeC()

	res, rerr := c.call(t, 1, "list_tabs", nil)
	if rerr != nil {
		t.Fatalf("list_tabs error: %+v", rerr)
	}
	var tabs []struct {
		ID         string `json:"id"`
		Host       string `json:"host"`
		Title      string `json:"title"`
		CWD        string `json:"cwd"`
		Foreground string `json:"foreground"`
		Closed     bool   `json:"closed"`
		ExitCode   int    `json:"exit_code"`
		Focused    bool   `json:"focused"`
	}
	if err := json.Unmarshal(res, &tabs); err != nil {
		t.Fatalf("decode list_tabs: %v", err)
	}
	if len(tabs) != 3 {
		t.Fatalf("want 3 tabs, got %d", len(tabs))
	}
	byID := map[string]int{}
	for i, tab := range tabs {
		byID[tab.ID] = i
	}
	// Namespacing: both hosts represented, distinct prefixes.
	if _, ok := byID["local:1"]; !ok {
		t.Errorf("missing local:1")
	}
	if _, ok := byID["kh:3"]; !ok {
		t.Errorf("missing kh:3")
	}
	// Triage metadata round-trips.
	l := tabs[byID["local:1"]]
	if l.CWD != "/home/x" || l.Foreground != "bash" || !l.Focused {
		t.Errorf("local:1 metadata wrong: %+v", l)
	}
	dead := tabs[byID["kh:7"]]
	if !dead.Closed || dead.ExitCode != 0 {
		t.Errorf("kh:7 should be closed exit 0: %+v", dead)
	}
}

// list_tabs reports each tab's label: the text on the user's tab bar,
// with no host prefix for local tabs and no leading status glyph.
func TestGUIMCPListTabsLabel(t *testing.T) {
	b := &fakeBackend{tabs: []guimcp.TabRef{
		{NSID: "local:1", Host: "local", Name: "build", Title: "zsh: ~/git", Foreground: "zsh"},
		{NSID: "local:2", Host: "local", Title: "vim notes.md", Foreground: "vim"},
		{NSID: "local:244", Host: "local", Title: "✳ Claude Code", Foreground: "claude"},
		{NSID: "kh:3", Host: "kh", Title: "⠐ Claude Code", Foreground: "claude"},
		{NSID: "kh:4", Host: "kh", Foreground: "top"},
	}}
	sock := startServer(t, b)
	c, closeC := dial(t, sock)
	defer closeC()

	res, rerr := c.call(t, 1, "list_tabs", nil)
	if rerr != nil {
		t.Fatalf("list_tabs error: %+v", rerr)
	}
	var tabs []struct {
		ID    string `json:"id"`
		Label string `json:"label"`
	}
	if err := json.Unmarshal(res, &tabs); err != nil {
		t.Fatalf("decode list_tabs: %v", err)
	}
	want := map[string]string{
		"local:1":   "build",
		"local:2":   "vim notes.md",
		"local:244": "Claude Code",
		"kh:3":      "kh: Claude Code",
		"kh:4":      "kh: top",
	}
	if len(tabs) != len(want) {
		t.Fatalf("want %d tabs, got %d", len(want), len(tabs))
	}
	for _, tab := range tabs {
		if tab.Label != want[tab.ID] {
			t.Errorf("%s label = %q, want %q", tab.ID, tab.Label, want[tab.ID])
		}
	}
}

func TestGUIMCPToolsCallEnvelope(t *testing.T) {
	b := &fakeBackend{tabs: []guimcp.TabRef{{NSID: "local:1", Host: "local"}}}
	sock := startServer(t, b)
	c, closeC := dial(t, sock)
	defer closeC()

	// tools/call list_tabs → MCP content envelope wrapping the JSON.
	res, rerr := c.call(t, 1, "tools/call", map[string]any{
		"name": "list_tabs", "arguments": map[string]any{},
	})
	if rerr != nil {
		t.Fatalf("tools/call error: %+v", rerr)
	}
	var wrap struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
		IsError bool `json:"isError"`
	}
	json.Unmarshal(res, &wrap)
	if wrap.IsError || len(wrap.Content) != 1 || wrap.Content[0].Type != "text" {
		t.Fatalf("bad envelope: %+v", wrap)
	}
	// The text payload is the JSON list_tabs result.
	var inner []map[string]any
	if err := json.Unmarshal([]byte(wrap.Content[0].Text), &inner); err != nil {
		t.Fatalf("content text not the JSON result: %v", err)
	}
	if len(inner) != 1 || inner[0]["id"] != "local:1" {
		t.Errorf("envelope content wrong: %s", wrap.Content[0].Text)
	}
}

func TestGUIMCPNamespacedResolveMiss(t *testing.T) {
	sock := startServer(t, &fakeBackend{})
	c, closeC := dial(t, sock)
	defer closeC()

	// SourceFor always misses in the fake → get_screen / send_input
	// return "tab not found", exercising guimcp's parse + lookup +
	// error path for namespaced IDs.
	for _, tc := range []struct {
		method string
		params map[string]any
	}{
		{"get_screen", map[string]any{"tab_id": "kh:99"}},
		{"send_input", map[string]any{"tab_id": "kh:99", "bytes": "ls\r"}},
		{"send_paste", map[string]any{"tab_id": "kh:99", "text": "x"}},
		{"get_scrollback", map[string]any{"tab_id": "kh:99"}},
	} {
		_, rerr := c.call(t, 1, tc.method, tc.params)
		if rerr == nil {
			t.Errorf("%s on missing tab: expected error, got success", tc.method)
			continue
		}
		if rerr.Code != -32004 {
			t.Errorf("%s: code %d, want -32004 (not found)", tc.method, rerr.Code)
		}
	}
}

func TestGUIMCPCreateAndCloseTab(t *testing.T) {
	fb := &fakeBackend{}
	sock := startServer(t, fb)
	c, closeC := dial(t, sock)
	defer closeC()

	// No host: the default hub, and no attach attempt.
	if _, rerr := c.call(t, 10, "create_tab", map[string]any{"name": "here"}); rerr != nil {
		t.Fatalf("create_tab on the default host: %+v", rerr)
	}
	if len(fb.attached) != 0 || len(fb.created) != 1 || fb.created[0] != "local/here" {
		t.Fatalf("default-host create: attached %v, created %v", fb.attached, fb.created)
	}

	// First create with a name: fresh tab.
	res, rerr := c.call(t, 1, "create_tab", map[string]any{"host": "kh", "name": "build"})
	if rerr != nil {
		t.Fatalf("create_tab: %+v", rerr)
	}
	var created struct {
		TabID  string `json:"tab_id"`
		Reused bool   `json:"reused"`
	}
	if err := json.Unmarshal(res, &created); err != nil {
		t.Fatalf("create_tab result: %v", err)
	}
	if created.TabID != "kh:99" || created.Reused {
		t.Fatalf("first create: %+v", created)
	}
	// kh had no hub, so the create attached it first.
	if len(fb.attached) != 1 || fb.attached[0] != "kh" {
		t.Fatalf("attach calls after first create: %v", fb.attached)
	}

	// Same name again: idempotent reuse.
	res, rerr = c.call(t, 2, "create_tab", map[string]any{"host": "kh", "name": "build"})
	if rerr != nil {
		t.Fatalf("create_tab reuse: %+v", rerr)
	}
	if err := json.Unmarshal(res, &created); err != nil {
		t.Fatalf("reuse result: %v", err)
	}
	if !created.Reused {
		t.Fatalf("second create with same name should report reused: %+v", created)
	}
	if len(fb.attached) != 1 {
		t.Fatalf("an attached host was attached again: %v", fb.attached)
	}

	// Close routes to the backend.
	if _, rerr := c.call(t, 3, "close_tab", map[string]any{"tab_id": "kh:99"}); rerr != nil {
		t.Fatalf("close_tab: %+v", rerr)
	}
	if len(fb.closed) != 1 || fb.closed[0] != "kh:99" {
		t.Fatalf("backend close calls: %v", fb.closed)
	}
}

func TestRenameTabRoutesToBackend(t *testing.T) {
	fb := &fakeBackend{}
	c, done := dial(t, startServer(t, fb))
	defer done()

	if _, rerr := c.call(t, 1, "rename_tab", map[string]any{"tab_id": "kh:3", "name": "logs"}); rerr != nil {
		t.Fatalf("rename_tab: %+v", rerr)
	}
	if _, rerr := c.call(t, 2, "rename_tab", map[string]any{"tab_id": "kh:3", "name": ""}); rerr != nil {
		t.Fatalf("rename_tab clear: %+v", rerr)
	}
	if want := []string{"kh:3=logs", "kh:3="}; len(fb.renamed) != 2 || fb.renamed[0] != want[0] || fb.renamed[1] != want[1] {
		t.Fatalf("backend rename calls = %v, want %v", fb.renamed, want)
	}
}

func TestAttachAndListHosts(t *testing.T) {
	fb := &fakeBackend{}
	c, done := dial(t, startServer(t, fb))
	defer done()

	var got struct {
		Host    string `json:"host"`
		Already bool   `json:"already_attached"`
	}
	for i, want := range []bool{false, true} {
		res, rerr := c.call(t, i+1, "attach_host", map[string]any{"host": "xhtpc"})
		if rerr != nil {
			t.Fatalf("attach_host: %+v", rerr)
		}
		if err := json.Unmarshal(res, &got); err != nil {
			t.Fatal(err)
		}
		if got.Host != "xhtpc" || got.Already != want {
			t.Fatalf("attach_host call %d = %+v, want already_attached=%v", i+1, got, want)
		}
	}
	if _, rerr := c.call(t, 3, "attach_host", map[string]any{}); rerr == nil || rerr.Code != -32602 {
		t.Fatalf("attach_host without host: %+v, want -32602", rerr)
	}

	res, rerr := c.call(t, 4, "list_hosts", nil)
	if rerr != nil {
		t.Fatalf("list_hosts: %+v", rerr)
	}
	var hosts struct {
		Hosts []struct {
			Name      string   `json:"name"`
			Attached  bool     `json:"attached"`
			KnownFrom []string `json:"known_from"`
		} `json:"hosts"`
	}
	if err := json.Unmarshal(res, &hosts); err != nil {
		t.Fatal(err)
	}
	if len(hosts.Hosts) != 2 || !hosts.Hosts[0].Attached || hosts.Hosts[0].KnownFrom == nil ||
		hosts.Hosts[1].Name != "xhtpc" || hosts.Hosts[1].KnownFrom[0] != "ssh_config" {
		t.Fatalf("list_hosts = %+v", hosts)
	}
}

// A create on a host that cannot be attached reports the attach
// failure and creates nothing.
func TestCreateTabAttachFailure(t *testing.T) {
	fb := &fakeBackend{attachErr: errors.New("ssh: Could not resolve hostname nope")}
	c, done := dial(t, startServer(t, fb))
	defer done()
	_, rerr := c.call(t, 1, "create_tab", map[string]any{"host": "nope", "name": "x"})
	if rerr == nil || !strings.Contains(rerr.Message, "Could not resolve hostname") {
		t.Fatalf("create_tab on an unreachable host: %+v", rerr)
	}
	if len(fb.created) != 0 {
		t.Fatalf("tab created despite the failed attach: %v", fb.created)
	}
}

// create_tab hands cwd to the backend, through tools/call as well as
// the direct method.
func TestCreateTabCwd(t *testing.T) {
	fb := &fakeBackend{}
	c, done := dial(t, startServer(t, fb))
	defer done()
	if _, rerr := c.call(t, 1, "create_tab", map[string]any{"name": "a", "cwd": "/srv/a"}); rerr != nil {
		t.Fatalf("create_tab: %+v", rerr)
	}
	if _, rerr := c.call(t, 2, "tools/call", map[string]any{
		"name": "create_tab", "arguments": map[string]any{"host": "kh", "name": "b", "cwd": "/srv/b"},
	}); rerr != nil {
		t.Fatalf("tools/call create_tab: %+v", rerr)
	}
	if want := []string{"/srv/a", "/srv/b"}; !slices.Equal(fb.cwds, want) {
		t.Fatalf("cwds = %q, want %q", fb.cwds, want)
	}
}

// An argument a tool does not take is an error, not silently dropped.
func TestUnknownArgumentRejected(t *testing.T) {
	fb := &fakeBackend{}
	c, done := dial(t, startServer(t, fb))
	defer done()
	for i, call := range []struct {
		tool string
		args map[string]any
	}{
		{"create_tab", map[string]any{"name": "x", "folder": "/tmp"}},
		{"list_tabs", map[string]any{"host": "kh"}},
		{"close_tab", map[string]any{"tab_id": "local:1", "force": true}},
	} {
		_, rerr := c.call(t, i+1, "tools/call", map[string]any{"name": call.tool, "arguments": call.args})
		if rerr == nil || !strings.Contains(rerr.Message, "unknown field") {
			t.Fatalf("%s with %v: error = %+v, want unknown field", call.tool, call.args, rerr)
		}
	}
	if len(fb.created) != 0 || len(fb.closed) != 0 {
		t.Fatalf("tool ran despite the bad argument: created %v closed %v", fb.created, fb.closed)
	}
}
