package daemon

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	uv "github.com/charmbracelet/ultraviolet"

	"github.com/LXXero/xerotty/internal/cellconv"
	"github.com/LXXero/xerotty/internal/protocol"
	"github.com/LXXero/xerotty/internal/scrollback"
	"github.com/LXXero/xerotty/internal/tabevents"
	"github.com/LXXero/xerotty/internal/terminal"
)

// writeProgressWindow is the idle-progress write timeout (Phase 10
// layer 3): the writer refreshes a deadline this far out after each
// SUCCESSFUL partial write, and declares the conn dead only if NO bytes
// move for the whole window. So a big-but-flowing write (a large paste)
// is never killed — only a genuinely stalled one. No-op over stdio,
// where SetWriteDeadline is a stub (heartbeat covers that transport).
const writeProgressWindow = 5 * time.Second

// deadlineWriter wraps a conn so each frame write is bounded by an
// idle-progress deadline (see writeProgressWindow). Only the writer
// goroutine (and handshake, pre-writer) uses it, so it needs no lock.
type deadlineWriter struct {
	conn   net.Conn
	window time.Duration
}

func (w *deadlineWriter) Write(p []byte) (int, error) {
	written := 0
	for len(p) > 0 {
		_ = w.conn.SetWriteDeadline(time.Now().Add(w.window))
		n, err := w.conn.Write(p)
		written += n
		p = p[n:]
		if err != nil {
			// Bytes moved before the deadline → progress, not a stall:
			// refresh the window and keep writing the rest. Only a
			// zero-progress timeout (or any non-timeout error) is fatal.
			if n > 0 && isTimeout(err) {
				continue
			}
			return written, err
		}
	}
	_ = w.conn.SetWriteDeadline(time.Time{}) // clear between frames
	return written, nil
}

func isTimeout(err error) bool {
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

// outFrame is one queued outbound frame for the writer goroutine.
type outFrame struct {
	typ  protocol.MsgType
	body protocol.Msg
}

// inputFrame is one ordered PTY write decoded from the connection.
type inputFrame struct {
	tab   *Tab
	bytes []byte
	paste bool
	// checked, when set, makes this a conditional write that is
	// answered (see checked_input.go).
	checked *protocol.InputChecked
	// received is when a conditional write arrived.
	received time.Time
}

// outQueueCap bounds the per-conn ordered send queue. Large enough to
// absorb a normal burst (initial paint + a scrollback batch) without
// back-pressuring a healthy client; a sustained-slow client fills it
// and gets reaped by the heartbeat (layer 2).
const outQueueCap = 256

// Keep blocked PTY writes off the connection read loop without allowing
// a client to pin unbounded memory while its foreground process is stalled.
// inputQueueMaxBytes caps the bytes one connection may have queued for its
// input worker; a frame past it closes the connection.
const (
	inputQueueCap      = 64
	inputQueueMaxBytes = 32 << 20
)

// inputDrainWindow is how long the input worker of a closed connection
// may go without writing a chunk to the PTY before its remaining input
// is dropped. Accepted input still reaches a PTY whose reader keeps up;
// a stalled one (a stopped foreground process) cannot hold the worker
// and its queued buffers after the client is gone. Per-conn overridable
// for tests.
const inputDrainWindow = 5 * time.Second

var errInputQueueFull = errors.New("daemon input queue full")

const (
	// defaultHeartbeatInterval is how often the daemon pings each client.
	defaultHeartbeatInterval = 5 * time.Second
	// defaultLivenessWindow reaps a client only after BOTH write-progress
	// and pong have been stale this long (~3 missed pings). Also bounds
	// the handshake. Per-Daemon overridable via SetHeartbeat.
	defaultLivenessWindow = 18 * time.Second
)

// serveConn handles one client connection from accept to close. It runs
// in its own goroutine, alongside a writer goroutine (sole owner of
// conn writes), a heartbeat goroutine, and, after Attach, per-tab
// publish loops.
func (d *Daemon) serveConn(conn net.Conn) {
	c := &clientConn{
		daemon:     d,
		conn:       conn,
		reader:     protocol.NewFrameReader(conn),
		joined:     time.Now(),
		outCh:      make(chan outFrame, outQueueCap),
		coalesceCh: make(chan struct{}, 1),
		outDone:    make(chan struct{}),
		inputCh:    make(chan inputFrame, inputQueueCap),
		inputStop:  make(chan struct{}),
		drainAfter: inputDrainWindow,
		dw:         &deadlineWriter{conn: conn, window: writeProgressWindow},
	}
	now := time.Now().UnixNano()
	c.lastWriteProgress.Store(now)
	c.lastPong.Store(now)
	// Install the unregister before handshake: handshake registers the
	// client on the daemon BEFORE writing HelloAck, so a failed ack
	// write would otherwise leak the client entry. unregisterClient is
	// a no-op delete if registration never happened (version mismatch
	// bails before registering).
	defer d.unregisterClient(c)
	// Handshake watchdog: the Hello read + HelloAck write run
	// synchronously BEFORE the writer/heartbeat goroutines exist, so
	// over stdio (where write deadlines are no-ops) a client that sends
	// Hello then stops reading could wedge the HelloAck write forever,
	// leaving a registered-but-stuck conn. Bound it: if the handshake
	// doesn't finish within livenessWindow, close the conn — that
	// unblocks both the read and the write, the handshake errors out,
	// and the deferred unregister cleans up.
	hsDone := make(chan struct{})
	hsTimer := time.AfterFunc(d.livenessWindow, func() {
		select {
		case <-hsDone:
		default:
			_ = conn.Close()
		}
	})
	err := c.handshake()
	close(hsDone)
	hsTimer.Stop()
	if err != nil {
		logf("handshake failed: %v", err)
		_ = conn.Close()
		return
	}
	// Lifecycle bookends: a client that cycles (a dozing laptop's SSH
	// dropping and re-dialing) shows up as connect/disconnect pairs —
	// the pattern that explains "the grid keeps fighting me" at a
	// glance, and invisible without these two lines.
	logf("client %q connected", c.clientID)
	defer logf("client %q disconnected", c.clientID)
	// From here the writer goroutine owns all conn writes.
	writerDone := make(chan struct{})
	go func() { c.writeLoop(); close(writerDone) }()
	inputDone := make(chan struct{})
	go func() { c.inputLoop(); close(inputDone) }()
	go c.heartbeatLoop()
	c.runReadLoop()
	// Read side ended (peer close / error / reap) — stop the writer and
	// unblock anything stuck in a Write, then wait for it to drain out.
	// (The heartbeat goroutine also exits on outDone.)
	c.shutdown()
	<-writerDone
	// The read loop closed inputCh on exit. Let the input worker finish
	// the input it accepted, but stop it once the PTY stops taking bytes.
	c.awaitInputWorker(inputDone)
}

// awaitInputWorker waits for the input worker to exit after the read
// loop has closed inputCh. While the worker keeps writing to the PTY it
// is left to finish; once it goes drainAfter without writing a chunk,
// its input is cancelled: the blocked write is abandoned (see
// terminal.WriteCancel), the queued frames are dropped and their bytes
// released, and the worker exits.
func (c *clientConn) awaitInputWorker(done <-chan struct{}) {
	window := c.drainAfter
	if window <= 0 {
		window = inputDrainWindow
	}
	c.inputProgress.Store(time.Now().UnixNano())
	ticker := time.NewTicker(window / 4)
	defer ticker.Stop()
	for {
		select {
		case <-done:
			return
		case <-ticker.C:
			idle := time.Since(time.Unix(0, c.inputProgress.Load()))
			if idle > window {
				logf("client %q: PTY input stalled for %s after disconnect; dropping %d queued bytes",
					c.clientID, idle.Round(time.Second), c.inputBytes.Load())
				c.cancelInput()
				<-done
				return
			}
		}
	}
}

// cancelInput stops the input worker's PTY writes. Idempotent.
func (c *clientConn) cancelInput() {
	c.inputStopOnce.Do(func() {
		if c.inputStop != nil {
			close(c.inputStop)
		}
	})
}

// heartbeatLoop probes the client periodically and reaps it only when
// it's both unable to RECEIVE (no PAYLOAD write progress for a window —
// heartbeat ping/pong writes are excluded, see writeFrameRaw) AND
// unresponsive (no pong for a window). Either signal fresh keeps it
// alive: a slow-but-flowing reader draining a backlog (payload writes
// progressing) is never reaped even if its pong is late (finding 1); a
// client that stopped reading wedges the writer AND stops ponging, so
// both go stale and it IS reaped — including one that keeps sending
// input, since generic inbound doesn't count (finding 2). On an IDLE
// session (no payload), write-progress goes stale, so a hung client that
// stops ponging IS reaped (the pong clock decides) while a ponging one
// stays — closing the idle-zombie blind spot where the daemon's own
// pings used to self-refresh the clock forever. This is the ONLY
// liveness detector over SSH-stdio (where write deadlines are no-ops).
// Reaping = shutdown(), routing through the existing race-safe teardown.
func (c *clientConn) heartbeatLoop() {
	ticker := time.NewTicker(c.daemon.heartbeatInterval)
	defer ticker.Stop()
	for {
		select {
		case <-c.outDone:
			return
		case <-ticker.C:
			window := c.daemon.livenessWindow
			writeIdle := time.Since(time.Unix(0, c.lastWriteProgress.Load()))
			pongIdle := time.Since(time.Unix(0, c.lastPong.Load()))
			if writeIdle > window && pongIdle > window {
				logf("reaping unresponsive client %q (no write progress %s, no pong %s)",
					c.clientID, writeIdle.Round(time.Second), pongIdle.Round(time.Second))
				c.shutdown()
				return
			}
			// Request an OUT-OF-BAND ping: the writer flushes it ahead
			// of the FIFO backlog (flushPriority), so a long outbound
			// queue can't delay the probe and inflate pong staleness.
			c.requestPing()
		}
	}
}

// requestPing arms the out-of-band ping slot and nudges the writer.
func (c *clientConn) requestPing() {
	c.pingPending.Store(true)
	select {
	case c.coalesceCh <- struct{}{}:
	default:
	}
}

// shutdown stops the async writer and closes the connection. Idempotent
// (called from serveConn after the read loop ends, and from the writer
// itself on a write error). Closing the conn unblocks both the read
// loop's ReadFrame and any in-flight Write; closing outDone releases
// producers blocked on a full queue.
func (c *clientConn) shutdown() {
	c.closeOnce.Do(func() {
		close(c.outDone)
		_ = c.conn.Close()
	})
}

// writeLoop is the per-conn writer goroutine: the SOLE writer of the
// connection. Each pass it flushes PRIORITY frames (an out-of-band
// heartbeat ping + the latest-wins topology/proposals slots) ahead of
// one FIFO frame, so a ping/snapshot can jump a large backlog. Any
// write error tears the conn down.
func (c *clientConn) writeLoop() {
	for {
		if err := c.flushPriority(); err != nil {
			c.shutdown()
			return
		}
		select {
		case <-c.outDone:
			return
		case f := <-c.outCh:
			if err := c.writeFrameRaw(f.typ, f.body); err != nil {
				c.shutdown()
				return
			}
			if f.typ == protocol.MsgAttached {
				// Open the priority lane (see flushPriority).
				c.attachedSent.Store(true)
			}
		case <-c.coalesceCh:
			// A priority slot changed (ping armed, or a coalesced
			// frame queued) — loop back to flushPriority.
		}
	}
}

// flushPriority writes the out-of-band ping (if armed) and any pending
// latest-wins frames, BEFORE the FIFO backlog. Loops until the slots
// drain so a slot set while writing another still goes out this pass.
func (c *clientConn) flushPriority() error {
	if c.pingPending.Swap(false) {
		if err := c.writeFrameRaw(protocol.MsgPing, &protocol.Ping{Nonce: c.pingNonce.Add(1)}); err != nil {
			return err
		}
	}
	// The latest-wins lane stays SHUT until the FIFO has delivered
	// MsgAttached: these frames jump the backlog by design, but the
	// client seeds its topology revision gate (and any session state)
	// from Attached — a topology/proposals frame overtaking it on the
	// wire would hit an unseeded client. The slots just stay pending;
	// the writeLoop re-enters here right after Attached goes out.
	if !c.attachedSent.Load() {
		return nil
	}
	for {
		c.coalesceMu.Lock()
		topo := c.pendingTopology
		props := c.pendingProposals
		c.pendingTopology = nil
		c.pendingProposals = nil
		c.coalesceMu.Unlock()
		if topo == nil && props == nil {
			return nil
		}
		if topo != nil {
			if err := c.writeFrameRaw(protocol.MsgTopologyChanged, topo); err != nil {
				return err
			}
		}
		if props != nil {
			if err := c.writeFrameRaw(protocol.MsgProposalsChanged, props); err != nil {
				return err
			}
		}
	}
}

// writeFrameRaw performs the actual conn write, through the
// idle-progress write deadline (layer 3), and records write progress
// for the heartbeat on success. Only the writeLoop goroutine (and
// handshake, before the writer starts) calls it.
//
// Heartbeat control frames (our own out-of-band Ping, and Pong replies)
// are EXCLUDED from write-progress. They're low-volume self-traffic the
// kernel buffers even for a hung-but-socket-open peer (SIGSTOP'd /
// deadlocked client), so counting a "successful" ping write as progress
// would let an IDLE session's pings self-refresh the clock forever and
// never reap a hung idle client — the symmetric blind spot to the
// client-side bug. Only SUBSTANTIVE payload draining (cell frames,
// scrollback, responses) proves the peer is reading; that's what keeps a
// slow-but-alive client draining a backlog from being reaped (finding 1).
// On idle, write-progress correctly goes stale and the pong clock alone
// decides liveness — a ponging client stays, a hung one is reaped.
func (c *clientConn) writeFrameRaw(t protocol.MsgType, body protocol.Msg) error {
	if err := protocol.WriteFrame(c.dw, t, body); err != nil {
		return err
	}
	if t != protocol.MsgPing && t != protocol.MsgPong {
		c.lastWriteProgress.Store(time.Now().UnixNano())
	}
	return nil
}

// clientConn is the per-connection state. The read loop owns
// dispatch; the publish loop (started after Attach) owns sending
// cell frames for attached tabs.
type clientConn struct {
	daemon *Daemon
	conn   net.Conn
	reader *protocol.FrameReader

	// Outbound async writer (Phase 10 layer 1). ALL frame writes go
	// through the single writeLoop goroutine, so a mutating goroutine
	// (broadcast fan-out, a tab's publish loop) NEVER blocks in a
	// synchronous Write on a slow/stuck client — it enqueues and moves
	// on. The writer is the sole owner of conn writes, replacing the
	// old write mutex.
	//
	//   - outCh:      bounded FIFO for ordered frames. Per-conn
	//                 producers (read-loop responses, publish loop)
	//                 may block on it (back-pressures only this conn);
	//                 fan-out producers use the non-blocking trySend.
	//   - coalesceCh: cap-1 nudge that a latest-wins slot is pending.
	//   - pendingTopology / pendingProposals: latest-wins slots so a
	//                 burst of structural / propose-queue broadcasts to
	//                 a slow client collapses to just the newest.
	//   - outDone:    closed by shutdown() to stop the writer; blocking
	//                 sends select on it so they never wedge.
	outCh      chan outFrame
	coalesceCh chan struct{}
	outDone    chan struct{}
	dw         *deadlineWriter // conn wrapped with the layer-3 write deadline
	inputCh    chan inputFrame
	inputBytes atomic.Int64
	// inputStop is closed by cancelInput to abandon the input worker's
	// PTY writes; inputProgress is the UnixNano of its last written
	// chunk; drainAfter is the idle window awaitInputWorker allows.
	inputStop     chan struct{}
	inputStopOnce sync.Once
	inputProgress atomic.Int64
	drainAfter    time.Duration

	coalesceMu       sync.Mutex
	pendingTopology  *protocol.TopologyChanged
	pendingProposals *protocol.ProposalsChanged

	closeOnce sync.Once

	// Heartbeat liveness (Phase 10 layer 2). Two independent UnixNano
	// progress clocks decide liveness; the conn is reaped ONLY when
	// BOTH are stale past livenessWindow:
	//
	//   - lastWriteProgress: a PAYLOAD frame was successfully written to
	//     the client (set by the writer; heartbeat ping/pong writes are
	//     excluded — see writeFrameRaw). If real bytes are still moving
	//     outbound, the client IS reading us — never reap it (a
	//     slow-but-flowing reader draining a backlog may answer pings
	//     late, but it's alive). On idle there's no payload, so this goes
	//     stale and the pong clock alone decides — a hung idle client no
	//     longer hides behind the daemon's own keepalive pings.
	//   - lastPong: a Pong arrived (set by the read loop). Proves the
	//     client's read+respond path is alive. Generic inbound does NOT
	//     count — a client that keeps SENDING but stopped reading must
	//     still be reaped, so only a real ping→pong round-trip counts.
	//
	// pingPending is the out-of-band ping slot: the writer flushes it
	// AHEAD of the FIFO backlog so a heartbeat ping isn't stuck behind a
	// large outbound queue (which would delay the pong and falsely
	// inflate staleness). pingNonce labels outbound pings.
	lastWriteProgress atomic.Int64
	lastPong          atomic.Int64
	pingPending       atomic.Bool
	// attachedSent gates the latest-wins priority lane: topology /
	// proposals frames must never overtake MsgAttached on the wire
	// (the client seeds its revision gate from Attached). Set by the
	// writeLoop when the Attached frame is actually written.
	attachedSent atomic.Bool
	pingNonce    atomic.Uint64

	clientID string // from Hello
	// peerVersion is the protocol version the client said in Hello,
	// within [MinProtocolVersion, ProtocolVersion]. Written once in
	// handshake, before any other goroutine of this connection runs.
	peerVersion uint16
	joined      time.Time // when this conn was accepted

	session *Session // nil until Attach succeeds; only the read loop touches it

	// sessionName mirrors session.Name ("" when detached) for
	// cross-goroutine reads. AttachedClients (called on the MCP
	// goroutine) needs the name but must not touch c.session, which
	// the read loop mutates without a lock. Always holds a string.
	sessionName atomic.Value

	// Subscriptions: per attached tab, a publish goroutine + the
	// state it needs (cancel channel + last-shipped grid for diff
	// computation).
	//
	// subSession is the session these subs belong to, guarded by the
	// SAME subsMu as the sub map. It's the synchronization point for
	// the cross-connection subscribe fan-out: subscribeSessionClients
	// (running on the CREATING connection's goroutine) and this
	// connection's own teardown (stopAllSubs, on detach/disconnect)
	// both take subsMu, so a subscribe can't slip in AFTER teardown
	// and leak a publish loop. nil = not attached / torn down → don't
	// accept subscriptions.
	subsMu     sync.Mutex
	subs       map[uint32]*tabSub
	subSession *Session
	// renameSeqs is, per tab, the Seq of this client's last handled
	// TabRename. Not on the sub: a rename can come before it exists.
	// Guarded by subsMu.
	renameSeqs map[uint32]uint64

	// imgAccum reassembles chunked image pastes, keyed by tab ID.
	// Chunks arrive in order on this (single) connection; on the
	// Final chunk the accumulated bytes get written + the path
	// typed. Only the read loop touches this, so no lock needed.
	imgAccum map[uint32]*imageAssembly
}

// maxConcurrentImageAssemblies caps how many in-progress chunked
// image pastes one connection may have open at once. Each assembly
// can buffer up to the 256MiB per-assembly ceiling, so without this
// a client could pin N×256MiB by interleaving uploads under distinct
// tab IDs. A real client pastes one image at a time; a few in flight
// is generous.
const maxConcurrentImageAssemblies = 4

// imageAssembly buffers an in-progress chunked image paste.
type imageAssembly struct {
	mime     string
	filename string
	buf      []byte
	nextSeq  uint32
}

type tabSub struct {
	cancel chan struct{}

	// desiredCols/desiredRows are THIS client's last-requested grid for
	// the tab. The daemon sizes a shared tab to the client whose last
	// GENUINE resize is most recent (Daemon.reconcileTabSize, ordered
	// by resizeSeq). 0 = never resized (doesn't constrain). Guarded by
	// the owning clientConn.subsMu.
	desiredCols uint16
	desiredRows uint16
	// resizeSeq is the daemon's resizeSeq stamp at this client's last
	// size CLAIM — a genuine resize (a size that DIFFERED from its
	// previous request, an edge, not the 0.5s same-size re-request) OR
	// real input from this client when it wasn't already the owner
	// (see noteSizeActivity). Highest stamp among attached clients wins
	// the shared grid. Guarded by subsMu.
	resizeSeq uint64

	// wake nudges this subscription's publishLoop to re-publish now,
	// independent of the shared Terminal.DataCh. DataCh is a single
	// cap-1 channel every client's publishLoop competes for, so a
	// resize token on it wakes only ONE subscriber; events that must
	// reach every attached client (resize repaint, scrollback clear)
	// signal each sub's own wake instead. cap 1 — coalescing is fine.
	wake chan struct{}

	// lastName mirrors sub.lastTitle for the assigned label — part of
	// the TabState metaSame dedupe.
	lastName string
	// lastRenameSeq is the TabState.RenameSeq last sent.
	lastRenameSeq uint64

	// clearPending is set by broadcastScrollbackCleared (off the
	// publish goroutine) and consumed by sendNewScrollback ON the
	// publish goroutine. Routing the reset + MsgScrollbackCleared send
	// through the publish goroutine serializes it against in-flight
	// scrollback appends, so a stale append can't repopulate cleared
	// history or leave lastScrollbackLen pointing past a cleared ring.
	clearPending atomic.Bool

	// resync is set by handleResize when this client asks for a new
	// size, and makes the next publish a CellFull. The client resizes
	// its own mirror as it sends the request (daemonsource
	// Source.Resize): a shrink drops the mirror's lower rows and a
	// grow adds blank ones, so lastGrid no longer matches what the
	// client holds. When the daemon's grid then ends where it was (a
	// provisional size and back), no cells change and a diff would
	// never refill those rows. Consumed on the publish goroutine.
	resync atomic.Bool

	// lastGrid is what we last shipped to this client for this
	// tab. Used to compute CellDiff frames — only cells whose
	// contents/style/width changed since last send go on the wire.
	// nil until the first CellFull has been sent. Sized as
	// rows × cols; resize invalidates and forces a fresh CellFull.
	lastGrid [][]protocol.Cell
	lastCols uint16
	lastRows uint16
	// lastGridInFrame is true while lastGrid is also the Grid of a
	// queued CellFull; such a grid is dropped instead of reused.
	lastGridInFrame bool
	// spareGrid is a grid no frame holds, overwritten by the next
	// publish's snapshot. Only touched on the publish goroutine.
	spareGrid [][]protocol.Cell

	// lastScrollbackLen is the highest absolute scrollback index we
	// shipped to this client. When the daemon's scrollback grows
	// past this, the new rows (lastScrollbackLen .. current) get
	// shipped as MsgScrollbackAppend. Atomic so the late DataCh-driven
	// re-publish (which may run after the publish goroutine already
	// advanced it) reads a coherent value; all writes happen on the
	// publish goroutine (advance here, reset on clearPending).
	lastScrollbackLen atomic.Int64

	// Per-sub cache of the last TabState we sent. Suppresses
	// re-sends when nothing changed since the previous tick.
	// stateInit goes true after the first push so an all-empty
	// initial state still emits a frame (the client needs the
	// app-cursor=false baseline even when CWD is "" because the
	// PTY hasn't said pwd yet).
	stateInit     bool
	lastCWD       string
	lastFg        string
	lastAppCursor bool
	lastAltScreen bool
	lastBracketed bool
	lastMouse     terminal.MouseMode
	lastTitle     string
	// activitySentAt throttles TabState frames sent PURELY to refresh
	// the activity age (output/input advanced but no metadata changed)
	// — capped to ~1/sec so a busy tab doesn't ship a TabState per
	// output batch. sentLastOut/sentLastIn are the stamps at the last
	// send, so a fully idle tab (no advance) sends NOTHING and the
	// client just ticks the age forward locally. Metadata changes
	// still send immediately (ages ride along fresh).
	activitySentAt time.Time
	sentLastOut    time.Time
	sentLastIn     time.Time
}

// scrollbackRows snapshots rows [from, to) in the form this client's
// protocol version takes: at stored length (no trailing blank cells)
// from ShortRowsVersion on, padded to the grid width before it.
func (c *clientConn) scrollbackRows(t *Tab, from, to int) [][]uv.Cell {
	if c.peerVersion >= protocol.ShortRowsVersion {
		return t.Term.SnapshotScrollbackRangeTrimmed(from, to)
	}
	return t.Term.SnapshotScrollbackRange(from, to)
}

func (c *clientConn) handshake() error {
	t, body, err := c.reader.ReadFrame()
	if err != nil {
		return fmt.Errorf("read hello: %w", err)
	}
	if t != protocol.MsgHello {
		return fmt.Errorf("expected MsgHello, got %v", t)
	}
	var hello protocol.Hello
	if _, err := hello.UnmarshalMsg(body); err != nil {
		return fmt.Errorf("unmarshal hello: %w", err)
	}
	if hello.Version < protocol.MinProtocolVersion || hello.Version > protocol.ProtocolVersion {
		// Send an Error and bail. Versions inside [MinProtocolVersion,
		// ProtocolVersion] are served as the client's own version (see
		// peerVersion); anything else is refused. Synchronous — the async writer isn't running
		// yet, and we're about to return anyway.
		_ = c.writeFrameRaw(protocol.MsgError, &protocol.Error{
			Code:    1,
			Message: fmt.Sprintf("unsupported protocol version %d; daemon speaks %d", hello.Version, protocol.ProtocolVersion),
		})
		return fmt.Errorf("version mismatch (client %d, server %d)", hello.Version, protocol.ProtocolVersion)
	}
	host, _ := os.Hostname()
	// Record this connection's claimed client ID on the daemon so
	// other clients / MCP agents can see who's attached.
	c.clientID = hello.ClientID
	c.peerVersion = hello.Version
	c.daemon.registerClient(c)
	return c.writeFrameRaw(protocol.MsgHelloAck, &protocol.HelloAck{
		ServerVersion: protocol.ProtocolVersion,
		ServerID:      fmt.Sprintf("%s:%d", host, os.Getpid()),
		Hostname:      host,
		Caps:          []string{protocol.CapCheckedInput, protocol.CapRenameSeq},
	})
}

// runReadLoop dispatches client commands until the connection is
// closed by the peer or the daemon stops.
func (c *clientConn) runReadLoop() {
	defer c.stopAllSubs()
	// The read loop is the only producer of inputCh. Closing it on exit
	// (peer close, reap, or input queue overflow) lets the input worker
	// write every frame already accepted and then stop.
	defer func() {
		if c.inputCh != nil {
			close(c.inputCh)
		}
	}()
	for {
		t, body, err := c.reader.ReadFrame()
		if err != nil {
			if err != io.EOF {
				logf("client %q read error: %v", c.clientID, err)
			}
			return
		}
		if err := c.dispatch(t, body); err != nil {
			logf("client %q dispatch %v: %v", c.clientID, t, err)
			if errors.Is(err, errInputQueueFull) {
				return
			}
			// continue — a bad command shouldn't kill the connection
		}
	}
}

func (c *clientConn) dispatch(t protocol.MsgType, body []byte) error {
	switch t {
	case protocol.MsgAttach:
		var msg protocol.Attach
		if _, err := msg.UnmarshalMsg(body); err != nil {
			return err
		}
		return c.handleAttach(&msg)
	case protocol.MsgDetach:
		c.stopAllSubs()
		c.session = nil
		c.sessionName.Store("")
		return nil
	case protocol.MsgTabCreate:
		var msg protocol.TabCreate
		if _, err := msg.UnmarshalMsg(body); err != nil {
			return err
		}
		return c.handleTabCreate(&msg)
	case protocol.MsgTabClose:
		var msg protocol.TabClose
		if _, err := msg.UnmarshalMsg(body); err != nil {
			return err
		}
		return c.handleTabClose(&msg)
	case protocol.MsgTabFocus:
		var msg protocol.TabFocus
		if _, err := msg.UnmarshalMsg(body); err != nil {
			return err
		}
		if c.session != nil {
			c.session.SetFocusedTab(msg.ID)
		}
		return nil
	case protocol.MsgWindowCreate:
		var msg protocol.WindowCreate
		if _, err := msg.UnmarshalMsg(body); err != nil {
			return err
		}
		return c.handleWindowCreate(&msg)
	case protocol.MsgWindowClose:
		var msg protocol.WindowClose
		if _, err := msg.UnmarshalMsg(body); err != nil {
			return err
		}
		if c.session != nil {
			c.daemon.CloseWindow(c.session, msg.ID)
		}
		return nil
	case protocol.MsgWindowMoveTab:
		var msg protocol.WindowMoveTab
		if _, err := msg.UnmarshalMsg(body); err != nil {
			return err
		}
		if c.session != nil {
			c.daemon.MoveTab(c.session, msg.TabID, msg.ToWindowID, int(msg.Index))
		}
		return nil
	case protocol.MsgWindowGeometry:
		var msg protocol.WindowGeometry
		if _, err := msg.UnmarshalMsg(body); err != nil {
			return err
		}
		if c.session != nil {
			c.session.SetWindowGeometry(msg.ID, msg.PosX, msg.PosY, msg.Width, msg.Height)
		}
		return nil
	case protocol.MsgWindowFocusTab:
		var msg protocol.WindowFocusTab
		if _, err := msg.UnmarshalMsg(body); err != nil {
			return err
		}
		if c.session != nil {
			c.session.SetWindowFocusedTab(msg.WindowID, msg.TabID)
		}
		return nil
	case protocol.MsgResize:
		var msg protocol.Resize
		if _, err := msg.UnmarshalMsg(body); err != nil {
			return err
		}
		return c.handleResize(&msg)
	case protocol.MsgInputBytes:
		var msg protocol.InputBytes
		if _, err := msg.UnmarshalMsg(body); err != nil {
			return err
		}
		return c.enqueueInput(msg.ID, msg.Bytes, false, msg.Agent)
	case protocol.MsgInputPaste:
		var msg protocol.InputPaste
		if _, err := msg.UnmarshalMsg(body); err != nil {
			return err
		}
		return c.handlePaste(msg.ID, msg.Bytes, msg.Agent)
	case protocol.MsgInputImage:
		var msg protocol.InputImage
		if _, err := msg.UnmarshalMsg(body); err != nil {
			return err
		}
		return c.handleImagePaste(&msg)
	case protocol.MsgInputImageChunk:
		var msg protocol.InputImageChunk
		if _, err := msg.UnmarshalMsg(body); err != nil {
			return err
		}
		return c.handleImageChunk(&msg)
	case protocol.MsgClipboardData:
		var msg protocol.ClipboardData
		if _, err := msg.UnmarshalMsg(body); err != nil {
			return err
		}
		return c.handleClipboardData(&msg)
	case protocol.MsgProposalResolve:
		var msg protocol.ProposalResolve
		if _, err := msg.UnmarshalMsg(body); err != nil {
			return err
		}
		if c.session != nil {
			if msg.Approve {
				found, action, tab := c.session.takeProposal(int(msg.Index))
				if found {
					err := c.enqueueInputForTab(tab, action.Bytes, action.IsPaste)
					if err != nil {
						// Queue full: keep the approved action pending
						// so another client can still approve it.
						c.session.restoreProposal(int(msg.Index), action)
					}
					c.session.notifyProposals()
					return err
				}
			} else {
				c.session.DropProposal(int(msg.Index))
			}
		}
		return nil
	case protocol.MsgClearScrollback:
		var msg protocol.ClearScrollback
		if _, err := msg.UnmarshalMsg(body); err != nil {
			return err
		}
		if c.session != nil {
			if t := c.session.Tab(msg.ID); t != nil {
				// Clear server-side (emu ring + disk) and
				// broadcast to ALL attached clients so their
				// local scrollback mirrors drop too. Without
				// the broadcast, other clients keep showing
				// stale history AND their subscription cursors
				// (lastScrollbackLen) stay pointed at the old
				// length, so they'd silently skip new rows
				// until daemon scrollback grew past the old
				// length again.
				t.Term.ClearScrollback()
				c.daemon.broadcastScrollbackCleared(t.ID)
			}
		}
		return nil
	case protocol.MsgScrollbackRequest:
		// Sliding-window fetch: the client mirrors only a bounded
		// window of scrollback and asks for absolute row ranges as it
		// scrolls (or jumps to a search match) outside it. We own the
		// full (disk-backed) history, so we serve any range.
		var msg protocol.ScrollbackRequest
		if _, err := msg.UnmarshalMsg(body); err != nil {
			return err
		}
		if c.session != nil {
			if t := c.session.Tab(msg.ID); t != nil {
				// Off the read loop: a range snapshot touches disk, and
				// a slow one must not stall input/heartbeat handling for
				// this client. Replies carry From, so the client tolerates
				// any ordering.
				go c.sendScrollbackRange(t, int(msg.From), int(msg.Count), msg.ReqID)
			}
		}
		return nil
	case protocol.MsgSearchRequest:
		// Daemon-side search: the windowed client can't search the
		// deep history it doesn't mirror, so we scan our full
		// scrollback (disk + memory) + the live screen and return
		// match coordinates. Runs on a goroutine — a big disk history
		// can take a moment and must not stall the read loop.
		var msg protocol.SearchRequest
		if _, err := msg.UnmarshalMsg(body); err != nil {
			return err
		}
		if c.session != nil {
			if t := c.session.Tab(msg.ID); t != nil {
				go c.runScrollbackSearch(t, &msg)
			}
		}
		return nil
	case protocol.MsgPing:
		// A live peer probing us — echo it back out-of-band.
		var msg protocol.Ping
		if _, err := msg.UnmarshalMsg(body); err != nil {
			return err
		}
		c.send(protocol.MsgPong, &protocol.Pong{Nonce: msg.Nonce})
		return nil
	case protocol.MsgPong:
		// Reply to our heartbeat ping — the ONLY thing that proves the
		// client's read+respond path is alive (generic inbound doesn't
		// count). Refresh the pong clock.
		c.lastPong.Store(time.Now().UnixNano())
		return nil
	case protocol.MsgClientsListReq:
		var msg protocol.ClientsListReq
		if _, err := msg.UnmarshalMsg(body); err != nil {
			return err
		}
		return c.handleClientsList(&msg)
	case protocol.MsgClientKick:
		var msg protocol.ClientKick
		if _, err := msg.UnmarshalMsg(body); err != nil {
			return err
		}
		logf("client %q requested kick of %q", c.clientID, msg.ClientID)
		c.daemon.KickClient(msg.ClientID)
		return nil
	case protocol.MsgEventsWaitReq:
		var msg protocol.EventsWaitReq
		if _, err := msg.UnmarshalMsg(body); err != nil {
			return err
		}
		// Blocks up to the request's timeout, so off the read loop
		// (which must keep answering pings).
		go c.handleEventsWait(&msg)
		return nil
	case protocol.MsgScreenReq:
		var msg protocol.ScreenReq
		if _, err := msg.UnmarshalMsg(body); err != nil {
			return err
		}
		// The reply can wait for queue room, so off the read loop,
		// which alone may read c.session.
		go c.handleScreenReq(c.tabByID(msg.ID), &msg)
		return nil
	case protocol.MsgInputChecked:
		var msg protocol.InputChecked
		if _, err := msg.UnmarshalMsg(body); err != nil {
			return err
		}
		c.handleInputChecked(&msg)
		return nil
	case protocol.MsgTabRename:
		var msg protocol.TabRename
		if _, err := msg.UnmarshalMsg(body); err != nil {
			return err
		}
		if c.session == nil {
			return nil
		}
		if c.daemon.RenameTab(c.session, msg.ID, msg.Name) {
			logf("tab %d renamed to %q by %q", msg.ID, msg.Name, c.clientID)
		}
		c.renameHandled(msg.ID, msg.Seq)
		return nil
	default:
		return fmt.Errorf("unknown message type %v", t)
	}
}

// handleClientsList replies with a snapshot of every attached wire
// client (the GUI's Clients menu). Same data as the MCP list_clients
// tool, plus a You marker for the requesting connection so the UI
// can flag a self-kick.
func (c *clientConn) handleClientsList(msg *protocol.ClientsListReq) error {
	d := c.daemon
	d.clientsMu.Lock()
	conns := make([]*clientConn, 0, len(d.clients))
	for cc := range d.clients {
		conns = append(conns, cc)
	}
	d.clientsMu.Unlock()
	infos := make([]protocol.ClientInfo, 0, len(conns))
	for _, cc := range conns {
		info := protocol.ClientInfo{
			ClientID:       cc.clientID,
			RemoteAddr:     cc.conn.RemoteAddr().String(),
			JoinedUnix:     cc.joined.Unix(),
			LastPongAgoSec: int64(time.Since(time.Unix(0, cc.lastPong.Load())).Seconds()),
			You:            cc == c,
		}
		if v, ok := cc.sessionName.Load().(string); ok {
			info.SessionName = v
		}
		cc.subsMu.Lock()
		info.SubscribedTabs = int32(len(cc.subs))
		cc.subsMu.Unlock()
		infos = append(infos, info)
	}
	c.send(protocol.MsgClientsList, &protocol.ClientsList{ReqID: msg.ReqID, Clients: infos})
	return nil
}

// handleEventsWait answers an EventsWaitReq from the daemon's tab
// event ring, blocking up to the request's (clamped) timeout. The wait
// ends early if this connection shuts down.
func (c *clientConn) handleEventsWait(msg *protocol.EventsWaitReq) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		select {
		case <-c.outDone:
			cancel()
		case <-ctx.Done():
		}
	}()
	res := c.daemon.events.Read(ctx, tabevents.QueryFromWire(msg))
	c.send(protocol.MsgEvents, tabevents.ResultToWire(msg.ReqID, res))
}

func (c *clientConn) handleAttach(msg *protocol.Attach) error {
	name := msg.SessionName
	if name == "" {
		name = "default"
	}
	c.session = c.daemon.session(name)
	c.sessionName.Store(c.session.Name)
	// Mark this connection as accepting subscriptions for the session
	// (guarded by subsMu, the same lock subscribe/stopAllSubs use) so
	// the cross-connection create fan-out can safely target us.
	c.subsMu.Lock()
	c.subSession = c.session
	c.subsMu.Unlock()
	created := false
	if msg.NewIfMissing {
		var err error
		if created, err = c.session.EnsureInitialTab(80, 24, ""); err != nil {
			c.send(protocol.MsgError, &protocol.Error{Code: 2, Message: err.Error()})
			return nil
		}
	}
	// Build the Attached frame from a consistent snapshot so its
	// Revision matches the windows/tabs it carries — the client seeds
	// its topology gate from this, so a mismatched revision would let
	// a same-revision broadcast be ignored and leave the client stale.
	snap := c.session.TopologySnapshot()
	c.send(protocol.MsgAttached, &protocol.Attached{
		SessionName:  c.session.Name,
		Windows:      snap.Windows,
		Tabs:         snap.Tabs,
		FocusedTabID: snap.FocusedTabID,
		Revision:     snap.Revision,
		InstanceID:   c.daemon.instanceID,
	})
	// Subscribe to each existing tab — start a publish goroutine
	// per tab that emits CellFull frames whenever the terminal's
	// data channel signals new output. (subscribe is idempotent and
	// keyed by tab ID; a since-changed set self-heals on the next
	// topology broadcast.)
	for _, t := range c.session.Tabs() {
		c.subscribe(c.session, t)
	}
	// If we just spawned the session's first tab, subscribe every
	// attached client to it (a client that attached to the then-empty
	// session must get its publish loop too, not just us) and tell
	// them all about the new topology.
	if created {
		for _, t := range c.session.Tabs() {
			c.daemon.subscribeSessionClients(c.session, t)
		}
		c.daemon.broadcastTopology(c.session)
	}
	// Push the current propose-mode queue so a freshly-attached
	// GUI shows any already-pending proposals in its gate.
	c.daemon.broadcastProposals()
	return nil
}

func (c *clientConn) handleTabCreate(msg *protocol.TabCreate) error {
	if c.session == nil {
		return fmt.Errorf("TabCreate before Attach")
	}
	cols := int(msg.Cols)
	if cols <= 0 {
		cols = 80
	}
	rows := int(msg.Rows)
	if rows <= 0 {
		rows = 24
	}
	// Route through the daemon funnel: it subscribes EVERY attached
	// client (including us) to the new tab and broadcasts the topology
	// (MsgTopologyChanged), so the tab isn't just acked to the creator.
	// Name routes through the session's find-or-create index (same
	// idempotency the daemon MCP server's create_tab offers) so wire
	// clients — the GUI's aggregating MCP among them — can say "the
	// tab labeled build" without stacking duplicates.
	// Optional `-e`/`-x` program override; nil = default shell.
	var launch *terminal.LaunchCmd
	if len(msg.Command) > 0 {
		launch = &terminal.LaunchCmd{Argv: msg.Command, Shell: msg.CommandShell}
	}
	t, w, created, err := c.daemon.createNamedTabFor(c, c.session, msg.Name, msg.WindowID, cols, rows, msg.Cwd, launch)
	if err != nil {
		// Echo ReqID so the requester's NewTabIn fails NOW rather than
		// blocking the GUI's UI thread for the whole create timeout.
		c.send(protocol.MsgError, &protocol.Error{Code: 3, Message: err.Error(), ReqID: msg.ReqID})
		return nil
	}
	// Unicast the ack to the requester, echoing ReqID so it can
	// correlate (the broadcast above is how OTHER clients learn).
	// Report the ACTUAL grid dims, not the requested ones —
	// Session.NewTab clamps to MaxTabDim, and the client (especially
	// daemonsource) sizes its local emulator from this, so handing
	// back the pre-clamp request would desync the mirror.
	c.send(protocol.MsgTabCreated, &protocol.TabCreated{
		Info: protocol.TabInfo{
			ID:    t.ID,
			Name:  t.Name(),
			Title: t.Title(),
			Cols:  uint16(t.Term.Width()),
			Rows:  uint16(t.Term.Height()),
		},
		WindowID: w.ID,
		ReqID:    msg.ReqID,
		Reused:   !created,
	})
	return nil
}

// claimCreatedTab makes the client that created tab t its size owner,
// at the grid the tab was minted with. The creating GUI sizes the
// request to the window that shows the tab, so a matching grid means
// it never sends a Resize. Without a claim, another attached GUI that
// mirrors the tab into a differently-sized window would make the FIRST
// claim with its own size report (a seeding report only defers when
// someone already owns the tab), and the daemon would resize the PTY
// to that other window's grid: `xerotty -e mutt` in a new 80x24 window
// drew mutt at another machine's 152x57, cut off at the bottom.
func (c *clientConn) claimCreatedTab(t *Tab) {
	c.subsMu.Lock()
	if sub, ok := c.subs[t.ID]; ok && sub.desiredCols == 0 && sub.desiredRows == 0 {
		sub.desiredCols = uint16(t.Term.Width())
		sub.desiredRows = uint16(t.Term.Height())
		sub.resizeSeq = c.daemon.resizeSeq.Add(1)
	}
	c.subsMu.Unlock()
}

func (c *clientConn) handleWindowCreate(msg *protocol.WindowCreate) error {
	if c.session == nil {
		return fmt.Errorf("WindowCreate before Attach")
	}
	w := c.daemon.CreateWindow(c.session, msg.PosX, msg.PosY, msg.Width, msg.Height)
	c.send(protocol.MsgWindowCreated, &protocol.WindowCreated{
		Info: protocol.WindowInfo{
			ID:           w.ID,
			PosX:         w.PosX,
			PosY:         w.PosY,
			Width:        w.Width,
			Height:       w.Height,
			TabIDs:       w.TabIDs,
			FocusedTabID: w.FocusedTabID,
		},
		ReqID: msg.ReqID,
	})
	return nil
}

func (c *clientConn) handleTabClose(msg *protocol.TabClose) error {
	if c.session == nil {
		return nil
	}
	// The funnel unsubscribes EVERY client (including us) before
	// closing the tab, so we don't unsubscribe here ourselves.
	c.daemon.CloseTab(c.session, msg.ID)
	return nil
}

func (c *clientConn) handleResize(msg *protocol.Resize) error {
	if c.session == nil {
		return nil
	}
	t := c.session.Tab(msg.ID)
	if t == nil {
		return nil
	}
	// Record THIS client's desired grid, then reconcile. The grid sizes
	// to whichever attached client resized most recently (reconcile
	// orders by resizeSeq), so a second viewer doesn't shrink yours.
	//
	// Only stamp a NEW resizeSeq when the size actually CHANGED for
	// this client — a genuine user resize, an edge. Each GUI's frame
	// loop re-requests its own size every 0.5s while mismatched
	// (app.resizeReq); treating those level re-requests as edges would
	// let two differently-sized clients ping-pong the grid ~2Hz (the
	// flashing). A level re-request is a no-op: no new stamp, no
	// reconcile, so the current winner stands.
	//
	// A subscription's FIRST size report (0×0 → W×H) is attach
	// bookkeeping, not a user resize — it must not claim ownership
	// when another client already holds it. Otherwise a client whose
	// connection cycles (a sleeping laptop's SSH dropping and
	// re-attaching) re-seeds on every round trip and steals the grid
	// with no human at the keyboard. It still records its desired
	// size (so it constrains fallback when the owner departs) and
	// claims normally when NO owner exists (first/solo client).
	//
	// maxTabResizeSeq is read before subsMu: it iterates every
	// client's subs under subsMu, including ours. The read is racy
	// against concurrent claims, but a lost race just means one extra
	// no-op reconcile.
	owned := c.daemon.maxTabResizeSeq(c.session, t.ID) > 0
	c.subsMu.Lock()
	sub, ok := c.subs[msg.ID]
	seeding := ok && sub.desiredCols == 0 && sub.desiredRows == 0
	changed := ok && (sub.desiredCols != msg.Cols || sub.desiredRows != msg.Rows)
	if changed {
		sub.desiredCols = msg.Cols
		sub.desiredRows = msg.Rows
		if !seeding || !owned {
			sub.resizeSeq = c.daemon.resizeSeq.Add(1)
		}
		sub.resync.Store(true)
		select {
		case sub.wake <- struct{}{}:
		default:
		}
	}
	c.subsMu.Unlock()
	if changed {
		c.daemon.reconcileTabSize(c.session, t.ID)
	}
	return nil
}

func (c *clientConn) handleInput(id uint32, b []byte) error {
	if c.session == nil {
		return nil
	}
	t := c.session.Tab(id)
	if t == nil {
		return nil
	}
	// Typing on a machine claims the shared grid's size for it (same
	// as resizing its window) — so switching boxes and working reflows
	// the PTY to the one you're now on. Keystrokes only: a pure mouse
	// report is excluded (the "keystroke + resize, not click" rule).
	if len(b) > 0 && !looksLikeMouseInput(b) {
		c.noteSizeActivity(id)
	}
	_, err := t.Term.Write(b)
	return err
}

// enqueueInput resolves and records the input target on the read loop,
// then hands the copied payload to the per-connection FIFO. Only that
// worker calls the potentially blocking PTY write methods.
//
// agent input (protocol.InputBytes.Agent) never claims the tab's size.
func (c *clientConn) enqueueInput(id uint32, b []byte, paste, agent bool) error {
	if c.session == nil {
		return nil
	}
	t := c.session.Tab(id)
	if t == nil {
		return nil
	}
	mouse := !paste && looksLikeMouseInput(b)
	if len(b) > 0 && !mouse && !agent {
		c.noteSizeActivity(id)
	}
	// Mouse input from an app that stopped reading must not close the
	// whole connection or crowd out keystrokes. A frame that is exactly
	// one motion or wheel report is dropped while earlier input is
	// still waiting (a healthy app drains the queue at once). Presses
	// and releases queue like keystrokes, so an app that is reading
	// never loses a release; one that finds the queue full is dropped
	// rather than disconnecting, since that app has stopped reading.
	single := mouse && singleMouseReport(b)
	if single && len(c.inputCh) > 0 && droppableMouseReport(b) {
		return nil
	}
	err := c.enqueueInputForTab(t, b, paste)
	if single && errors.Is(err, errInputQueueFull) {
		return nil
	}
	return err
}

func (c *clientConn) enqueueInputForTab(t *Tab, b []byte, paste bool) error {
	return c.enqueueFrame(inputFrame{tab: t, bytes: b, paste: paste})
}

// enqueueFrame queues a copy of frame's bytes. A frame without a tab
// or bytes is ignored.
func (c *clientConn) enqueueFrame(frame inputFrame) error {
	if frame.tab == nil || len(frame.bytes) == 0 {
		return nil
	}
	n := int64(len(frame.bytes))
	for {
		pending := c.inputBytes.Load()
		if pending+n > inputQueueMaxBytes {
			return errInputQueueFull
		}
		if c.inputBytes.CompareAndSwap(pending, pending+n) {
			break
		}
	}
	frame.bytes = append([]byte(nil), frame.bytes...)
	select {
	case c.inputCh <- frame:
		return nil
	default:
		c.inputBytes.Add(-n)
		return errInputQueueFull
	}
}

// inputLoop serializes PTY writes in wire order while allowing the
// connection reader to keep handling heartbeat control frames. It runs
// until the read loop closes inputCh, so frames the reader accepted
// still reach the PTY after the connection closes, unless cancelInput
// fires: then the write in progress is abandoned and every frame still
// queued is dropped, releasing its bytes.
func (c *clientConn) inputLoop() {
	progress := func(int) { c.inputProgress.Store(time.Now().UnixNano()) }
	for frame := range c.inputCh {
		n := int64(len(frame.bytes))
		if !c.inputCancelled() {
			data := frame.bytes
			if frame.paste {
				data = frame.tab.Term.PasteBytes(string(frame.bytes))
			}
			var err error
			if frame.checked != nil {
				err = c.writeChecked(frame, data)
				progress(len(data))
			} else {
				_, err = frame.tab.Term.WriteCancel(c.inputStop, data, progress)
			}
			if err != nil && !errors.Is(err, terminal.ErrWriteCancelled) {
				logf("client %q input write to tab %d: %v", c.clientID, frame.tab.ID, err)
			}
		}
		c.inputBytes.Add(-n)
	}
}

func (c *clientConn) inputCancelled() bool {
	select {
	case <-c.inputStop:
		return true
	default:
		return false
	}
}

// looksLikeMouseInput reports whether an input frame is a mouse report
// — CSI M (X10) or CSI < (SGR/1006). In apps with mouse reporting on,
// mouse events arrive here as PTY bytes indistinguishable from typing;
// excluding them keeps clicks/hover from claiming the grid size, per
// the user's "keystroke + resize, not click" choice. Only the size
// CLAIM is gated — the bytes are still written to the PTY regardless.
func looksLikeMouseInput(b []byte) bool {
	return len(b) >= 3 && b[0] == 0x1b && b[1] == '[' && (b[2] == 'M' || b[2] == '<')
}

// singleMouseReport reports whether b is exactly one mouse report and
// nothing else: SGR "CSI < digits ; digits ; digits M|m", or the
// six-byte X10 "CSI M" form. The CLI client forwards stdin in arbitrary
// chunks, so a frame can hold a report followed by keystrokes; only a
// lone report may be dropped.
func singleMouseReport(b []byte) bool {
	if len(b) < 3 || b[0] != 0x1b || b[1] != '[' {
		return false
	}
	if b[2] == 'M' {
		return len(b) == 6
	}
	if b[2] != '<' {
		return false
	}
	fields, digits := 0, 0
	for i := 3; i < len(b); i++ {
		switch c := b[i]; {
		case c >= '0' && c <= '9':
			digits++
		case c == ';' && digits > 0 && fields < 2:
			fields++
			digits = 0
		case (c == 'M' || c == 'm') && digits > 0 && fields == 2:
			return i == len(b)-1
		default:
			return false
		}
	}
	return false
}

// droppableMouseReport reports whether a mouse report (one that
// passed looksLikeMouseInput) is motion or wheel rather than a button
// press or release: the button code carries the motion bit (32) or the
// wheel bit (64). SGR sends the code as decimal digits after "CSI <";
// the X10 encoding sends it as one byte offset by 32 after "CSI M".
func droppableMouseReport(b []byte) bool {
	var code int
	if b[2] == '<' {
		i := 3
		for ; i < len(b) && b[i] >= '0' && b[i] <= '9'; i++ {
			code = code*10 + int(b[i]-'0')
		}
		if i == 3 {
			return false
		}
	} else {
		if len(b) < 4 {
			return false
		}
		code = int(b[3]) - 32
	}
	return code&(32|64) != 0
}

// noteSizeActivity makes THIS client the size owner of the tab when it
// sends real input, mirroring how a window resize claims it: the
// shared grid follows whichever machine you most recently typed on or
// resized. A fast no-op when this client is already the owner (you
// keep typing where you are) — one resizeSeq comparison, no grid
// change. Only GUI input reaches here; agent/MCP input writes to the
// PTY through a separate path, so an agent driving a tab never steals
// the human's grid size.
func (c *clientConn) noteSizeActivity(tabID uint32) {
	if c.session == nil {
		return
	}
	c.subsMu.Lock()
	sub, ok := c.subs[tabID]
	var mySeq uint64
	var dc, dr uint16
	if ok {
		mySeq, dc, dr = sub.resizeSeq, sub.desiredCols, sub.desiredRows
	}
	c.subsMu.Unlock()
	// Can't own a size we haven't reported yet; and skip when we're
	// already the most-recent owner (the hot path).
	if !ok || dc == 0 || dr == 0 || mySeq >= c.daemon.maxTabResizeSeq(c.session, tabID) {
		return
	}
	// Behind the current owner → claim: stamp a fresh max and size the
	// shared grid to our window.
	c.subsMu.Lock()
	if sub, ok := c.subs[tabID]; ok {
		sub.resizeSeq = c.daemon.resizeSeq.Add(1)
	}
	c.subsMu.Unlock()
	c.daemon.reconcileTabSize(c.session, tabID)
}

// handlePaste routes the bytes through Terminal.Paste so the daemon
// wraps the payload in CSI 200~ / 201~ when the foreground app has
// enabled DECSET 2004 (bracketed paste). This is why InputPaste is
// a separate message type from InputBytes — only the daemon knows
// whether the tab is in bracketed-paste mode at this moment.
func (c *clientConn) handlePaste(id uint32, b []byte, agent bool) error {
	return c.enqueueInput(id, b, true, agent)
}

// handleImagePaste writes the image bytes to a daemon-side temp file
// and types the path into the tab's PTY as if the user had typed it.
// Solves the "paste a screenshot into remote claude code over SSH"
// pain — the file lives on the daemon's machine where Claude Code
// can read it natively without any base64/OSC52 dance.
//
// The path is typed via Paste (so bracketed-paste wrapping applies
// if the app supports it), surrounded by spaces so it doesn't
// concatenate with prior typed input. We don't quote the path
// because the temp filename is constructed to contain only safe
// characters.
//
// Filename hint from the client (if provided) becomes the prefix —
// useful so the user sees a meaningful name in shell history. We
// always append a 16-char random suffix + extension derived from
// MIME to avoid collisions and give the file a recognizable type.
//
// Temp files persist until /tmp is cleaned by the OS or the user;
// the daemon doesn't try to garbage-collect them (they may still be
// open in editors / referenced by long-lived agent sessions).
func (c *clientConn) handleImagePaste(msg *protocol.InputImage) error {
	return c.writeImageAndType(msg.ID, msg.MIME, msg.Filename, msg.Bytes)
}

// handleImageChunk accumulates one chunk of a chunked image paste.
// On the Final chunk it flushes the assembled bytes through the
// same write-temp-file-and-type-path logic as the single-frame
// path. Out-of-order or oversized streams are dropped defensively.
func (c *clientConn) handleImageChunk(msg *protocol.InputImageChunk) error {
	if c.session == nil {
		return nil
	}
	// Don't buffer bytes for a tab that doesn't exist — otherwise a
	// client could pin memory under arbitrary bogus tab IDs that no
	// Final flush will ever target. Also drops any stale partial.
	if c.session.Tab(msg.ID) == nil {
		delete(c.imgAccum, msg.ID)
		return nil
	}
	if c.imgAccum == nil {
		c.imgAccum = make(map[uint32]*imageAssembly)
	}
	asm := c.imgAccum[msg.ID]
	if msg.Seq == 0 {
		// Cap concurrent assemblies so a client can't pin many
		// parallel 256MiB buffers under distinct tab IDs.
		if asm == nil && len(c.imgAccum) >= maxConcurrentImageAssemblies {
			c.send(protocol.MsgError, &protocol.Error{
				Code: 14, Message: "image paste: too many concurrent uploads",
			})
			return nil
		}
		// First chunk (re)starts the assembly — capture metadata.
		asm = &imageAssembly{mime: msg.MIME, filename: msg.Filename}
		c.imgAccum[msg.ID] = asm
	}
	if asm == nil {
		// Got a non-zero seq with no assembly in progress — the
		// stream is corrupt/reordered. Drop it.
		return nil
	}
	if msg.Seq != asm.nextSeq {
		// Sequence gap — abandon the partial image rather than
		// splice in garbage.
		delete(c.imgAccum, msg.ID)
		return nil
	}
	asm.buf = append(asm.buf, msg.Data...)
	asm.nextSeq++
	// Bound memory: a runaway stream shouldn't OOM the daemon.
	if len(asm.buf) > 256*1024*1024 { // 256 MiB hard ceiling
		delete(c.imgAccum, msg.ID)
		c.send(protocol.MsgError, &protocol.Error{
			Code: 13, Message: "image paste: exceeds 256MiB ceiling",
		})
		return nil
	}
	if !msg.Final {
		return nil
	}
	delete(c.imgAccum, msg.ID)
	return c.writeImageAndType(msg.ID, asm.mime, asm.filename, asm.buf)
}

// writeImageAndType writes image bytes to a daemon-side temp file
// and types the path into the tab's PTY. Shared by the single-
// frame (handleImagePaste) and chunked (handleImageChunk) paths.
//
// The path is typed via Paste (so bracketed-paste wrapping applies
// if the app supports it), surrounded by spaces so it doesn't
// concatenate with prior typed input. We don't quote the path
// because the temp filename is constructed to contain only safe
// characters.
//
// Temp files persist until /tmp is cleaned by the OS or the user;
// the daemon doesn't try to garbage-collect them (they may still be
// open in editors / referenced by long-lived agent sessions).
func (c *clientConn) writeImageAndType(tabID uint32, mime, filename string, data []byte) error {
	if c.session == nil {
		return nil
	}
	t := c.session.Tab(tabID)
	if t == nil {
		return nil
	}
	if len(data) == 0 {
		return nil // empty image — nothing to do
	}
	ext := extForMIME(mime)
	prefix := "xerotty-paste"
	if hint := sanitizeFilename(filename); hint != "" {
		prefix += "-" + hint
	}
	f, err := os.CreateTemp("", prefix+"-*"+ext)
	if err != nil {
		c.send(protocol.MsgError, &protocol.Error{
			Code: 10, Message: "image paste: temp file: " + err.Error(),
		})
		return nil
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		_ = os.Remove(f.Name())
		c.send(protocol.MsgError, &protocol.Error{
			Code: 11, Message: "image paste: write: " + err.Error(),
		})
		return nil
	}
	if err := f.Close(); err != nil {
		c.send(protocol.MsgError, &protocol.Error{
			Code: 12, Message: "image paste: close: " + err.Error(),
		})
		return nil
	}
	return c.enqueueInputForTab(t, []byte(" "+f.Name()+" "), true)
}

// handleClipboardData records the client's clipboard contents on the
// session. Future PTY children reading via OSC 52 get this back.
func (c *clientConn) handleClipboardData(msg *protocol.ClipboardData) error {
	if c.session == nil {
		return nil
	}
	c.session.SetClipboard(msg.Text)
	return nil
}

// extForMIME maps common image MIME types to file extensions. Falls
// back to ".bin" for anything unrecognized — tools can still open
// the file, the extension is just a hint.
func extForMIME(mime string) string {
	switch mime {
	case "image/png":
		return ".png"
	case "image/jpeg", "image/jpg":
		return ".jpg"
	case "image/gif":
		return ".gif"
	case "image/webp":
		return ".webp"
	case "image/bmp":
		return ".bmp"
	case "image/tiff":
		return ".tiff"
	case "image/svg+xml":
		return ".svg"
	default:
		return ".bin"
	}
}

// sanitizeFilename keeps only path-safe ASCII so the temp-file name
// doesn't accidentally introduce shell metacharacters when the PTY
// child reads it back. We use this as a prefix; os.CreateTemp adds
// its own random suffix so collision-safety isn't our problem.
func sanitizeFilename(s string) string {
	if s == "" {
		return ""
	}
	out := make([]byte, 0, len(s))
	for i := 0; i < len(s) && len(out) < 32; i++ {
		ch := s[i]
		switch {
		case ch >= 'a' && ch <= 'z',
			ch >= 'A' && ch <= 'Z',
			ch >= '0' && ch <= '9',
			ch == '-' || ch == '_' || ch == '.':
			out = append(out, ch)
		default:
			// Skip anything else — spaces, slashes, quotes, etc.
		}
	}
	return string(out)
}

// initialBackfillRows is how many recent scrollback rows the daemon
// ships at subscribe time so reattach restores history. Trade-off:
//   - Too low: reopened windows feel like they "forgot" recent
//     output.
//   - Too high: the initial dump pegs the wire for a few seconds
//     on large sessions.
//
// 5000 rows ≈ ~200 viewport-fulls of 25-line screens; covers most
// "what was I just looking at?" cases without flooding.
const initialBackfillRows = 5000

// subscribe spawns the per-tab publish goroutine. Seeds
// lastScrollbackLen so the daemon ships at most initialBackfillRows
// of pre-attach history (chunked by sendNewScrollback's batch cap),
// then streams post-attach growth normally. Older-than-backfill
// history stays on the daemon for future scrollback-request
// protocol additions but isn't proactively shipped.
func (c *clientConn) subscribe(sess *Session, t *Tab) {
	c.subsMu.Lock()
	// Only subscribe if this connection is currently attached to the
	// session the tab belongs to. Checked under subsMu (same lock
	// stopAllSubs uses) so a concurrent detach/disconnect can't let a
	// subscribe land after teardown — which would leak the publish
	// loop, since the cancel that stops it has already been closed.
	if c.subSession != sess {
		c.subsMu.Unlock()
		return
	}
	if c.subs == nil {
		c.subs = make(map[uint32]*tabSub)
	}
	if _, exists := c.subs[t.ID]; exists {
		c.subsMu.Unlock()
		return
	}
	sbLen := t.Term.ScrollbackLen()
	backfillFrom := sbLen - initialBackfillRows
	if backfillFrom < 0 {
		backfillFrom = 0
	}
	sub := &tabSub{
		cancel: make(chan struct{}),
		wake:   make(chan struct{}, 1),
	}
	sub.lastScrollbackLen.Store(int64(backfillFrom))
	c.subs[t.ID] = sub
	c.subsMu.Unlock()

	go c.publishLoop(t, sub)
}

func (c *clientConn) unsubscribe(id uint32) {
	c.subsMu.Lock()
	sess := c.subSession
	_, removed := c.subs[id]
	if sub, ok := c.subs[id]; ok {
		close(sub.cancel)
		delete(c.subs, id)
	}
	delete(c.renameSeqs, id)
	c.subsMu.Unlock()
	// This client no longer constrains the tab's size — the remaining
	// clients' minimum may now be larger, so grow the PTY back if so.
	// Done after releasing subsMu (reconcileTabSize takes other clients'
	// subsMu, including this one's, so it can't be held here).
	if removed && sess != nil {
		c.daemon.reconcileTabSize(sess, id)
	}
}

func (c *clientConn) stopAllSubs() {
	c.subsMu.Lock()
	// Clear subSession under the lock so any subscribe racing this
	// teardown (from another connection's create fan-out) sees we're
	// no longer attached and skips, rather than adding a sub whose
	// cancel we've already closed.
	sess := c.subSession
	c.subSession = nil
	ids := make([]uint32, 0, len(c.subs))
	for id, sub := range c.subs {
		close(sub.cancel)
		delete(c.subs, id)
		ids = append(ids, id)
	}
	c.subsMu.Unlock()
	// This client is detaching entirely; recompute each tab's size so
	// the remaining viewers' minimum (now larger) takes effect.
	if sess != nil {
		for _, id := range ids {
			c.daemon.reconcileTabSize(sess, id)
		}
	}
}

// minPublishInterval caps how often one subscription publishes cell
// frames during a burst of output: about 120 per second, above the
// refresh rate of the displays the GUI runs on.
const minPublishInterval = 8 * time.Millisecond

// publishLoop watches a tab's DataCh and emits cell frames whenever
// the terminal produces new output. First frame for each tab is a
// CellFull (so the client gets full state); subsequent frames are
// CellDiff (only changed cells) for bandwidth efficiency.
//
// A grid resize (or first publish) invalidates the cached lastGrid
// and forces a CellFull resync. Cursor updates go out at the same
// cadence as cell updates.
//
// Doesn't run a high-rate cursor-blink timer — UIs handle blink
// locally. The select timeout is just a cancel-responsiveness floor.
func (c *clientConn) publishLoop(t *Tab, sub *tabSub) {
	// Initial full paint + cursor + state push so the client has
	// CWD / foreground proc / app-cursor mode before its first
	// render.
	c.sendCellsAndCursor(t, sub)
	c.sendTabState(t, sub)

	// Slow tick for state. CWD + foreground change rarely (cd, a
	// program starts); DECCKM (sub.lastAppCursor) is push-on-change
	// from the emulator callback already — this tick is the
	// fallback in case we miss an edge.
	stateTick := time.NewTicker(750 * time.Millisecond)
	defer stateTick.Stop()

	// exitedCh fires once when the child reaps; we then nil it so the
	// select stops re-firing but the loop STAYS ALIVE. A held/exited
	// tab (user keeps it open to read the final output) still has a
	// live subscription, so a scrollback clear from another client —
	// delivered via sub.wake → clearPending — still reaches this
	// client. The loop ends only on sub.cancel (tab closed / detach).
	exitedCh := t.Exited
	lastPublish := time.Now()
	for {
		select {
		case <-sub.cancel:
			return
		case <-sub.wake:
			// Coalesce bursts: a busy program wakes this loop on every
			// PTY read, often hundreds of times a second, and each
			// publish converts and compares the whole screen. The first
			// publish after a quiet spell goes out at once (typing
			// latency is unchanged); later ones wait out the interval
			// and then ship everything that arrived meanwhile.
			if wait := minPublishInterval - time.Since(lastPublish); wait > 0 {
				timer := time.NewTimer(wait)
				select {
				case <-sub.cancel:
					timer.Stop()
					return
				case <-timer.C:
				}
				// A wake that came in during the wait is covered by the
				// snapshot about to be taken.
				select {
				case <-sub.wake:
				default:
				}
			}
			lastPublish = time.Now()
			// Per-sub nudge: PTY output (fanned out from Terminal.OnData
			// via WakeTabSubscribers), resize repaint, and scrollback
			// clear all land here. This reaches THIS subscriber
			// specifically, so EVERY attached client reacts — unlike the
			// old shared cap-1 DataCh, whose single token went to only
			// whichever loop won the race, leaving the rest to poll on
			// the 500ms fallback (both-clients-laggy bug).
			c.sendCellsAndCursor(t, sub)
			// Cheap flag check on every content publish: alt-screen /
			// app-cursor flips (vim, less, Claude Code views) always
			// EMIT output, so riding the same wake makes the client's
			// mirror flip with the content instead of up to a state
			// tick (750ms) later. The lag was user-visible: the wheel
			// picks scrollback-vs-arrow-keys from the mirrored
			// alt-screen flag, so a daemon tab's wheel drove arrows
			// into the app (scrolling its UI) for up to 750ms after
			// it left the alt screen — PTY tabs read the emulator
			// live and never had the window. Title/name ride along
			// for the same freshness at no extra cost; the expensive
			// reads (cwd, foreground proc) stay on the tick, so this
			// only pays a few atomic loads + string compares per
			// publish unless something actually changed.
			if t.Term.IsAltScreen() != sub.lastAltScreen ||
				t.Term.AppCursorMode() != sub.lastAppCursor ||
				t.Term.BracketedPasteMode() != sub.lastBracketed ||
				t.Term.MouseMode() != sub.lastMouse ||
				t.Title() != sub.lastTitle || t.Name() != sub.lastName ||
				c.renameSeq(t.ID) != sub.lastRenameSeq {
				c.sendTabState(t, sub)
			}
		case <-stateTick.C:
			c.sendTabState(t, sub)
		case <-exitedCh:
			// Child reaped. Flush any final cell state first (the
			// shell's "logout"/"exit" line is interesting!), then ship
			// MsgChildExit. Don't return — keep serving the held tab
			// (see exitedCh comment above).
			c.sendCellsAndCursor(t, sub)
			c.send(protocol.MsgChildExit, &protocol.ChildExit{
				ID:       t.ID,
				ExitCode: atomic.LoadInt32(&t.ExitCode),
			})
			exitedCh = nil
			// Stop polling tab state: cwd/fg-proc can't change on a
			// dead child, and sendTabState reads the PTY fd
			// (ForegroundProcessName), which would race the ptmx being
			// closed once the tab is finally torn down. The loop lives
			// on for sub.cancel + wake (scrollback clear).
			stateTick.Stop()
		case <-time.After(500 * time.Millisecond):
			// Keeps us responsive to cancel. No-op otherwise.
		}
	}
}

// renameHandled records that this client's rename seq of a tab has been
// applied or refused, and has the tab's state sent again to say so. A
// refusal changes nothing else, so an idle tab would send none.
func (c *clientConn) renameHandled(id uint32, seq uint64) {
	if seq == 0 {
		return
	}
	c.subsMu.Lock()
	defer c.subsMu.Unlock()
	if c.renameSeqs == nil {
		c.renameSeqs = make(map[uint32]uint64)
	}
	c.renameSeqs[id] = seq
	if sub := c.subs[id]; sub != nil {
		select {
		case sub.wake <- struct{}{}:
		default:
		}
	}
}

func (c *clientConn) renameSeq(id uint32) uint64 {
	c.subsMu.Lock()
	defer c.subsMu.Unlock()
	return c.renameSeqs[id]
}

// sendTabState pushes the current per-tab metadata (cwd, fg proc,
// app cursor) IF anything changed since last push. Comparing
// against the per-sub cache avoids spamming the wire when nothing
// moved.
func (c *clientConn) sendTabState(t *Tab, sub *tabSub) {
	cwd := t.Term.GetCWD()
	fg := t.Term.ForegroundProcessName()
	appCursor := t.Term.AppCursorMode()
	altScreen := t.Term.IsAltScreen()
	bracketed := t.Term.BracketedPasteMode()
	mouse := t.Term.MouseMode()
	title := t.Title()
	// Before the name: a name read after this includes that rename.
	renameSeq := c.renameSeq(t.ID)
	name := t.Name()
	now := time.Now()
	lastOut := t.Term.LastOutput()
	lastIn := t.Term.LastInput()

	metaSame := sub.stateInit && cwd == sub.lastCWD && fg == sub.lastFg &&
		appCursor == sub.lastAppCursor && altScreen == sub.lastAltScreen &&
		bracketed == sub.lastBracketed && mouse == sub.lastMouse &&
		title == sub.lastTitle && name == sub.lastName &&
		renameSeq == sub.lastRenameSeq
	// Refresh purely-activity changes at most ~1/sec; a truly idle tab
	// (no advance) sends nothing — the client ticks the age locally.
	activityAdvanced := lastOut.After(sub.sentLastOut) || lastIn.After(sub.sentLastIn)
	if metaSame && !(activityAdvanced && now.Sub(sub.activitySentAt) >= 900*time.Millisecond) {
		return
	}
	sub.lastCWD = cwd
	sub.lastFg = fg
	sub.lastAppCursor = appCursor
	sub.lastAltScreen = altScreen
	sub.lastBracketed = bracketed
	sub.lastMouse = mouse
	sub.lastTitle = title
	sub.lastName = name
	sub.lastRenameSeq = renameSeq
	sub.activitySentAt = now
	sub.sentLastOut = lastOut
	sub.sentLastIn = lastIn
	sub.stateInit = true
	c.send(protocol.MsgTabState, &protocol.TabState{
		ID:                    t.ID,
		CWD:                   cwd,
		ForegroundProcessName: fg,
		AppCursorMode:         appCursor,
		AltScreen:             altScreen,
		BracketedPaste:        bracketed,
		MouseTracking:         uint16(mouse.Tracking),
		MouseSGR:              mouse.SGR,
		Title:                 title,
		Name:                  name,
		LastOutputAgeMs:       tabAgeMs(now, lastOut),
		LastInputAgeMs:        tabAgeMs(now, lastIn),
		RenameSeq:             renameSeq,
	})
}

// tabAgeMs is ms since ts, or -1 for a never-set stamp.
func tabAgeMs(now, ts time.Time) int64 {
	if ts.IsZero() {
		return -1
	}
	return now.Sub(ts).Milliseconds()
}

// sendCellsAndCursor publishes whatever changed since the last
// publish for this (client, tab) pair: either a CellFull (resync /
// first frame) or a CellDiff. Then a Cursor frame.
func (c *clientConn) sendCellsAndCursor(t *Tab, sub *tabSub) {
	// Atomic snapshot under publishMu so we don't smear cells
	// across a mid-write scroll (the `1, 6573, 3, 4, 5` bug).
	// Written into the spare grid from the previous publish, so a busy
	// tab doesn't allocate a whole screen per PTY read.
	grid := t.Term.SnapshotViewportWire(sub.spareGrid)
	sub.spareGrid = nil
	rows := uint16(len(grid))
	var cols uint16
	if rows > 0 {
		cols = uint16(len(grid[0]))
	}
	cellconv.CapFrameLinks(grid)

	// A size request from this client changed its mirror (see
	// tabSub.resync): resend everything. Held while a shrink is
	// pending; applying it changes the dimensions, which sends a
	// CellFull anyway, and cancelling it wakes this loop.
	if !t.shrinkPending() && sub.resync.Swap(false) {
		sub.lastGrid = nil
	}

	// Decide: resync with CellFull (first paint, or dimensions
	// changed), or diff against lastGrid.
	if sub.lastGrid == nil || sub.lastCols != cols || sub.lastRows != rows {
		// Cell frames are droppable (trySend): only advance lastGrid if
		// the frame was actually queued. On a drop the stale lastGrid
		// makes the NEXT publish re-send a fresh CellFull — natural
		// coalescing, never a desync.
		if c.trySend(protocol.MsgCellFull, &protocol.CellFull{
			ID:   t.ID,
			Cols: cols,
			Rows: rows,
			Grid: grid,
		}) {
			sub.retireLastGrid()
			sub.lastGrid = grid
			// The queued frame holds this grid until the writer encodes
			// it, so it must never come back as a spare.
			sub.lastGridInFrame = true
			sub.lastCols = cols
			sub.lastRows = rows
		} else {
			sub.spareGrid = grid
		}
	} else {
		diff := computeCellDiff(t.ID, sub.lastGrid, grid)
		// Diff entries are copies of the cells, so grid itself is not
		// held by the frame and can be reused either way.
		if len(diff.Cells) > 0 && c.trySend(protocol.MsgCellDiff, diff) {
			sub.retireLastGrid()
			sub.lastGrid = grid
		} else {
			// Nothing changed (cursor-only escapes), or the diff was
			// dropped and its cells fold into the next one (no desync).
			sub.spareGrid = grid
		}
	}

	c.sendCursor(t)
	c.sendNewScrollback(t, sub)
}

// scrollbackBatchMax caps how many rows go into a single
// MsgScrollbackAppend frame. A burst like `seq 80000` would
// otherwise produce a multi-megabyte frame that blocks the
// publishLoop for seconds while the client decodes it; chunking
// to 256 rows keeps each frame in the ~20KB range so the GUI
// stays responsive and the rest of the burst streams through
// later publish cycles.
//
// Lower = smoother but more frame overhead. 256 was chosen
// empirically — fits in one or two typical socket-send syscalls
// at 80-col grids.
const scrollbackBatchMax = 256

// scrollbackRangeMax caps a single on-demand ScrollbackRange reply.
// The client requests at most a window's worth, but clamp defensively
// so a bogus or huge Count can't make the daemon snapshot gigabytes
// into one frame.
const scrollbackRangeMax = 4096

// sendNewScrollback ships rows that rolled off the top of the
// viewport since the last publish. Reads through
// t.Term.ScrollbackLen / ScrollbackCellAt which transparently
// handle the disk-backed "unlimited" mode — so the wire format
// is mode-agnostic.
//
// Caps each frame at scrollbackBatchMax rows. If more accumulated,
// the rest streams on the next publishLoop tick — DataCh is
// signaled again as the PTY produces more output, or the 500ms
// fallback fires, so the queue drains within a few cycles even
// when the user just walked away from a `seq 80000` burst.
//
// subscribe() seeded sub.lastScrollbackLen with the snapshot at
// attach time, so this naturally streams only post-attach growth.
// Pre-attach back-fill is a separate (future) request/response.
// protoRowsFromUV converts a snapshot of scrollback rows to the wire
// cell format. Shared by the append-publish loop and the on-demand
// range fetch.
func protoRowsFromUV(uvRows [][]uv.Cell) [][]protocol.Cell {
	rows := make([][]protocol.Cell, 0, len(uvRows))
	for _, uvRow := range uvRows {
		row := make([]protocol.Cell, len(uvRow))
		for col := range uvRow {
			cell := uvRow[col]
			row[col] = cellFromUV(&cell)
		}
		rows = append(rows, row)
	}
	cellconv.CapFrameLinks(rows)
	return rows
}

// sendScrollbackRange answers a client's ScrollbackRequest with the
// rows in [from, from+count). Clamps to the tab's actual scrollback
// extent; SnapshotScrollbackRange handles the disk/memory split. The
// reply always carries From so the client can place the rows even if
// the range was clamped or came back short, and echoes ReqID so a
// private (MCP) fetch reaches its waiter instead of the GUI window.
func (c *clientConn) sendScrollbackRange(t *Tab, from, count int, reqID uint64) {
	if count <= 0 {
		return
	}
	if from < 0 {
		from = 0
	}
	if count > scrollbackRangeMax {
		count = scrollbackRangeMax
	}
	uvRows := c.scrollbackRows(t, from, from+count)
	c.send(protocol.MsgScrollbackRange, &protocol.ScrollbackRange{
		ID:    t.ID,
		From:  uint32(from),
		Rows:  protoRowsFromUV(uvRows),
		ReqID: reqID,
	})
}

// maxSearchMatches caps a daemon-side search reply. Matches are 12
// bytes each on the wire, so 50k ≈ 600 KB — a generous ceiling that
// still bounds a pathological query (e.g. "e" over a million lines).
// Truncated tells the client it's a partial set.
const maxSearchMatches = 50_000

// runScrollbackSearch scans the tab's full scrollback (disk +
// in-memory) then the live screen for the requested query, emitting
// absolute line coordinates: scrollback row R as line R, screen row r
// as line scrollbackLen+r — exactly the coordinate space the client's
// renderer/scroll math uses (it subtracts the total to get the
// screen-relative line). Shares scrollback.LineSearcher with the GUI
// so server-side hits land identically to local ones.
func (c *clientConn) runScrollbackSearch(t *Tab, msg *protocol.SearchRequest) {
	ls, err := scrollback.NewLineSearcher(msg.Query, msg.CaseSensitive, msg.Regex, msg.WholeWord)
	if err != nil || msg.Query == "" {
		// Invalid regex / empty query → empty result set.
		c.send(protocol.MsgSearchResults, &protocol.SearchResults{ID: t.ID, ReqID: msg.ReqID})
		return
	}
	cols := t.Term.Width()
	sbLen := t.Term.ScrollbackLen()
	var matches []protocol.SearchMatch
	truncated := false

	emitLine := func(absLine int, line string) bool {
		ls.Find(line, func(col, length int) {
			if truncated {
				return
			}
			matches = append(matches, protocol.SearchMatch{
				Line: uint32(absLine), Col: uint32(col), Len: uint32(length),
			})
			if len(matches) >= maxSearchMatches {
				truncated = true
			}
		})
		return !truncated
	}

	for row := 0; row < sbLen && !truncated; row++ {
		if !emitLine(row, t.Term.ScrollbackLineText(row, cols)) {
			break
		}
	}
	if !truncated {
		rows := t.Term.Height()
		for row := 0; row < rows && !truncated; row++ {
			if !emitLine(sbLen+row, screenLineText(t.Term, row, cols)) {
				break
			}
		}
	}
	c.send(protocol.MsgSearchResults, &protocol.SearchResults{
		ID: t.ID, ReqID: msg.ReqID, Matches: matches, Truncated: truncated,
	})
}

// screenLineText builds the text of one live-screen row the same way
// the scrollback line text is built (one cell content per column,
// space for empties) so search columns align.
func screenLineText(term *terminal.Terminal, row, cols int) string {
	var b strings.Builder
	b.Grow(cols)
	for col := 0; col < cols; col++ {
		if c := term.CellAt(col, row); c != nil && c.Content != "" {
			b.WriteString(c.Content)
		} else {
			b.WriteByte(' ')
		}
	}
	return b.String()
}

func (c *clientConn) sendNewScrollback(t *Tab, sub *tabSub) {
	// Flush a pending scrollback-clear first, on this (publish)
	// goroutine, so the reset + MsgScrollbackCleared are ordered
	// against the append below rather than racing it from the
	// clearing client's goroutine. The server already dropped its
	// scrollback (ClearScrollback) before flagging, so ScrollbackLen
	// reads 0 here and the append guard short-circuits — no cleared
	// history gets repopulated.
	if sub.clearPending.Swap(false) {
		sub.lastScrollbackLen.Store(0)
		c.send(protocol.MsgScrollbackCleared, &protocol.ScrollbackCleared{ID: t.ID})
	}
	cur := t.Term.ScrollbackLen()
	last := int(sub.lastScrollbackLen.Load())
	if cur <= last {
		return
	}
	end := cur
	if end-last > scrollbackBatchMax {
		end = last + scrollbackBatchMax
	}
	// Atomic snapshot of the requested range under publishMu so the
	// rows can't shift mid-iteration. (Even in unlimited+disk mode
	// the disk evict-from-memory step happens under publishMu, so
	// here we get a coherent view.)
	uvRows := c.scrollbackRows(t, last, end)
	if len(uvRows) == 0 {
		return
	}
	// Advance by what was actually shipped, not by the requested end:
	// the client extends its window only from BaseIdx == its end, so
	// claiming rows the snapshot didn't return would open a gap it
	// silently drops every later append behind.
	end = last + len(uvRows)
	c.send(protocol.MsgScrollbackAppend, &protocol.ScrollbackAppend{
		ID:      t.ID,
		BaseIdx: uint32(last),
		Rows:    protoRowsFromUV(uvRows),
		Total:   uint32(cur),
	})
	sub.lastScrollbackLen.Store(int64(end))
	// More to ship? Nudge THIS sub's own wake so the next iteration of
	// its publishLoop continues draining the batch immediately rather
	// than waiting for the 500ms fallback. Using sub.wake (not the
	// shared DataCh) ensures the continuation reaches this subscriber
	// specifically — a DataCh token could be consumed by another
	// client's loop, stalling this one's drain. Non-blocking; cap 1.
	if end < cur {
		select {
		case sub.wake <- struct{}{}:
		default:
		}
	}
}

// retireLastGrid keeps the outgoing lastGrid as the next spare,
// unless a queued CellFull still holds it.
func (sub *tabSub) retireLastGrid() {
	if sub.lastGrid != nil && !sub.lastGridInFrame {
		sub.spareGrid = sub.lastGrid
	}
	sub.lastGridInFrame = false
}

// computeCellDiff produces a CellDiff containing only cells that
// changed between prev and cur. Both grids must be the same
// dimensions (caller's responsibility — dimension change forces
// CellFull above).
func computeCellDiff(tabID uint32, prev, cur [][]protocol.Cell) *protocol.CellDiff {
	out := &protocol.CellDiff{ID: tabID}
	for r := 0; r < len(cur); r++ {
		for col := 0; col < len(cur[r]); col++ {
			if !cellEqual(prev[r][col], cur[r][col]) {
				out.Cells = append(out.Cells, protocol.CellDiffEntry{
					Row:  uint16(r),
					Col:  uint16(col),
					Cell: cur[r][col],
				})
			}
		}
	}
	return out
}

// cellEqual reports whether two cells are visually identical. The
// generated *_gen.go provides MarshalMsg etc but no Equal — define
// it here to localize the "what counts as a change" decision.
func cellEqual(a, b protocol.Cell) bool {
	return a.Content == b.Content &&
		a.Style == b.Style &&
		a.Width == b.Width &&
		a.FgRGB == b.FgRGB &&
		a.BgRGB == b.BgRGB &&
		a.Link == b.Link
}

func (c *clientConn) sendCursor(t *Tab) {
	pos := t.Term.Emu.CursorPosition()
	style, blink, styleSet := t.Term.CursorStyle()
	c.trySend(protocol.MsgCursor, &protocol.Cursor{
		ID:       t.ID,
		Row:      uint16(pos.Y),
		Col:      uint16(pos.X),
		Visible:  t.Term.CursorVisible(),
		Style:    style,
		Blink:    blink,
		StyleSet: styleSet,
	})
}

// send enqueues a frame, blocking until there's room OR the conn is
// torn down. For PER-CONN producers (read-loop responses, a tab's
// publish loop) where back-pressure stays local to this connection and
// the frame must not be dropped (responses, scrollback rows, child
// exit). Fan-out callers must NOT use this — use trySend/sendTopology.
func (c *clientConn) send(t protocol.MsgType, body protocol.Msg) {
	select {
	case c.outCh <- outFrame{typ: t, body: body}:
	case <-c.outDone:
	}
}

// trySend enqueues without blocking, returning false if the queue is
// full (frame dropped). For fan-out broadcasts (bell, clipboard, ping)
// that run on a mutating/shared goroutine and must never block on a
// slow client, and for droppable cell frames whose state re-syncs on
// the next publish (the caller must skip its lastGrid update on a
// false return so the dropped delta is re-included next time).
func (c *clientConn) trySend(t protocol.MsgType, body protocol.Msg) bool {
	select {
	case c.outCh <- outFrame{typ: t, body: body}:
		return true
	default:
		return false
	}
}

// sendTopology stores the snapshot in the latest-wins topology slot
// (keeping the newest revision) and nudges the writer. Non-blocking —
// the fan-out caller never waits on a slow client.
func (c *clientConn) sendTopology(snap *protocol.TopologyChanged) {
	c.coalesceMu.Lock()
	if c.pendingTopology == nil || snap.Revision >= c.pendingTopology.Revision {
		c.pendingTopology = snap
	}
	c.coalesceMu.Unlock()
	select {
	case c.coalesceCh <- struct{}{}:
	default:
	}
}

// sendProposals stores the propose-queue list in the latest-wins slot
// (the list is a full snapshot, so newest simply replaces) and nudges
// the writer. Non-blocking.
func (c *clientConn) sendProposals(p *protocol.ProposalsChanged) {
	c.coalesceMu.Lock()
	c.pendingProposals = p
	c.coalesceMu.Unlock()
	select {
	case c.coalesceCh <- struct{}{}:
	default:
	}
}
