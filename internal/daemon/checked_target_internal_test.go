package daemon

import (
	"testing"
	"time"

	"github.com/LXXero/xerotty/internal/config"
	"github.com/LXXero/xerotty/internal/protocol"
	"github.com/LXXero/xerotty/internal/terminal"
)

// Between the comparison and the release, neither a rename nor a title
// change completes.
func TestHeldTargetStopsRenameAndTitle(t *testing.T) {
	cfg := config.Default()
	term, err := terminal.NewWithCmd(&cfg, 80, 24, "", &terminal.LaunchCmd{Argv: []string{"cat"}})
	if err != nil {
		t.Skipf("PTY unavailable: %v", err)
	}
	t.Cleanup(term.Close)
	for name, change := range map[string]func(*Tab){
		"rename": func(tab *Tab) { tab.setName("deploy") },
		"title":  func(tab *Tab) { tab.SetTitle("deploy") },
	} {
		t.Run(name, func(t *testing.T) {
			tab := &Tab{ID: 1, Term: term, title: "✳ build"}
			label := "build"
			compare := tab.holdTarget(&protocol.InputChecked{Label: &label})
			release, ok := compare()
			if !ok {
				t.Fatal("the label did not match")
			}
			done := make(chan struct{})
			go func() { change(tab); close(done) }()
			select {
			case <-done:
				t.Fatal("the change completed while the target was held")
			case <-time.After(50 * time.Millisecond):
			}
			release()
			<-done
			if _, ok := compare(); ok {
				t.Error("the old label still matches")
			}
		})
	}
}

func TestUnreadableForegroundMatchesNothing(t *testing.T) {
	cfg := config.Default()
	term, err := terminal.NewWithCmd(&cfg, 80, 24, "", &terminal.LaunchCmd{Argv: []string{"cat"}})
	if err != nil {
		t.Skipf("PTY unavailable: %v", err)
	}
	term.Close()
	unknown := ""
	if _, ok := (&Tab{ID: 1, Term: term}).holdTarget(&protocol.InputChecked{Foreground: &unknown})(); ok {
		t.Error("an unreadable foreground process matched")
	}
}
