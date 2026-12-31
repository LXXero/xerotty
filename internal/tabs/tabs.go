// Package tabs manages terminal tabs.
package tabs

import (
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/LXXero/xerotty/internal/config"
	"github.com/LXXero/xerotty/internal/terminal"
)

// atomicBool aliases sync/atomic.Bool so the Tab struct comment
// can refer to it without importing noise elsewhere.
type atomicBool = atomic.Bool

// Tab represents a single terminal tab.
//
// Title is set by the OSC 0/2 escape sequence (most shells set it
// from their prompt, claude/vim/etc set it as their UI title). When
// no OSC has fired yet, DisplayTitle() falls back to the PTY's
// foreground process name (vim, top, ssh) so the title bar / tab bar
// shows what's actually running — matching iTerm2/Terminal.app
// behaviour for apps that don't emit OSC themselves.
type Tab struct {
	ID int
	// Host is the named remote host this tab's PTY lives on (from
	// cfg.Hosts). Empty for local tabs (in-process PTY or local
	// daemon). The GUI uses this to render a host badge in the
	// tab title so users know which machine each tab is on.
	Host string
	// Terminal is the abstraction over the tab's PTY+grid. Default
	// impl is *terminal.Terminal (in-process PTY); when the daemon
	// arc is wired up this is a daemon-backed source instead. The
	// GUI only ever talks through this interface.
	Terminal terminal.Source
	Dirty    bool
	Closed   bool

	// title is the OSC-set title, set from the PTY/daemon callback
	// goroutine and read from the render thread — guarded by
	// titleMu. Accessed via Title() / SetTitle().
	titleMu sync.RWMutex
	title   string

	// name is the user/agent-assigned label for LOCAL (pty) tabs —
	// top display priority, and unlike the OSC title it is never
	// auto-cleared by the app→shell stale-title logic (renames used
	// to ride the OSC slot and vim's exit could eat them). Daemon-
	// backed tabs do NOT use this: their assigned name lives
	// daemon-side and is read live through the namer interface in
	// titleBase, so all clients agree and renames survive
	// serve --upgrade.
	nameMu sync.RWMutex
	name   string

	// bellPending is set (off the render thread) when the tab's
	// terminal rang the bell while not focused; the tab bar
	// renders an urgency marker (●) and clears it on focus.
	// atomic so the cross-goroutine set/read is safe.
	bellPending atomicBool

	// foregroundCache + foregroundAt throttle the per-tab PTY-pgid +
	// processName lookup so we don't fork `ps` on macOS every frame.
	// The cache is invalidated after foregroundCacheTTL.
	foregroundCache string
	foregroundAt    time.Time

	// cfg is the manager's live config (nil in tests); read for
	// display options that Apply in prefs can change at any time.
	cfg *config.Config
}

const foregroundCacheTTL = 500 * time.Millisecond

// DisplayTitle returns the user-facing title for this tab — OSC-set
// title if the running app emitted one (priority), otherwise the
// foreground process name from the PTY (e.g. "vim", "top"), with a
// "shell" fallback when neither is available. Cached to throttle the
// foreground lookup (forks `ps` on macOS, cheap on Linux).
//
// Remote tabs (t.Host != "") get a "host: " prefix so the user can
// tell at a glance which machine the tab lives on.
func (t *Tab) DisplayTitle() string {
	return withHost(t.Host, t.titleBase())
}

func withHost(host, base string) string {
	if host != "" {
		return host + ": " + base
	}
	return base
}

// pickTitle is the tab bar's fallback chain once there is no assigned
// name: the OSC title, else the foreground process, else "shell".
func pickTitle(title, foreground string) string {
	if title != "" {
		return title
	}
	if foreground != "" {
		return foreground
	}
	return "shell"
}

// Label is the text the tab bar shows for a tab, built from plain
// values so the MCP servers can compute it off the render thread:
// the assigned name, else the OSC title, else the foreground process,
// with a "host: " prefix for remote tabs (host "" = local). Unlike
// DisplayTitle, it never carries a status glyph: none is stripped from
// the title (Claude Code's "✳ Claude Code" / spinner frames) and none
// is put in front of a name (status_glyph_on_named_tabs), so the label
// stays the same while the app works and an agent can name the tab to
// the user by it. The raw title in list_tabs keeps the glyph.
func Label(host, name, title, foreground string) string {
	if name != "" {
		return withHost(host, name)
	}
	return withHost(host, pickTitle(StripStatusGlyphs(title), foreground))
}

// TrimHost removes the prefix Label puts on a remote tab's label.
// false when label doesn't start with host's prefix. host "" (a local
// tab) has none, so the label comes back unchanged.
func TrimHost(host, label string) (string, bool) {
	return strings.CutPrefix(label, withHost(host, ""))
}

// StaleTitle reports whether the program title was left behind by an
// app that has exited: the foreground went from an app (prev) back to
// a SHELL (now). An OSC title belongs to the process that set it, and a
// shell with no title precmd never overrides e.g. vim's "Thanks for
// flying Vim!", which would otherwise stick forever. Gated on app→shell
// specifically: don't clear a shell's own title on the first poll
// (prev ""), and don't clobber an app's fresh title when ENTERING it.
//
// Whoever owns the title applies this: the daemon for its tabs, Tab
// for in-process ones and for daemons too old to do it.
func StaleTitle(prev, now string) bool {
	return prev != "" && !isShellProcess(prev) && isShellProcess(now)
}

// StripStatusGlyphs removes leading status symbols (✳ ◐ ⠂ ● · and the
// like: Unicode "other symbol" runes plus middle dot and bullet) and
// the spaces around them from a title. A title that is only glyphs
// becomes "".
func StripStatusGlyphs(s string) string {
	return strings.TrimLeftFunc(s, func(r rune) bool {
		return unicode.Is(unicode.So, r) || unicode.IsSpace(r) ||
			unicode.Is(unicode.Mn, r) || // variation selectors (U+FE0F)
			r == '·' || r == '•'
	})
}

// StatusGlyphs returns the leading status symbols of a title, the
// part StripStatusGlyphs removes, without surrounding spaces:
// "✳ Claude Code" → "✳". "" when the title starts with none.
func StatusGlyphs(s string) string {
	return strings.TrimSpace(s[:len(s)-len(StripStatusGlyphs(s))])
}

// Program states a title's status glyph can signal (GlyphState).
const (
	GlyphWorking = "working"
	GlyphIdle    = "idle"
)

// GlyphState classifies a status glyph string (StatusGlyphs) by its
// first symbol. Known conventions, checked against the programs:
//   - Claude Code: a spinner while working (braille frames such as
//     ⠂ ⠐, or ◐ ◓ ◑ ◒), ✳ when idle.
//   - Codex: braille spinner frames (⠋ ⠙ ⠹ ⠸ ⠼ ⠴ ⠦ ⠧ ⠇ ⠏, the frame
//     sometimes doubled: "⠹ ⠹ | project") while working. When idle
//     it sets a title with no glyph at all ("project" or
//     "<thread> | project"), so its idle state shows up as the glyph
//     going away, which this function reports as "".
//
// Any braille pattern counts as a spinner frame. Unknown glyphs
// return "" so callers pass them through unclassified.
func GlyphState(glyph string) string {
	r, _ := utf8.DecodeRuneInString(glyph)
	switch {
	case r >= 0x2800 && r <= 0x28FF: // Braille Patterns block
		return GlyphWorking
	case r == '◐' || r == '◓' || r == '◑' || r == '◒':
		return GlyphWorking
	case r == '✳':
		return GlyphIdle
	}
	return ""
}

// Name returns the assigned label for a local tab ("" = none).
func (t *Tab) Name() string {
	t.nameMu.RLock()
	defer t.nameMu.RUnlock()
	return t.name
}

// SetName assigns a local tab's label (rename dialog). Daemon-backed
// tabs rename via daemonsource.Source.Rename instead.
func (t *Tab) SetName(n string) {
	t.nameMu.Lock()
	t.name = n
	t.nameMu.Unlock()
}

// namer is implemented by daemon-backed sources: the assigned label
// (MCP name / rename) mirrored from the daemon. Reading it live here
// means renames from OTHER clients show up with no sync plumbing.
type namer interface{ Name() string }

// staleTitleDropper is implemented by daemon-backed sources: whether
// the connected daemon applies StaleTitle itself.
type staleTitleDropper interface{ DropsStaleTitle() bool }

// AssignedName resolves the tab's label: the daemon-authoritative
// name for daemon-backed tabs, the local name for pty tabs. "" when
// unnamed.
func (t *Tab) AssignedName() string {
	if n, ok := t.Terminal.(namer); ok {
		return n.Name()
	}
	return t.Name()
}

// Title returns the OSC-set title (thread-safe).
func (t *Tab) Title() string {
	t.titleMu.RLock()
	defer t.titleMu.RUnlock()
	return t.title
}

// SetTitle sets the OSC-set title (thread-safe; called from the
// PTY/daemon title callback on a non-render goroutine).
func (t *Tab) SetTitle(s string) {
	t.titleMu.Lock()
	t.title = s
	t.titleMu.Unlock()
}

// BellPending reports whether the tab beeped while unfocused.
func (t *Tab) BellPending() bool { return t.bellPending.Load() }

// SetBellPending sets/clears the bell-urgency flag.
func (t *Tab) SetBellPending(b bool) { t.bellPending.Store(b) }

func (t *Tab) titleBase() string {
	// An assigned label beats everything — it's the one the user or
	// an agent chose on purpose. The title's status glyph can still
	// ride in front of it, so a named Claude tab shows ✳/◐.
	if n := t.AssignedName(); n != "" {
		if t.cfg == nil || !t.cfg.Tabs.StatusGlyphOnNamedTabs {
			return n
		}
		t.refreshForeground()
		if g := StatusGlyphs(t.Title()); g != "" {
			return g + " " + n
		}
		return n
	}
	t.refreshForeground()
	return pickTitle(t.Title(), t.foregroundCache)
}

// refreshForeground updates the cached foreground process name
// (throttled), clearing the OSC title when an app exits back to the
// shell. Runs BEFORE the title is read so a stale title is gone first.
func (t *Tab) refreshForeground() {
	if time.Since(t.foregroundAt) > foregroundCacheTTL && t.Terminal != nil {
		fg := t.Terminal.ForegroundProcessName()
		// A daemon that applies the rule itself has already sent the
		// result. Applying it again here, on a mirror that lags, could
		// drop the title the shell set since and leave the tab bar
		// disagreeing with the label the daemon compares.
		d, ok := t.Terminal.(staleTitleDropper)
		if !(ok && d.DropsStaleTitle()) && StaleTitle(t.foregroundCache, fg) {
			t.SetTitle("")
		}
		t.foregroundCache = fg
		t.foregroundAt = time.Now()
	}
}

// Manager manages the set of open tabs.
type Manager struct {
	Tabs      []*Tab
	ActiveIdx int
	NextID    int
	cfg       *config.Config

	// SourceFactory builds a terminal.Source for a new tab. When
	// nil (the default), NewTab spawns an in-process *terminal.Terminal.
	// The GUI sets this to a daemon-backed factory when the user
	// configured tab_source = "daemon" so all new tabs go through
	// the daemon connection instead.
	SourceFactory func(cols, rows int, cwd string, launch *terminal.LaunchCmd) (terminal.Source, error)

	// ClipboardSetFn / ClipboardGetFn inject OS-clipboard access
	// into each new/adopted tab's source for OSC 52. The tabs
	// package can't import the SDL-backed clipboard directly
	// (cgo), so the app sets these. nil → OSC 52 clipboard sync
	// is disabled for that direction.
	ClipboardSetFn func(string)
	ClipboardGetFn func() string
}

// NewManager creates a new tab manager.
func NewManager(cfg *config.Config) *Manager {
	return &Manager{
		cfg:    cfg,
		NextID: 1,
	}
}

// RemoveTab pulls a tab out of the manager without closing its
// terminal — used by drag-between-windows to detach a tab so a
// different Manager can AdoptTab it. Returns the removed *Tab (or
// nil on out-of-range). Adjusts ActiveIdx so the active tab stays
// the same (or shifts to a neighbor if the removed tab was active).
func (m *Manager) RemoveTab(idx int) *Tab {
	if idx < 0 || idx >= len(m.Tabs) {
		return nil
	}
	tab := m.Tabs[idx]
	m.Tabs = append(m.Tabs[:idx], m.Tabs[idx+1:]...)
	if len(m.Tabs) == 0 {
		m.ActiveIdx = 0
	} else if m.ActiveIdx >= len(m.Tabs) {
		m.ActiveIdx = len(m.Tabs) - 1
	} else if idx < m.ActiveIdx {
		m.ActiveIdx--
	}
	return tab
}

// AdoptTab takes ownership of an already-running Source, wrapping
// it in a new Tab entry at the end of this manager's list and
// switching focus to it. The Source's existing PTY/connection +
// goroutines keep running; only the tab-list ownership changes.
//
// Re-installs the OSC-title callback so the new Tab's Title field
// keeps updating. Without this, adopted tabs (cross-window drag,
// daemon reattach, remote tab reattach) lose title updates — the
// old callback still points at the previous (now-dead) tab struct.
//
// Used by drag-between-windows after the source Manager
// RemoveTab'd the entry, and by daemon-source reattach paths.
func (m *Manager) AdoptTab(term terminal.Source) *Tab {
	tab := &Tab{
		ID:       m.NextID,
		Terminal: term,
		cfg:      m.cfg,
	}
	m.NextID++
	m.Tabs = append(m.Tabs, tab)
	m.ActiveIdx = len(m.Tabs) - 1
	term.SetOnTitle(func(title string) {
		tab.SetTitle(title)
	})
	term.SetOnBell(func() {
		tab.SetBellPending(true)
	})
	m.installClipboardHooks(term)
	return tab
}

// installClipboardHooks wires the source's OSC 52 clipboard
// callbacks to the manager's injected OS-clipboard funcs (set by
// the app). No-op when the app didn't provide them.
func (m *Manager) installClipboardHooks(term terminal.Source) {
	if m.ClipboardSetFn != nil {
		term.SetOnClipboardSet(m.ClipboardSetFn)
	}
	if m.ClipboardGetFn != nil {
		term.SetClipboardProvider(m.ClipboardGetFn)
	}
}

// MoveTab reorders the tabs slice: removes the tab currently at
// index `from` and inserts it at `to`. Keeps ActiveIdx pointing at
// the same Tab (its slice position shifts based on the move). Used
// by drag-to-reorder in the tab bar. No-op on out-of-range or
// no-change moves.
func (m *Manager) MoveTab(from, to int) {
	n := len(m.Tabs)
	if from < 0 || from >= n || to < 0 || to >= n || from == to {
		return
	}
	active := m.Tabs[m.ActiveIdx]
	tab := m.Tabs[from]
	// Remove from current position.
	m.Tabs = append(m.Tabs[:from], m.Tabs[from+1:]...)
	// Insert at target position (which may need adjusting if the
	// removal shifted the indices, but `to` is the user-visible
	// target slot — interpret as "I want the dragged tab to end up
	// at slice index `to` in the final order").
	if to > len(m.Tabs) {
		to = len(m.Tabs)
	}
	m.Tabs = append(m.Tabs[:to], append([]*Tab{tab}, m.Tabs[to:]...)...)
	// Re-resolve ActiveIdx so the same Tab stays selected after move.
	for i, t := range m.Tabs {
		if t == active {
			m.ActiveIdx = i
			break
		}
	}
}

// NewTab creates a new tab with a fresh terminal. cwd is the starting
// directory for the shell; pass "" to inherit xerotty's CWD. Callers
// thread the parent tab's CWD when cfg.Tabs.InheritCWD is set so
// "New Tab" opens in the same directory the user was already in.
//
// If m.SourceFactory is set (daemon-backed mode) the new tab's
// source comes from there instead of an in-process PTY.
func (m *Manager) NewTab(cols, rows int, cwd string) (*Tab, error) {
	return m.NewTabCmd(cols, rows, cwd, nil)
}

// NewTabCmd is NewTab with an optional command override (the `-e`/`-x`
// launch feature): the new tab runs that program instead of the shell.
// nil launch is the normal shell tab.
func (m *Manager) NewTabCmd(cols, rows int, cwd string, launch *terminal.LaunchCmd) (*Tab, error) {
	var term terminal.Source
	var err error
	if m.SourceFactory != nil {
		term, err = m.SourceFactory(cols, rows, cwd, launch)
	} else {
		term, err = terminal.NewWithCmd(m.cfg, cols, rows, cwd, launch)
	}
	if err != nil {
		return nil, err
	}

	tab := &Tab{
		ID:       m.NextID,
		Terminal: term,
		cfg:      m.cfg,
		// Title intentionally left empty — DisplayTitle() falls back
		// to the foreground process name (or "shell" if even that
		// lookup fails) until the app emits an OSC 0/2 title.
	}
	term.SetOnTitle(func(title string) {
		tab.SetTitle(title)
	})
	term.SetOnBell(func() {
		tab.SetBellPending(true)
	})
	m.installClipboardHooks(term)
	m.NextID++
	m.Tabs = append(m.Tabs, tab)
	m.ActiveIdx = len(m.Tabs) - 1
	return tab, nil
}

// CloseTab closes the tab at the given index. Removal goes through
// RemoveTab so closing a tab BEFORE the active one (another client or
// an MCP agent closing it) keeps the user on the same tab instead of
// sliding them one tab to the right.
func (m *Manager) CloseTab(idx int) {
	if tab := m.RemoveTab(idx); tab != nil {
		tab.Terminal.Close()
	}
}

// CloseActive closes the currently active tab.
func (m *Manager) CloseActive() {
	m.CloseTab(m.ActiveIdx)
}

// Active returns the currently active tab, or nil if none.
func (m *Manager) Active() *Tab {
	if m.ActiveIdx < 0 || m.ActiveIdx >= len(m.Tabs) {
		return nil
	}
	return m.Tabs[m.ActiveIdx]
}

// Next switches to the next tab (clamped, no wrap).
func (m *Manager) Next() {
	if m.ActiveIdx < len(m.Tabs)-1 {
		m.ActiveIdx++
	}
}

// Prev switches to the previous tab (clamped, no wrap).
func (m *Manager) Prev() {
	if m.ActiveIdx > 0 {
		m.ActiveIdx--
	}
}

// GoTo switches to tab number n (1-indexed).
func (m *Manager) GoTo(n int) {
	idx := n - 1
	if idx >= 0 && idx < len(m.Tabs) {
		m.ActiveIdx = idx
	}
}

// SetTitle sets the title of the active tab.
func (m *Manager) SetTitle(title string) {
	if tab := m.Active(); tab != nil {
		tab.SetTitle(title)
	}
}

// Count returns the number of open tabs.
func (m *Manager) Count() int {
	return len(m.Tabs)
}

// DrainData drains data notifications from all tabs, marking dirty ones.
func (m *Manager) DrainData() {
	for _, tab := range m.Tabs {
		select {
		case <-tab.Terminal.DataChan():
			tab.Dirty = true
		default:
		}
	}
}

// CheckClosed checks for tabs whose child processes have exited.
func (m *Manager) CheckClosed() {
	for _, tab := range m.Tabs {
		if !tab.Closed && tab.Terminal.IsClosed() {
			tab.Closed = true
		}
	}
}

// isShellProcess reports whether name looks like an interactive shell
// — used to detect "an app exited back to the shell" so a stale OSC
// title set by the app (e.g. vim's farewell) can be dropped. Matches
// the bare executable name (ForegroundProcessName returns comm, not a
// path), tolerating the leading-dash login-shell form (e.g. "-zsh").
func isShellProcess(name string) bool {
	switch strings.TrimPrefix(name, "-") {
	case "zsh", "bash", "sh", "dash", "fish", "ksh", "tcsh", "csh", "nu", "elvish", "xonsh", "ash", "mksh":
		return true
	}
	return false
}
