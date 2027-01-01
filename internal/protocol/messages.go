package protocol

//go:generate msgp -unexported=false

// ProtocolVersion is the wire-format version this build of xerotty
// and xerottyd speak. Bump on any backwards-incompatible change to
// any of the message structs below. Minor field additions are NOT
// breaking — msgpack lets newer servers send fields older clients
// ignore.
// ProtocolVersion history:
//
//	 1 — initial.
//	 2 — Style packing grew fgSet/bgSet flag bits (ANSI black vs
//	     "no color").
//	 3 — added MsgInputImageChunk, MsgClipboardSet,
//	     MsgProposalsChanged, MsgProposalResolve, MsgScrollbackCleared,
//	     Cursor.Blink/StyleSet; chunked image paste dropped
//	     maxFrameSize back to 16 MiB. A v2 client sending a >16 MiB
//	     single-frame image to a v3 daemon would be disconnected;
//	     a v3 client's MsgInputImageChunk would be ignored by a v2
//	     daemon. Incompatible → bump. The Hello handshake rejects
//	     version mismatches, so this is the gate that prevents the
//	     silent-misbehavior scenarios.
//	 4 — Phase 9: request correlation (TabCreate/TabCreated.ReqID) +
//	     MsgTopologyChanged broadcast + Attached.Revision. A v3 client
//	     wouldn't echo/match ReqID and would ignore MsgTopologyChanged,
//	     so structural changes from other clients would silently not
//	     propagate. Hard-gated by the handshake.
//	 5 — WindowCreate/WindowCreated.ReqID. The client now REQUIRES the
//	     echoed ReqID (a reply without it is dropped as unmatched), so a
//	     v5 client against an early-v4 daemon — which didn't echo window
//	     ReqIDs — would drop every WindowCreated and hang the
//	     window-create wait. Bumping forces the handshake to reject the
//	     skew (clean error) instead of silently hanging.
//	 6 — Phase 10: MsgPing/MsgPong heartbeat. The daemon pings and reaps
//	     a client with no inbound traffic for ~18s. A v6 daemon pinging
//	     a v5 client (which would treat MsgPing as unknown and never
//	     pong) would reap a perfectly-live client; the handshake gate
//	     prevents that mismatch.
//	 7 — Phase 10 layer 4c fix: Attached.InstanceID (a random nonce
//	     minted once per daemon process). The client scopes its
//	     close-tombstones to this identity and drops them on reconnect
//	     to a DIFFERENT instance (a restarted daemon with a reused
//	     tab-id space) so a legitimately-recreated tab isn't suppressed
//	     forever. A v6 client gets InstanceID="" and would keep
//	     cross-restart tombstones; the handshake gate forces the clean
//	     version error instead of that silent misbehavior.
//	 8 — TabCreate.Name + TabCreated.Reused: named (idempotent) tab
//	     create over the wire, so the GUI's aggregating MCP server can
//	     reach the daemon's find-or-create-by-label semantics. A v7
//	     daemon would silently ignore Name and stack duplicate tabs on
//	     every "reuse" call — degradation the handshake gate should
//	     reject loudly instead.
//	 9 — Sliding-window scrollback: ScrollbackAppend.Total (daemon's
//	     true scrollback depth), MsgScrollbackRequest/Range (fetch an
//	     arbitrary absolute row range so the client mirrors only a
//	     bounded window instead of the whole — possibly unbounded —
//	     history), and MsgSearchRequest/Results (daemon-side search of
//	     its full disk-backed scrollback, returning match coordinates).
//	     A v8 daemon ignores the requests, so the client would show
//	     blank cold history and search only its window — the handshake
//	     gate forces a clean version error instead.
//	10 — added MsgTabRename (client → server) making tab labels
//	     daemon-authoritative: renames used to live only in GUI
//	     memory, so a serve --upgrade reattach wiped them and the
//	     daemon/GUI MCP sockets disagreed about names. TabInfo and
//	     TabState grew Name (additive), but the new client→server
//	     message errors a v9 daemon's read loop, so the handshake
//	     gate must force the version pair.
//	11 — scrollback rows are sent at their stored length: trailing
//	     blank cells (empty or space, default style, no link — the rule
//	     the vt scrollback uses when it stores a row) are left off
//	     ScrollbackAppend and ScrollbackRange rows, and a reader treats
//	     a column past a row's end as blank. No message changed shape,
//	     so this is the first version negotiated instead of gated: an
//	     11 daemon accepts a version-10 Hello and sends that client
//	     full-width rows as before, and an 11 client refused by a
//	     version-10 daemon reconnects speaking 10 and trims the rows
//	     itself (MinProtocolVersion).
const ProtocolVersion uint16 = 11

// MinProtocolVersion is the oldest peer version this build still
// talks to. Versions in [MinProtocolVersion, ProtocolVersion] differ
// only in ways the newer side can adapt to per connection.
const MinProtocolVersion uint16 = 10

// ShortRowsVersion is the first version whose clients take scrollback
// rows without trailing blank cells.
const ShortRowsVersion uint16 = 11

// MsgType discriminates frame bodies. The codec writes a single
// MsgType byte right after the length prefix, then the msgpack-
// encoded payload struct.
//
// IDs are stable — append new types, never reuse a removed ID's
// number. Add corresponding struct + Encode/Decode wiring below.
type MsgType uint8

const (
	MsgHello    MsgType = 1 // client → server
	MsgHelloAck MsgType = 2 // server → client
	MsgAttach   MsgType = 3 // client → server: attach to a session
	MsgAttached MsgType = 4 // server → client: attach OK, here's tab list
	MsgDetach   MsgType = 5 // client → server: detach gracefully
	MsgError    MsgType = 6 // server → client: protocol-level error

	MsgTabCreate  MsgType = 10 // client → server
	MsgTabClose   MsgType = 11 // client → server
	MsgTabFocus   MsgType = 12 // client → server
	MsgTabCreated MsgType = 13 // server → client (echo + assigned ID)

	MsgWindowCreate   MsgType = 14 // client → server: new UI window
	MsgWindowClose    MsgType = 15 // client → server: tear down a window
	MsgWindowCreated  MsgType = 16 // server → client (echo + assigned ID)
	MsgWindowMoveTab  MsgType = 17 // client → server: drag tab between windows
	MsgWindowGeometry MsgType = 18 // client → server: window pos/size moved
	MsgWindowFocusTab MsgType = 19 // client → server: focused tab within window changed

	MsgResize          MsgType = 20 // client → server (per-tab cols/rows)
	MsgInputBytes      MsgType = 21 // client → server: raw bytes for PTY
	MsgInputPaste      MsgType = 22 // client → server: paste (may be longer)
	MsgInputImage      MsgType = 23 // client → server: paste an image (binary blob, single frame)
	MsgClipboardData   MsgType = 24 // client → server: client's clipboard text (for OSC52 reads)
	MsgInputImageChunk MsgType = 25 // client → server: one chunk of a chunked image paste
	MsgClipboardSet    MsgType = 26 // server → client: app set the clipboard via OSC 52

	MsgCellFull          MsgType = 30 // server → client: full grid (initial / resync)
	MsgCellDiff          MsgType = 31 // server → client: changed cells
	MsgCursor            MsgType = 32 // server → client: cursor position/style
	MsgTitle             MsgType = 33 // server → client: tab title (from OSC)
	MsgBell              MsgType = 34 // server → client
	MsgChildExit         MsgType = 35 // server → client: PTY child exited
	MsgTabState          MsgType = 36 // server → client: cwd, foreground proc, app cursor
	MsgScrollbackAppend  MsgType = 37 // server → client: new scrollback rows
	MsgScrollbackCleared MsgType = 38 // server → client: scrollback was cleared (broadcast to all attached)
	MsgProposalsChanged  MsgType = 39 // server → client: full list of pending propose-mode writes

	MsgClearScrollback MsgType = 40 // client → server: drop scrollback (Ctrl+L hard clear path)
	MsgProposalResolve MsgType = 41 // client → server: approve/drop a pending proposal

	MsgTopologyChanged MsgType = 42 // server → client: full session topology snapshot (broadcast on structural change)

	MsgPing MsgType = 43 // either direction: liveness probe (heartbeat)
	MsgPong MsgType = 44 // either direction: reply echoing Ping.Nonce

	MsgScrollbackRequest MsgType = 45 // client → server: fetch absolute scrollback row range
	MsgScrollbackRange   MsgType = 46 // server → client: rows for a ScrollbackRequest
	MsgSearchRequest     MsgType = 47 // client → server: search the tab's full scrollback
	MsgSearchResults     MsgType = 48 // server → client: match coordinates for a SearchRequest

	// Additive (no version bump): an old daemon logs these as unknown
	// and keeps the connection; the client's request just times out
	// (empty Clients menu) — benign degradation, unlike the silent
	// misbehaviors that motivated bumps 5-9.
	MsgClientsListReq MsgType = 49 // client → server: list attached wire clients
	MsgClientsList    MsgType = 50 // server → client: reply for ClientsListReq
	MsgClientKick     MsgType = 51 // client → server: force-disconnect a client by id

	MsgTabRename MsgType = 52 // client → server: set a tab's assigned name (label)

	// Additive (no version bump), like MsgClientsListReq: an old
	// daemon logs the request as unknown and never replies, and the
	// waiting client reports that host as unable to serve events.
	MsgEventsWaitReq MsgType = 53 // client → server: tab events after a cursor, blocking up to a timeout
	MsgEvents        MsgType = 54 // server → client: reply for EventsWaitReq

	// Additive (no version bump): a client sends these only to a daemon
	// whose HelloAck lists CapCheckedInput.
	MsgScreenReq         MsgType = 55 // client → server: read the live screen and its counters
	MsgScreen            MsgType = 56 // server → client: reply for ScreenReq
	MsgInputChecked      MsgType = 57 // client → server: write input if the tab is unchanged
	MsgInputCheckedReply MsgType = 58 // server → client: reply for InputChecked
)

// CapCheckedInput in HelloAck.Caps: the daemon answers MsgScreenReq
// and MsgInputChecked.
const CapCheckedInput = "checked-input"

// CapCheckedTarget in HelloAck.Caps: the daemon compares
// InputChecked.Label and Foreground. A daemon without it skips those
// fields as unknown and would write on the counters alone, so a client
// must not send them there. It also means the daemon itself drops a
// title left behind by an app that exited to a shell (tabs.StaleTitle),
// so clients show the title it reports as it is.
const CapCheckedTarget = "checked-target"

// CapRenameSeq in HelloAck.Caps: the daemon answers a TabRename that
// has a Seq with TabState.RenameSeq, also when it refuses the name.
const CapRenameSeq = "rename-seq"

// Hello is the first frame a client sends after connecting. The
// server validates the version and replies with HelloAck.
type Hello struct {
	Version  uint16   `msg:"version"`
	ClientID string   `msg:"client_id"`      // free-form: "xerotty-ui-laptop", "claude-code-1"
	Caps     []string `msg:"caps,omitempty"` // optional capability strings, reserved for future use
}

// HelloAck answers a Hello. ServerVersion lets the client decide
// whether to proceed (the client may downgrade behavior to match).
//
// Hostname is the daemon's host (typically os.Hostname() — for SSH
// transports it's the remote box's name). UIs use this to render
// per-tab host badges so users know which machine each tab lives
// on when they have a mix of local + remote daemons attached.
type HelloAck struct {
	ServerVersion uint16 `msg:"server_version"`
	ServerID      string `msg:"server_id"`          // unique per daemon instance: hostname:pid
	Hostname      string `msg:"hostname,omitempty"` // just the hostname, for UI display
	// Caps lists optional features this daemon has (CapCheckedInput,
	// CapCheckedTarget, CapRenameSeq).
	Caps []string `msg:"caps,omitempty"`
}

// Attach asks the server to attach this connection to a session. A
// session is a collection of tabs that survives detach. Empty
// SessionName means "default session" (which the daemon creates if
// missing). NewIfMissing creates a fresh tab in the session if the
// session has no tabs yet.
type Attach struct {
	SessionName  string `msg:"session_name"`
	NewIfMissing bool   `msg:"new_if_missing"`
}

// Attached reports back the state at attach time: window+tab layout
// so any client can reconstruct the user's intended UI shape no
// matter which machine they attached from. Tabs is the flat list of
// every tab in the session (each tab also appears in exactly one
// Window's TabIDs list).
type Attached struct {
	SessionName  string       `msg:"session_name"`
	Windows      []WindowInfo `msg:"windows"`
	Tabs         []TabInfo    `msg:"tabs"`
	FocusedTabID uint32       `msg:"focused_tab_id"` // app-wide focused tab
	// Revision is the session's topology revision at attach time. It
	// seeds the client's gate so subsequent MsgTopologyChanged frames
	// (which carry monotonically-increasing revisions) are applied
	// only when newer — Attached IS the revision-N snapshot.
	Revision uint64 `msg:"revision"`
	// InstanceID is a random nonce minted once when the daemon PROCESS
	// starts (not per-session, not per-connection). It identifies the
	// daemon's tab-id space: reconnecting to the same daemon yields the
	// same InstanceID; reconnecting after a restart yields a fresh one.
	// The client uses the change to drop close-tombstones whose tab IDs
	// belonged to the dead daemon — otherwise a restarted daemon reusing
	// an ID (tab IDs reset to 1) would have a legit new tab suppressed.
	InstanceID string `msg:"instance_id,omitempty"`
}

// WindowInfo describes a top-level UI window — a grouping of tabs.
// PosX/PosY/Width/Height are hints the UI uses on restore; under
// Wayland the compositor may ignore them but the UI still tries.
// TabIDs is the tab-bar order (left-to-right). FocusedTabID is the
// tab that's currently in front within this window.
type WindowInfo struct {
	ID           uint32   `msg:"id"`
	PosX         int32    `msg:"pos_x"`
	PosY         int32    `msg:"pos_y"`
	Width        int32    `msg:"width"`
	Height       int32    `msg:"height"`
	TabIDs       []uint32 `msg:"tab_ids"`
	FocusedTabID uint32   `msg:"focused_tab_id"`
}

// TabInfo is a slim summary of a tab sent at attach time. Full cell
// state comes via CellFull after the client requests it.
type TabInfo struct {
	ID uint32 `msg:"id"`
	// Name is the tab's assigned label (MCP-created name or a user
	// rename) — daemon-authoritative, distinct from the OSC Title.
	Name  string `msg:"name,omitempty"`
	Title string `msg:"title"`
	Cols  uint16 `msg:"cols"`
	Rows  uint16 `msg:"rows"`
}

// Detach asks the server to release this connection without killing
// any tabs. The session and its tabs persist.
type Detach struct{}

// Error reports a protocol-level error. The server may close the
// connection after sending one of these.
//
// ReqID, when non-zero, echoes the ReqID of the request that failed
// (today: TabCreate) so the client can fail that one waiter at once
// instead of sitting out its create timeout. Additive + omitempty, and
// deliberately NOT a ProtocolVersion bump: an older daemon just never
// sets it (the client degrades to the old timeout), and an older
// client skips the unknown field. No skew pairing misbehaves.
type Error struct {
	Code    uint16 `msg:"code"`
	Message string `msg:"message"`
	ReqID   uint64 `msg:"req_id,omitempty"`
}

// TabCreate asks the daemon to spawn a new tab in the attached
// session. WindowID picks which window the tab joins (0 means "the
// session's default/first window"). Cwd/Command optional.
type TabCreate struct {
	WindowID uint32 `msg:"window_id,omitempty"`
	Cols     uint16 `msg:"cols"`
	Rows     uint16 `msg:"rows"`
	Cwd      string `msg:"cwd,omitempty"`
	// Command is an optional program override (the `-e`/`-x` launch
	// feature): argv to run instead of the shell. Empty = default shell.
	// CommandShell runs the joined Command through `$SHELL -c` (`-x`)
	// rather than exec'ing argv directly (`-e`).
	Command      []string `msg:"command,omitempty"`
	CommandShell bool     `msg:"command_shell,omitempty"`
	// ReqID correlates this request with its MsgTabCreated reply. The
	// daemon echoes it verbatim. The client matches on it so a LATE
	// ack (after a prior create timed out) can't be mistaken for the
	// reply to a newer create — and so multiple in-flight creates can
	// coexist. 0 means "uncorrelated" (legacy callers / fire-and-forget).
	ReqID uint64 `msg:"req_id,omitempty"`
	// Name is an optional idempotency label: non-empty routes through
	// the session's find-or-create index, so a second create with the
	// same name returns the existing live tab (TabCreated.Reused)
	// instead of stacking a duplicate. Same semantics as the daemon
	// MCP server's create_tab name.
	Name string `msg:"name,omitempty"`
}

// TabClose asks the daemon to close a tab. Daemon kills the child
// and removes the tab from the session.
type TabClose struct {
	ID uint32 `msg:"id"`
}

// TabFocus tells the daemon which tab the user is looking at. The
// daemon may use this to prioritize cell-diff frame delivery for
// the focused tab over background tabs.
type TabFocus struct {
	ID uint32 `msg:"id"`
}

// TabRename sets a tab's assigned name (the label, not the OSC
// title). Empty Name clears it. The daemon rejects (ignores) a
// rename that would collide with another live tab's name — names
// double as idempotency keys for MCP create_tab.
//
// Seq numbers a client's renames of one tab, rising, from 1 or more.
// 0 = the client doesn't ask for TabState.RenameSeq. Additive: an older daemon
// skips it.
type TabRename struct {
	ID   uint32 `msg:"id"`
	Name string `msg:"name,omitempty"`
	Seq  uint64 `msg:"seq,omitempty"`
}

// TabCreate (revised) — now optionally attaches the new tab to a
// specific window. Empty WindowID means "default window" / "session's
// only window".
type TabCreatedInfo TabInfo

// TabCreated confirms a newly-spawned tab's assigned ID + initial
// dimensions, and which window it landed in. ReqID echoes the
// TabCreate.ReqID so the requesting client can correlate (see
// TabCreate.ReqID). It's unicast to the requester; the broadcast that
// tells OTHER clients about the new tab is MsgTopologyChanged.
type TabCreated struct {
	Info     TabInfo `msg:"info"`
	WindowID uint32  `msg:"window_id"`
	ReqID    uint64  `msg:"req_id,omitempty"`
	// Reused: the request carried a Name that matched a live tab, and
	// Info describes that existing tab rather than a fresh one.
	Reused bool `msg:"reused,omitempty"`
}

// WindowCreate asks the daemon to register a new logical UI window
// in the session. The window has no tabs yet — the UI follows up
// with TabCreate (or MoveTab) to populate it. ReqID correlates the
// reply (see TabCreate.ReqID) so a late WindowCreated from a
// timed-out request can't be mistaken for a newer one's ack.
type WindowCreate struct {
	PosX   int32  `msg:"pos_x,omitempty"`
	PosY   int32  `msg:"pos_y,omitempty"`
	Width  int32  `msg:"width,omitempty"`
	Height int32  `msg:"height,omitempty"`
	ReqID  uint64 `msg:"req_id,omitempty"`
}

// WindowCreated confirms a new window's assigned ID. ReqID echoes
// WindowCreate.ReqID for correlation.
type WindowCreated struct {
	Info  WindowInfo `msg:"info"`
	ReqID uint64     `msg:"req_id,omitempty"`
}

// WindowClose tears down a window. Tabs in the window get reassigned
// to another window in the session (the first one); if it was the
// last window, the tabs are moved into a freshly-created default
// window so they stay accessible from a future attach.
type WindowClose struct {
	ID uint32 `msg:"id"`
}

// WindowMoveTab moves a tab from one window to another. Index is
// the position within the destination window's tab bar (left-to-
// right). Negative or out-of-range index appends.
type WindowMoveTab struct {
	TabID      uint32 `msg:"tab_id"`
	ToWindowID uint32 `msg:"to_window_id"`
	Index      int32  `msg:"index"`
}

// WindowGeometry reports a UI window's new position/size. The
// daemon stores this so a roaming UI can re-open the window in
// the same place.
type WindowGeometry struct {
	ID     uint32 `msg:"id"`
	PosX   int32  `msg:"pos_x"`
	PosY   int32  `msg:"pos_y"`
	Width  int32  `msg:"width"`
	Height int32  `msg:"height"`
}

// WindowFocusTab reports which tab is in front within a given
// window. Per-window focus (TabFocus is app-wide).
type WindowFocusTab struct {
	WindowID uint32 `msg:"window_id"`
	TabID    uint32 `msg:"tab_id"`
}

// Resize tells the daemon the user resized the tab's grid. Daemon
// resizes the PTY winsize and the SafeEmulator screen.
type Resize struct {
	ID   uint32 `msg:"id"`
	Cols uint16 `msg:"cols"`
	Rows uint16 `msg:"rows"`
}

// InputBytes carries raw bytes to write to a tab's PTY. Used for
// keystrokes that the UI already translated into VT escape
// sequences (see internal/input).
type InputBytes struct {
	ID    uint32 `msg:"id"`
	Bytes []byte `msg:"bytes"`
	// Agent marks input an AI agent sent through the GUI's MCP server
	// rather than the person at that GUI. It does not claim the tab's
	// size for the sending client (see the daemon's noteSizeActivity):
	// an agent typing into a tab someone is using from another machine
	// must not resize it to the GUI the agent happens to go through.
	// Older daemons skip the unknown field and claim as before.
	Agent bool `msg:"agent,omitempty"`
}

// InputPaste carries pasted text — same destination as InputBytes
// but framed separately so the daemon can decide whether to wrap
// in bracketed-paste escapes (CSI ?200 h / CSI ?201 h) based on
// the tab's current bracketed-paste mode.
type InputPaste struct {
	ID    uint32 `msg:"id"`
	Bytes []byte `msg:"bytes"`
	Agent bool   `msg:"agent,omitempty"` // see InputBytes.Agent
}

// InputImage carries a pasted image blob — bytes are the raw image
// (PNG, JPEG, etc., MIME identifies which). Daemon writes the bytes
// to a temp file on the daemon-side filesystem (so Claude Code or
// any other PTY child can read it natively without base64 / OSC
// shenanigans) and types the path into the PTY as if the user had
// typed it. This is the original motivation for the daemon arc:
// pasting screenshots into a remote Claude Code session "just
// works" without the SSH escape-sequence brittleness that breaks
// over flaky links.
//
// MIME helps the daemon pick a sensible file extension. Filename
// (optional) is a UI hint — daemon may incorporate it into the
// temp filename but appends a unique suffix to avoid collisions.
type InputImage struct {
	ID       uint32 `msg:"id"`
	MIME     string `msg:"mime"`
	Filename string `msg:"filename,omitempty"`
	Bytes    []byte `msg:"bytes"`
}

// InputImageChunk carries one slice of a chunked image paste. Big
// screenshots (4K PNGs run 8-20 MiB) would otherwise need a single
// huge frame; chunking lets the frame-size cap stay small. Chunks
// for one image arrive in order on the same connection. The daemon
// accumulates Data per (connection, tab) and, on the chunk with
// Final=true, writes the assembled bytes to a temp file + types the
// path (same as InputImage's single-frame path).
//
// MIME + Filename only need to be set on the first chunk (Seq 0);
// the daemon captures them then. Seq is for sanity/ordering checks.
type InputImageChunk struct {
	ID       uint32 `msg:"id"`
	MIME     string `msg:"mime,omitempty"`
	Filename string `msg:"filename,omitempty"`
	Seq      uint32 `msg:"seq"`
	Final    bool   `msg:"final"`
	Data     []byte `msg:"data"`
}

// ProposalInfo summarizes one queued propose-mode write for the
// GUI's approval gate. Preview is a truncated, display-safe
// rendering of the payload (control chars escaped) so the banner
// can show "ls -la⏎" without dumping raw bytes.
type ProposalInfo struct {
	Index   uint32 `msg:"index"`
	TabID   uint32 `msg:"tab_id"`
	Kind    string `msg:"kind"` // "input" | "paste"
	Preview string `msg:"preview"`
}

// ProposalsChanged is pushed server→client whenever the propose-
// mode queue changes (an MCP agent queued a write, or one got
// approved/dropped). Carries the FULL current list — clients
// replace their local view wholesale, sidestepping index-shift
// bookkeeping. Sent to every attached wire client (the GUI shows
// an approval banner).
type ProposalsChanged struct {
	Proposals []ProposalInfo `msg:"proposals"`
}

// ProposalResolve is sent client→server when the user approves or
// drops a pending proposal from the GUI gate. Approve=true applies
// it to the target tab; false discards it. Index is from the most
// recent ProposalsChanged.
type ProposalResolve struct {
	Index   uint32 `msg:"index"`
	Approve bool   `msg:"approve"`
}

// ClipboardSet is pushed server→client when a PTY app sets the
// system clipboard via OSC 52. The client writes Text to the local
// OS clipboard so copy-in-remote-app → paste-in-local-app works.
type ClipboardSet struct {
	Text string `msg:"text"`
}

// ClipboardData carries clipboard text. The direction tells the
// receiver what to do with it:
//
//   - Client → Server: "this is what the user just put in their
//     local clipboard." Daemon makes it available to PTY children
//     via OSC 52 reads.
//
//   - Server → Client: "an app on the daemon side wrote to the
//     clipboard via OSC 52 set." Client puts it on the local
//     system clipboard.
//
// ClipboardData is the client→server direction. The server→client
// direction (a daemon app's OSC 52 set propagating to the client's
// OS clipboard) is its own message, ClipboardSet. Both are wired:
// the vt emulator's OSC 52 handling lives in
// internal/terminal/terminal.go's dispatchOSC52.
type ClipboardData struct {
	Text string `msg:"text"`
	MIME string `msg:"mime,omitempty"` // default "text/plain"
}

// Cell is the wire representation of a single grid cell. Mirrors
// ultraviolet.Cell but with style packed for compactness.
//
// Style is a 32-bit packed value:
//
//	bits  0..7  attribute flags (bold/italic/underline/etc.)
//	bits  8..19 fg index (0xFFF means "RGB follows")
//	bits 20..31 bg index (0xFFF means "RGB follows")
//
// When fg or bg uses the "RGB follows" sentinel, the cell is
// serialized with RGB fields populated. 99% of terminal output uses
// palette colors so the common case is 4 bytes + content.
type Cell struct {
	Content string `msg:"c"`            // single grapheme cluster; "" treated as " "
	Style   uint32 `msg:"s"`            // packed (see above)
	Width   uint8  `msg:"w"`            // 0 (combining), 1 (normal), 2 (wide)
	FgRGB   uint32 `msg:"fg,omitempty"` // present only when style fg-idx == 0xFFF
	BgRGB   uint32 `msg:"bg,omitempty"` // present only when style bg-idx == 0xFFF
	Link    string `msg:"l,omitempty"`  // OSC 8 hyperlink target; absent on nearly every cell
}

// CellDiffEntry is one cell + position. CellDiff messages carry a
// slice of these.
type CellDiffEntry struct {
	Row  uint16 `msg:"r"`
	Col  uint16 `msg:"c"`
	Cell Cell   `msg:"v"`
}

// CellDiff carries cells that changed since the last frame for a
// given tab. Only the changed cells; empty diffs are not sent.
type CellDiff struct {
	ID    uint32          `msg:"id"`
	Cells []CellDiffEntry `msg:"cells"`
}

// CellFull is the entire visible grid for a tab. Sent on initial
// attach and after any forced resync. Rows are top-to-bottom, each
// row is left-to-right cells.
type CellFull struct {
	ID   uint32   `msg:"id"`
	Cols uint16   `msg:"cols"`
	Rows uint16   `msg:"rows"`
	Grid [][]Cell `msg:"grid"`
}

// Cursor reports the cursor position for a tab. Sent whenever the
// cursor moves OR its visibility/style changes.
//
// Style uses the vt shape enum (0=block, 1=underline, 2=bar) — NOT
// the raw DECSCUSR 1..6 codes. Blink carries the blink flag
// separately (DECSCUSR's odd/even convention is decoded on the
// daemon side). StyleSet reports whether the foreground app
// explicitly chose a cursor style via DECSCUSR: when false the
// client should fall back to its own configured cursor preference
// rather than the (block) default.
type Cursor struct {
	ID       uint32 `msg:"id"`
	Row      uint16 `msg:"row"`
	Col      uint16 `msg:"col"`
	Visible  bool   `msg:"visible"`
	Style    uint8  `msg:"style"` // vt enum: 0=block, 1=underline, 2=bar
	Blink    bool   `msg:"blink"`
	StyleSet bool   `msg:"style_set"`
}

// Title carries an OSC 0/1/2 title update for a tab.
type Title struct {
	ID    uint32 `msg:"id"`
	Title string `msg:"title"`
}

// Bell signals the terminal bell (BEL = 0x07) was received.
type Bell struct {
	ID uint32 `msg:"id"`
}

// ChildExit reports that a tab's PTY child process exited. The tab
// itself stays in the daemon's tab list until explicitly closed (so
// the user can scroll the final output and decide).
type ChildExit struct {
	ID       uint32 `msg:"id"`
	ExitCode int32  `msg:"exit_code"`
}

// TabState carries slow-changing per-tab metadata: the foreground
// process's working directory, its command name (for tab-title
// fallback), and DECCKM (app cursor mode, for keyboard translation).
// Daemon pushes proactively rather than answering per-request:
//
//   - once at attach time (so the client has values immediately)
//   - whenever DECCKM toggles (response is immediate; keyboards
//     need this to be correct)
//   - on a slow timer when the foreground process changes (so the
//     title bar updates within a beat of `vim` starting)
//
// Push-not-pull avoids the per-frame round-trip the GUI would
// otherwise need for every renderable change.
type TabState struct {
	ID                    uint32 `msg:"id"`
	CWD                   string `msg:"cwd,omitempty"`
	ForegroundProcessName string `msg:"fg_proc,omitempty"`
	AppCursorMode         bool   `msg:"app_cursor"`
	// AltScreen is whether the foreground app is on the alternate
	// screen (vim, mutt, less). The GUI needs it to decide wheel
	// behavior: on the alt screen the wheel drives arrow keys
	// (alternate-scroll) instead of the client-side scrollback.
	AltScreen bool `msg:"alt_screen,omitempty"`
	// Title is the OSC 0/2 title the foreground app set. Pushed
	// here (rather than a separate MsgTitle stream) because it
	// already shares the "slow-changing per-tab metadata" cadence
	// with cwd/fg_proc/app_cursor. Empty = no title set yet.
	Title string `msg:"title,omitempty"`
	// Name is the assigned label (MCP name / user rename), pushed on
	// the same cadence so every client mirrors renames live and a
	// reattach after serve --upgrade can't lose them. Empty = no
	// assigned name (display falls back to Title / fg proc).
	Name string `msg:"name,omitempty"`

	// LastOutputAgeMs / LastInputAgeMs are the tab's activity age at
	// SEND time — ms since the daemon last saw PTY output / input.
	// Shipped as an AGE (not an absolute stamp) so the client anchors
	// it to its own receive clock, sidestepping daemon↔client skew on
	// remote connections. The client re-derives an absolute time and
	// ticks it forward locally (staleness + the unviewed glow). -1 =
	// unknown (a pre-this-version daemon omits these → zero → treated
	// as unknown). Additive: no ProtocolVersion bump.
	LastOutputAgeMs int64 `msg:"last_out_age_ms,omitempty"`
	LastInputAgeMs  int64 `msg:"last_in_age_ms,omitempty"`
	// BracketedPaste is whether the foreground app enabled DECSET 2004.
	// The GUI MCP's send_keys reads it to wrap its text in paste
	// markers. Additive: an older daemon omits it, which reads as off,
	// so send_keys sends today's raw bytes.
	BracketedPaste bool `msg:"bracketed_paste,omitempty"`
	// MouseTracking is the mouse tracking mode the foreground app set
	// (0, 9, 1000, 1002 or 1003) and MouseSGR whether it chose SGR
	// encoding (1006). The GUI needs them to report mouse events to the
	// app. Zero when the daemon predates the fields.
	MouseTracking uint16 `msg:"mouse_tracking,omitempty"`
	MouseSGR      bool   `msg:"mouse_sgr,omitempty"`
	// RenameSeq is the Seq of the last TabRename from THIS connection
	// that the daemon had handled, applied or refused, when it read
	// Name. A lower one than the client's last rename means Name is
	// older than that rename. Additive: 0 when the client sent none.
	RenameSeq uint64 `msg:"rename_seq,omitempty"`
}

// ClearScrollback asks the daemon to drop the tab's scrollback ring.
// Issued by Ctrl+L's "hard clear" path. The daemon clears the
// emulator's scrollback in addition to any disk-backed extension.
type ClearScrollback struct {
	ID uint32 `msg:"id"`
}

// ScrollbackCleared notifies a client that the tab's scrollback was
// dropped (either by this client, another attached client, or the
// daemon itself). Receivers should drop their local scrollback
// mirror so the GUI doesn't keep showing stale history. The
// scrollback append index resets to 0 on the daemon side, so the
// next ScrollbackAppend will start from 0 too.
type ScrollbackCleared struct {
	ID uint32 `msg:"id"`
}

// ScrollbackAppend ships rows that just rolled off the top of the
// visible viewport into the daemon's scrollback ring. Client appends
// to its own scrollback buffer so scrolling up shows history.
//
// BaseIdx is the absolute scrollback row index of the first row in
// Rows (0 = oldest line ever scrolled). Lets the client detect
// gaps (e.g. after a reattach where the daemon's scrollback already
// has rows the client never saw) and either request a backfill or
// just skip ahead.
//
// Rows are oldest-first (Rows[0] is older than Rows[1]). Daemons
// can batch — sending several rows in one frame is allowed when
// multiple lines scroll off in quick succession (e.g. `find /`
// output).
type ScrollbackAppend struct {
	ID      uint32   `msg:"id"`
	BaseIdx uint32   `msg:"base_idx"`
	Rows    [][]Cell `msg:"rows"`
	// Total is the daemon's full scrollback depth at send time (disk
	// + in-memory). The client uses it to size the scrollbar and know
	// how far back cold history extends even though it only mirrors a
	// bounded window. Monotonic in unlimited mode (rows never
	// discard). Zero from a pre-v9 daemon.
	Total uint32 `msg:"total,omitempty"`
}

// ScrollbackRequest asks the daemon for a contiguous range of
// scrollback rows by ABSOLUTE index (0 = oldest). The client uses it
// to fill its sliding window when the user scrolls (or jumps to a
// search match) outside the rows it currently mirrors. From is the
// absolute index of the first row wanted; Count is how many.
type ScrollbackRequest struct {
	ID    uint32 `msg:"id"`
	From  uint32 `msg:"from"`
	Count uint32 `msg:"count"`
	// ReqID, when non-zero, marks a PRIVATE fetch (an MCP history read)
	// rather than a display-window fetch: the daemon echoes it, and the
	// client routes the reply to the waiting caller instead of merging
	// it into the GUI's scrollback window. 0 = window fetch.
	ReqID uint64 `msg:"req_id,omitempty"`
}

// ScrollbackRange answers a ScrollbackRequest with the rows that
// exist in [From, From+len(Rows)). May be shorter than requested if
// the range runs past the live end. Rows are oldest-first; From is
// the absolute index of Rows[0].
type ScrollbackRange struct {
	ID   uint32   `msg:"id"`
	From uint32   `msg:"from"`
	Rows [][]Cell `msg:"rows"`
	// ReqID echoes ScrollbackRequest.ReqID (0 = window fetch).
	ReqID uint64 `msg:"req_id,omitempty"`
}

// SearchRequest asks the daemon to search the tab's ENTIRE scrollback
// (disk + in-memory) server-side and return match coordinates. The
// client mirrors only a window, so it can't search deep history
// locally — the daemon, which owns the full history, does it. ReqID
// correlates the async Results; a stale reply (older ReqID) is
// dropped so a fast retype doesn't show results for the old query.
type SearchRequest struct {
	ID            uint32 `msg:"id"`
	ReqID         uint64 `msg:"req_id"`
	Query         string `msg:"query"`
	CaseSensitive bool   `msg:"case,omitempty"`
	Regex         bool   `msg:"regex,omitempty"`
	WholeWord     bool   `msg:"word,omitempty"`
}

// SearchMatch is one hit: Line is the ABSOLUTE scrollback row index
// (0 = oldest), Col the starting column, Len the match length in
// columns.
type SearchMatch struct {
	Line uint32 `msg:"line"`
	Col  uint32 `msg:"col"`
	Len  uint32 `msg:"len"`
}

// SearchResults answers a SearchRequest. Matches are ordered oldest
// → newest. Truncated is set when the daemon hit its match cap and
// stopped early (the client surfaces "showing first N").
type SearchResults struct {
	ID        uint32        `msg:"id"`
	ReqID     uint64        `msg:"req_id"`
	Matches   []SearchMatch `msg:"matches"`
	Truncated bool          `msg:"truncated,omitempty"`
}

// TopologyChanged is broadcast server→client to EVERY client attached
// to a session whenever its structure changes — a tab or window is
// created/closed, or a tab moves between windows (whether the change
// came from a wire client or an MCP agent). It carries a full
// snapshot, not a delta, so there's no ordering/merge bug class: the
// client replaces its tab/window view wholesale, idempotently.
//
// Revision is a monotonically-increasing per-session counter. The
// client applies a snapshot only if Revision is strictly greater than
// the last one it applied (seeded from Attached.Revision), so a
// reordered or duplicated broadcast can't roll the view backwards.
// Windows/Tabs/FocusedTabID mirror the Attached frame's fields.
type TopologyChanged struct {
	SessionName  string       `msg:"session_name"`
	Revision     uint64       `msg:"revision"`
	Windows      []WindowInfo `msg:"windows"`
	Tabs         []TabInfo    `msg:"tabs"`
	FocusedTabID uint32       `msg:"focused_tab_id"`
}

// Ping is a liveness probe (Phase 10 heartbeat). The daemon sends it
// ~every 5s; a live peer replies with Pong echoing Nonce. Either side
// may ping. Any inbound frame (including Pong) counts as liveness, so
// the Nonce is mainly for the pinger's own round-trip / reconnect
// detection.
type Ping struct {
	Nonce uint64 `msg:"nonce"`
}

// Pong replies to a Ping, echoing its Nonce.
type Pong struct {
	Nonce uint64 `msg:"nonce"`
}

// ClientsListReq asks the daemon for a snapshot of every attached
// wire-protocol client (the GUI's right-click Clients menu). ReqID
// correlates the ClientsList reply, mirroring TabCreate's pattern.
type ClientsListReq struct {
	ReqID uint64 `msg:"req_id"`
}

// ClientInfo is one attached client in a ClientsList reply.
// LastPongAgoSec is the "anyone actually home" signal: a dozing
// laptop holding its TCP session open shows a growing number while a
// live client stays near zero.
type ClientInfo struct {
	ClientID       string `msg:"client_id"`
	RemoteAddr     string `msg:"remote_addr"`
	SessionName    string `msg:"session"`
	JoinedUnix     int64  `msg:"joined"`
	LastPongAgoSec int64  `msg:"pong_ago"`
	SubscribedTabs int32  `msg:"tabs"`
	// You marks the requesting connection's own entry, so a UI can
	// label it and warn before a self-kick (which just forces a
	// reconnect, but still).
	You bool `msg:"you"`
}

// ClientsList replies to ClientsListReq.
type ClientsList struct {
	ReqID   uint64       `msg:"req_id"`
	Clients []ClientInfo `msg:"clients"`
}

// ClientKick asks the daemon to force-disconnect every attached
// client with this ClientID. Teardown runs the normal disconnect
// path (unsubscribe + size reconcile), exactly as if the client
// dropped on its own.
type ClientKick struct {
	ClientID string `msg:"client_id"`
}

// EventsWaitReq asks the daemon for the tab events after a cursor
// (internal/tabevents), blocking up to TimeoutMs for at least one.
// Epoch + After are the cursor from the previous Events reply (Epoch
// "" = none yet). Tabs and Kinds filter; empty matches everything.
// ReqID correlates the Events reply.
type EventsWaitReq struct {
	ReqID     uint64   `msg:"req_id"`
	Epoch     string   `msg:"epoch,omitempty"`
	After     uint64   `msg:"after"`
	TimeoutMs int64    `msg:"timeout_ms"`
	Tabs      []uint32 `msg:"tabs,omitempty"`
	Kinds     []string `msg:"kinds,omitempty"`
}

// TabEvent is one tab event on the wire. Fields mirror
// tabevents.Event; TimeUnixNano is its timestamp and HasExitCode
// marks ExitCode as set (child_exited).
type TabEvent struct {
	Seq          uint64 `msg:"seq"`
	TimeUnixNano int64  `msg:"time"`
	Kind         string `msg:"kind"`
	Tab          uint32 `msg:"tab"`
	Name         string `msg:"name,omitempty"`
	HasExitCode  bool   `msg:"has_exit,omitempty"`
	ExitCode     int32  `msg:"exit_code,omitempty"`
	OldName      string `msg:"old_name,omitempty"`
	NewName      string `msg:"new_name,omitempty"`
	OldTitle     string `msg:"old_title,omitempty"`
	NewTitle     string `msg:"new_title,omitempty"`
	OldGlyph     string `msg:"old_glyph,omitempty"`
	NewGlyph     string `msg:"new_glyph,omitempty"`
	OldState     string `msg:"old_state,omitempty"`
	NewState     string `msg:"new_state,omitempty"`
	Protocol     string `msg:"protocol,omitempty"`
	NotifyTitle  string `msg:"notify_title,omitempty"`
	NotifyBody   string `msg:"notify_body,omitempty"`
}

// Events replies to EventsWaitReq: the matching events (oldest
// first), the newest seq in the daemon's ring (the next After), the
// ring's epoch, and Missed when events after the cursor are gone
// (ring overflow, or a cursor from an earlier daemon process).
type Events struct {
	ReqID  uint64     `msg:"req_id"`
	Events []TabEvent `msg:"events"`
	Last   uint64     `msg:"last"`
	Epoch  string     `msg:"epoch"`
	Missed bool       `msg:"missed,omitempty"`
}

// ScreenReq asks the daemon for a tab's screen as it is now. The cell
// frames a client mirrors arrive separately from the cursor and carry
// no counters, so a mirror can't say which state it shows.
type ScreenReq struct {
	ID    uint32 `msg:"id"`
	ReqID uint64 `msg:"req_id"`
}

// Screen replies to ScreenReq with one consistent state: the grid, the
// cursor, and the counters to pass back in InputChecked. InputSeq goes
// up with every input write and ScreenSeq with every output or resize.
// Error is set, and the rest empty, when the tab doesn't exist.
type Screen struct {
	ReqID          uint64   `msg:"req_id"`
	Grid           [][]Cell `msg:"grid"`
	CursorRow      uint16   `msg:"cursor_row"`
	CursorCol      uint16   `msg:"cursor_col"`
	CursorVisible  bool     `msg:"cursor_visible"`
	InputSeq       uint64   `msg:"input_seq"`
	ScreenSeq      uint64   `msg:"screen_seq"`
	LastInputAgeMs int64    `msg:"last_input_age_ms"`
	Error          string   `msg:"error,omitempty"`
}

// InputChecked is agent input that the daemon writes only if the tab
// still has both counters from a Screen. It is queued behind the
// input this connection sent earlier. Paste wraps Bytes like
// InputPaste.
//
// Label and Foreground, when set, must also match at the moment of the
// write: Label is tabs.Label without a host prefix, Foreground the
// foreground process name. Only for a daemon that lists
// CapCheckedTarget.
type InputChecked struct {
	ID        uint32 `msg:"id"`
	ReqID     uint64 `msg:"req_id"`
	Bytes     []byte `msg:"bytes"`
	Paste     bool   `msg:"paste,omitempty"`
	InputSeq  uint64 `msg:"input_seq"`
	ScreenSeq uint64 `msg:"screen_seq"`

	Label      *string `msg:"label,omitempty"`
	Foreground *string `msg:"foreground,omitempty"`
}

// InputCheckedReply answers InputChecked. Written=false without an
// Error means a condition did not hold and nothing was written. InputSeq is
// the counter after the write.
type InputCheckedReply struct {
	ReqID    uint64 `msg:"req_id"`
	Written  bool   `msg:"written"`
	InputSeq uint64 `msg:"input_seq"`
	Error    string `msg:"error,omitempty"`
}
