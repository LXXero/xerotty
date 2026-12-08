package input

import "testing"

func TestModifiedSpecialKeys(t *testing.T) {
	cases := []struct {
		name string
		got  []byte
		want string
	}{
		{"End", homeEndKey("F", "", false, false, false, false), "\x1b[F"},
		{"End app mode", homeEndKey("F", "", true, false, false, false), "\x1bOF"},
		{"Ctrl+End", homeEndKey("F", "", false, true, false, false), "\x1b[1;5F"},
		{"Ctrl+End app mode", homeEndKey("F", "", true, true, false, false), "\x1b[1;5F"},
		{"Ctrl+Home vt", homeEndKey("H", "vt", false, true, false, false), "\x1b[1;5H"},
		{"Up", arrowKey('A', false, false, false, false).Bytes, "\x1b[A"},
		{"Up app mode", arrowKey('A', false, false, false, true).Bytes, "\x1bOA"},
		{"Alt+Left", arrowKey('D', false, false, true, false).Bytes, "\x1b[1;3D"},
		{"Ctrl+Shift+Right", arrowKey('C', true, true, false, false).Bytes, "\x1b[1;6C"},
		{"Ctrl+PageDown", pageKey(6, "scroll_page_down", true, false, false).Bytes, "\x1b[6;5~"},
		{"PageUp", pageKey(5, "scroll_page_up", false, false, false).Bytes, "\x1b[5~"},
		{"Ctrl+Delete", tildeKey(3, []byte{0x7f}, xtermModifier(true, false, false)), "\x1b[3;5~"},
		{"F1", functionKey('P', 0, 1), "\x1bOP"},
		{"Shift+F1", functionKey('P', 0, 2), "\x1b[1;2P"},
		{"Ctrl+F5", functionKey(0, 15, 5), "\x1b[15;5~"},
	}
	for _, c := range cases {
		if string(c.got) != c.want {
			t.Errorf("%s: got %q, want %q", c.name, c.got, c.want)
		}
	}
	if ev := pageKey(5, "scroll_page_up", false, true, false); ev.Action != "scroll_page_up" || ev.Bytes != nil {
		t.Errorf("Shift+PageUp: got %+v, want the scroll_page_up action", ev)
	}
}
