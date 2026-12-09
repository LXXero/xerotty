# Mobile Plan: a xerotty phone client

Status: DESIGN (nothing implemented). A living document: edit it as
decisions are made, and keep every claim about the existing code tied
to a `file:line` citation that still holds.

The app itself will be a **new Flutter repository**, created later. It
targets iOS first and Android after. Nothing in this repository's Go
code changes for the first version; where the phone needs something the
daemon cannot do today, it is listed under [Open questions](#9-open-questions)
as a protocol requirement.

Citations are relative to the xerotty repository root unless noted.

---

## 1. Goals and non-goals

### Goals for the first version

1. Connect to **one host** over SSH and attach to its running xerotty
   daemon.
2. **List the tabs** of the attached session.
3. **View one tab** and **type into it**.
4. **Scrollback**: scroll up through the tab's history.
5. **Reconnect after backgrounding**: when iOS suspends the app and the
   connection dies, reattach on return and show the same tabs.

### Non-goals for the first version

- More than one host at a time (the desktop GUI aggregates several;
  the phone does not need to yet).
- Creating, closing, renaming or moving tabs and windows. The messages
  exist (`internal/protocol/messages.go:107-117`, `:159`), but the
  first version only reads the topology.
- Image paste (`MsgInputImage`/`MsgInputImageChunk`,
  `internal/protocol/messages.go:122-124`), propose-mode approvals
  (`:136`, `:139`), the clients list and kick (`:155-157`).
- Mouse reporting to applications.
- A terminal emulator on the phone (see [2.3](#23-grid-rendering)).

---

## 2. Architecture

### 2.1 Transport

The desktop GUI reaches a remote daemon by running
`ssh -T -- <dest> xerotty serve --stdio` and speaking the wire protocol
over the SSH channel's stdin and stdout
(`internal/clientproto/ssh.go:45-62`, argument list at `:65-88`). It
adds `ServerAliveInterval=10` and `ServerAliveCountMax=3` so a dead path
is noticed in about 30 seconds (`internal/clientproto/ssh.go:70-80`),
and `-T` so no pseudo-terminal translates the binary frames
(`internal/clientproto/ssh.go:81-87`).

On the remote side, `serve --stdio` is a **bridge**: it connects to the
host's persistent daemon socket (starting a daemon if none is running)
and copies bytes between stdin/stdout and that socket
(`internal/runner/serve.go:50`, `:109-121`). So the phone sees the
**same session and tabs** as the desktop, and tabs outlive the phone's
connection. (`--stdio-ephemeral` is the old one-client, in-process mode
and is not what the phone wants: `internal/runner/serve.go:52-53`,
`:96-107`.)

The phone has no `ssh(1)` to spawn, so the app embeds an SSH client
library, **dartssh2**, opens one session channel without a PTY, execs
`xerotty serve --stdio` on it (the same default command line,
`internal/clientproto/ssh.go:66-68`), and treats the channel's
stdout/stdin as the framed byte stream. **No new daemon listener and no
new authentication path**: the phone is one more SSH client of the
host, like the desktop GUI's remote attach.

Use dartssh2 key authentication and wire its `onVerifyHostKey` callback
to the pinned-host-key policy in [section 7](#7-security); do not leave
the callback unset. See the package
[documentation](https://pub.dev/packages/dartssh2) for the SSH API.
These are phone implementation choices, not existing Go code.

### 2.2 Framing and handshake

Every frame is `[u32 length, big-endian][u8 message type][msgpack body]`;
the length counts the type byte plus the body, and a frame larger than
16 MiB is refused (`internal/protocol/codec.go:12-22`,
`:67-80`). Bodies are msgpack generated with `tinylib/msgp`
(`docs/DAEMON_PLAN.md:237`). Struct fields carry explicit msgpack keys
(for example `Cell` uses `c`, `s`, `w`, `fg`, `bg`, `l`:
`internal/protocol/messages.go:528-535`), so a Dart client encodes and
decodes maps with those keys.

The first frame must be `Hello`; the daemon accepts a version in
`[MinProtocolVersion, ProtocolVersion]` and otherwise answers `Error`
and closes (`internal/daemon/conn.go:622-639`). Today that range is 10
to 11 (`internal/protocol/messages.go:80`, `:85`). The phone should
speak 11, which sends scrollback rows without trailing blank cells
(`internal/protocol/messages.go:70-79`); a column past a short row's end
is blank.

`Hello.ClientID` is free-form (`internal/protocol/messages.go:170-174`)
and the daemon records it as the connection's client id
(`internal/daemon/conn.go:640-645`); the phone should send something
recognizable such as `xerotty-ios-<device name>`.

After `HelloAck`, the phone sends `Attach` with an empty session name
(the default session, `internal/protocol/messages.go:189-197`,
`internal/daemon/conn.go:978-983`). The daemon answers `Attached`
(windows, tabs, focused tab, topology revision, daemon instance id:
`internal/protocol/messages.go:204-222`) and then **subscribes the
connection to every tab in the session**, one publish loop per tab
(`internal/daemon/conn.go:1012-1019`). Each new subscription ships up to
5000 recent scrollback rows (`internal/daemon/conn.go:1608-1617`,
`:1643-1652`).

### 2.3 Grid rendering

**The phone does not need a terminal emulator.** The daemon runs the
emulator and sends finished cell grids, not PTY bytes:

- `CellFull` is the whole visible grid of a tab, rows top to bottom
  (`internal/protocol/messages.go:552-560`). It is sent on first paint
  and whenever the grid's dimensions change
  (`internal/daemon/conn.go:1886-1902`).
- `CellDiff` carries only the cells that changed since the last frame,
  each with its row and column (`internal/protocol/messages.go:537-550`,
  `internal/daemon/conn.go:1903-1911`).
- `Cursor` gives position, visibility, shape and blink
  (`internal/protocol/messages.go:562-580`).
- `ScrollbackAppend` ships rows that scrolled off the top, with their
  absolute index and the daemon's total scrollback depth
  (`internal/protocol/messages.go:675-699`).

Cell frames are droppable: if the connection's queue is full the daemon
skips the frame and sends a fresh `CellFull` or a larger diff next time,
so the client never has to handle a gap in diffs
(`internal/daemon/conn.go:1889-1892`, `:1906-1907`).

The phone keeps, per tab: the current grid (applying `CellFull` and
`CellDiff`), the cursor, and a window of scrollback rows. Rendering is
drawing that grid with a Flutter `CustomPainter` and a monospace font
([section 8](#8-rendering)); no VT parser is added to the phone.

### 2.4 Protocol subset the phone uses

**Sent by the phone**

| Message | ID | Purpose |
|---|---|---|
| `Hello` | 1 | version and client id (`messages.go:100`, struct `:170`) |
| `Attach` | 3 | attach to the default session (`:102`, `:194`) |
| `Detach` | 5 | clean leave (`:104`, `:253`) |
| `TabFocus` | 12 | see the note below (`:109`, `:307`) |
| `Resize` | 20 | fit mode only ([section 3](#3-display-modes)) (`:119`, `:396`) |
| `InputBytes` | 21 | keystrokes and key sequences (`:120`, `:405`) |
| `InputPaste` | 22 | pasted and dictated text (`:121`, `:414`) |
| `ScrollbackRequest` | 45 | fetch older rows by absolute index (`:146`, `:706`) |
| `SearchRequest` | 47 | later: search full scrollback on the daemon (`:148`, `:735`) |
| `Ping` / `Pong` | 43 / 44 | heartbeat (`:143-144`, `:788-795`) |

`TabFocus` sets the **session-wide** focused tab
(`internal/daemon/conn.go:708-716`, `internal/daemon/session.go:849-857`),
the value the session snapshot puts in `Attached.FocusedTabID` and
`TopologyChanged` for every client (`internal/daemon/session.go:782`,
`internal/protocol/messages.go:208`). The phone should therefore **not**
send it just because the user switched tabs on the phone; see
[Open questions](#9-open-questions).

**Received by the phone**

| Message | ID | Use |
|---|---|---|
| `HelloAck` | 2 | server version, host name for display (`:101`, `:183`) |
| `Attached` | 4 | initial topology snapshot (`:103`, `:204`) |
| `Error` | 6 | handshake or request failure (`:105`, `:264`) |
| `TopologyChanged` | 42 | full topology on any structural change, revision-gated (`:141`, `:775`) |
| `CellFull` / `CellDiff` | 30 / 31 | the grid (`:127-128`) |
| `Cursor` | 32 | cursor (`:129`) |
| `Title` | 33 | OSC title (`:130`) |
| `Bell` | 34 | haptic tap (`:131`) |
| `ChildExit` | 35 | the tab's shell exited (`:132`, `:596`) |
| `TabState` | 36 | cwd, foreground process, cursor-key mode, alt screen, bracketed paste (`:133`, `:614`) |
| `ScrollbackAppend` / `ScrollbackCleared` | 37 / 38 | scrollback (`:134-135`) |
| `ScrollbackRange` | 46 | reply to `ScrollbackRequest` (`:147`, `:721`) |
| `ClipboardSet` | 26 | an application set the clipboard via OSC 52 (`:125`, `:491`) |
| `Ping` / `Pong` | 43 / 44 | heartbeat |

Any other message type is ignored by the phone.

### 2.5 Heartbeat

The daemon pings every 5 seconds and reaps a client only when both its
writes and its pongs have been stale for 18 seconds
(`internal/daemon/conn.go:104-111`; `Ping` echoes a nonce,
`internal/protocol/messages.go:783-795`). The phone must answer `Ping`
with `Pong` promptly while in the foreground.

### 2.6 Reconnect state

iOS suspends a backgrounded app, so its SSH channel dies and the daemon
reaps the connection after about 18 seconds. Tabs survive because the
host daemon outlives the connection ([2.1](#21-transport)).

The desktop client's reconnect is the model
(`internal/daemonsource/hub.go:1119-1181`): hold the last frame on
screen, drop input while disconnected, redial with backoff from 500 ms
to a 5 s cap and never give up on its own, then rebuild topology from
the new `Attached` without revision-gating it
(`internal/daemonsource/hub.go:1214-1223`).

The phone keeps across a reconnect:

- the host and SSH settings,
- the selected tab id and display mode,
- the scroll position, as an absolute scrollback index,
- the last daemon `InstanceID` (`internal/protocol/messages.go:214-221`).

On reattach, a changed `InstanceID` means the daemon restarted and tab
ids may have been reused, so the selected tab is matched by name or
dropped rather than trusted by id. The fresh subscriptions resend
`CellFull` and the recent scrollback ([2.2](#22-framing-and-handshake)),
so the phone discards its grids and repaints from them.

---

## 3. Display modes

A tab has one PTY, so one grid size, however many clients view it.

### 3.1 How the daemon picks the size today

- Each client's subscription to a tab records that client's desired
  size and a claim stamp (`resizeSeq`); a desired size of 0 means
  "never resized" and does not constrain
  (`internal/daemon/conn.go:515-531`).
- The grid takes the desired size of the client with the **highest
  claim stamp** among clients that have a non-zero desired size. If no
  client has one, the grid is left as it is
  (`internal/daemon/daemon.go:560-597`). The other clients letterbox.
  Exception after a daemon handoff: a tab can carry an owner stamp
  (`sizeOwnerSeq`), which counts as owned before any client reports a
  size (`internal/daemon/daemon.go:512-525`). Reconciliation preserves
  the carried grid while that stamp is newer than the best attached
  claimant (`internal/daemon/daemon.go:598-602`). A first size report
  therefore does not take ownership in that case either; a genuine
  subsequent resize or input with a reported size claims it normally.
- A client **claims** (gets a new stamp) when:
  - it sends a `Resize` whose size differs from its previous one, except
    for its **first** size report on that subscription while another
    client already owns the tab: that report records the size but takes
    no stamp (`internal/daemon/conn.go:1157-1186`);
  - it sends keyboard input (`InputBytes`) or a paste (`InputPaste`)
    while it has a non-zero desired size and is not already the newest
    claimant (`internal/daemon/conn.go:1216-1227`,
    `:1369-1402`). Mouse reports do not claim
    (`internal/daemon/conn.go:1303-1311`).
- A client with **no** desired size never claims by typing: the claim
  path returns early when the desired size is 0
  (`internal/daemon/conn.go:1389-1393`).
- When a client unsubscribes or detaches, the tab is reconciled again
  and the next-newest claimant takes over
  (`internal/daemon/conn.go:1659-1699`).
- Shrinking waits until the requested size has held for 150 ms; growing
  is immediate (`internal/daemon/daemon.go:92-97`, `:616-630`).
  Dimensions are clamped to 1..2000 (`internal/daemon/session.go:122-134`,
  `internal/daemon/daemon.go:604-605`).

### 3.2 Pan/zoom mode (default)

The phone views the tab at whatever size it is now, normally the
desktop's, and **never claims it**.

- The phone **never sends `Resize`** for the tab. Its desired size stays
  0, so it does not constrain the grid, and **typing and pasting do not
  claim the size either** (the early return at
  `internal/daemon/conn.go:1389-1393`). The desktop is never resized by
  phone input in this mode.
- The phone renders the grid it receives (dimensions come in every
  `CellFull`, `internal/protocol/messages.go:555-560`) into a canvas the
  user can pinch-zoom and pan, like any phone image or web page.
- Follow the cursor: when new output arrives or the user types, pan so
  the cursor cell is visible, unless the user has panned away by hand in
  the last few seconds.
- Default zoom fits the grid's width to the screen; double-tap toggles
  between fit-width and 1:1 cells at the user's font size.

### 3.3 Fit mode

The phone resizes the tab to its own screen and claims the size, so
desktop clients letterbox until someone resizes or types there.

Transitions with the current protocol:

1. **Entering fit mode, nobody owns the tab.** The phone sends
   `Resize(cols, rows)` computed from its screen and font. Because no
   client owns the tab, even this first report takes a stamp, and the
   grid takes the phone's size (`internal/daemon/conn.go:1170-1180`).
2. **Entering fit mode while another client owns the tab** (the usual
   case: the desktop). The phone's first `Resize` on this subscription
   **records its size but does not claim**
   (`internal/daemon/conn.go:1157-1164`, `:1173-1180`), so the grid stays
   at the desktop's size. The phone claims the grid when the user then
   **types or pastes** (`internal/daemon/conn.go:1369-1402`). Until then
   the phone shows the desktop-sized grid letterboxed or in pan/zoom,
   with a "fit applies when you type" hint. Claiming at the moment fit
   mode is chosen, without typing, has no message today; see
   [Open questions](#9-open-questions).
3. **Input-driven claims.** In fit mode every keystroke or paste after
   another client has claimed takes the size back for the phone
   (`internal/daemon/conn.go:1391-1401`). The same rule lets the desktop
   take it back by typing there. This is the existing "most recent
   machine you typed on wins" behaviour, not a phone special case.
4. **Rotation in fit mode.** Rotation changes the phone's cols and rows;
   the phone sends a new `Resize`. Because the size differs from its
   previous report, this claims (`internal/daemon/conn.go:1174-1180`).
   Landscape to portrait narrows the grid, which is a shrink and lands
   after the 150 ms settle (`internal/daemon/daemon.go:616-630`).
   The phone should debounce rotation and keyboard show/hide so it does
   not send several sizes during the animation.
5. **Software keyboard shown or hidden in fit mode.** Rows change, so
   this is a resize exactly like rotation. To avoid resizing the
   desktop every time the keyboard opens, the default is to size rows
   to the screen **with the keyboard shown** while typing is the expected
   use, and leave the size alone when the keyboard hides. This is a
   phone-side choice and needs no protocol change.
6. **Returning to pan/zoom from fit mode.** The phone must stop
   constraining the grid and stop claiming on input. The current code
   would treat `Resize(0, 0)` as clearing: `handleResize` stores the
   requested size without validating it
   (`internal/daemon/conn.go:1137-1186`), a desired size of 0 is skipped
   when picking the owner (`internal/daemon/daemon.go:587-589`), and the
   input claim path returns early at 0
   (`internal/daemon/conn.go:1389-1393`). The grid would then go back to
   the newest remaining claimant, normally the desktop. This is a
   reading of the code, not a documented or tested contract, so the
   first version must not rely on it until it is one; see
   [Open questions](#9-open-questions). The fallback that works today is
   to **detach and reattach**: detaching drops all of the connection's
   subscriptions and reconciles each tab
   (`internal/daemon/conn.go:691-695`, `:1677-1699`), and a reattach
   resubscribes with desired size 0
   (`internal/daemon/conn.go:1012-1019`, `:1648-1653`). It repaints every
   tab, so it is a stopgap. This resets size reports for **all tabs**,
   including other tabs the phone left in fit mode. Treat the operation
   as a session reconnect: pause input, rebuild from `Attached`, and
   resend the desired size for every surviving tab still in fit mode;
   send no size for tabs in pan/zoom. Those first reports obey transition
   2 and do not automatically regain ownership from a desktop. Do not
   replay old keystrokes or send synthetic input to reclaim the sizes.
7. **After a reconnect.** A new connection's subscriptions start at
   desired size 0. In pan/zoom nothing is sent. For every surviving tab
   remembered in fit mode, the phone sends its size again, including
   tabs not currently viewed; as in transition 2 this does not take the grid
   from the desktop until the phone types. After a daemon handoff, a
   carried owner stamp likewise preserves the old grid even if no
   desktop is currently attached ([3.1](#31-how-the-daemon-picks-the-size-today)).
   This matches the daemon's
   stated reason for the rule: a client whose connection cycles must
   not steal the grid with nobody at the keyboard
   (`internal/daemon/conn.go:1157-1164`).

### 3.4 Rotation and mode switching

- **Pan/zoom**: rotation only changes the viewport. Nothing is sent.
  Keep the zoom level and keep the cursor or the user's pan anchor in
  view.
- **Fit**: rotation is a resize (transition 4).
- **Switching modes**: a toolbar toggle, per tab, remembered across
  reconnects. Pan/zoom to fit is transition 1 or 2; fit to pan/zoom is
  transition 6.
- Default to pan/zoom. Fit is a deliberate choice for "extensive phone
  work", because it reflows the desktop's view of the tab.

---

## 4. Tabs list

Like a phone browser's tab switcher: a full-screen list or grid of
cards, one per tab, tap to open.

- The list comes from `Attached.Tabs` at attach and from each
  `TopologyChanged` after it (`internal/protocol/messages.go:204-213`,
  `:763-781`). Apply a `TopologyChanged` only when its `Revision` is
  greater than the last one applied (`internal/protocol/messages.go:770-774`).
- Each card shows:
  - the label: initially `TabInfo.Name` if set, else `Title`
    (`internal/protocol/messages.go:241-249`). Update both from
    `TabState.Name` and `TabState.Title`, including empty values
    (`internal/protocol/messages.go:624-633`). The daemon sends title
    and rename updates through `TabState`
    (`internal/daemon/conn.go:1796-1847`); do not wait for a structural
    `TopologyChanged` or a separate `Title` frame;
  - from `TabState`: the working directory and foreground process
    (`internal/protocol/messages.go:614-617`) and time since last output
    (`:635-644`);
  - optionally a small thumbnail of the tab's last grid, which the phone
    already has because it is subscribed to every tab
    ([2.2](#22-framing-and-handshake)).
- Order follows the windows' `TabIDs` (tab-bar order,
  `internal/protocol/messages.go:224-237`), window by window, so the list
  matches the desktop's tab bars.
- A tab whose shell exited (`ChildExit`) stays in the list until closed
  elsewhere (`internal/protocol/messages.go:593-599`).
- Creating and closing tabs from the phone is later work (non-goal).

---

## 5. Input

### 5.1 Keystrokes and key sequences: `InputBytes`

`InputBytes` carries bytes the client has already translated into what
the PTY expects (`internal/protocol/messages.go:402-408`). The desktop
does that translation in `internal/input` (for example arrow keys send
`ESC O` instead of `ESC [` in application cursor mode:
`internal/input/input.go:615-621`), driven by ImGui key state
(`internal/input/input.go:125-128`); the phone needs its own translation
table in Dart.

- Track `TabState.AppCursorMode` per tab
  (`internal/protocol/messages.go:618`): arrows send `ESC O A` style
  sequences when it is on, `ESC [ A` when off.
- The software keyboard's text goes out as UTF-8 bytes in `InputBytes`.

### 5.2 Extra key bar

A row above the software keyboard, scrollable, with:

- **Ctrl** and **Alt** as sticky modifiers (tap once for the next key,
  double-tap to lock). Ctrl+letter sends the control byte; Alt sends
  `ESC` before the key.
- **Esc**, **Tab**, **arrows** (and a swipe pad for repeated arrows),
  **Home/End**, **PgUp/PgDn**, `|`, `~`, `/`, `-`.
- A key for the user's saved sequences ([section 6](#6-terminal-tuned-voice-input)).

Each key sends `InputBytes`. A deliberate multi-key sequence (for
example Ctrl-C then `!!` Enter) is sent as `InputBytes` too, as the
exact bytes, never as a paste, because a paste would be wrapped in
bracketed-paste markers and an application would not treat it as keys.

### 5.3 Paste: `InputPaste`

Pasted text goes in `InputPaste`, never `InputBytes`. The daemon routes
it through `Terminal.Paste`, which wraps it in `CSI 200~`/`CSI 201~`
when the application has enabled bracketed paste
(`internal/daemon/conn.go:1404-1411`; message
`internal/protocol/messages.go:410-417`). Only the daemon knows that
mode at the moment the text arrives. The phone must not wrap the text
itself, even though `TabState.BracketedPaste` reports the mode
(`internal/protocol/messages.go:645-649`).

Both `InputBytes` and `InputPaste` count as input for the size claim
([3.1](#31-how-the-daemon-picks-the-size-today)), which matters only in
fit mode.

---

## 6. Terminal-tuned voice input

Two separate things, kept apart in the UI and in code:

### 6.1 Dictation: text inserted, never executed

The user holds a mic button and speaks. The recognized text is shown in
an edit field above the key bar, where the user can correct it, then
**inserted with `InputPaste`** ([5.3](#53-paste-inputpaste)). Dictation
**never appends Enter**. Running it is a separate tap on Enter.
Before insertion, replace CR/LF with spaces and reject other control
characters (including ESC), showing the resulting text for review.
Apply this check after recognizer tuning and user edits, immediately
before sending. This keeps dictation from supplying Enter or terminal
escape sequences itself. `InputPaste` alone cannot enforce that:
without bracketed-paste mode the daemon sends the payload unchanged
(`internal/terminal/input_write.go:94-101`). Do not rely on the cached
`TabState.BracketedPaste` value to bypass this check.

Terminal tuning of the recognizer output, all on the phone:

- spoken punctuation and symbols: "dash dash", "pipe", "tilde",
  "slash", "dot", "star", "quote";
- no automatic capitalisation or trailing period at the start of a
  command line;
- a custom vocabulary from the user's phrases, command names
  (`git`, `kubectl`, `ssh`), and names from the current tab such as the
  working directory and foreground process from `TabState`.

### 6.2 Spoken phrases: actions and key sequences

A phrase is a spoken trigger mapped to an action. The phone checks
whether a whole utterance matches a phrase **before** treating it as
dictation. On a match it shows what will run, with a short cancel
window for anything that sends Enter or Ctrl-C. Kinds of action:

| Kind | Example phrase | Sends |
|---|---|---|
| Key | "control c", "escape", "tab" | `InputBytes` of that key |
| Sequence | "save and quit" | `InputBytes` of `ESC : w q CR` |
| Command | "git status" | `InputBytes` of `git status` plus `CR` |
| Text template | "commit message" | `InputPaste` of validated text, no Enter |
| App action | "next tab", "fit mode", "scroll up" | same handler as the corresponding touch control; see below |

App actions follow the same protocol rules as touch controls. Switching
the locally viewed tab sends no `TabFocus` ([2.4](#24-protocol-subset-the-phone-uses)).
"Fit mode" performs the size reports in [3.3](#33-fit-mode), and returning
to pan/zoom may detach and reattach. "Scroll up" can fetch older rows
with `ScrollbackRequest` or send arrow-key `InputBytes` on the alternate
screen ([8.5](#85-scrollback)). These actions are not all network-free.

Text templates use the same final validation and review as dictation
([6.1](#61-dictation-text-inserted-never-executed)): replace CR/LF with
spaces and reject other control characters, after template expansion
and user edits, immediately before sending. Apply this to built-in,
edited and imported templates. An embedded newline could otherwise
execute a command when bracketed paste is off
(`internal/terminal/input_write.go:94-101`). To send Enter or control
keys deliberately, save a Key, Sequence or Command action instead;
never silently promote a text template to one of those actions.

Running a sequence and inserting dictated text use different messages
on purpose: a sequence is keystrokes and must reach the application as
keys, so it uses `InputBytes`; dictated text is data and must be
protected by bracketed paste, so it uses `InputPaste`.

**Where phrases live**: in a file on the phone (JSON), with a few
built-in defaults. The app has an editor screen to add, rename, record
a test utterance against, and delete phrases. Export and import as a
file. Sharing phrases with the desktop is an open question; the
desktop's planned action registry (`docs/ACTIONS_PLAN.md:1-3`,
`:23-38`) is design-only today and covers GUI actions, not PTY key
sequences.

**What runs on the device**: speech recognition uses the platform
recognizer in on-device mode where the platform offers it (Apple's
Speech framework, Android's on-device recognizer), so audio does not
leave the phone. Phrase matching and the text tuning above run in the
app. Nothing about voice goes to the host except the resulting
`InputBytes` or `InputPaste`.

---

## 7. Security

- **No new daemon listener and no new authentication path.** The phone
  uses SSH to the host and runs the same `xerotty serve --stdio` bridge
  as the desktop's remote attach ([2.1](#21-transport)). The daemon's
  own socket stays local to the host.
- **Phone SSH keys**: generate an Ed25519 key on the phone and keep the
  private key in the iOS Keychain / Android Keystore, unexportable where
  the platform allows it. Show the public key for the user to add to
  the host's `authorized_keys`, ideally with a forced command restricting
  that key to `xerotty serve --stdio`. Optional: Face ID / biometric
  unlock before the key is used. Importing an existing key is possible
  but not the default.
- **Host-key verification**: trust on first use with the fingerprint
  shown and confirmed by the user, then pinned; a changed host key is a
  hard stop with the old and new fingerprints, never a silent accept.
  Allow pasting a known fingerprint ahead of time.
- **SSH agent forwarding and port forwarding**: off.
- **Destination parsing**: the desktop passes `--` before the
  destination so a value beginning with `-` cannot become an ssh option
  (`internal/clientproto/ssh.go:81-87`). The phone does not run
  `ssh(1)`, but it must likewise treat the host field as a host name
  only.
- **Clipboard**: `ClipboardSet` lets a remote application set the
  phone's clipboard via OSC 52 (`internal/protocol/messages.go:125`,
  `:491`). Default to asking, or to a per-host setting, before writing
  the phone's clipboard. The phone never sends clipboard contents
  unprompted (`ClipboardData`, `internal/protocol/messages.go:123`,
  `:511-514`, is not in the first version).
- **Hyperlinks**: cells may carry OSC 8 link targets
  (`internal/protocol/messages.go:534`). Show the full URL and confirm
  before opening.

---

## 8. Rendering

### 8.1 Cells, styles and colors

- `Cell.Content` is one grapheme cluster; an empty value is drawn as a
  space (`internal/protocol/messages.go:529`; the daemon already sends
  `" "` for empty cells, `internal/cellconv/cellconv.go:49-52`).
- `Cell.Style` is decoded with the layout in
  `internal/protocol/style.go:3-23`: attribute bits 0-6 (bold, italic,
  faint, blink, reverse, strike, conceal: `style.go:25-34`), underline
  style in bits 7-9 (`style.go:38-48`), 9-bit palette indices with
  separate "is RGB" and "is set" flags for fg and bg
  (`style.go:51-68`, decode at `:103-121`). When "is RGB" is set the
  color is in `FgRGB`/`BgRGB` (`internal/protocol/messages.go:532-533`).
  "Not set" means the theme's default color, distinct from palette
  index 0. Note: the comment above `Cell` in
  `internal/protocol/messages.go:516-526` describes an older bit layout;
  `style.go` is the one the code uses.
- Themes: the phone ships the same palette files as the desktop if they
  can be shared (`internal/themes`), mapping palette indices 0-255 plus
  default fg/bg/cursor colors.

### 8.2 Wide characters

`Cell.Width` is 0, 1 or 2 (`internal/protocol/messages.go:531`). A wide
character arrives as a width-2 cell followed by a width-0 cell for its
second column; the emulator marks that continuation column with zero
width (ultraviolet fork,
`github.com/LXXero/ultraviolet@v0.0.0-20261030032615-75fc2429fd86/cell.go:68-69`,
pinned by `go.mod:34`), and the daemon passes the width through
(`internal/cellconv/cellconv.go:57-60`). The renderer draws a width-2
cell across two columns and draws nothing for a width-0 cell.

### 8.3 Fonts

- A bundled monospace font with Nerd Font symbols and a CJK fallback,
  with a fixed cell size from the primary font's advance; fallback
  glyphs are scaled into the cell, never allowed to change it.
- Font size is a user setting; in fit mode it determines the cols and
  rows sent in `Resize`.
- Draw rows into a cached picture per row and repaint only rows a
  `CellDiff` touched.

### 8.4 Cursor

Use `Cursor.Style` (0 block, 1 underline, 2 bar) and `Blink`; when
`StyleSet` is false use the phone's own preference
(`internal/protocol/messages.go:562-580`).

### 8.5 Scrollback

- Mirror a bounded window of rows, like the desktop's sliding window:
  `ScrollbackAppend.Total` gives the full depth for the scrollbar
  (`internal/protocol/messages.go:691-698`), and `ScrollbackRequest`
  fetches older rows by absolute index, answered by `ScrollbackRange`
  (`internal/protocol/messages.go:701-727`). Leave `ReqID` at 0 for
  display fetches (`:710-714`).
- On `ScrollbackCleared`, drop the local mirror; the next append starts
  at 0 again (`internal/protocol/messages.go:665-673`).
- On the alternate screen (`TabState.AltScreen`,
  `internal/protocol/messages.go:619-623`), a scroll gesture sends arrow
  keys instead of scrolling history, as the desktop does.

### 8.6 Selection and copy

Long-press starts a selection on cell boundaries, with drag handles; it
can extend into scrollback. Copy builds text from the selected cells
(skipping width-0 continuation cells, trimming trailing blanks per row,
joining rows with newlines). All of this is on the phone; nothing is
sent to the daemon.

---

## 9. Open questions

### Protocol requirements (things the current protocol cannot do)

1. **Explicit size claim on entering fit mode.** Today a phone entering
   fit mode while the desktop owns the tab gets the grid only when it
   types ([3.3](#33-fit-mode), transition 2). Needed: a way for a client
   to claim on demand, for example a flag on `Resize` that claims even
   on a subscription's first report. This must keep the rule that a
   reconnecting client does not claim by itself
   (`internal/daemon/conn.go:1157-1164`).
2. **Explicit release of a client's size.** Returning to pan/zoom
   needs the client's desired size cleared ([3.3](#33-fit-mode),
   transition 6). `Resize(0, 0)` appears to do this in the current code
   but is not a documented or tested contract. Needed: document it and
   add a daemon test, or add a separate message. Until then the phone
   detaches and reattaches.
3. **Per-client tab subscription.** Every attached client gets a publish
   loop and up to 5000 scrollback rows for **every** tab
   (`internal/daemon/conn.go:1012-1019`, `:1608-1617`). On a phone link
   that is a lot of data at each reattach. Needed: a way to subscribe
   only to the tab being viewed (plus cheap metadata for the rest), or a
   smaller initial backfill chosen by the client.
4. **Viewing a tab without changing session focus.** `TabFocus` sets
   the session-wide focused tab (`internal/daemon/session.go:849-857`).
   Needed: decide whether the phone should ever send it, or add a
   per-client focus so the daemon can prioritize the phone's tab without
   changing what other clients see as focused.

### Design questions

5. **One host or many?** The first version attaches to one host. The
   desktop aggregates several; when does the phone need that?
6. **Sharing phrases with the desktop.** Keep phrases phone-only, or
   store them on the host (a file next to `config.toml`, or entries in
   the planned action registry, `docs/ACTIONS_PLAN.md`) so desktop and
   phone share them?
7. **Background behaviour on iOS.** Accept disconnect on background and
   reconnect on return (the first version), or try to keep a short
   background window for a running command's output and a notification
   on `Bell` or `ChildExit`?
8. **Notifications.** Bell and child exit while the app is not in front
   need either a push path from the host or a background connection.
   Both are out of scope for the first version.
9. **Default display mode per host or per tab**, and whether fit mode
   should be refused when another client is actively typing.
10. **Font and theme sharing** with the desktop's `internal/themes` and
    font settings: copy files into the app, or fetch them from the host?
11. **Key management UX**: generated key only, or also import, or also
    hardware-backed keys (Secure Enclave) with an SSH library that
    supports them?
