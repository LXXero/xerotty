package terminal

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime/debug"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/LXXero/xerotty/internal/cellconv"
	"github.com/LXXero/xerotty/internal/config"
	"github.com/LXXero/xerotty/internal/protocol"
	uv "github.com/charmbracelet/ultraviolet"
	"github.com/charmbracelet/x/ansi"
	"github.com/charmbracelet/x/vt"
	"github.com/creack/pty"
	"golang.org/x/sys/unix"
)

// Wake is called from PTY reader goroutines after new data arrives so
// the main loop can break out of its WaitEventTimeout sleep early and
// render. App.Run() sets this to a function that pushes an SDL wake
// event. nil means the main loop is poll-based (cimgui-go default) and
// the DataCh send alone is enough.
var Wake func()

// Terminal wraps a SafeEmulator + PTY + reader goroutines for one tab.
type Terminal struct {
	Emu     *vt.SafeEmulator
	ptmx    *os.File
	cmd     *exec.Cmd
	DataCh  chan struct{} // signals new data for rendering (buffered, cap 1)
	OnTitle func(string)  // called when OSC 0/2 sets window title

	// OnChildExit fires from the waitChild goroutine the instant
	// the PTY child reaps. Caller gets the exit code; the daemon
	// uses this to ship a MsgChildExit to attached wire clients,
	// the GUI uses it to drive the on-child-exit policy. Set via
	// SetOnChildExit so the callback swap is mutex-guarded.
	OnChildExit func(int)

	// OnBell fires when the terminal bell (BEL = 0x07) is
	// received. Daemon ships MsgBell on this. Set via SetOnBell.
	OnBell func()

	// OnNotify fires when the program sends a desktop notification
	// (OSC 9, OSC 777 notify, OSC 99). The daemon records it as a tab
	// event; nothing displays it. Set via SetOnNotify. Fires on the
	// readPTY goroutine.
	OnNotify func(Notification)

	// kittyNotify joins chunked OSC 99 notifications. Touched only
	// by dispatchOSC on the readPTY goroutine.
	kittyNotify kittyNotifyAssembler

	// OnData fires after each PTY output batch is ingested. The daemon
	// uses it to wake EVERY attached client's publishLoop (per-sub
	// wake), instead of relying on the shared cap-1 DataCh — which only
	// hands its single token to whichever client's loop wins the race,
	// leaving the others to poll on a 500ms fallback (the "both clients
	// laggy with 2 attached" bug). Set via SetOnData. Fires on the
	// readPTY goroutine, same as the DataCh signal.
	OnData func()

	// OnClipboardSet fires when a PTY app issues OSC 52 set
	// (writes the clipboard). Arg is the decoded text. PTY mode
	// writes it to the local OS clipboard; daemon mode ships
	// MsgClipboardSet to attached clients. Set via SetOnClipboardSet.
	OnClipboardSet func(string)

	// ClipboardProvider returns the current clipboard text for OSC
	// 52 GET (the "?" query) — a PTY app asking "what's on the
	// clipboard?". The response is written back to the PTY as an
	// OSC 52 reply. nil → GET queries are answered with empty.
	// Set via SetClipboardProvider.
	ClipboardProvider func() string

	// cursorVisible / cursorStyle / cursorBlink track DECTCEM +
	// DECSCUSR via the vt emulator's callbacks so the daemon's
	// MsgCursor frames can carry the real values (style 0..6,
	// visibility, blink). Without these the daemon hard-coded
	// visible=true, style=0=block.
	cursorVisible atomic.Bool
	cursorStyle   atomic.Uint32 // packed: bit0..7=vt style enum, bit8=blink
	// cursorStyleSet goes true the first time the foreground app
	// issues DECSCUSR. Until then the GUI should use its config
	// cursor preference rather than the vt default (block).
	cursorStyleSet atomic.Bool

	cols        int
	rows        int
	released    bool // ReleaseForHandoff() ran — fds surrendered, goroutines stopped
	closed      bool // Close() has run and released resources
	childExited bool // child process has exited (Wait() returned)
	ExitCode    int  // exit code of child process (-1 = still running or unknown)
	mu          sync.Mutex
	closeOnce   sync.Once
	done        chan struct{}

	// writeSem serializes input writes to the PTY master (see
	// writeSlot and WriteCancel). writeSemOnce creates it lazily.
	writeSem     chan struct{}
	writeSemOnce sync.Once

	// readerDone closes when readPTY returns. It exists because closing
	// done does NOT stop that goroutine promptly: the PTY master is a
	// blocking fd (creack/pty hands it over that way), so ptmx.Close()
	// cannot interrupt the read(2) the reader is parked in — it only
	// wakes when the child writes again or the PTY dies. Anything that
	// must know the reader is really gone (an in-process handoff, where
	// a lingering reader would steal the adopter's next chunk) waits on
	// this rather than assuming Close did it.
	readerDone chan struct{}

	// publishMu serializes the emulator's "ingest a chunk of PTY
	// output" (readPTY → t.Emu.Write) with bulk snapshots of the
	// grid + scrollback (SnapshotViewport / SnapshotScrollbackRange,
	// used by the daemon to build CellFull / CellDiff frames). The
	// SafeEmulator's own RLock is per-cell — without this outer
	// coordination, the daemon would read row 0 → Emu scrolls →
	// daemon reads row 1 from the now-shifted grid, producing the
	// "live cells scrambled with stale cells" pattern (see the
	// `1, 6573, 3, 4, 5` bug). Held briefly per PTY write batch
	// and per snapshot; nothing nested under it.
	publishMu sync.Mutex

	// startOnce runs startPipelines once: at construction, or at
	// Start for a terminal made by NewDaemonHostedHeld.
	startOnce sync.Once

	// renderGen counts draw-relevant content changes — bumped after
	// every emulator ingest (readPTY batch), resize, clear, adopt
	// replay. The renderer's cell-layer cache keys on it: equal
	// generations promise an identical grid, letting animation-only
	// frames replay the previous primitive list untouched.
	renderGen atomic.Uint64

	// lastOutputAt / lastInputAt are unix-nanos of the most recent PTY
	// OUTPUT batch (real child output, stamped in readPTY — never
	// cursor blink or GUI animation) and the most recent INPUT written
	// to the child (Write). They're the activity clock: MCP surfaces
	// their age so agents can tell a hung tab (input recent, output
	// stale) from a live one, and a fresh tab from one abandoned weeks
	// ago. Seeded to creation time so a never-active tab reads stale
	// from birth, not epoch. Persisted across hot-upgrade handoff so a
	// two-week-old tab stays two weeks old after `serve --upgrade`.
	lastOutputAt atomic.Int64
	lastInputAt  atomic.Int64

	// inputSeq counts input writes (see markInput). InputSeq and
	// ScreenSeq add seqBase, the creation time in microseconds, so a
	// counter read before a hot upgrade can't match one counted from
	// zero again after it.
	inputSeq atomic.Uint64
	// inputPending counts input writes still in progress.
	inputPending atomic.Int32
	seqBase      uint64

	// appCursor tracks DECCKM (DEC private mode 1). When set, arrow keys
	// emit `ESC O X` instead of `ESC [ X` so pagers (less, git diff via
	// less, vim insert-mode movement) recognize them. Flipped on the PTY
	// reader goroutine via the EnableMode/DisableMode emulator callbacks;
	// read from the UI goroutine when translating key events.
	appCursor atomic.Bool

	// sgrMouse tracks SGR mouse mode (1006). When set, mouse events are
	// reported in SGR format (CSI < ... m) instead of the default format.
	sgrMouse atomic.Bool

	// mouseTracking is the mouse tracking mode the foreground app
	// set: 0 (off), 9 (X10), 1000 (normal), 1002 (button event) or
	// 1003 (any event). Read by the GUI to report mouse events.
	mouseTracking atomic.Int32

	// bracketedPaste tracks bracketed paste mode (2004). When set, paste
	// events are wrapped in CSI ? 200 h and CSI ? 201 h.
	bracketedPaste atomic.Bool

	// modes records every DEC/ANSI mode the foreground app has set or
	// reset, as last reported by the emulator's mode callbacks. It
	// exists for hot-upgrade handoff: Adopt rebuilds a FRESH emulator
	// and nothing re-sends DECSETs on a daemon swap, so without this
	// bracketed paste (2004), mouse reporting (1000-1006), a hidden
	// cursor (25l) and the alt screen (1049) all silently reverted to
	// defaults after every `serve --upgrade`. The user-visible symptom
	// was multi-line pastes into Claude Code arriving unbracketed
	// (every newline submitted) and image-paste paths typed raw
	// instead of recognized as a paste.
	modeMu sync.Mutex
	modes  map[ansi.Mode]bool

	// onStateChange fires when the app changes state a resumed
	// terminal has to replay (a mode, the scroll margins, a charset).
	// The daemon uses it to refresh its supervisor's crash-resume
	// state promptly. Runs on the reader goroutine under publishMu, so
	// it must only schedule work. Set via SetOnStateChange.
	//
	// Atomic, not guarded by mu: the reader fires it while holding the
	// emulator lock, and resize takes mu then the emulator lock. Taking
	// mu here deadlocked a tab that changed mode during a resize.
	onStateChange atomic.Pointer[func()]

	// emuPanics counts emulator panics contained by readPTY and
	// Resize (under mu); ingestHook and resizeHook are test-only taps
	// into ingest (read under publishMu) and Resize (read under mu),
	// used to inject one.
	emuPanics  int
	ingestHook func(p []byte)
	resizeHook func(cols, rows int)

	// disk-backed scrollback state, used only when the configured
	// scrollback Mode is "unlimited". When vt's in-mem scrollback
	// grows past 2*liveWindow, the oldest (memLen - liveWindow)
	// lines are evicted to disk in one batch. Lines live in EXACTLY
	// ONE place — disk for indices 0..disk.Len()-1, vt's in-mem
	// ring for the rest.
	disk       *DiskScrollback
	liveWindow int // soft cap on in-mem scrollback when disk-backed
	// memMirrored is how many of vt's in-memory scrollback lines
	// (its oldest ones) are already on disk. Disk-backed scrollback
	// is WRITE-THROUGH: every line reaches the disk store as it
	// scrolls off the grid (so a daemon death loses none of it —
	// the supervisor hands the file to the next daemon), and vt's
	// ring is only a read cache for the newest liveWindow lines.
	// Total = disk.Len() + (memLen - memMirrored). Guarded by mu.
	memMirrored int

	// adoptedProc is set instead of cmd for terminals rebuilt around
	// an inherited PTY + child PID (hot-upgrade resume, see
	// handoff.go). waitChild/Close use it when cmd is nil — legal
	// only because exec-in-place keeps us the child's parent.
	adoptedProc *os.Process

	// foreign marks an adopted child that is NOT our process child
	// (crash resume via the supervisor): waitpid is impossible, so
	// waitChild blocks on exitCh, fed by NotifyExit when the
	// supervisor relays the exit.
	foreign bool
	exitCh  chan int
}

// New creates a terminal with the given dimensions and starts the shell.
// NewDaemonHosted is New with the scrollback config forcibly set
// to "unlimited" mode. Used by the daemon (cmd/xerotty serve →
// internal/daemon.Session.NewTab) so its in-memory scrollback ring
// never rotates and absolute scrollback indices stay stable for
// shipping to wire clients. The user's "memory" preference becomes
// a client-side display cap (daemonsource.Hub.SetScrollbackCap)
// rather than a server-side ring cap; the daemon's job is to
// retain everything until the client decides what to mirror.
//
// Disk usage lives under /tmp via internal/terminal.DiskScrollback
// and is cleaned up on Terminal.Close.
func NewDaemonHosted(cfg *config.Config, cols, rows int, cwd string) (*Terminal, error) {
	return NewDaemonHostedCmd(cfg, cols, rows, cwd, nil)
}

// NewDaemonHostedCmd is NewDaemonHosted with an optional command
// override (the `-e`/`-x` launch feature). nil launch = default shell.
func NewDaemonHostedCmd(cfg *config.Config, cols, rows int, cwd string, launch *LaunchCmd) (*Terminal, error) {
	t, err := NewDaemonHostedHeld(cfg, cols, rows, cwd, launch)
	if err != nil {
		return nil, err
	}
	t.Start()
	return t, nil
}

// NewDaemonHostedHeld is NewDaemonHostedCmd that does not read the
// PTY yet: the child runs, and its output waits in the PTY until
// Start. The daemon uses it to install its callbacks and record the
// tab's creation first, so the events in a program's first output (a
// title, a bell) are neither lost nor recorded ahead of tab_created.
func NewDaemonHostedHeld(cfg *config.Config, cols, rows int, cwd string, launch *LaunchCmd) (*Terminal, error) {
	override := *cfg
	override.Scrollback.Mode = "unlimited"
	return newWithCmd(&override, cols, rows, cwd, launch, false)
}

// Start begins reading the PTY of a Terminal made by
// NewDaemonHostedHeld. Calling it again does nothing.
func (t *Terminal) Start() {
	t.startOnce.Do(t.startPipelines)
}

func New(cfg *config.Config, cols, rows int, cwd string) (*Terminal, error) {
	return NewWithCmd(cfg, cols, rows, cwd, nil)
}

// NewWithCmd is New with an optional command override (the `-e`/`-x`
// launch feature): when launch is non-nil the tab runs that program
// instead of the shell. nil launch preserves the normal shell tab.
func NewWithCmd(cfg *config.Config, cols, rows int, cwd string, launch *LaunchCmd) (*Terminal, error) {
	return newWithCmd(cfg, cols, rows, cwd, launch, true)
}

// newWithCmd is NewWithCmd; start=false leaves the PTY unread until
// Start (see NewDaemonHostedHeld).
func newWithCmd(cfg *config.Config, cols, rows int, cwd string, launch *LaunchCmd, start bool) (*Terminal, error) {
	ptmx, cmd, err := spawnPTY(cfg, uint16(cols), uint16(rows), cwd, launch)
	if err != nil {
		return nil, err
	}

	emu := vt.NewSafeEmulator(cols, rows)

	t := &Terminal{
		Emu:      emu,
		ptmx:     ptmx,
		cmd:      cmd,
		DataCh:   make(chan struct{}, 1),
		cols:     cols,
		rows:     rows,
		ExitCode: -1,
		done:     make(chan struct{}),

		readerDone: make(chan struct{}),
	}
	t.applyScrollbackConfig(cfg)

	// Seed the activity clock to creation time so a tab that never
	// produces output still reads "stale since created", not epoch.
	now := time.Now().UnixNano()
	t.lastOutputAt.Store(now)
	t.lastInputAt.Store(now)
	t.seqBase = uint64(now / 1000)

	// Default cursor state — visible block. vt's callbacks will
	// update these as the emulator parses DECTCEM / DECSCUSR.
	t.cursorVisible.Store(true)
	t.cursorStyle.Store(packCursorStyle(0, true)) // style 0 = block, blink

	t.installCallbacks()
	if start {
		t.Start()
	}
	return t, nil
}

// installCallbacks wires the vt emulator's event callbacks to this
// Terminal's state + observer hooks. Shared by New and Adopt.
func (t *Terminal) installCallbacks() {
	t.observeStateSequences()
	t.Emu.Emulator.SetCallbacks(vt.Callbacks{
		Title: func(title string) {
			// Snapshot OnTitle under t.mu so this read doesn't
			// race a concurrent SetOnTitle. The callback itself
			// is invoked OUTSIDE the lock so application code in
			// the callback can't deadlock on Terminal methods
			// that also take t.mu.
			t.mu.Lock()
			cb := t.OnTitle
			t.mu.Unlock()
			if cb != nil {
				cb(title)
			}
		},
		Bell: func() {
			t.mu.Lock()
			cb := t.OnBell
			t.mu.Unlock()
			if cb != nil {
				cb()
			}
		},
		CursorVisibility: func(visible bool) {
			t.cursorVisible.Store(visible)
		},
		CursorStyle: func(style vt.CursorStyle, steady bool) {
			// IMPORTANT: x/vt invokes this callback with the
			// STEADY flag (the inverse of blink) as the second
			// arg — see screen.go setCursorStyle's
			// `cb.CursorStyle(style, !blink)`. So blink = !steady.
			// Storing steady-as-blink would invert: DECSCUSR 1
			// (blinking block) would render steady and vice-versa.
			//
			// style is the vt shape enum (0=block, 1=underline,
			// 2=bar) — ship that, NOT a DECSCUSR code.
			t.cursorStyle.Store(packCursorStyle(uint8(style), !steady))
			t.cursorStyleSet.Store(true)
		},
		EnableMode: func(mode ansi.Mode) {
			t.noteMode(mode, true)
			t.stateChanged()
			switch mode {
			case ansi.ModeCursorKeys:
				t.appCursor.Store(true)
			case ansi.ModeMouseExtSgr:
				t.sgrMouse.Store(true)
			case ansi.ModeBracketedPaste:
				t.bracketedPaste.Store(true)
			case ansi.ModeMouseX10, ansi.ModeMouseNormal, ansi.ModeMouseButtonEvent, ansi.ModeMouseAnyEvent:
				// As in xterm, the mode set last is the one in force.
				t.mouseTracking.Store(int32(mode.Mode()))
				t.noteMouseTracking(mode)
			}
		},
		DisableMode: func(mode ansi.Mode) {
			t.noteMode(mode, false)
			t.stateChanged()
			switch mode {
			case ansi.ModeCursorKeys:
				t.appCursor.Store(false)
			case ansi.ModeMouseExtSgr:
				t.sgrMouse.Store(false)
			case ansi.ModeBracketedPaste:
				t.bracketedPaste.Store(false)
			case ansi.ModeMouseX10, ansi.ModeMouseNormal, ansi.ModeMouseButtonEvent, ansi.ModeMouseAnyEvent:
				// Resetting any tracking mode turns tracking off, as
				// in xterm.
				t.mouseTracking.Store(0)
				t.noteMouseTracking(nil)
			}
		},
	})
}

// SetOnStateChange registers the hook described on onStateChange.
func (t *Terminal) SetOnStateChange(fn func()) {
	if fn == nil {
		t.onStateChange.Store(nil)
		return
	}
	t.onStateChange.Store(&fn)
}

func (t *Terminal) stateChanged() {
	if fn := t.onStateChange.Load(); fn != nil {
		(*fn)()
	}
}

// noteMode records a mode's latest setting for ModeSnapshot.
func (t *Terminal) noteMode(mode ansi.Mode, set bool) {
	t.modeMu.Lock()
	if t.modes == nil {
		t.modes = make(map[ansi.Mode]bool)
	}
	t.modes[mode] = set
	t.modeMu.Unlock()
}

// trackingModes are the mouse tracking modes, of which only the one
// set last is in force.
var trackingModes = []ansi.Mode{ansi.ModeMouseX10, ansi.ModeMouseNormal, ansi.ModeMouseButtonEvent, ansi.ModeMouseAnyEvent}

// noteMouseTracking makes the recorded modes describe the tracking in
// force rather than each mode's last value, so a handoff (which
// replays modes in numeric order) restores the same tracking: only
// active stays set, and with active nil all four are reset.
func (t *Terminal) noteMouseTracking(active ansi.Mode) {
	t.modeMu.Lock()
	for _, m := range trackingModes {
		if active == nil {
			t.modes[m] = false
		} else if m != active {
			delete(t.modes, m)
		}
	}
	t.modeMu.Unlock()
}

// ModeSnapshot returns the DEC private and ANSI modes the foreground
// app has explicitly set or reset, each list ascending, for replay
// into an adopted emulator (handoff.go). Modes the app never touched
// are absent: the fresh emulator's defaults already cover them.
func (t *Terminal) ModeSnapshot() (decSet, decReset, ansiSet, ansiReset []int) {
	t.modeMu.Lock()
	for mode, set := range t.modes {
		switch m := mode.(type) {
		case ansi.DECMode:
			if set {
				decSet = append(decSet, int(m))
			} else {
				decReset = append(decReset, int(m))
			}
		case ansi.ANSIMode:
			if set {
				ansiSet = append(ansiSet, int(m))
			} else {
				ansiReset = append(ansiReset, int(m))
			}
		}
	}
	t.modeMu.Unlock()
	sort.Ints(decSet)
	sort.Ints(decReset)
	sort.Ints(ansiSet)
	sort.Ints(ansiReset)
	return decSet, decReset, ansiSet, ansiReset
}

// startPipelines launches the PTY reader, the emulator-response
// reader, and the child waiter. Shared by New and Adopt.
func (t *Terminal) startPipelines() {
	// PTY Reader goroutine: PTY → SafeEmulator
	go t.readPTY()
	// Emulator Reader goroutine: SafeEmulator → PTY (device responses)
	go t.readEmu()
	// Wait for child process exit
	go t.waitChild()
}

// liveWindowDefault is how many recent lines we keep in vt's
// in-memory ring under unlimited mode before trimming to disk.
// 4096 ≈ 100 page-fulls of an 80x40 terminal — enough that the
// active scrollback experience never hits disk for typical use.
const liveWindowDefault = 4096

// applyScrollbackConfig sets the emulator's scrollback buffer size
// from config. Mode == "unlimited" maps to a very large cap (no
// realistic terminal session hits 2 billion lines) and spills oldest
// lines to disk via NewDiskScrollback; "memory" (or any other value)
// uses cfg.Scrollback.Lines as a finite ring buffer with no disk
// backing.
//
// Caller must hold t.mu (or be in a path where racing is OK, e.g.
// during construction before goroutines start).
func (t *Terminal) applyScrollbackConfig(cfg *config.Config) {
	if t.Emu == nil {
		return
	}
	switch cfg.Scrollback.Mode {
	case "unlimited":
		// Keep vt's MaxLines high so it doesn't auto-evict; we
		// manage trimming ourselves after mirroring to disk.
		t.Emu.SetScrollbackSize(int(^uint(0) >> 1))
		t.liveWindow = liveWindowDefault
		if t.disk == nil {
			if d, err := NewDiskScrollback(); err == nil {
				t.disk = d
			}
			// If disk creation fails we silently fall back to
			// memory-only "unlimited" — same UX as before this
			// patch. Practically rare (/tmp not writable etc.).
		}
	default:
		lines := cfg.Scrollback.Lines
		if lines < 0 {
			lines = 0
		}
		t.Emu.SetScrollbackSize(lines)
		t.liveWindow = 0
		if t.disk != nil {
			_ = t.disk.Close()
			t.disk = nil
		}
	}
}

// SetScrollbackFromConfig re-applies the scrollback Mode + Lines
// config to a running terminal. Called from the preferences-apply
// path when the user changes scrollback settings without quitting.
func (t *Terminal) SetScrollbackFromConfig(cfg *config.Config) {
	// publishMu first, as in resize: resizing the ring rewrites cells
	// CellAt and ScrollbackCellAt copy under publishMu.
	t.publishMu.Lock()
	defer t.publishMu.Unlock()
	t.mu.Lock()
	defer t.mu.Unlock()
	t.applyScrollbackConfig(cfg)
}

// mirrorScrollback evicts old in-memory scrollback lines to disk
// whenever vt's in-mem count exceeds 2x liveWindow. Strict
// eviction: a line either lives in vt's in-mem ring OR on disk,
// never both. No-op if disk isn't initialized (not unlimited mode).
//
// Invariant:
//   - lines [0 .. disk.Len()-1]                  live ONLY on disk
//   - lines [disk.Len() .. disk.Len()+memLen-1]  live ONLY in vt
//   - total ScrollbackLen() = disk.Len() + memLen
//
// 2x hysteresis on the trim point avoids trim-on-every-line thrash:
// the in-mem window grows up to 2*liveWindow, then we evict the
// oldest (memLen - liveWindow) lines in one batch.
func (t *Terminal) mirrorScrollback() {
	t.mu.Lock()
	disk := t.disk
	liveWindow := t.liveWindow
	t.mu.Unlock()
	if disk == nil || liveWindow <= 0 {
		return
	}
	mirrored, memLen := t.mirrorNewLines(disk)
	// Trim the cache once everything in it is on disk. The shrink
	// drops the OLDEST lines, which are exactly the mirrored prefix.
	if memLen > liveWindow*2 && mirrored == memLen {
		t.Emu.SetScrollbackSize(liveWindow)
		t.Emu.SetScrollbackSize(int(^uint(0) >> 1))
		t.mu.Lock()
		t.memMirrored = t.Emu.ScrollbackLen()
		t.mu.Unlock()
	}
}

// mirrorNewLines appends every in-memory scrollback line that is not
// on disk yet, in one batched write, and returns the updated
// (mirrored, memLen). Runs under publishMu (ingest / flush), the only
// place vt's ring changes, so the tail indices are stable here.
func (t *Terminal) mirrorNewLines(disk *DiskScrollback) (mirrored, memLen int) {
	t.mu.Lock()
	mirrored = t.memMirrored
	t.mu.Unlock()
	memLen = t.Emu.ScrollbackLen()
	if mirrored > memLen {
		// The ring shrank under us (ED 3 from the app clears it):
		// what's on disk stays history; nothing in memory is new.
		mirrored = memLen
	}
	var batch []uv.Line
	if newN := memLen - mirrored; newN > 0 {
		if sb := t.Emu.Scrollback(); sb != nil {
			batch = make([]uv.Line, 0, newN)
			for i := memLen - newN; i < memLen; i++ {
				line := sb.Line(i)
				if line == nil {
					break
				}
				batch = append(batch, line)
			}
		}
	}
	// The disk append and the memMirrored bump happen under ONE t.mu
	// hold: scrollbackLayout reads disk.Len() and memMirrored under
	// t.mu, and a reader landing between the two (the daemon's
	// lock-free ScrollbackLen in sendNewScrollback) used to count the
	// freshly mirrored lines twice — once on disk, once still
	// "unmirrored" in memory. That overstated total made the daemon
	// ship a short ScrollbackAppend whose Total and next BaseIdx left
	// a gap the windowed client could never close.
	t.mu.Lock()
	wrote, _ := disk.AppendBatch(batch)
	mirrored += wrote
	t.memMirrored = mirrored
	t.mu.Unlock()
	return mirrored, memLen
}

// scrollbackLayout resolves the disk/memory split for reads: total
// absolute rows, and the absolute row at which vt's in-memory cache
// starts (rows >= memStart are served from memory, the rest from
// disk). Without a disk store memory is everything.
func (t *Terminal) scrollbackLayout() (disk *DiskScrollback, total, memStart, memLen int) {
	// disk.Len() and memMirrored are read as one pair under t.mu —
	// mirrorNewLines changes them together under it, so the pair is
	// never half-updated. memLen is read after, outside t.mu (reading
	// it under t.mu would take the emulator lock inside mu, the
	// reverse of ingest's Bell callback). Ingest only grows memLen,
	// and the trim shrinks it only once every line is mirrored, which
	// the clamp below absorbs — but only if no new line arrived
	// between the trim and this read: a pair read before the trim
	// then clamps those new lines away and undercounts. The trim
	// always changes memMirrored, so re-reading the pair and retrying
	// when it moved rules that out.
	// Bounded, so heavy output cannot hold a reader here; after the
	// last try the result is at worst as stale as it was before.
	var mirrored, diskLen int
	for try := 0; try < 8; try++ {
		disk, mirrored, diskLen = t.mirrorPair()
		memLen = t.Emu.ScrollbackLen()
		d2, m2, l2 := t.mirrorPair()
		if d2 == disk && m2 == mirrored && l2 == diskLen {
			break
		}
	}
	if disk == nil {
		return nil, memLen, 0, memLen
	}
	if mirrored > memLen {
		mirrored = memLen
	}
	total = diskLen + memLen - mirrored
	return disk, total, total - memLen, memLen
}

// mirrorPair reads the disk store, memMirrored and disk.Len() under
// t.mu, the set mirrorNewLines and the trim update together.
func (t *Terminal) mirrorPair() (disk *DiskScrollback, mirrored, diskLen int) {
	t.mu.Lock()
	defer t.mu.Unlock()
	disk = t.disk
	mirrored = t.memMirrored
	if disk != nil {
		diskLen = disk.Len()
	}
	return disk, mirrored, diskLen
}

// ScrollbackLen returns total scrollback length (disk + in-memory).
// Used by the renderer and scroll-offset clamping logic; replaces
// callers that used to read Emu.ScrollbackLen() directly.
func (t *Terminal) ScrollbackLen() int {
	_, total, _, _ := t.scrollbackLayout()
	return total
}

// ScrollbackCellAt returns the cell at (col, row) in scrollback,
// reading from disk for rows below disk.Len() and from vt's
// in-memory ring for rows above. Returns nil for out-of-range or
// past-end-of-line indices (renderer treats as empty cell).
//
// The cell is a copy taken under publishMu: the emulator returns a
// pointer into its live ring, which readPTY rewrites, so reading it
// after the lock (as link hover and selection did) was a data race.
func (t *Terminal) ScrollbackCellAt(col, row int) *uv.Cell {
	t.publishMu.Lock()
	defer t.publishMu.Unlock()
	return t.scrollbackCellAtLocked(col, row)
}

// scrollbackCellAtLocked is ScrollbackCellAt for a caller holding
// publishMu.
func (t *Terminal) scrollbackCellAtLocked(col, row int) *uv.Cell {
	disk, _, memStart, _ := t.scrollbackLayout()
	if disk == nil || row >= memStart {
		return copyCell(t.Emu.ScrollbackCellAt(col, row-memStart))
	}
	line := disk.LineAt(row)
	if line == nil || col < 0 || col >= len(line) {
		return nil
	}
	c := line[col]
	return &c
}

// ScrollbackLineText returns row's text in ONE disk read — the
// search fast path (scrollback.scrollbackLineTexter). Going through
// ScrollbackCellAt per column re-read and re-decoded the whole line
// once per CELL in disk mode: a 200-column search row cost 400
// pread syscalls + 200 decodes instead of 2 + 1.
func (t *Terminal) ScrollbackLineText(row, cols int) string {
	disk, _, memStart, _ := t.scrollbackLayout()

	var line []uv.Cell
	if disk != nil && row < memStart {
		line = disk.LineAt(row)
	} else {
		row -= memStart
	}

	var b strings.Builder
	b.Grow(cols)
	for col := 0; col < cols; col++ {
		var content string
		if line != nil {
			if col < len(line) {
				content = line[col].Content
			}
		} else if cell := t.Emu.ScrollbackCellAt(col, row); cell != nil {
			content = cell.Content
		}
		if content != "" {
			b.WriteString(content)
		} else {
			b.WriteByte(' ')
		}
	}
	return b.String()
}

// ScrollbackRow returns row's cells in ONE disk read, for the same
// reason as ScrollbackLineText: link hit-testing reads whole rows on
// every frame the mouse is over text.
func (t *Terminal) ScrollbackRow(row, cols int) []uv.Cell {
	disk, _, memStart, _ := t.scrollbackLayout()
	out := make([]uv.Cell, cols)
	if disk != nil && row < memStart {
		copy(out, disk.LineAt(row))
		return out
	}
	for col := 0; col < cols; col++ {
		if c := t.Emu.ScrollbackCellAt(col, row-memStart); c != nil {
			out[col] = *c
		}
	}
	return out
}

// Width / Height / CellAt / CursorPosition pass through to the
// emulator. Defined here so callers can use *terminal.Terminal as
// the renderer.EmulatorView interface without changing every site
// to dig through .Emu.
func (t *Terminal) Width() int                  { return t.Emu.Width() }
func (t *Terminal) Height() int                 { return t.Emu.Height() }
func (t *Terminal) CursorPosition() uv.Position { return t.Emu.CursorPosition() }

// CellAt returns a copy of the grid cell, taken under publishMu for
// the same reason as ScrollbackCellAt.
func (t *Terminal) CellAt(col, row int) *uv.Cell {
	t.publishMu.Lock()
	defer t.publishMu.Unlock()
	return copyCell(t.Emu.CellAt(col, row))
}

// GridRow returns a copy of one row of the live grid, cols long,
// under one publishMu hold: link hover reads whole rows, and CellAt
// per column would take the lock once per cell.
func (t *Terminal) GridRow(row, cols int) []uv.Cell {
	t.publishMu.Lock()
	defer t.publishMu.Unlock()
	out := make([]uv.Cell, cols)
	for col := range out {
		if c := t.Emu.CellAt(col, row); c != nil {
			out[col] = *c
		}
	}
	return out
}

// copyCell returns a copy of c, or nil.
func copyCell(c *uv.Cell) *uv.Cell {
	if c == nil {
		return nil
	}
	cp := *c
	return &cp
}

// Write sends data to the PTY (keyboard input).
func (t *Terminal) Write(p []byte) (int, error) {
	if len(p) > 0 {
		defer t.beginInput()()
	}
	return t.writePTY(p)
}

// beginInput marks an input write and holds WriteChecked off until the
// returned func is called.
func (t *Terminal) beginInput() (done func()) {
	t.inputPending.Add(1)
	t.markInput()
	return func() { t.inputPending.Add(-1) }
}

// markInput stamps the input activity clock, then counts the write: a
// reader that sees the new count also sees the new stamp.
func (t *Terminal) markInput() {
	t.lastInputAt.Store(time.Now().UnixNano())
	t.inputSeq.Add(1)
}

// LastOutput / LastInput report the wall-clock time of the most recent
// PTY output batch and the most recent input write. Zero time only if
// the terminal was somehow never seeded (shouldn't happen — New seeds
// both to creation time).
func (t *Terminal) LastOutput() time.Time { return unixNanoTime(t.lastOutputAt.Load()) }
func (t *Terminal) LastInput() time.Time  { return unixNanoTime(t.lastInputAt.Load()) }

// LastOutputUnixNano / LastInputUnixNano expose the raw stamps for the
// hot-upgrade handoff (0 = unseeded).
func (t *Terminal) LastOutputUnixNano() int64 { return t.lastOutputAt.Load() }
func (t *Terminal) LastInputUnixNano() int64  { return t.lastInputAt.Load() }

func unixNanoTime(n int64) time.Time {
	if n == 0 {
		return time.Time{}
	}
	return time.Unix(0, n)
}

// Resize updates the PTY and emulator dimensions. Like readPTY it
// is a containment boundary: an emulator panic during the resize
// goes through containPanic, and after a successful reset the resize
// is retried on the clean emulator so its size matches the PTY. Past
// the panic budget the tab is closed; the caller (a client's resize
// request, or the GUI) keeps running either way.
func (t *Terminal) Resize(cols, rows int) {
	for {
		r, stack := t.resize(cols, rows)
		if r == nil || !t.containPanic(r, stack) {
			return
		}
	}
}

// resize does one Resize attempt and returns the recovered panic, if
// any. The unlock is deferred so a panic can't leave mu held, and
// containPanic (which takes mu) runs only after this returns.
func (t *Terminal) resize(cols, rows int) (r any, stack []byte) {
	defer func() {
		if r = recover(); r != nil {
			stack = debug.Stack()
		}
	}()
	// publishMu before mu (the order ingest and ClearScrollback use):
	// the emulator resize rewrites cells that CellAt and
	// ScrollbackCellAt copy under publishMu, and holding it keeps
	// resize and ingest apart. Without it, resize held mu while
	// waiting for the emulator lock, and ingest held the emulator lock
	// while the Bell callback waited for mu.
	t.publishMu.Lock()
	defer t.publishMu.Unlock()
	t.mu.Lock()
	defer t.mu.Unlock()
	t.cols = cols
	t.rows = rows
	_ = pty.Setsize(t.ptmx, &pty.Winsize{
		Rows: uint16(rows),
		Cols: uint16(cols),
	})
	if t.resizeHook != nil {
		t.resizeHook(cols, rows)
	}
	t.Emu.Resize(cols, rows)
	t.renderGen.Add(1)
	return nil, nil
}

// Close shuts down the terminal: kills the child, closes the PTY, stops
// goroutines. Idempotent via sync.Once so the natural-exit path
// (waitChild already returned, child reaped) still releases the PTY fd
// when the user later closes the tab.
func (t *Terminal) Close() {
	t.closeOnce.Do(func() {
		t.mu.Lock()
		t.closed = true
		t.mu.Unlock()

		close(t.done)
		// Unblock readEmu, which is parked in t.Emu.Read (a blocking
		// io.PipeReader read that the done-channel select can't
		// interrupt). Closing the emulator's INPUT pipe makes that
		// Read return io.EOF. We deliberately do NOT call Emu.Close():
		// that also flips vt's unsynchronized `closed` bool, which
		// races readEmu's own `if e.closed` check (caught by -race in
		// TestCursorStyleDECSCUSR). Closing the pipe touches only the
		// pipe's internally-locked state, so there's no race.
		if pw, ok := t.Emu.InputPipe().(*io.PipeWriter); ok {
			_ = pw.CloseWithError(io.EOF)
		}
		if t.cmd != nil && t.cmd.Process != nil {
			_ = t.cmd.Process.Kill()
		} else if t.adoptedProc != nil {
			_ = t.adoptedProc.Kill()
		}
		_ = t.ptmx.Close()
		// waitChild goroutine handles cmd.Wait()
	})
}

// AppCursorMode reports whether DECCKM is currently set, meaning arrow
// keys should be sent as `ESC O X` instead of `ESC [ X`.
func (t *Terminal) AppCursorMode() bool {
	return t.appCursor.Load()
}

// BracketedPasteMode reports whether the foreground app enabled
// DECSET 2004, so pasted text should go inside ESC[200~ ... ESC[201~.
func (t *Terminal) BracketedPasteMode() bool {
	return t.bracketedPaste.Load()
}

// MouseMode reports the mouse tracking mode and encoding the
// foreground app asked for.
func (t *Terminal) MouseMode() MouseMode {
	return MouseMode{Tracking: int(t.mouseTracking.Load()), SGR: t.sgrMouse.Load()}
}

// IsAltScreen reports whether the foreground app is on the alternate
// screen (vim/mutt/less). The GUI uses it for alternate-scroll: wheel
// drives arrow keys instead of the scrollback when true.
func (t *Terminal) IsAltScreen() bool {
	return t.Emu.IsAltScreen()
}

// SnapshotViewport returns a consistent snapshot of the visible
// grid (current cols × rows). Held under publishMu so no PTY write
// can scroll the emulator mid-snapshot. Returned cells are values
// (not pointers); safe to retain.
//
// Used by the daemon to build CellFull / CellDiff frames where a
// torn mid-scroll read would otherwise ship garbage.
func (t *Terminal) SnapshotViewport() [][]uv.Cell {
	t.publishMu.Lock()
	defer t.publishMu.Unlock()
	return t.viewportLocked()
}

// viewportLocked is SnapshotViewport for a caller holding publishMu.
func (t *Terminal) viewportLocked() [][]uv.Cell {
	cols := t.Emu.Width()
	rows := t.Emu.Height()
	out := make([][]uv.Cell, rows)
	for r := 0; r < rows; r++ {
		row := make([]uv.Cell, cols)
		for col := 0; col < cols; col++ {
			c := t.Emu.CellAt(col, r)
			if c != nil {
				row[col] = *c
			}
		}
		out[r] = row
	}
	return out
}

// SnapshotViewportWire is SnapshotViewport converted straight to the
// wire encoding, written into dst when dst already has the current
// dimensions. The daemon publishes on every PTY read; copying the
// grid as uv.Cell and then converting it to a second freshly
// allocated grid cost about 2.5 MB per publish on a 204x71 tab
// (500+ MB/s for a busy agent). Pass back a grid the caller no longer
// shares with a queued frame.
func (t *Terminal) SnapshotViewportWire(dst [][]protocol.Cell) [][]protocol.Cell {
	t.publishMu.Lock()
	defer t.publishMu.Unlock()
	return t.viewportWireLocked(dst)
}

// viewportWireLocked is SnapshotViewportWire for a caller holding
// publishMu.
func (t *Terminal) viewportWireLocked(dst [][]protocol.Cell) [][]protocol.Cell {
	cols := t.Emu.Width()
	rows := t.Emu.Height()
	if len(dst) != rows || (rows > 0 && len(dst[0]) != cols) {
		backing := make([]protocol.Cell, rows*cols)
		dst = make([][]protocol.Cell, rows)
		for r := range dst {
			dst[r] = backing[r*cols : (r+1)*cols : (r+1)*cols]
		}
	}
	// A nil cell converts as an empty uv.Cell, which is what
	// viewportLocked's zero value produced before conversion.
	var empty uv.Cell
	for r := 0; r < rows; r++ {
		row := dst[r]
		for col := 0; col < cols; col++ {
			c := t.Emu.CellAt(col, r)
			if c == nil {
				c = &empty
			}
			row[col] = cellconv.FromUV(c)
		}
	}
	return dst
}

// SnapshotScrollbackRange returns rows [from, to) from the
// scrollback as a consistent snapshot under publishMu. Returns at
// most (to - from) rows; may return fewer if the range extends past
// the actual scrollback length. row indices are absolute (0 =
// oldest); ScrollbackCellAt handles the disk + in-memory split.
func (t *Terminal) SnapshotScrollbackRange(from, to int) [][]uv.Cell {
	return t.snapshotScrollback(from, to, false)
}

// SnapshotScrollbackRangeTrimmed is SnapshotScrollbackRange with each
// row at its stored length: trailing blank cells (cellconv.IsBlank)
// are left off, so a row is as long as its last non-blank cell and an
// empty line is a zero-length row. Rows are still clipped to the
// current width. It builds each row in one reused buffer, so a range
// costs the trimmed cells and not rows x width.
func (t *Terminal) SnapshotScrollbackRangeTrimmed(from, to int) [][]uv.Cell {
	return t.snapshotScrollback(from, to, true)
}

func (t *Terminal) snapshotScrollback(from, to int, trim bool) [][]uv.Cell {
	t.publishMu.Lock()
	defer t.publishMu.Unlock()
	sbLen := t.ScrollbackLen()
	if to > sbLen {
		to = sbLen
	}
	if from < 0 {
		from = 0
	}
	if to <= from {
		return nil
	}
	cols := t.Emu.Width()
	disk, _, memStart, _ := t.scrollbackLayout()
	out := make([][]uv.Cell, 0, to-from)
	var scratch []uv.Cell
	if trim {
		scratch = make([]uv.Cell, cols)
	}
	for r := from; r < to; r++ {
		var row []uv.Cell
		if trim {
			row = scratch
			clear(row)
		} else {
			row = make([]uv.Cell, cols)
		}
		if disk != nil && r < memStart {
			// ONE disk read+decode for the whole line. The per-cell
			// path (ScrollbackCellAt per column) re-read and re-decoded
			// the entire line once PER COLUMN — an 80× disk amplifier
			// that, under the on-demand range fetch, thrashed the
			// daemon into hanging.
			line := disk.LineAt(r)
			for col := 0; col < cols && col < len(line); col++ {
				row[col] = line[col]
			}
		} else {
			mr := r - memStart
			for col := 0; col < cols; col++ {
				if c := t.Emu.ScrollbackCellAt(col, mr); c != nil {
					row[col] = *c
				}
			}
		}
		if trim {
			row = slices.Clone(row[:cellconv.TrimmedLen(row)])
		}
		out = append(out, row)
	}
	return out
}

// SnapshotWindow implements renderer.EmulatorView: it returns a
// consistent rows×cols copy of the visible window at scrollOffset,
// resolving each viewport row from scrollback or the live grid in ONE
// publishMu critical section. The renderer walks this copy instead of
// reading cells live — otherwise a readPTY write that scrolls a line
// from the grid into scrollback (rotating the ring, shifting absolute
// indices) mid-frame would tear the grid↔scrollback boundary into
// duplicated / half-drawn rows. base is the content-row index of
// viewport row 0; gen is the render generation observed under the
// lock so the cell-layer cache key matches the snapshot content.
//
// It reads cells through the *Locked helpers and the emulator
// directly, since the public CellAt / ScrollbackCellAt take
// publishMu themselves.
func (t *Terminal) SnapshotWindow(scrollOffset, asOfSbLen, rows, cols int) ([][]uv.Cell, int, uint64) {
	t.publishMu.Lock()
	defer t.publishMu.Unlock()
	sbLen := t.ScrollbackLen()
	// Anchor drift compensation — see terminal.Source.SnapshotWindow.
	// scrollOffset was computed against asOfSbLen; rows pushed to
	// scrollback since then would otherwise shift the scrolled
	// viewport toward the live tail by exactly the growth.
	if scrollOffset > 0 && asOfSbLen > 0 && sbLen > asOfSbLen {
		scrollOffset += sbLen - asOfSbLen
		if scrollOffset > sbLen {
			scrollOffset = sbLen
		}
	}
	base := sbLen - scrollOffset
	out := make([][]uv.Cell, rows)
	for row := 0; row < rows; row++ {
		line := make([]uv.Cell, cols)
		contentIdx := base + row
		for col := 0; col < cols; col++ {
			var c *uv.Cell
			if contentIdx >= 0 && contentIdx < sbLen {
				c = t.scrollbackCellAtLocked(col, contentIdx)
			} else if contentIdx >= sbLen {
				c = t.Emu.CellAt(col, contentIdx-sbLen)
			}
			if c != nil {
				line[col] = *c
			}
		}
		out[row] = line
	}
	return out, base, t.renderGen.Load()
}

// Source interface shims. These exist so *Terminal satisfies
// terminal.Source without renaming the exported Emu / ExitCode /
// DataCh fields (which a lot of internal code reads directly).
//
// Method names deliberately differ from the field names to dodge
// the field-vs-method conflict Go would otherwise flag.

// Emulator returns the underlying vt.SafeEmulator. Same value as the
// public Emu field; method form is what terminal.Source requires.
func (t *Terminal) Emulator() *vt.SafeEmulator { return t.Emu }

// ChildExitCode returns the child process's exit code (-1 if still
// running / unknown). Method form of the public ExitCode field for
// Source-interface use.
func (t *Terminal) ChildExitCode() int { return t.ExitCode }

// DataChan returns the dirty-tab signal channel. Method form of the
// public DataCh field for Source-interface use.
func (t *Terminal) DataChan() <-chan struct{} { return t.DataCh }

// Detach is equivalent to Close for in-process PTYs (the child
// can't outlive xerotty). Daemon-backed sources override this with
// a "let the daemon keep the session alive" semantic.
func (t *Terminal) Detach() { t.Close() }

// PasteImage writes the image bytes to a local temp file and
// types the path into the PTY (via Paste, so bracketed-paste mode
// applies if the foreground app enabled it). Matches what the
// daemon does for MsgInputImage so PTY-backed and daemon-backed
// tabs behave the same to user-facing apps like Claude Code.
//
// mime selects the file extension; filename is a sanitized prefix.
// Empty filename → "xerotty-paste".
func (t *Terminal) PasteImage(mime, filename string, data []byte) error {
	prefix := "xerotty-paste"
	if hint := sanitizeForFile(filename); hint != "" {
		prefix += "-" + hint
	}
	f, err := os.CreateTemp("", prefix+"-*"+extForImageMIME(mime))
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		_ = os.Remove(f.Name())
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	t.Paste(" " + f.Name() + " ")
	return nil
}

// extForImageMIME mirrors the daemon's mime→ext logic so PTY-mode
// temp files have recognizable extensions.
func extForImageMIME(mime string) string {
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

// sanitizeForFile keeps only [A-Za-z0-9_.-] so the prefix can't
// inject shell metacharacters when the PTY child reads the path.
func sanitizeForFile(s string) string {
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
		}
	}
	return string(out)
}

// ClearScrollback drops both the emulator's in-memory scrollback
// ring AND any disk-backed extension. Wraps the operation in
// publishMu so a daemon-side bulk snapshot can't read a partially-
// cleared state. Safe to call from any goroutine.
func (t *Terminal) ClearScrollback() {
	t.publishMu.Lock()
	t.Emu.ClearScrollback()
	t.mu.Lock()
	if t.disk != nil {
		_ = t.disk.Clear()
	}
	t.memMirrored = 0
	t.mu.Unlock()
	t.renderGen.Add(1)
	t.publishMu.Unlock()
	// Wake any DataChan waiter so the GUI repaints the now-empty
	// scrollback region.
	select {
	case t.DataCh <- struct{}{}:
	default:
	}
}

// SetOnTitle registers a callback fired on OSC 0/2 title changes.
// Pass nil to clear. Holds t.mu so callers swapping the callback
// from a different goroutine don't race the readPTY goroutine that
// invokes it.
func (t *Terminal) SetOnTitle(fn func(string)) {
	t.mu.Lock()
	t.OnTitle = fn
	t.mu.Unlock()
}

// packCursorStyle / unpackCursorStyle pack a (style, blink) pair
// into a single uint32 so atomic Load/Store can carry both.
// Style enum lives in the low 8 bits, blink in bit 8.
func packCursorStyle(style uint8, blink bool) uint32 {
	v := uint32(style)
	if blink {
		v |= 1 << 8
	}
	return v
}

// CursorStyle returns the current cursor shape (vt enum: 0=block,
// 1=underline, 2=bar), blink flag, and whether the foreground app
// explicitly set it via DECSCUSR. When styleSet is false the GUI
// should use its configured default cursor instead.
func (t *Terminal) CursorStyle() (style uint8, blink bool, styleSet bool) {
	v := t.cursorStyle.Load()
	return uint8(v & 0xFF), (v>>8)&1 != 0, t.cursorStyleSet.Load()
}

// CursorVisible reports whether the cursor is currently visible.
// Updated by the vt CursorVisibility callback from DECTCEM.
func (t *Terminal) CursorVisible() bool {
	return t.cursorVisible.Load()
}

// SetOnBell registers a callback fired on terminal bell. Daemon
// uses this to ship MsgBell to attached clients.
func (t *Terminal) SetOnBell(fn func()) {
	t.mu.Lock()
	t.OnBell = fn
	t.mu.Unlock()
}

// SetOnNotify registers a callback fired when the program sends a
// desktop notification (see Terminal.OnNotify).
func (t *Terminal) SetOnNotify(fn func(Notification)) {
	t.mu.Lock()
	t.OnNotify = fn
	t.mu.Unlock()
}

// SetOnData registers a callback fired after each PTY output batch.
// The daemon uses it to fan a repaint nudge out to every attached
// client (see Terminal.OnData).
func (t *Terminal) SetOnData(fn func()) {
	t.mu.Lock()
	t.OnData = fn
	t.mu.Unlock()
}

// SetOnClipboardSet registers a callback fired when a PTY app
// writes the clipboard via OSC 52. Arg is the decoded text.
func (t *Terminal) SetOnClipboardSet(fn func(string)) {
	t.mu.Lock()
	t.OnClipboardSet = fn
	t.mu.Unlock()
}

// SetClipboardProvider registers a function returning the current
// clipboard text, used to answer OSC 52 GET queries.
func (t *Terminal) SetClipboardProvider(fn func() string) {
	t.mu.Lock()
	t.ClipboardProvider = fn
	t.mu.Unlock()
}

// SetOnChildExit registers a callback fired the instant the PTY
// child exits. May fire immediately if the child has already
// exited by the time this is called (rare but possible — e.g. a
// shell that crashes during init). Pass nil to clear.
func (t *Terminal) SetOnChildExit(fn func(int)) {
	t.mu.Lock()
	t.OnChildExit = fn
	alreadyExited := t.childExited
	code := t.ExitCode
	t.mu.Unlock()
	if alreadyExited && fn != nil {
		fn(code)
	}
}

// IsClosed reports whether this Terminal is no longer usable — either
// because Close() ran or because the child process exited on its own.
// Used by tabs.CheckClosed to mark a tab as "Closed" in the UI so the
// on-child-exit policy (close/hold) can apply.
func (t *Terminal) IsClosed() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.closed || t.childExited
}

// waitChild waits for the child process to exit and records its exit code.
// Sets childExited (not closed) so a later Close() call still runs the
// cleanup once — otherwise the PTY fd, done channel, and any other
// per-tab resources would leak whenever a tab exits naturally before the
// user closes it explicitly.
//
// Fires t.OnChildExit (under the mutex, after state is set) so any
// observer — the daemon's publishLoop, the GUI's tab manager, etc.
// — gets notified synchronously with the state transition. Without
// this, attached clients in daemon mode never learn the shell died
// and the tab hangs forever (no DataCh signal because the PTY
// reader has nothing to read; no MsgChildExit because nobody sent
// it).
func (t *Terminal) waitChild() {
	var code int
	if t.cmd != nil {
		err := t.cmd.Wait()
		if err == nil {
			code = 0
		} else if exitErr, ok := err.(*exec.ExitError); ok {
			code = exitErr.ExitCode()
		} else {
			code = 1
		}
	} else if t.exitCh != nil {
		// Foreign child (crash resume): not our child, so no waitpid.
		// The supervisor reaps or observes it and the daemon relays
		// the exit code here.
		code = <-t.exitCh
	} else {
		// Adopted child (hot-upgrade resume): wait by pid. Works
		// because exec-in-place preserved our PID, so the shell is
		// still OUR child.
		st, err := t.adoptedProc.Wait()
		if err == nil && st != nil {
			code = st.ExitCode()
		} else {
			fmt.Fprintf(os.Stderr, "xerotty: adopted waitChild pid %d: err=%v st=%v\n", t.adoptedProc.Pid, err, st)
			code = 1
		}
	}
	t.mu.Lock()
	t.ExitCode = code
	t.childExited = true
	cb := t.OnChildExit
	t.mu.Unlock()
	if cb != nil {
		cb(code)
	}
}

// readPTY reads from the PTY and writes to the SafeEmulator. It is
// also a containment boundary: a panic raised while feeding the
// emulator (an emulator bug tripped by THIS tab's byte stream) is
// recovered and the reader resumes, instead of unwinding the whole
// process and taking every other tab with it — which is how one
// stale scroll margin killed a daemon and all its sessions on
// 2026-10-06.
func (t *Terminal) readPTY() {
	defer close(t.readerDone)
	for t.readPTYLoop() {
	}
}

// readPTYLoop runs the read loop until the terminal is done (returns
// false) or a panic was contained and the loop should start over
// (returns true). The OSC pre-processor state is local, so a restart
// begins clean.
func (t *Terminal) readPTYLoop() (again bool) {
	defer func() {
		if r := recover(); r != nil {
			again = t.containPanic(r, debug.Stack())
		}
	}()
	buf := make([]byte, 32*1024)
	// OSC pre-processor state. Carries over across Read calls in case an
	// OSC sequence spans buffer boundaries.
	var oscBuf []byte
	inOSC := false
	for {
		select {
		case <-t.done:
			return false
		default:
		}

		n, err := t.ptmx.Read(buf)
		if n > 0 {
			cleaned, newOSCBuf, newInOSC := t.preprocessOSC(buf[:n], oscBuf, inOSC)
			oscBuf = newOSCBuf
			inOSC = newInOSC
			if len(cleaned) > 0 {
				t.ingest(cleaned)
			}
			select {
			case t.DataCh <- struct{}{}:
			default:
			}
			if Wake != nil {
				Wake()
			}
			t.mu.Lock()
			onData := t.OnData
			t.mu.Unlock()
			if onData != nil {
				onData()
			}
		}
		if err != nil {
			if err != io.EOF {
				// PTY closed or error — mark terminal as done
			}
			return false
		}
	}
}

// FeedOutput hands p to the emulator as if the child had written it,
// with the same locking and generation bump as real PTY output. For
// tests and benchmarks in other packages; the child never sees it.
func (t *Terminal) FeedOutput(p []byte) { t.ingest(p) }

// ingest feeds one cleaned PTY chunk to the emulator. publishMu
// serializes it with daemon-side bulk snapshots so they see a
// consistent grid + scrollback rather than a half-shifted mid-write
// state; the unlock is DEFERRED so a panic inside the emulator can't
// leave publishMu held (every snapshot would then deadlock behind it).
func (t *Terminal) ingest(cleaned []byte) {
	t.publishMu.Lock()
	defer t.publishMu.Unlock()
	if t.ingestHook != nil {
		t.ingestHook(cleaned)
	}
	t.Emu.Write(cleaned)
	// Activity clock: real child output just landed. Stamp here (not
	// on cursor blink / GUI animation, which never reach readPTY) so
	// idle-age reflects genuine output.
	t.lastOutputAt.Store(time.Now().UnixNano())
	// Mirror new scrollback lines to disk in unlimited mode. No-op
	// otherwise. Runs on this goroutine so the mirror always sees
	// writes in PTY-arrival order.
	t.mirrorScrollback()
	// Inside publishMu: equal-gen ⇒ identical-content requires
	// readers seeing the new gen to also see the completed write.
	t.renderGen.Add(1)
}

// maxEmulatorPanics is how many contained panics one terminal gets
// before it is closed: a stream that keeps tripping the emulator is
// poison, and the alternative is a hot loop of reset-and-crash.
const maxEmulatorPanics = 3

// containPanic handles a panic recovered from the read loop. It logs
// the stack, resets the SAME emulator (RIS — SafeEmulator releases
// its lock through a defer, so the object is usable; swapping the
// Emu pointer would race every unsynchronized reader), pokes the
// child with SIGWINCH so full-screen apps repaint, and reports
// whether the reader should resume. Past the panic budget, or if
// the reset itself panics, the tab is closed instead — the
// pre-existing outcome for every tab, now limited to this one.
func (t *Terminal) containPanic(r any, stack []byte) bool {
	t.mu.Lock()
	t.emuPanics++
	n := t.emuPanics
	pid := t.childPIDLocked()
	t.mu.Unlock()
	fmt.Fprintf(os.Stderr, "xerotty: terminal: contained emulator panic %d/%d (child pid %d): %v\n%s",
		n, maxEmulatorPanics, pid, r, stack)
	if n >= maxEmulatorPanics {
		fmt.Fprintf(os.Stderr, "xerotty: terminal: closing tab (child pid %d) after %d emulator panics\n", pid, n)
		go t.Close()
		return false
	}
	if !t.resetEmulator() {
		fmt.Fprintf(os.Stderr, "xerotty: terminal: emulator reset panicked too; closing tab (child pid %d)\n", pid)
		go t.Close()
		return false
	}
	if pid > 0 {
		_ = unix.Kill(pid, unix.SIGWINCH)
	}
	select {
	case t.DataCh <- struct{}{}:
	default:
	}
	if Wake != nil {
		Wake()
	}
	return true
}

// resetEmulator writes RIS to the emulator under publishMu. ok is
// false if the reset itself panicked (the emulator is beyond use).
func (t *Terminal) resetEmulator() (ok bool) {
	defer func() {
		if recover() != nil {
			ok = false
		}
	}()
	t.publishMu.Lock()
	defer t.publishMu.Unlock()
	_, _ = t.Emu.Write([]byte("\x1bc"))
	t.renderGen.Add(1)
	return true
}

// ChildPID returns the shell's pid, 0 if none.
func (t *Terminal) ChildPID() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.childPIDLocked()
}

// ForeignChild reports whether the shell is not this process's child
// (see AdoptSpec.ForeignChild). The handoff carries it forward.
func (t *Terminal) ForeignChild() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.foreign
}

// NotifyExit delivers a foreign child's exit code (relayed from the
// supervisor). No-op for terminals that wait on their own child.
func (t *Terminal) NotifyExit(code int) {
	if t.exitCh == nil {
		return
	}
	select {
	case t.exitCh <- code:
	default:
	}
}

// DupFiles returns fresh duplicates of the PTY master and the disk
// scrollback file (nil when there is none) for handing to the
// supervisor over SCM_RIGHTS. Duplicated through SyscallConn, never
// Fd(): Fd() flips the file to blocking mode, after which Close no
// longer interrupts a pending Read in readPTY. The caller closes the
// returned files once sent.
func (t *Terminal) DupFiles() (ptmx, disk *os.File, err error) {
	rc, err := t.ptmx.SyscallConn()
	if err != nil {
		return nil, nil, err
	}
	var dupErr error
	var dupFD int
	if cerr := rc.Control(func(fd uintptr) {
		dupFD, dupErr = unix.Dup(int(fd))
	}); cerr != nil {
		return nil, nil, cerr
	}
	if dupErr != nil {
		return nil, nil, dupErr
	}
	unix.CloseOnExec(dupFD)
	ptmx = os.NewFile(uintptr(dupFD), "ptmx-dup")
	t.mu.Lock()
	d := t.disk
	t.mu.Unlock()
	if d != nil {
		disk, err = d.DupFile()
		if err != nil {
			_ = ptmx.Close()
			return nil, nil, err
		}
	}
	return ptmx, disk, nil
}

// childPIDLocked returns the shell's pid (spawned or adopted), 0 if
// none. Caller holds t.mu.
func (t *Terminal) childPIDLocked() int {
	switch {
	case t.cmd != nil && t.cmd.Process != nil:
		return t.cmd.Process.Pid
	case t.adoptedProc != nil:
		return t.adoptedProc.Pid
	}
	return 0
}

// preprocessOSC intercepts OSC sequences before they reach the vt emulator,
// because charm/x/ansi's parser misinterprets UTF-8 continuation byte 0x9c
// as the C1 String Terminator. That breaks any OSC body containing
// multi-byte UTF-8 (e.g. claude's window title "✳ Claude Code"): the title
// is truncated to the first byte and the remaining bytes leak onto the
// screen as plain text. We scan the byte stream, dispatch known OSC
// sequences directly, and strip them from what gets sent to vt. OSC 8
// alone goes on to vt, which owns the cell's Link, rewritten by
// appendOSC8 so that it is safe to parse.
//
// State (oscBuf, inOSC) carries across Read calls in case a sequence spans
// buffer boundaries, including between the ESC and '\\' of a terminator:
// the ESC waits as the last byte of oscBuf. Returns the cleaned-of-OSC
// bytes plus the new state.
func (t *Terminal) preprocessOSC(in, oscBufIn []byte, inOSCIn bool) ([]byte, []byte, bool) {
	out := make([]byte, 0, len(in))
	oscBuf := oscBufIn
	inOSC := inOSCIn
	for i := 0; i < len(in); i++ {
		b := in[i]
		if !inOSC {
			// Recognize only the 7-bit OSC introducer (ESC ']'). The 8-bit
			// form 0x9d is also a valid UTF-8 continuation byte (e.g. the
			// box-drawing char U+255D ╝ is \xe2\x95\x9d), so matching it
			// would incorrectly enter OSC mode mid-glyph and swallow the
			// rest of the rendering. Modern apps emit 7-bit forms anyway.
			if b == 0x1b && i+1 < len(in) && in[i+1] == ']' {
				inOSC = true
				oscBuf = oscBuf[:0]
				i++ // skip the ']'
				continue
			}
			out = append(out, b)
			continue
		}
		// Inside OSC body. Terminators: BEL (0x07), or ESC '\\' (string
		// terminator). We deliberately do NOT treat 0x9c as a terminator
		// here — that's the byte that breaks vt — and pass it through as
		// part of the body so the UTF-8 sequence stays intact.
		if b == 0x07 {
			t.dispatchOSC(oscBuf)
			out = appendOSC8(out, oscBuf)
			oscBuf = oscBuf[:0]
			inOSC = false
			continue
		}
		if b == '\\' && len(oscBuf) > 0 && oscBuf[len(oscBuf)-1] == 0x1b {
			oscBuf = oscBuf[:len(oscBuf)-1] // drop the terminator's ESC
			t.dispatchOSC(oscBuf)
			out = appendOSC8(out, oscBuf)
			oscBuf = oscBuf[:0]
			inOSC = false
			continue
		}
		oscBuf = append(oscBuf, b)
	}
	return out, oscBuf, inOSC
}

// maxLinkURL is the longest OSC 8 target kept. Every cell of a link
// holds its URL, in the disk scrollback and on the wire too, so the
// program in the terminal doesn't get to make that arbitrarily big. It
// comfortably fits the long OAuth URLs CLI logins print.
const maxLinkURL = 8192

// appendOSC8 adds an OSC 8 hyperlink to out if body is one, re-encoded
// for vt: it splits the body on every ';' and ignores the sequence when
// there are more than three parts, and it ends the string at the byte
// 0x9c (see preprocessOSC), so both are percent-encoded out of the URL,
// along with spaces and control bytes. The params are left out: nothing
// here reads them. A URL too long to keep ends the link instead, so the
// text after it doesn't inherit the link before it.
func appendOSC8(out, body []byte) []byte {
	if !bytes.HasPrefix(body, []byte("8;")) {
		return out
	}
	rest := body[2:]
	semi := bytes.IndexByte(rest, ';')
	if semi < 0 {
		return out
	}
	const hex = "0123456789ABCDEF"
	url := make([]byte, 0, len(rest)-semi-1)
	for _, b := range rest[semi+1:] {
		if b <= ' ' || b >= 0x7f || b == ';' {
			url = append(url, '%', hex[b>>4], hex[b&0xf])
		} else {
			url = append(url, b)
		}
	}
	if len(url) > maxLinkURL {
		url = url[:0]
	}
	out = append(out, "\x1b]8;;"...)
	out = append(out, url...)
	return append(out, "\x1b\\"...)
}

// dispatchOSC handles a complete OSC body (between OSC introducer and
// terminator). Handled: OSC 0/1/2 (window title / icon name), 52
// (clipboard) and the notification forms 9, 777 and 99. Other OSC
// commands are silently dropped, which matches what an unsupported
// terminal would do, except OSC 8: see appendOSC8.
func (t *Terminal) dispatchOSC(body []byte) {
	semi := -1
	for i, b := range body {
		if b == ';' {
			semi = i
			break
		}
	}
	if semi <= 0 {
		return
	}
	cmd := string(body[:semi])
	data := body[semi+1:]
	switch cmd {
	case "0", "1", "2":
		// Snapshot under lock — SetOnTitle can race this read
		// otherwise. Invoke outside the lock so callbacks that
		// touch Terminal methods don't deadlock.
		t.mu.Lock()
		cb := t.OnTitle
		t.mu.Unlock()
		if cb != nil {
			cb(string(data))
		}
	case "52":
		t.dispatchOSC52(data)
	case "9":
		if n, ok := parseOSC9(data); ok {
			t.notify(n)
		}
	case "777":
		if n, ok := parseOSC777(data); ok {
			t.notify(n)
		}
	case "99":
		if n, ok := t.kittyNotify.add(data); ok {
			t.notify(n)
		}
	}
}

func (t *Terminal) notify(n Notification) {
	t.mu.Lock()
	cb := t.OnNotify
	t.mu.Unlock()
	if cb != nil {
		cb(n)
	}
}

// dispatchOSC52 handles OSC 52 (clipboard) bodies. After the "52;"
// prefix the body is "<selection>;<payload>":
//   - payload "?"  → GET: the app wants the current clipboard. We
//     reply by writing an OSC 52 set back to the PTY carrying the
//     base64 of ClipboardProvider()'s text.
//   - payload b64  → SET: decode + fire OnClipboardSet so the
//     clipboard gets written (local OS clipboard in PTY mode, or
//     shipped to clients in daemon mode).
//
// We ignore the selection field (c/p/s/...) and treat everything
// as the clipboard — matches what most terminals practically do.
func (t *Terminal) dispatchOSC52(data []byte) {
	semi := -1
	for i, b := range data {
		if b == ';' {
			semi = i
			break
		}
	}
	if semi < 0 {
		return
	}
	payload := string(data[semi+1:])

	if payload == "?" {
		// GET — reply with current clipboard as OSC 52 set.
		t.mu.Lock()
		provider := t.ClipboardProvider
		t.mu.Unlock()
		var cur string
		if provider != nil {
			cur = provider()
		}
		enc := base64.StdEncoding.EncodeToString([]byte(cur))
		// ESC ] 52 ; c ; <b64> BEL
		_, _ = t.ptmx.WriteString("\x1b]52;c;" + enc + "\x07")
		return
	}

	// SET — decode base64. Tolerate missing padding (some apps
	// emit unpadded). Empty/garbage decodes are ignored.
	dec, err := base64.StdEncoding.DecodeString(payload)
	if err != nil {
		if d2, e2 := base64.RawStdEncoding.DecodeString(payload); e2 == nil {
			dec = d2
		} else {
			return
		}
	}
	t.mu.Lock()
	cb := t.OnClipboardSet
	t.mu.Unlock()
	if cb != nil {
		cb(string(dec))
	}
}

// readEmu reads device responses from the SafeEmulator and writes them back to the PTY.
// A panic here closes only this tab rather than unwinding the
// process; there is no emulator state to reset on this side.
func (t *Terminal) readEmu() {
	defer func() {
		if r := recover(); r != nil {
			fmt.Fprintf(os.Stderr, "xerotty: terminal: device-response reader panicked; closing tab (child pid %d): %v\n%s",
				t.ChildPID(), r, debug.Stack())
			go t.Close()
		}
	}()
	buf := make([]byte, 4096)
	for {
		select {
		case <-t.done:
			return
		default:
		}

		n, err := t.Emu.Read(buf)
		// Discard close-time wakeups: Close() unblocks the Read above
		// by closing the input pipe, but the bytes (if any) are stale
		// and the ptmx is about to close — re-check done before
		// writing back so we don't push a response into a dying PTY.
		select {
		case <-t.done:
			return
		default:
		}
		if n > 0 {
			_, _ = t.ptmx.Write(buf[:n])
		}
		if err != nil {
			return
		}
	}
}

// GetCWD returns the current working directory of the shell process.
// Implementation is platform-specific (see terminal_linux.go / terminal_darwin.go).
func (t *Terminal) GetCWD() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	// Bail once closed: Close() sets t.closed (under t.mu) BEFORE it
	// closes the PTY, so checking it here under the same lock keeps us
	// from touching the process/fd as it's torn down.
	if t.closed {
		return ""
	}
	// The child pid lives in cmd for spawned terminals and in
	// adoptedProc for hot-upgrade-adopted ones — checking only cmd
	// made every tab's cwd read as empty after an upgrade.
	pid := 0
	switch {
	case t.cmd != nil && t.cmd.Process != nil:
		pid = t.cmd.Process.Pid
	case t.adoptedProc != nil:
		pid = t.adoptedProc.Pid
	}
	if pid <= 0 {
		return ""
	}
	return processCWD(pid)
}

// ForegroundProcessName returns the executable name of the PTY's
// current foreground process group leader — what shell users would
// think of as "the thing currently running in this tab" (vim, top,
// ssh, etc). iTerm2 and most modern terminals use this to populate
// the window title when the app doesn't emit OSC 0/2 itself.
//
// We get the foreground process group ID via TIOCGPGRP on the PTY
// master fd, then look up that PID's name via the platform-specific
// processName (ps on macOS, /proc/<pid>/comm on Linux).
//
// Returns "" if anything in the lookup fails — caller should fall
// back to OSC title or a default.
func (t *Terminal) ForegroundProcessName() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	// Bail once closed (see GetCWD): Close() marks t.closed under t.mu
	// before closing the PTY, so this guard prevents reading the ptmx
	// fd concurrently with its close (a -race-flagged data race).
	if t.closed || t.ptmx == nil {
		return ""
	}
	pgid, err := unix.IoctlGetInt(int(t.ptmx.Fd()), unix.TIOCGPGRP)
	if err != nil || pgid <= 0 {
		return ""
	}
	return processName(pgid)
}

// Paste sends text to the PTY, wrapping with bracketed-paste markers
// (ESC[200~ ... ESC[201~) when the application has enabled DECSET 2004.
// Use this for all clipboard paste paths so editors/shells that opted
// into bracketed paste cannot interpret pasted newlines as commands.
func (t *Terminal) Paste(text string) {
	defer t.beginInput()()
	_, _ = t.writePTY(t.PasteBytes(text))
}

// scrollbackCell holds serialized cell data for persistence.
type scrollbackCell struct {
	Content string
}

// SaveScrollback serializes the current scrollback buffer to a file.
func (t *Terminal) SaveScrollback(filePath string) error {
	// publishMu before mu, the order resize and ingest use: holding mu
	// alone while reading the emulator could deadlock against ingest,
	// whose Bell callback takes mu under the emulator lock.
	t.publishMu.Lock()
	defer t.publishMu.Unlock()
	t.mu.Lock()
	defer t.mu.Unlock()

	sbLen := t.Emu.ScrollbackLen()
	cols := t.Emu.Width()
	lines := make([][]scrollbackCell, sbLen)

	for row := 0; row < sbLen; row++ {
		line := make([]scrollbackCell, cols)
		for col := 0; col < cols; col++ {
			cell := t.Emu.ScrollbackCellAt(col, row)
			if cell != nil {
				line[col] = scrollbackCell{
					Content: cell.Content,
				}
			}
		}
		lines[row] = line
	}

	data, err := json.Marshal(lines)
	if err != nil {
		return err
	}

	dir := filepath.Dir(filePath)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}

	return os.WriteFile(filePath, data, 0600)
}

// LoadScrollback deserializes a scrollback buffer from a file.
// Note: This loads the data but does not restore it to the emulator
// (charmbracelet/x/vt does not provide an API to modify scrollback after creation).
// This is preserved for future use or alternative implementations.
func (t *Terminal) LoadScrollback(filePath string) ([][]scrollbackCell, error) {
	data, err := os.ReadFile(filePath)
	if err != nil {
		return nil, err
	}

	var lines [][]scrollbackCell
	if err := json.Unmarshal(data, &lines); err != nil {
		return nil, err
	}

	return lines, nil
}

// RenderGeneration implements renderer.EmulatorView / Source: a
// monotonic counter of draw-relevant content changes (PTY ingest,
// resize, scrollback clear). The renderer's cell-layer cache keys on
// it — equal generations promise an identical grid.
func (t *Terminal) RenderGeneration() uint64 { return t.renderGen.Load() }
