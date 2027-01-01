package tabs

import (
	"testing"
	"time"

	"github.com/LXXero/xerotty/internal/config"
	"github.com/LXXero/xerotty/internal/terminal"
)

func TestIsShellProcess(t *testing.T) {
	shells := []string{"zsh", "bash", "-zsh", "-bash", "fish", "sh", "dash", "nu"}
	for _, s := range shells {
		if !isShellProcess(s) {
			t.Errorf("isShellProcess(%q) = false, want true", s)
		}
	}
	apps := []string{"vim", "nvim", "less", "top", "claude", "node", "python", ""}
	for _, a := range apps {
		if isShellProcess(a) {
			t.Errorf("isShellProcess(%q) = true, want false", a)
		}
	}
}

// Label is what list_tabs reports as the text on the user's tab bar.
func TestLabel(t *testing.T) {
	cases := []struct {
		desc, host, name, title, fg, want string
	}{
		{"named tab: the assigned name wins", "", "build", "zsh: ~/git", "zsh", "build"},
		{"unnamed tab with a program title", "", "", "vim notes.md", "vim", "vim notes.md"},
		{"Claude title: status glyph removed", "", "", "✳ Claude Code", "claude", "Claude Code"},
		{"Claude spinner frame: same label", "", "", "⠐ Claude Code", "claude", "Claude Code"},
		{"half-circle glyph removed", "", "", "◐ working", "node", "working"},
		{"glyph-only title falls back to the process", "", "", "✳", "claude", "claude"},
		{"no title: foreground process", "", "", "", "top", "top"},
		{"nothing known: shell", "", "", "", "", "shell"},
		{"remote tab gets the host prefix", "kh", "", "✳ Claude Code", "claude", "kh: Claude Code"},
		{"remote named tab", "kh", "logs", "tail", "tail", "kh: logs"},
	}
	for _, c := range cases {
		if got := Label(c.host, c.name, c.title, c.fg); got != c.want {
			t.Errorf("%s: Label(%q, %q, %q, %q) = %q, want %q", c.desc, c.host, c.name, c.title, c.fg, got, c.want)
		}
	}
}

// The label must match what the tab bar draws for the same tab, apart
// from the glyph removal.
func TestLabelMatchesDisplayTitle(t *testing.T) {
	tab := &Tab{Host: "kh"}
	tab.SetTitle("vim notes.md")
	if got, want := Label(tab.Host, "", tab.Title(), ""), tab.DisplayTitle(); got != want {
		t.Errorf("Label = %q, DisplayTitle = %q", got, want)
	}
	tab.SetName("build")
	if got, want := Label(tab.Host, tab.Name(), tab.Title(), ""), tab.DisplayTitle(); got != want {
		t.Errorf("named: Label = %q, DisplayTitle = %q", got, want)
	}
}

func TestStatusGlyphs(t *testing.T) {
	cases := map[string]string{
		"✳ Claude Code":     "✳",
		"◐ fixing-xyphia":   "◐",
		"⠐ Claude Code":     "⠐",
		"vim notes.md":      "",
		"A Running Process": "",
		"1 job running":     "",
		"- dash list":       "",
		"🚀 deploy":          "🚀",
		"✳":                 "✳",
		"":                  "",
	}
	for in, want := range cases {
		if got := StatusGlyphs(in); got != want {
			t.Errorf("StatusGlyphs(%q) = %q, want %q", in, got, want)
		}
	}
}

// A named tab shows the title's status glyph in front of the name only
// when the option is on; the name itself never changes.
func TestNamedTabStatusGlyph(t *testing.T) {
	cfg := &config.Config{}
	tab := &Tab{cfg: cfg}
	tab.SetName("build")
	tab.SetTitle("◐ some task")

	if got := tab.DisplayTitle(); got != "build" {
		t.Errorf("option off: DisplayTitle = %q, want %q", got, "build")
	}
	cfg.Tabs.StatusGlyphOnNamedTabs = true
	if got := tab.DisplayTitle(); got != "◐ build" {
		t.Errorf("option on: DisplayTitle = %q, want %q", got, "◐ build")
	}
	tab.SetTitle("zsh: ~/git")
	if got := tab.DisplayTitle(); got != "build" {
		t.Errorf("title without glyph: DisplayTitle = %q, want %q", got, "build")
	}
	tab.Host = "kh"
	tab.SetTitle("✳ done")
	if got := tab.DisplayTitle(); got != "kh: ✳ build" {
		t.Errorf("remote: DisplayTitle = %q, want %q", got, "kh: ✳ build")
	}
}

func TestGlyphState(t *testing.T) {
	cases := []struct{ title, want string }{
		{"✳ Claude Code", GlyphIdle},
		{"⠐ Claude Code", GlyphWorking},
		{"⠂ Claude Code", GlyphWorking},
		{"◐ fixing-xyphia", GlyphWorking},
		{"◓ x", GlyphWorking},
		{"◑ x", GlyphWorking},
		{"◒ x", GlyphWorking},
		// Codex, as captured from codex-cli 0.163.0 in a xerotty tab.
		{"⠹ codexprobe", GlyphWorking},
		{"⠹ ⠹ | codexprobe", GlyphWorking},
		{"⠏ | codexprobe", GlyphWorking},
		{"codexprobe", ""},
		{"Reply with hi | codexprobe", ""},
		// Unknown glyphs pass through unclassified.
		{"🚀 deploy", ""},
		{"● build", ""},
		{"", ""},
	}
	for _, c := range cases {
		if got := GlyphState(StatusGlyphs(c.title)); got != c.want {
			t.Errorf("GlyphState(StatusGlyphs(%q)) = %q, want %q", c.title, got, c.want)
		}
	}
}

func TestTrimHost(t *testing.T) {
	cases := []struct {
		host, label, want string
		ok                bool
	}{
		{"", "vim: notes", "vim: notes", true},
		{"kh", "kh: vim", "vim", true},
		{"kh", "kh: kh: vim", "kh: vim", true},
		{"kh", "vim", "", false},
		{"kh", "xlin: vim", "", false},
		{"kh", "kh:vim", "", false},
	}
	for _, c := range cases {
		got, ok := TrimHost(c.host, c.label)
		if ok != c.ok || (ok && got != c.want) {
			t.Errorf("TrimHost(%q, %q) = %q, %v; want %q, %v", c.host, c.label, got, ok, c.want, c.ok)
		}
	}
}

// fgSource is a terminal whose foreground process the test sets.
type fgSource struct {
	terminal.Source
	fg    string
	drops bool
}

func (s *fgSource) ForegroundProcessName() string { return s.fg }
func (s *fgSource) DropsStaleTitle() bool         { return s.drops }

// The tab applies the stale-title rule unless its daemon already does.
func TestStaleTitleHasOneOwner(t *testing.T) {
	for _, daemonDrops := range []bool{false, true} {
		src := &fgSource{fg: "vim", drops: daemonDrops}
		tab := &Tab{Terminal: src}
		tab.SetTitle("Thanks for flying Vim!")
		_ = tab.DisplayTitle()
		src.fg = "zsh"
		tab.foregroundAt = time.Time{}
		want := "zsh"
		if daemonDrops {
			want = "Thanks for flying Vim!"
		}
		if got := tab.DisplayTitle(); got != want {
			t.Errorf("daemon drops %v: DisplayTitle = %q, want %q", daemonDrops, got, want)
		}
	}
}
