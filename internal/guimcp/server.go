// Package guimcp is the GUI's aggregating MCP server. Where each
// daemon exposes its OWN tabs on its OWN MCP socket, the GUI talks
// to several daemons at once (local + remote hosts), so an agent
// wanting "everything I can see in this xerotty window" would
// otherwise have to connect to each daemon's socket separately.
//
// This server runs ONE socket inside the GUI process and presents
// a unified view: tab IDs are namespaced "<host>:<tabid>" (host
// "local" for the local daemon), and each tool routes to the
// right daemon hub's Source. Read/write go through the same
// daemonsource.Source the GUI renders from, so the agent sees
// exactly what the user sees.
//
// Speaks the same line-delimited JSON-RPC 2.0 + MCP shape
// (initialize / tools/list / tools/call) as internal/mcp. Tools:
//
//	list_tabs                    -> [{id, host, label, title, cols, rows, window, daemon_window_id, ...}]
//	get_screen   {tab_id}         -> {cols, rows, lines, cursor, input_seq, screen_seq, checked_target, if_label, if_foreground}
//	get_scrollback {tab_id, ...}  -> {from, to, total, lines}
//	send_input   {tab_id, bytes, if_input_seq?, if_screen_seq?, if_label?, if_foreground?}
//	send_keys    {tab_id, text?, keys?[]}
//	send_paste   {tab_id, text, if_input_seq?, if_screen_seq?, if_label?, if_foreground?}
//	create_tab   {host?, name?, cols?, rows?, cwd?} -> {tab_id, reused}
//	attach_host  {host}           -> {host, already_attached}
//	list_hosts                    -> {hosts: [{name, attached, known_from}]}
//	close_tab    {tab_id}
//	rename_tab   {tab_id, name}
//	wait_for_events {cursor?, timeout_ms?, tab_ids?, kinds?, hosts?} -> {events, cursor, missed?, errors?}
//
// No write-gating here: the GUI is the user's own trusted process.
// (The daemon-side MCP servers keep their observe/propose/auto
// gating for agents connecting directly to a daemon.)
package guimcp

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	uv "github.com/charmbracelet/ultraviolet"

	"github.com/LXXero/xerotty/internal/daemonsource"
	"github.com/LXXero/xerotty/internal/memreport"
	"github.com/LXXero/xerotty/internal/screentext"
	"github.com/LXXero/xerotty/internal/sendkeys"
	"github.com/LXXero/xerotty/internal/sockpath"
	"github.com/LXXero/xerotty/internal/tabevents"
	"github.com/LXXero/xerotty/internal/tabs"
)

// Backend is what the GUI provides: enumeration of all tabs across
// every connected daemon, + resolution of a namespaced tab ID to
// its Source.
type Backend interface {
	// ListTabs returns every tab across all daemon hubs, with
	// namespaced IDs ("local:5", "kh:3").
	ListTabs() []TabRef
	// SourceFor resolves a namespaced ID to its Source.
	SourceFor(nsID string) (*daemonsource.Source, bool)
	// CreateTab opens (or, for a non-empty name, finds) a tab on the
	// named host's daemon. host "" means the default ("local") hub.
	// Returns the namespaced ID and whether an existing named tab was
	// reused. The new tab pops into the GUI via the daemon's topology
	// broadcast — same path as any other client creating one. cwd is
	// the shell's starting folder on that host ("" = the daemon's).
	CreateTab(host, name string, cols, rows int, cwd string) (nsID string, reused bool, err error)
	// CloseTab closes the tab (daemon-side close; the GUI tab reaps
	// via the normal vanish path).
	CloseTab(nsID string) error
	// RenameTab sets the tab's daemon-side name ("" clears it).
	// Errors when the tab is unknown or another tab on the same host
	// already has the name.
	RenameTab(nsID, name string) error
	// EventHosts lists the host namespaces whose daemons can be read
	// for tab events (every connected hub).
	EventHosts() []string
	// WaitEvents reads one host's tab event ring through q, blocking
	// up to q.Timeout for a matching event (tabevents.Ring.Read on
	// that host's daemon). Returns ctx's error if ctx ends first.
	WaitEvents(ctx context.Context, host string, q tabevents.Query) (tabevents.Result, error)
	// AttachHost connects the GUI to host's daemon the way the Remote
	// menu's Reattach does (ssh, `xerotty serve --stdio`, the host's
	// existing tabs adopted into the GUI). already is true when the
	// GUI was attached before the call. host is a [[hosts]] name, an
	// ~/.ssh/config alias or an ssh destination.
	AttachHost(ctx context.Context, host string) (already bool, err error)
	// ListHosts lists the hosts the GUI is attached to or knows of.
	ListHosts(ctx context.Context) ([]HostRef, error)
}

// HostRef is one host in list_hosts. KnownFrom says where the GUI
// learned of it: "hosts" ([[hosts]] in the config), "connect" (typed
// into the connect dialog this session), "ssh_config" (a Host alias
// in ~/.ssh/config). An attached host may have none of these, as
// "local" does.
type HostRef struct {
	Name      string
	Attached  bool
	KnownFrom []string
}

// TabRef is one tab in the aggregated view. Beyond identity +
// dims it carries the metadata an orchestrator wants to triage
// tabs without reading every screen: working dir, foreground
// process, whether the shell exited, and whether it's the
// user's focused tab.
type TabRef struct {
	NSID       string // "<host>:<tabid>"
	Host       string
	Name       string // assigned label (MCP name / rename), daemon-authoritative
	Title      string
	Cols       int
	Rows       int
	CWD        string    // foreground proc's cwd ("" if unknown)
	Foreground string    // foreground process name (vim, less, ...)
	Closed     bool      // child process exited
	ExitCode   int       // -1 while running
	Focused    bool      // the user's currently-focused tab in the GUI
	LastOutput time.Time // most recent PTY output (zero = unknown)
	LastInput  time.Time // most recent input written (zero = unknown)

	// WindowIndex is the GUI window showing the tab (index in the
	// GUI's window list, -1 = not shown). DaemonWindowID is the window
	// the daemon's record has it in (0 = unknown); GUIDaemonWindowID is
	// the daemon window that GUI window maps to. They differ when the
	// daemon's record has drifted from what the GUI shows.
	WindowIndex       int
	DaemonWindowID    uint32
	GUIDaemonWindowID uint32
}

// Server is the GUI's aggregating MCP listener.
type Server struct {
	backend    Backend
	socketPath string
	listener   net.Listener
}

// New builds a Server. Call Run to listen, Stop to tear down.
func New(b Backend, socketPath string) *Server {
	return &Server{backend: b, socketPath: socketPath}
}

// SocketPath returns the path the server listens on.
func (s *Server) SocketPath() string { return s.socketPath }

// Run blocks until the listener errors or Stop is called.
func (s *Server) Run() error {
	if fi, err := os.Stat(s.socketPath); err == nil {
		// Never delete a non-socket that happens to live at this path.
		if fi.Mode()&os.ModeSocket == 0 {
			return fmt.Errorf("guimcp: %s exists and is not a socket; refusing to remove it", s.socketPath)
		}
		if c, err := net.Dial("unix", s.socketPath); err == nil {
			c.Close()
			return fmt.Errorf("guimcp: socket %s already in use", s.socketPath)
		}
		_ = os.Remove(s.socketPath)
	}
	ln, err := net.Listen("unix", s.socketPath)
	if err != nil {
		return fmt.Errorf("guimcp: listen %s: %w", s.socketPath, err)
	}
	s.listener = ln
	_ = os.Chmod(s.socketPath, 0o600)
	// Record where we actually bound so `xerotty mcp` (possibly
	// spawned with a different environment — macOS TMPDIR varies by
	// launch context) can find us without recomputing defaults.
	_ = sockpath.Record(sockpath.RecordGUIMCP, s.socketPath)
	for {
		conn, err := ln.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return nil
			}
			return err
		}
		go s.serve(conn)
	}
}

// Stop closes the listener + removes the socket.
func (s *Server) Stop() error {
	if s.listener != nil {
		_ = s.listener.Close()
	}
	if s.socketPath != "" {
		_ = os.Remove(s.socketPath)
	}
	return nil
}

func (s *Server) serve(conn net.Conn) {
	defer conn.Close()
	// ctx ends when the connection closes, cutting short any events
	// wait still running for it.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sc := bufio.NewScanner(conn)
	sc.Buffer(make([]byte, 0, 1<<16), 1<<20)
	enc := json.NewEncoder(conn)
	// Events waits reply from their own goroutines, concurrently with
	// the loop's replies.
	var encMu sync.Mutex
	reply := func(resp *rpcResponse) {
		encMu.Lock()
		_ = enc.Encode(resp)
		encMu.Unlock()
	}
	for sc.Scan() {
		line := sc.Bytes()
		if len(line) == 0 {
			continue
		}
		var req rpcRequest
		if err := json.Unmarshal(line, &req); err != nil {
			reply(rpcErrResp(nil, -32700, "parse error: "+err.Error()))
			continue
		}
		if req.ID == nil {
			continue // notification — no reply
		}
		if isBlocking(&req) {
			// A wait can block for minutes; don't hold up other calls
			// on this connection. JSON-RPC ids correlate the replies.
			go func() { reply(s.handle(ctx, &req)) }()
			continue
		}
		reply(s.handle(ctx, &req))
	}
}

// isBlocking reports whether req is an events wait, which serve runs
// on its own goroutine. attach_host and create_tab can also wait (for
// ssh, up to a minute) but stay in line, so calls on one connection
// are answered in the order they were sent.
func isBlocking(req *rpcRequest) bool {
	switch req.Method {
	case "wait_for_events":
		return true
	case "tools/call":
		var p struct {
			Name string `json:"name"`
		}
		_ = json.Unmarshal(req.Params, &p)
		return p.Name == "wait_for_events"
	}
	return false
}

func (s *Server) handle(ctx context.Context, req *rpcRequest) *rpcResponse {
	switch req.Method {
	case "initialize":
		return okResp(req.ID, map[string]any{
			"protocolVersion": "2025-06-18",
			"capabilities":    map[string]any{"tools": map[string]any{"listChanged": true}},
			"serverInfo":      map[string]any{"name": "xerotty-gui", "version": "0.1.0"},
			// Usage briefing injected into the agent's context by the
			// client (same idea as the daemon server's instructions).
			"instructions": "xerotty GUI aggregator: every terminal tab across all daemons this GUI is attached to " +
				"(local + remote hosts). Tab IDs are namespaced strings '<host>:<id>' (e.g. 'local:1', 'kh:3') — list_tabs " +
				"shows cwd/foreground/focused for triage. Each tab's `label` is the text on the user's tab bar: when " +
				"talking to the user, refer to a tab by its label (e.g. \"the build tab\", \"kh: vim\"); use tab_id only " +
				"in tool calls — the user never sees ids. No trust gating here (this is the user's own GUI). " +
				"(xerotty also has per-daemon MCP sockets with plain-integer ids and a trust model; which server " +
				"you are connected to was fixed when this connection was created and cannot switch mid-session, " +
				"including across GUI restarts and xerotty upgrades.) " +
				"Use send_keys for keystrokes (named keys: enter, ctrl+c, arrows; {\"text\":\"ls\",\"keys\":[\"enter\"]}) " +
				"rather than raw bytes. create_tab takes host + a stable name for idempotent reuse; a host the GUI is not " +
				"attached to yet is attached first (attach_host does that alone, list_hosts shows the known hosts). get_screen always " +
				"returns cursor {row,col}; styled=true returns styled runs — faint text at/after the cursor is " +
				"autocomplete ghost text, NOT user input. To find out when something happens in any tab on any host " +
				"(an agent finishes or goes idle, a command exits, a bell, a desktop notification), call wait_for_events " +
				"in a loop with the cursor from its previous reply instead of polling get_screen.",
		})
	case "tools/list":
		return okResp(req.ID, map[string]any{"tools": toolCatalog()})
	case "tools/call":
		return s.handleToolsCall(ctx, req)
	// Native methods for nc -U debugging.
	case "list_tabs":
		return s.listTabs(req.ID, req.Params)
	case "get_screen":
		return s.getScreen(req.ID, req.Params)
	case "get_scrollback":
		return s.getScrollback(req.ID, req.Params)
	case "send_input":
		return s.sendInput(req.ID, req.Params)
	case "send_keys":
		return s.sendKeys(req.ID, req.Params)
	case "send_paste":
		return s.sendPaste(req.ID, req.Params)
	case "create_tab":
		return s.createTab(ctx, req.ID, req.Params)
	case "attach_host":
		return s.attachHost(ctx, req.ID, req.Params)
	case "list_hosts":
		return s.listHosts(ctx, req.ID, req.Params)
	case "close_tab":
		return s.closeTab(req.ID, req.Params)
	case "rename_tab":
		return s.renameTab(req.ID, req.Params)
	case "wait_for_events":
		return s.waitForEvents(ctx, req.ID, req.Params)
	default:
		return rpcErrResp(req.ID, -32601, "method not found: "+req.Method)
	}
}

func (s *Server) handleToolsCall(ctx context.Context, req *rpcRequest) *rpcResponse {
	var p struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	}
	if err := json.Unmarshal(req.Params, &p); err != nil {
		return rpcErrResp(req.ID, -32602, "invalid params: "+err.Error())
	}
	var inner *rpcResponse
	switch p.Name {
	case "list_tabs":
		inner = s.listTabs(req.ID, p.Arguments)
	case "get_screen":
		inner = s.getScreen(req.ID, p.Arguments)
	case "get_heap_report":
		inner = s.heapReport(req.ID, p.Arguments)
	case "get_scrollback":
		inner = s.getScrollback(req.ID, p.Arguments)
	case "create_tab":
		inner = s.createTab(ctx, req.ID, p.Arguments)
	case "attach_host":
		inner = s.attachHost(ctx, req.ID, p.Arguments)
	case "list_hosts":
		inner = s.listHosts(ctx, req.ID, p.Arguments)
	case "close_tab":
		inner = s.closeTab(req.ID, p.Arguments)
	case "rename_tab":
		inner = s.renameTab(req.ID, p.Arguments)
	case "send_input":
		inner = s.sendInput(req.ID, p.Arguments)
	case "send_keys":
		inner = s.sendKeys(req.ID, p.Arguments)
	case "send_paste":
		inner = s.sendPaste(req.ID, p.Arguments)
	case "wait_for_events":
		inner = s.waitForEvents(ctx, req.ID, p.Arguments)
	default:
		return rpcErrResp(req.ID, -32601, "tools/call: unknown tool "+p.Name)
	}
	if inner.Error != nil {
		return inner
	}
	return okResp(req.ID, map[string]any{
		"content": []map[string]any{{"type": "text", "text": string(inner.Result)}},
		"isError": false,
	})
}

func (s *Server) listTabs(id json.RawMessage, params json.RawMessage) *rpcResponse {
	if bad := noArgs(id, params); bad != nil {
		return bad
	}
	refs := s.backend.ListTabs()
	now := time.Now()
	out := make([]map[string]any, len(refs))
	for i, r := range refs {
		lastAny := r.LastOutput
		if r.LastInput.After(lastAny) {
			lastAny = r.LastInput
		}
		out[i] = map[string]any{
			"id":                   r.NSID,
			"host":                 r.Host,
			"name":                 r.Name,
			"label":                tabLabel(r),
			"title":                r.Title,
			"cols":                 r.Cols,
			"rows":                 r.Rows,
			"cwd":                  r.CWD,
			"foreground":           r.Foreground,
			"closed":               r.Closed,
			"exit_code":            r.ExitCode,
			"focused":              r.Focused,
			"last_output":          rfc3339OrEmpty(r.LastOutput),
			"last_input":           rfc3339OrEmpty(r.LastInput),
			"last_output_age_ms":   ageMs(now, r.LastOutput),
			"last_input_age_ms":    ageMs(now, r.LastInput),
			"last_activity":        rfc3339OrEmpty(lastAny),
			"idle_ms":              ageMs(now, lastAny),
			"window":               r.WindowIndex,
			"daemon_window_id":     r.DaemonWindowID,
			"gui_window_daemon_id": r.GUIDaemonWindowID,
		}
	}
	return okResp(id, out)
}

// tabLabel is the text on the user's tab bar for r. Local tabs carry
// no host prefix there, so neither does the label.
func tabLabel(r TabRef) string {
	return tabs.Label(labelHost(r.Host), r.Name, r.Title, r.Foreground)
}

// labelHost is the host a label is prefixed with, "" for none.
func labelHost(host string) string {
	if host == "local" {
		return ""
	}
	return host
}

// rfc3339OrEmpty / ageMs mirror the per-daemon MCP server so the
// aggregator's activity fields read identically.
func rfc3339OrEmpty(ts time.Time) string {
	if ts.IsZero() {
		return ""
	}
	return ts.Format(time.RFC3339)
}

func ageMs(now, ts time.Time) int64 {
	if ts.IsZero() {
		return -1
	}
	return now.Sub(ts).Milliseconds()
}

func (s *Server) getScreen(id json.RawMessage, params json.RawMessage) *rpcResponse {
	var p struct {
		TabID  string `json:"tab_id"`
		Styled bool   `json:"styled,omitempty"`
	}
	if err := decodeArgs(params, &p); err != nil {
		return rpcErrResp(id, -32602, err.Error())
	}
	src, ok := s.backend.SourceFor(p.TabID)
	if !ok {
		return rpcErrResp(id, -32004, "tab not found: "+p.TabID)
	}
	res := map[string]any{}
	var grid [][]uv.Cell
	var row, col int
	var visible bool
	// The daemon's own screen carries the counters a checked write
	// needs. The mirror is the fallback for a daemon that can't answer;
	// it has none, so nothing can be checked against it.
	if live, err := src.LiveScreen(); err == nil {
		grid, row, col, visible = live.Grid, live.CursorRow, live.CursorCol, live.CursorVisible
		res["input_seq"], res["screen_seq"] = live.InputSeq, live.ScreenSeq
		// Only ever true or missing: callers look for these by name to
		// learn which conditions this tab's daemon can compare.
		if live.CheckedTarget {
			res["checked_target"], res["if_label"], res["if_foreground"] = true, true, true
		}
	} else {
		grid = src.SnapshotViewport()
		pos := src.Emulator().CursorPosition()
		row, col, visible = pos.Y, pos.X, src.CursorVisible()
	}
	cols := 0
	if len(grid) > 0 {
		cols = len(grid[0])
	}
	res["cols"], res["rows"] = cols, len(grid)
	res["cursor"] = map[string]any{"row": row, "col": col, "visible": visible}
	if p.Styled {
		res["runs"] = screentext.StyledLines(grid)
	} else {
		res["lines"] = screentext.Lines(grid)
	}
	return okResp(id, res)
}

func (s *Server) getScrollback(id json.RawMessage, params json.RawMessage) *rpcResponse {
	var p struct {
		TabID  string `json:"tab_id"`
		From   *int   `json:"from,omitempty"`
		To     *int   `json:"to,omitempty"`
		Styled bool   `json:"styled,omitempty"`
	}
	if err := decodeArgs(params, &p); err != nil {
		return rpcErrResp(id, -32602, err.Error())
	}
	src, ok := s.backend.SourceFor(p.TabID)
	if !ok {
		return rpcErrResp(id, -32004, "tab not found: "+p.TabID)
	}
	total := src.ScrollbackLen()
	from := total - 200
	to := total
	if p.From != nil {
		from = *p.From
	}
	if p.To != nil {
		to = *p.To
	}
	if from < 0 {
		from = 0
	}
	if to > total {
		to = total
	}
	res := map[string]any{"from": from, "to": to, "total": total}
	if to > from {
		grid := src.SnapshotScrollbackRange(from, to)
		// The source returns a correctly-positioned prefix; if part of
		// the range couldn't be served (daemon unreachable / fetch timed
		// out) say so instead of letting the caller mistake a short read
		// for empty or shifted history.
		if served := from + len(grid); served < to {
			res["to"] = served
			res["truncated"] = true
		}
		if p.Styled {
			res["runs"] = screentext.StyledLines(grid)
		} else {
			res["lines"] = screentext.Lines(grid)
		}
	} else if !p.Styled {
		res["lines"] = []string{}
	}
	return okResp(id, res)
}

// heapReport returns the GUI process's heap and resident size
// (memreport.Report). With profile=true it also writes a pprof heap
// profile into the GUI MCP socket's directory and returns its path;
// the file name is chosen here, never by the caller.
func (s *Server) heapReport(id json.RawMessage, params json.RawMessage) *rpcResponse {
	var p struct {
		GC      *bool `json:"gc"`
		Profile bool  `json:"profile"`
	}
	if len(params) > 0 {
		if err := decodeArgs(params, &p); err != nil {
			return rpcErrResp(id, -32602, "invalid params: "+err.Error())
		}
	}
	gc := p.GC == nil || *p.GC
	rep, err := memreport.ReportWithProfile("gui", filepath.Dir(s.socketPath), gc, p.Profile)
	if err != nil {
		return rpcErrResp(id, -32603, "heap profile: "+err.Error())
	}
	return okResp(id, rep)
}

func (s *Server) sendInput(id json.RawMessage, params json.RawMessage) *rpcResponse {
	var p struct {
		TabID string `json:"tab_id"`
		Bytes string `json:"bytes"`
		ifUnchanged
	}
	if err := decodeArgs(params, &p); err != nil {
		return rpcErrResp(id, -32602, err.Error())
	}
	src, ok := s.backend.SourceFor(p.TabID)
	if !ok {
		return rpcErrResp(id, -32004, "tab not found: "+p.TabID)
	}
	if p.given() {
		return checkedWrite(id, p.TabID, src, []byte(p.Bytes), false, p.ifUnchanged)
	}
	if _, err := src.AgentWrite([]byte(p.Bytes)); err != nil {
		return rpcErrResp(id, -32000, "write: "+err.Error())
	}
	return okResp(id, map[string]bool{"ok": true})
}

func (s *Server) sendKeys(id json.RawMessage, params json.RawMessage) *rpcResponse {
	var p struct {
		TabID string   `json:"tab_id"`
		Text  string   `json:"text,omitempty"`
		Keys  []string `json:"keys,omitempty"`
	}
	if err := decodeArgs(params, &p); err != nil {
		return rpcErrResp(id, -32602, err.Error())
	}
	src, ok := s.backend.SourceFor(p.TabID)
	if !ok {
		return rpcErrResp(id, -32004, "tab not found: "+p.TabID)
	}
	// Text first (typed verbatim, or pasted when the app enabled
	// bracketed paste), then the keys — so the common "type command,
	// press enter" is one call with no escape grammar.
	buf, err := sendkeys.Compose(p.Text, p.Keys, src.AppCursorMode(), src.BracketedPasteMode())
	if err != nil {
		return rpcErrResp(id, -32602, err.Error())
	}
	if len(buf) == 0 {
		return rpcErrResp(id, -32602, "nothing to send: pass text and/or keys")
	}
	if _, err := src.AgentWrite(buf); err != nil {
		return rpcErrResp(id, -32000, "write: "+err.Error())
	}
	return okResp(id, map[string]bool{"ok": true})
}

func (s *Server) sendPaste(id json.RawMessage, params json.RawMessage) *rpcResponse {
	var p struct {
		TabID string `json:"tab_id"`
		Text  string `json:"text"`
		ifUnchanged
	}
	if err := decodeArgs(params, &p); err != nil {
		return rpcErrResp(id, -32602, err.Error())
	}
	src, ok := s.backend.SourceFor(p.TabID)
	if !ok {
		return rpcErrResp(id, -32004, "tab not found: "+p.TabID)
	}
	if p.given() {
		return checkedWrite(id, p.TabID, src, []byte(p.Text), true, p.ifUnchanged)
	}
	src.AgentPaste(p.Text)
	return okResp(id, map[string]bool{"ok": true})
}

// ifUnchanged is the optional condition on send_input and send_paste:
// the counters of the get_screen reply the caller decided from, and
// the label and foreground list_tabs showed for the tab.
// Raw, so that an explicit null still counts as a condition: a caller
// copying counters a get_screen reply didn't have must be refused.
type ifUnchanged struct {
	InputSeq  json.RawMessage `json:"if_input_seq,omitempty"`
	ScreenSeq json.RawMessage `json:"if_screen_seq,omitempty"`

	Label      json.RawMessage `json:"if_label,omitempty"`
	Foreground json.RawMessage `json:"if_foreground,omitempty"`
}

func (c ifUnchanged) given() bool {
	return c.InputSeq != nil || c.ScreenSeq != nil || c.Label != nil || c.Foreground != nil
}

// stringCondition decodes an optional string condition. nil means the
// key was not passed; ok is false for a null or any other type.
func stringCondition(raw json.RawMessage) (s *string, ok bool) {
	if raw == nil {
		return nil, true
	}
	return s, json.Unmarshal(raw, &s) == nil && s != nil
}

// checkedWrite writes only if the tab still meets every condition. It
// never falls back to an unconditional write.
func checkedWrite(id json.RawMessage, nsID string, src *daemonsource.Source, b []byte, paste bool, c ifUnchanged) *rpcResponse {
	var in, screen *uint64
	if json.Unmarshal(c.InputSeq, &in) != nil || json.Unmarshal(c.ScreenSeq, &screen) != nil || in == nil || screen == nil {
		return rpcErrResp(id, -32602, "pass if_input_seq and if_screen_seq together, as integers; nothing was written")
	}
	want := daemonsource.Conditions{InputSeq: *in, ScreenSeq: *screen}
	var labelOK, foregroundOK bool
	want.Label, labelOK = stringCondition(c.Label)
	want.Foreground, foregroundOK = stringCondition(c.Foreground)
	if !labelOK || !foregroundOK {
		return rpcErrResp(id, -32602, "if_label and if_foreground must be strings; nothing was written")
	}
	if want.Label != nil {
		// The daemon doesn't know the name this GUI has for its host, so
		// the prefix is compared here and the rest there.
		base, ok := tabs.TrimHost(labelHost(nsID[:max(strings.LastIndex(nsID, ":"), 0)]), *want.Label)
		if !ok {
			return okResp(id, map[string]any{"written": false})
		}
		want.Label = &base
	}
	written, seq, err := src.CheckedWrite(b, paste, want)
	if err != nil {
		return rpcErrResp(id, -32000, "checked write: "+err.Error())
	}
	if !written {
		return okResp(id, map[string]any{"written": false})
	}
	return okResp(id, map[string]any{"written": true, "input_seq": seq})
}

// --- helpers ---

// noArgs refuses arguments sent to a tool that takes none.
func noArgs(id json.RawMessage, params json.RawMessage) *rpcResponse {
	if len(params) == 0 {
		return nil
	}
	if err := decodeArgs(params, &struct{}{}); err != nil {
		return rpcErrResp(id, -32602, err.Error())
	}
	return nil
}

func (s *Server) createTab(ctx context.Context, id json.RawMessage, params json.RawMessage) *rpcResponse {
	var p struct {
		Host string `json:"host,omitempty"`
		Name string `json:"name,omitempty"`
		Cols int    `json:"cols,omitempty"`
		Rows int    `json:"rows,omitempty"`
		Cwd  string `json:"cwd,omitempty"`
	}
	if len(params) > 0 {
		if err := decodeArgs(params, &p); err != nil {
			return rpcErrResp(id, -32602, err.Error())
		}
	}
	if p.Cols <= 0 {
		p.Cols = 80
	}
	if p.Rows <= 0 {
		p.Rows = 24
	}
	// A host with no hub yet is attached first, as attach_host would.
	if p.Host != "" && !slices.Contains(s.backend.EventHosts(), p.Host) {
		if _, err := s.backend.AttachHost(ctx, p.Host); err != nil {
			return rpcErrResp(id, -32000, "create tab: attach "+p.Host+": "+err.Error())
		}
	}
	nsID, reused, err := s.backend.CreateTab(p.Host, p.Name, p.Cols, p.Rows, p.Cwd)
	if err != nil {
		return rpcErrResp(id, -32000, "create tab: "+err.Error())
	}
	return okResp(id, map[string]any{"tab_id": nsID, "name": p.Name, "reused": reused})
}

func (s *Server) attachHost(ctx context.Context, id json.RawMessage, params json.RawMessage) *rpcResponse {
	var p struct {
		Host string `json:"host"`
	}
	if err := decodeArgs(params, &p); err != nil {
		return rpcErrResp(id, -32602, err.Error())
	}
	if p.Host == "" {
		return rpcErrResp(id, -32602, "host is required")
	}
	already, err := s.backend.AttachHost(ctx, p.Host)
	if err != nil {
		return rpcErrResp(id, -32000, "attach "+p.Host+": "+err.Error())
	}
	return okResp(id, map[string]any{"host": p.Host, "already_attached": already})
}

func (s *Server) listHosts(ctx context.Context, id json.RawMessage, params json.RawMessage) *rpcResponse {
	if bad := noArgs(id, params); bad != nil {
		return bad
	}
	refs, err := s.backend.ListHosts(ctx)
	if err != nil {
		return rpcErrResp(id, -32000, "list hosts: "+err.Error())
	}
	out := make([]map[string]any, len(refs))
	for i, r := range refs {
		from := r.KnownFrom
		if from == nil {
			from = []string{}
		}
		out[i] = map[string]any{"name": r.Name, "attached": r.Attached, "known_from": from}
	}
	return okResp(id, map[string]any{"hosts": out})
}

func (s *Server) closeTab(id json.RawMessage, params json.RawMessage) *rpcResponse {
	var p struct {
		TabID string `json:"tab_id"`
	}
	if err := decodeArgs(params, &p); err != nil {
		return rpcErrResp(id, -32602, err.Error())
	}
	if err := s.backend.CloseTab(p.TabID); err != nil {
		return rpcErrResp(id, -32004, err.Error())
	}
	return okResp(id, map[string]any{"closed": p.TabID})
}

func (s *Server) renameTab(id json.RawMessage, params json.RawMessage) *rpcResponse {
	var p struct {
		TabID string `json:"tab_id"`
		Name  string `json:"name"`
	}
	if err := decodeArgs(params, &p); err != nil {
		return rpcErrResp(id, -32602, err.Error())
	}
	if err := s.backend.RenameTab(p.TabID, p.Name); err != nil {
		return rpcErrResp(id, -32004, err.Error())
	}
	return okResp(id, map[string]any{"tab_id": p.TabID, "name": p.Name})
}

// MakeNSID builds a namespaced tab ID from host + daemon tab ID.
func MakeNSID(host string, tabID uint32) string {
	return host + ":" + strconv.FormatUint(uint64(tabID), 10)
}

func toolCatalog() []map[string]any {
	strProp := func(desc string) map[string]any { return map[string]any{"type": "string", "description": desc} }
	obj := func(props map[string]any, req ...string) map[string]any {
		m := map[string]any{"type": "object", "properties": props}
		if len(req) > 0 {
			m["required"] = req
		}
		return m
	}
	seqProp := map[string]any{"type": "integer", "description": "write only if this counter from get_screen is unchanged; pass both counters"}
	labelProp := strProp("write only if the tab's label still equals this: list_tabs' label, unchanged, including the \"host: \" prefix of a remote tab. Needs both counters, and if_label=true in get_screen")
	foregroundProp := strProp("write only if the tab's foreground process still equals this: list_tabs' foreground. Needs both counters, and if_foreground=true in get_screen")
	const checked = " With if_input_seq and if_screen_seq (from the get_screen reply you decided from) the tab's daemon compares and writes in one step: {written:false} means someone typed, the screen changed or another condition did not hold, and nothing was written; {written:true, input_seq} gives the input counter after this write. if_label and if_foreground (from list_tabs) add the tab's label and foreground process to that comparison, for a tab whose get_screen reports checked_target=true; for any other tab they are an error. Passing any if_* argument makes the write conditional: a missing counter, a null or a wrong type is an error and nothing is written."
	return []map[string]any{
		{"name": "list_tabs", "description": "List every tab across all daemons this GUI is connected to (local + remote hosts). IDs are namespaced \"<host>:<tabid>\". label is the text on the user's tab bar (assigned name, else program title, else foreground process; \"host: \" prefix for remote tabs; never includes a status glyph like ✳/◐ even where the tab bar shows one — read title for that) — refer to tabs by label when talking to the user, and use the id only in tool calls.", "inputSchema": obj(map[string]any{})},
		{"name": "get_screen", "description": "Read a tab's visible viewport. tab_id is the namespaced ID from list_tabs. Always includes cursor {row, col, visible}. input_seq (goes up with every write to the tab's input) and screen_seq (goes up with every output or resize) are for send_input / send_paste's if_* conditions; both are missing when the tab's daemon is too old or not connected. checked_target, if_label and if_foreground are true when the tab's daemon can also compare send_input / send_paste's if_label and if_foreground, and missing when it can't. With styled=true, lines become runs of styled text ({t, fg, bg, a}) instead of flat strings — use it to tell presentation apart from content: faint (a:\"faint\") text at/after the cursor is typically a TUI's autocomplete ghost text the user has NOT typed; red fg usually means an error.", "inputSchema": obj(map[string]any{"tab_id": strProp("namespaced id"), "styled": map[string]any{"type": "boolean", "description": "return styled runs instead of flat lines"}}, "tab_id")},
		{"name": "get_heap_report", "description": "Return the GUI process's memory reading: live heap, heap in use, heap released, resident size, the GC percent and memory limit in effect, and the collector's CPU time (seconds, and as a share of the runtime's total CPU time, /cpu/classes/total:cpu-seconds, which counts idle processors). gc (default true) runs a collection first. profile=true also writes a pprof heap profile next to the GUI MCP socket and returns its path.", "inputSchema": obj(map[string]any{"gc": map[string]any{"type": "boolean"}, "profile": map[string]any{"type": "boolean"}})},
		{"name": "get_scrollback", "description": "Read a tab's scrollback history. from/to are absolute row indices (0 = oldest; total = current depth); defaults to the last 200 rows. The reply's from/to is the range actually served — truncated=true means rows past `to` could not be read (e.g. daemon unreachable). styled=true returns styled runs instead of flat lines (see get_screen).", "inputSchema": obj(map[string]any{"tab_id": strProp("namespaced id"), "from": map[string]any{"type": "integer"}, "to": map[string]any{"type": "integer"}, "styled": map[string]any{"type": "boolean"}}, "tab_id")},
		{"name": "send_input", "description": "Write raw bytes to a tab's PTY. The string is used as-is after standard JSON unescaping — no extra escape layer. Prefer send_keys for keystrokes (enter, ctrl+c, arrows): it cannot be mis-escaped." + checked, "inputSchema": obj(map[string]any{"tab_id": strProp("namespaced id"), "bytes": strProp("raw bytes"), "if_input_seq": seqProp, "if_screen_seq": seqProp, "if_label": labelProp, "if_foreground": foregroundProp}, "tab_id", "bytes")},
		{"name": "send_keys", "description": "Press keys by NAME — use this instead of guessing raw byte escapes for send_input (sending Enter as \\r/\\n escape soup is a known failure loop; here it is just \"enter\"). Optional `text` is sent first, completely literally (no escape interpretation), then each `keys` token is pressed in order. When the app turned on bracketed paste (DECSET 2004), the text is sent as a paste (wrapped in paste markers) so a trailing enter still submits; otherwise it is typed. Tokens: a single literal character, or a named key (enter, esc, tab, backspace, space, delete, insert, up, down, left, right, home, end, pageup, pagedown, f1-f12), with optional modifier prefixes joined by + or - (ctrl+c, alt+enter, ctrl+shift+up, ctrl++ = ctrl and '+'; tmux-style C-c / M-x also accepted). Arrows honor the tab's app-cursor mode automatically. Example: run a command = {text: \"ls\", keys: [\"enter\"]}; interrupt = {keys: [\"ctrl+c\"]}.", "inputSchema": obj(map[string]any{"tab_id": strProp("namespaced id"), "text": strProp("literal text sent before the keys (pasted when the app enabled bracketed paste)"), "keys": map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "key tokens pressed in order"}}, "tab_id")},
		{"name": "send_paste", "description": "Paste text into a tab (bracketed-paste aware)." + checked, "inputSchema": obj(map[string]any{"tab_id": strProp("namespaced id"), "text": strProp("text"), "if_input_seq": seqProp, "if_screen_seq": seqProp, "if_label": labelProp, "if_foreground": foregroundProp}, "tab_id", "text")},
		{"name": "create_tab", "description": "Open a tab on a host's daemon (default: the local one). Pass a stable `name` to make this idempotent — the first call spawns and labels the tab, later calls with the same name return that same tab (reused=true) instead of stacking duplicates; prefer that over spawning fresh tabs. The tab appears in the user's GUI immediately. Returns the namespaced tab_id.", "inputSchema": obj(map[string]any{"host": strProp("host namespace from list_tabs or list_hosts (default \"\" = local); a host the GUI is not attached to yet is attached first, as attach_host does"), "name": strProp("stable reuse label (e.g. \"build\"); omit for a one-off tab"), "cols": map[string]any{"type": "integer"}, "rows": map[string]any{"type": "integer"}, "cwd": strProp("starting folder for the shell, on that host; a folder that does not exist there falls back to the home folder. Ignored when reusing an existing named tab.")})},
		{"name": "attach_host", "description": "Attach the GUI to a host's daemon, as the Remote menu's Reattach does: ssh to it, run `xerotty serve --stdio` there (which starts the host's daemon if it is not running), and adopt the host's existing tabs into the user's active window. It shows the user no dialog; a failure comes back to you only. host is a [[hosts]] name, a destination typed into the connect dialog this session, or an ssh destination: [user@]host[:port] with user and host made of letters, digits, '.', '_' and '-' (not starting with '-') and port 1-65535, or [user@] and a bare IPv6 address. It becomes the host namespace in tab ids. Idempotent: already_attached=true when it was attached before. Waits up to 60s; a dial that takes longer is cancelled.", "inputSchema": obj(map[string]any{"host": strProp("host name or ssh destination")}, "host")},
		{"name": "list_hosts", "description": "List the hosts the GUI is attached to (attached=true) and the ones it knows of: known_from lists \"hosts\" ([[hosts]] in the config), \"connect\" (typed into the connect dialog this session) and \"ssh_config\" (a Host alias in ~/.ssh/config). Any ssh destination can be attached, listed or not.", "inputSchema": obj(map[string]any{})},
		{"name": "close_tab", "description": "Close a tab (daemon-side; it disappears from the user's GUI too). tab_id is the namespaced ID.", "inputSchema": obj(map[string]any{"tab_id": strProp("namespaced id")}, "tab_id")},
		{"name": "wait_for_events", "description": eventsToolDescription, "inputSchema": eventsToolSchema()},
		{"name": "rename_tab", "description": "Set a tab's name, the label shown on the user's tab bar. An empty name clears it, so the tab shows its program's title again. Names are also create_tab's reuse key: clearing or changing a name means a later create_tab with the old name opens a new tab. Fails if another tab on the same host already has the name.", "inputSchema": obj(map[string]any{"tab_id": strProp("namespaced id"), "name": strProp("new name; \"\" clears it")}, "tab_id", "name")},
	}
}
