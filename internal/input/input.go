// Package input handles ImGui key → VT escape sequence translation.
package input

import (
	"fmt"
	"runtime"
	"strings"

	"github.com/AllenDang/cimgui-go/imgui"
	"github.com/LXXero/xerotty/internal/sdlhack"
)

// KeyEvent represents a translated key event ready to send to the PTY.
type KeyEvent struct {
	Bytes  []byte // VT sequence or UTF-8 bytes to write to PTY
	Action string // keybind action name, empty if not a keybind
}

// KeyOptions configures per-key behavior the prefs UI exposes:
// what Backspace / Delete send, and whether Shift+Enter is a plain
// newline or a distinguishable escape sequence. Mirrors cfg.Keys so
// the app layer can just hand the struct through.
//
// Empty strings fall back to terminal-conventional defaults
// (ascii_del / vt_sequence / newline) so callers don't have to
// initialize the struct when they don't care.
type KeyOptions struct {
	Backspace  string // "ascii_del" (0x7F, default) | "ascii_bs" (0x08)
	Delete     string // "vt_sequence" (\x1b[3~, default) | "ascii_del" (0x7F)
	ShiftEnter string // "newline" (\n, default) | "escape_sequence" (\x1bOM)
	// HomeEnd picks the Home/End encoding:
	//   "auto" (default) — SS3 (\x1bOH/\x1bOF) in application cursor
	//     mode, CSI (\x1b[H/\x1b[F) otherwise. xterm-faithful.
	//   "ss3"  — always \x1bOH/\x1bOF. This is terminfo khome/kend
	//     for xterm-256color, so the standard zsh incantation
	//     `bindkey "${terminfo[khome]}" beginning-of-line` works even
	//     when the shell never enables application mode (no smkx).
	//   "csi"  — always \x1b[H/\x1b[F.
	//   "vt"   — \x1b[1~/\x1b[4~ (VT220 / linux console form).
	HomeEnd string
}

// xtermModifier is the modifier parameter xterm puts in PC-style
// function-key sequences: 1 + Shift + 2*Alt + 4*Ctrl, so Ctrl+End is
// CSI 1;5F. 1 means no modifier, where the plain sequence is sent.
// Apps bind these (Claude Code's Ctrl+End jumps to the bottom), so
// dropping the modifier turns the chord into the bare key.
func xtermModifier(ctrl, shift, alt bool) int {
	m := 1
	if shift {
		m++
	}
	if alt {
		m += 2
	}
	if ctrl {
		m += 4
	}
	return m
}

// letterKey is a key whose modified form is CSI 1;<mod><letter>:
// arrows, Home, End, F1-F4.
func letterKey(letter byte, plain []byte, mod int) []byte {
	if mod == 1 {
		return plain
	}
	return fmt.Appendf(nil, "\x1b[1;%d%c", mod, letter)
}

// tildeKey is a key whose modified form is CSI <n>;<mod>~: Insert,
// Delete, PageUp, PageDown, F5-F12.
func tildeKey(n int, plain []byte, mod int) []byte {
	if mod == 1 {
		return plain
	}
	return fmt.Appendf(nil, "\x1b[%d;%d~", n, mod)
}

// withMeta prefixes ESC when Alt is held: the meta convention for keys
// with no CSI modifier form.
func withMeta(alt bool, b ...byte) []byte {
	if alt {
		return append([]byte{0x1b}, b...)
	}
	return b
}

// homeEndKey is Home (which="H") or End (which="F") with modifiers.
func homeEndKey(which string, mode string, app, ctrl, shift, alt bool) []byte {
	return letterKey(which[0], homeEndSeq(which, mode, app), xtermModifier(ctrl, shift, alt))
}

// pageKey is PageUp (n=5) or PageDown (n=6). Shift alone scrolls
// xerotty's scrollback instead of reaching the app.
func pageKey(n int, action string, ctrl, shift, alt bool) KeyEvent {
	if shift && !ctrl && !alt {
		return KeyEvent{Action: action}
	}
	return KeyEvent{Bytes: tildeKey(n, fmt.Appendf(nil, "\x1b[%d~", n), xtermModifier(ctrl, shift, alt))}
}

// homeEndSeq returns the byte sequence for Home (which="H") or End
// (which="F") under the configured encoding and current app-cursor
// mode.
func homeEndSeq(which string, mode string, app bool) []byte {
	switch mode {
	case "ss3":
		return []byte("\x1bO" + which)
	case "csi":
		return []byte("\x1b[" + which)
	case "vt":
		if which == "H" {
			return []byte("\x1b[1~")
		}
		return []byte("\x1b[4~")
	default: // "auto"
		if app {
			return []byte("\x1bO" + which)
		}
		return []byte("\x1b[" + which)
	}
}

// PollKeys checks ImGui's key state and returns all pending key events.
// This replaces the broken SDL key callback approach.
func PollKeys(keybinds map[string]string, appMode bool, opts KeyOptions) []KeyEvent {
	ctrl := imgui.IsKeyDown(imgui.ModCtrl)
	shift := imgui.IsKeyDown(imgui.ModShift)
	alt := imgui.IsKeyDown(imgui.ModAlt)
	super := imgui.IsKeyDown(imgui.ModSuper)

	// On macOS, ImGui's ConfigMacOSXBehaviors swaps ImGuiMod_Ctrl <->
	// ImGuiMod_Super internally so cross-platform shortcuts written as
	// "Ctrl+X" fire on physical Cmd. That swap is what keybinds rely on,
	// so leave it alone for matchKeybind. But terminal-bound Ctrl
	// behaviour — ASCII control codes (Ctrl+C → 0x03) and Ctrl+arrow
	// escape sequences — needs the physical Ctrl key, which arrives in
	// the cimgui-named `super` flag on Mac.
	ctrlPhysical := ctrl
	if runtime.GOOS == "darwin" {
		ctrlPhysical = super
	}

	var events []KeyEvent

	// Check keybinds first (Ctrl+Shift+F for search, etc.)
	for bind, action := range keybinds {
		if matchKeybind(bind, ctrl, shift, alt, super) {
			events = append(events, KeyEvent{Action: action})
			return events
		}
	}

	// Ctrl+letter → ASCII control codes (1-26), plus the non-letter
	// punctuation Ctrl combos every shell relies on:
	//   Ctrl+@ / Ctrl+Space → 0x00 (NUL — readline set-mark)
	//   Ctrl+[              → 0x1B (ESC — alternate to Escape key)
	//   Ctrl+\              → 0x1C (FS  — SIGQUIT)
	//   Ctrl+]              → 0x1D (GS  — telnet escape, readline abort)
	//   Ctrl+/              → 0x1F (US  — readline undo on some configs)
	//   Ctrl+Shift+6 (^)    → 0x1E (RS) on US layout
	//   Ctrl+Shift+- (_)    → 0x1F (US) on US layout (alternate to Ctrl+/)
	// Keybinds match earlier in this function, so a user who binds
	// Ctrl+Shift+- to something else still wins; the falls-through path
	// only fires when nothing claimed the combo. On macOS, the
	// ConfigMacOSXBehaviors swap means physical Cmd is what arrives as
	// ModCtrl and triggers keybinds — physical Ctrl arrives as Super
	// (and ctrlPhysical above), so Ctrl+Shift+- can't collide with a
	// "Ctrl+Shift+-" keybind there at all.
	//
	// Ctrl+2..8 are the X11/xterm control-digit map (2=NUL, 3=ESC,
	// 4=FS, 5=GS, 6=RS, 7=US, 8=DEL). Ctrl+Alt sends the same byte
	// behind ESC, the meta prefix (Ctrl+Alt+H is ESC ^H, emacs
	// backward-kill-word); SDL delivers no text for Ctrl chords, so
	// without this the chord vanished.
	if ctrlPhysical && !shift {
		var meta []byte
		if alt {
			meta = []byte{0x1b}
		}
		for k := imgui.KeyA; k <= imgui.KeyZ; k++ {
			if imgui.IsKeyPressedBool(k) {
				code := byte(k-imgui.KeyA) + 1
				events = append(events, KeyEvent{Bytes: append(append([]byte{}, meta...), code)})
			}
		}
		punct := []struct {
			key  imgui.Key
			code byte
		}{
			{imgui.KeySpace, 0x00},
			{imgui.KeyLeftBracket, 0x1B},
			{imgui.KeyBackslash, 0x1C},
			{imgui.KeyRightBracket, 0x1D},
			{imgui.KeySlash, 0x1F},
			{imgui.Key2, 0x00},
			{imgui.Key3, 0x1B},
			{imgui.Key4, 0x1C},
			{imgui.Key5, 0x1D},
			{imgui.Key6, 0x1E},
			{imgui.Key7, 0x1F},
			{imgui.Key8, 0x7F},
		}
		for _, p := range punct {
			if imgui.IsKeyPressedBool(p.key) {
				events = append(events, KeyEvent{Bytes: append(append([]byte{}, meta...), p.code)})
			}
		}
		if len(events) > 0 {
			return events
		}
	}
	if ctrlPhysical && !alt && shift {
		shiftPunct := []struct {
			key  imgui.Key
			code byte
		}{
			{imgui.Key6, 0x1E},     // Ctrl+Shift+6 (^) → RS
			{imgui.KeyMinus, 0x1F}, // Ctrl+Shift+- (_) → US
		}
		for _, p := range shiftPunct {
			if imgui.IsKeyPressedBool(p.key) {
				events = append(events, KeyEvent{Bytes: []byte{p.code}})
			}
		}
		if len(events) > 0 {
			return events
		}
	}

	// Special keys
	type specialKey struct {
		key    imgui.Key
		repeat bool // fire on OS key-repeat too, or edge-only?
		fn     func(ctrl, shift, alt, appMode bool) KeyEvent
	}

	enterFn := func(_, shift, alt, _ bool) KeyEvent {
		if alt {
			// Alt is the meta prefix: ESC CR (xterm, ghostty, kitty).
			return KeyEvent{Bytes: []byte("\x1b\r")}
		}
		if shift {
			// "newline" (default): \n — distinguishable from plain
			// Enter's \r so apps like REPLs / chat UIs can detect
			// shift+enter as "soft newline" rather than "submit".
			// "escape_sequence": \x1bOM — the VT100 keypad-Enter
			// sequence; rarely the desired default but some users
			// bind it for app-specific shortcuts.
			if opts.ShiftEnter == "escape_sequence" {
				return KeyEvent{Bytes: []byte("\x1bOM")}
			}
			return KeyEvent{Bytes: []byte("\n")}
		}
		return KeyEvent{Bytes: []byte("\r")}
	}
	// Backspace: most modern terminfo entries (xterm-256color, etc.)
	// expect 0x7F so the shell's "erase" character matches what kbs=
	// reports — that's why "ascii_del" is the default. Some legacy
	// curses apps / very old hosts want 0x08 (^H) instead, which is
	// what "ascii_bs" emits.
	bsByte := byte(0x7f)
	if opts.Backspace == "ascii_bs" {
		bsByte = 0x08
	}
	// Delete: \x1b[3~ is the xterm-style VT sequence every modern
	// editor knows. Some users prefer the simpler 0x7F so Delete acts
	// the same as Backspace (handy on keyboards where Backspace is
	// remapped or absent, like old-school Mac layouts).
	delBytes := []byte("\x1b[3~")
	if opts.Delete == "ascii_del" {
		delBytes = []byte{0x7f}
	}
	specials := []specialKey{
		// Enter / Backspace / Tab: terminals routinely auto-repeat
		// (hold backspace to delete a word, hold arrow to navigate).
		{imgui.KeyEnter, true, enterFn},
		{imgui.KeyKeypadEnter, true, enterFn},
		// Ctrl+Backspace sends the other erase byte and Alt adds the
		// meta prefix, as xterm, ghostty and kitty do, so shells and
		// editors can bind them to delete a word.
		{imgui.KeyBackspace, true, func(ctrl, _, alt, _ bool) KeyEvent {
			b := bsByte
			if ctrl {
				b = 0x7f ^ 0x08 ^ bsByte
			}
			return KeyEvent{Bytes: withMeta(alt, b)}
		}},
		{imgui.KeyTab, true, func(_, shift, alt, _ bool) KeyEvent {
			if shift {
				return KeyEvent{Bytes: withMeta(alt, []byte("\x1b[Z")...)}
			}
			return KeyEvent{Bytes: withMeta(alt, '\t')}
		}},
		// Escape: explicitly no-repeat. With repeat=true, holding
		// Escape for >500ms triggers OS key-repeat at ~30ms intervals.
		// That stream of 0x1b bytes keeps firing well after the user
		// has stopped intending to press Escape, and any code that
		// reopens a UI element keyed off "search action" gets
		// immediately closed again by the still-streaming repeats.
		// Real terminal apps that want repeated Escape are vanishingly
		// rare.
		{imgui.KeyEscape, false, func(_, _, alt, _ bool) KeyEvent {
			return KeyEvent{Bytes: withMeta(alt, 0x1b)}
		}},
		{imgui.KeyDelete, true, func(ctrl, shift, alt, _ bool) KeyEvent {
			return KeyEvent{Bytes: tildeKey(3, delBytes, xtermModifier(ctrl, shift, alt))}
		}},
		{imgui.KeyInsert, true, func(ctrl, shift, alt, _ bool) KeyEvent {
			return KeyEvent{Bytes: tildeKey(2, []byte("\x1b[2~"), xtermModifier(ctrl, shift, alt))}
		}},
		{imgui.KeyUpArrow, true, func(ctrl, shift, alt, app bool) KeyEvent {
			return arrowKey('A', ctrl, shift, alt, app)
		}},
		{imgui.KeyDownArrow, true, func(ctrl, shift, alt, app bool) KeyEvent {
			return arrowKey('B', ctrl, shift, alt, app)
		}},
		{imgui.KeyRightArrow, true, func(ctrl, shift, alt, app bool) KeyEvent {
			return arrowKey('C', ctrl, shift, alt, app)
		}},
		{imgui.KeyLeftArrow, true, func(ctrl, shift, alt, app bool) KeyEvent {
			return arrowKey('D', ctrl, shift, alt, app)
		}},
		{imgui.KeyHome, true, func(ctrl, shift, alt, app bool) KeyEvent {
			return KeyEvent{Bytes: homeEndKey("H", opts.HomeEnd, app, ctrl, shift, alt)}
		}},
		{imgui.KeyEnd, true, func(ctrl, shift, alt, app bool) KeyEvent {
			return KeyEvent{Bytes: homeEndKey("F", opts.HomeEnd, app, ctrl, shift, alt)}
		}},
		{imgui.KeyPageUp, true, func(ctrl, shift, alt, _ bool) KeyEvent {
			return pageKey(5, "scroll_page_up", ctrl, shift, alt)
		}},
		{imgui.KeyPageDown, true, func(ctrl, shift, alt, _ bool) KeyEvent {
			return pageKey(6, "scroll_page_down", ctrl, shift, alt)
		}},
	}

	// Keypad navigation when NumLock is OFF. SDL/ImGui report keypad keys
	// regardless of NumLock state (KeyKeypad8 always fires on physical
	// press), so we have to gate on NumLock to avoid double-emitting:
	// with NumLock ON, the OS produces a TEXTINPUT event for the digit
	// which writes through the InputQueueCharacters path; if we ALSO
	// emitted an arrow-key sequence here, the user would see both '8'
	// and Up arrow. With NumLock OFF, no TEXTINPUT fires for keypad
	// keys, so emitting the navigation sequence here is the only path.
	//
	// Skipped entries (KP 5, +, -, *, /, =, .): no standard navigation
	// equivalent. KP Enter is handled in `specials` above (always fires
	// regardless of NumLock state, same as Enter).
	if !sdlhack.NumLockOn() {
		specials = append(specials,
			specialKey{imgui.KeyKeypad8, true, func(c, s, a, app bool) KeyEvent { return arrowKey('A', c, s, a, app) }},
			specialKey{imgui.KeyKeypad2, true, func(c, s, a, app bool) KeyEvent { return arrowKey('B', c, s, a, app) }},
			specialKey{imgui.KeyKeypad6, true, func(c, s, a, app bool) KeyEvent { return arrowKey('C', c, s, a, app) }},
			specialKey{imgui.KeyKeypad4, true, func(c, s, a, app bool) KeyEvent { return arrowKey('D', c, s, a, app) }},
			specialKey{imgui.KeyKeypad7, true, func(c, s, a, app bool) KeyEvent {
				return KeyEvent{Bytes: homeEndKey("H", opts.HomeEnd, app, c, s, a)}
			}},
			specialKey{imgui.KeyKeypad1, true, func(c, s, a, app bool) KeyEvent {
				return KeyEvent{Bytes: homeEndKey("F", opts.HomeEnd, app, c, s, a)}
			}},
			specialKey{imgui.KeyKeypad9, true, func(c, s, a, _ bool) KeyEvent {
				return pageKey(5, "scroll_page_up", c, s, a)
			}},
			specialKey{imgui.KeyKeypad3, true, func(c, s, a, _ bool) KeyEvent {
				return pageKey(6, "scroll_page_down", c, s, a)
			}},
			specialKey{imgui.KeyKeypad0, true, func(c, s, a, _ bool) KeyEvent {
				return KeyEvent{Bytes: tildeKey(2, []byte("\x1b[2~"), xtermModifier(c, s, a))}
			}},
			specialKey{imgui.KeyKeypadDecimal, true, func(c, s, a, _ bool) KeyEvent {
				return KeyEvent{Bytes: tildeKey(3, []byte("\x1b[3~"), xtermModifier(c, s, a))}
			}},
		)
	}

	// Function keys. F1-F4 are SS3 letters unmodified and CSI 1;<mod>
	// letters modified; F5-F12 are tilde keys.
	fkeys := []struct {
		key    imgui.Key
		letter byte
		n      int
	}{
		{imgui.KeyF1, 'P', 0}, {imgui.KeyF2, 'Q', 0},
		{imgui.KeyF3, 'R', 0}, {imgui.KeyF4, 'S', 0},
		{imgui.KeyF5, 0, 15}, {imgui.KeyF6, 0, 17},
		{imgui.KeyF7, 0, 18}, {imgui.KeyF8, 0, 19},
		{imgui.KeyF9, 0, 20}, {imgui.KeyF10, 0, 21},
		{imgui.KeyF11, 0, 23}, {imgui.KeyF12, 0, 24},
	}

	for _, sk := range specials {
		if imgui.IsKeyPressedBoolV(sk.key, sk.repeat) {
			ev := sk.fn(ctrlPhysical, shift, alt, appMode)
			events = append(events, ev)
		}
	}

	for _, fk := range fkeys {
		if imgui.IsKeyPressedBool(fk.key) {
			events = append(events, KeyEvent{Bytes: functionKey(fk.letter, fk.n, xtermModifier(ctrlPhysical, shift, alt))})
		}
	}

	return events
}

// ValidChord reports whether a keybind chord parses: any of the
// modifier prefixes (Ctrl+ / Shift+ / Alt+ / Cmd+ / Super+, in any
// order) followed by a key name this package knows. The prefs
// keybind editor uses it to reject garbage at add time instead of
// shipping a bind that can never fire.
func ValidChord(bind string) bool {
	keyPart := bind
	for {
		if len(keyPart) > 5 && keyPart[:5] == "Ctrl+" {
			keyPart = keyPart[5:]
		} else if len(keyPart) > 6 && keyPart[:6] == "Shift+" {
			keyPart = keyPart[6:]
		} else if len(keyPart) > 4 && keyPart[:4] == "Alt+" {
			keyPart = keyPart[4:]
		} else if len(keyPart) > 4 && keyPart[:4] == "Cmd+" {
			keyPart = keyPart[4:]
		} else if len(keyPart) > 6 && keyPart[:6] == "Super+" {
			keyPart = keyPart[6:]
		} else {
			break
		}
	}
	return nameToImGuiKey(keyPart) != imgui.KeyNone
}

func matchKeybind(bind string, ctrl, shift, alt, super bool) bool {
	wantCtrl := false
	wantShift := false
	wantAlt := false
	wantSuper := false
	keyPart := bind

	for {
		if len(keyPart) > 5 && keyPart[:5] == "Ctrl+" {
			wantCtrl = true
			keyPart = keyPart[5:]
		} else if len(keyPart) > 6 && keyPart[:6] == "Shift+" {
			wantShift = true
			keyPart = keyPart[6:]
		} else if len(keyPart) > 4 && keyPart[:4] == "Alt+" {
			wantAlt = true
			keyPart = keyPart[4:]
		} else if len(keyPart) > 4 && keyPart[:4] == "Cmd+" {
			wantSuper = true
			keyPart = keyPart[4:]
		} else if len(keyPart) > 6 && keyPart[:6] == "Super+" {
			wantSuper = true
			keyPart = keyPart[6:]
		} else {
			break
		}
	}

	if ctrl != wantCtrl || shift != wantShift || alt != wantAlt || super != wantSuper {
		return false
	}

	imKey := nameToImGuiKey(keyPart)
	if imKey == imgui.KeyNone {
		return false
	}
	// repeat=false: keybind actions are conceptually discrete (Cmd+W
	// closes ONE tab, Cmd+T opens ONE tab, Cmd+F opens search ONCE).
	// With the default repeat=true, holding the keybind for ~500ms
	// triggers OS key-repeat at ~30ms intervals — Cmd+W cascades
	// through every tab in the window until the window itself empties
	// and closes. Edge-only matches user intent: hold doesn't fire,
	// only the initial press.
	return imgui.IsKeyPressedBoolV(imKey, false)
}

// keyNameTable is the ONE canonical chord-key table, shared by both
// directions: nameToImGuiKey (matching a configured chord) and
// PressedChord (the keybind editor's capture-from-keystroke, which
// needs the reverse mapping). Order matters for the reverse: when a
// key has alias names, the FIRST entry is the canonical spelling a
// capture emits.
var keyNameTable = []struct {
	Name string
	Key  imgui.Key
}{
	{"A", imgui.KeyA},
	{"B", imgui.KeyB},
	{"C", imgui.KeyC},
	{"D", imgui.KeyD},
	{"E", imgui.KeyE},
	{"F", imgui.KeyF},
	{"G", imgui.KeyG},
	{"H", imgui.KeyH},
	{"I", imgui.KeyI},
	{"J", imgui.KeyJ},
	{"K", imgui.KeyK},
	{"L", imgui.KeyL},
	{"M", imgui.KeyM},
	{"N", imgui.KeyN},
	{"O", imgui.KeyO},
	{"P", imgui.KeyP},
	{"Q", imgui.KeyQ},
	{"R", imgui.KeyR},
	{"S", imgui.KeyS},
	{"T", imgui.KeyT},
	{"U", imgui.KeyU},
	{"V", imgui.KeyV},
	{"W", imgui.KeyW},
	{"X", imgui.KeyX},
	{"Y", imgui.KeyY},
	{"Z", imgui.KeyZ},
	{"0", imgui.Key0},
	{"1", imgui.Key1},
	{"2", imgui.Key2},
	{"3", imgui.Key3},
	{"4", imgui.Key4},
	{"5", imgui.Key5},
	{"6", imgui.Key6},
	{"7", imgui.Key7},
	{"8", imgui.Key8},
	{"9", imgui.Key9},
	{"Enter", imgui.KeyEnter},
	{"Tab", imgui.KeyTab},
	{"Backspace", imgui.KeyBackspace},
	{"Escape", imgui.KeyEscape},
	{"Space", imgui.KeySpace},
	{"Delete", imgui.KeyDelete},
	{"Insert", imgui.KeyInsert},
	{"Home", imgui.KeyHome},
	{"End", imgui.KeyEnd},
	{"PageUp", imgui.KeyPageUp},
	{"PageDown", imgui.KeyPageDown},
	{"Up", imgui.KeyUpArrow},
	{"Down", imgui.KeyDownArrow},
	{"Left", imgui.KeyLeftArrow},
	{"Right", imgui.KeyRightArrow},
	{"F1", imgui.KeyF1},
	{"F2", imgui.KeyF2},
	{"F3", imgui.KeyF3},
	{"F4", imgui.KeyF4},
	{"F5", imgui.KeyF5},
	{"F6", imgui.KeyF6},
	{"F7", imgui.KeyF7},
	{"F8", imgui.KeyF8},
	{"F9", imgui.KeyF9},
	{"F10", imgui.KeyF10},
	{"F11", imgui.KeyF11},
	{"F12", imgui.KeyF12},
	{"Minus", imgui.KeyMinus},
	{"Plus", imgui.KeyEqual},
	{"Comma", imgui.KeyComma},
	{"Period", imgui.KeyPeriod},
	{"Slash", imgui.KeySlash},
	{"Semicolon", imgui.KeySemicolon},
	{"Equal", imgui.KeyEqual},
	{"Backslash", imgui.KeyBackslash},
	{"LeftBracket", imgui.KeyLeftBracket},
	{"RightBracket", imgui.KeyRightBracket},
	{"Apostrophe", imgui.KeyApostrophe},
	{"Grave", imgui.KeyGraveAccent},
}

var keyByName = func() map[string]imgui.Key {
	m := make(map[string]imgui.Key, len(keyNameTable))
	for _, e := range keyNameTable {
		if _, dup := m[e.Name]; !dup {
			m[e.Name] = e.Key
		}
	}
	return m
}()

func nameToImGuiKey(name string) imgui.Key {
	return keyByName[name] // zero value = KeyNone
}

// PressedChord reports the chord for a non-modifier key pressed THIS
// frame combined with the currently-held modifiers ("Ctrl+Shift+T").
// The keybind editor's capture mode polls it once per frame; Escape
// is the caller's cancel key and is deliberately never captured.
// Modifier naming mirrors what matchKeybind reads: on darwin ImGui
// swaps physical Cmd onto ModCtrl, so captured chords come out in the
// same "Ctrl+X"-means-Cmd space the default darwin keybinds use.
func PressedChord() (string, bool) {
	for _, e := range keyNameTable {
		if e.Key == imgui.KeyEscape {
			continue
		}
		if !imgui.IsKeyPressedBoolV(e.Key, false) {
			continue
		}
		var b strings.Builder
		if imgui.IsKeyDown(imgui.ModCtrl) {
			b.WriteString("Ctrl+")
		}
		if imgui.IsKeyDown(imgui.ModShift) {
			b.WriteString("Shift+")
		}
		if imgui.IsKeyDown(imgui.ModAlt) {
			b.WriteString("Alt+")
		}
		if imgui.IsKeyDown(imgui.ModSuper) {
			b.WriteString("Super+")
		}
		b.WriteString(e.Name)
		return b.String(), true
	}
	return "", false
}

func arrowKey(dir byte, ctrl, shift, alt, appMode bool) KeyEvent {
	plain := []byte{0x1b, '[', dir}
	if appMode {
		plain = []byte{0x1b, 'O', dir}
	}
	return KeyEvent{Bytes: letterKey(dir, plain, xtermModifier(ctrl, shift, alt))}
}

// functionKey is F1-F4 (letter set) or F5-F12 (n set).
func functionKey(letter byte, n, mod int) []byte {
	if letter != 0 {
		return letterKey(letter, []byte{0x1b, 'O', letter}, mod)
	}
	return tildeKey(n, fmt.Appendf(nil, "\x1b[%d~", n), mod)
}
