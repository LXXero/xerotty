package daemonsource

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/LXXero/xerotty/internal/clientproto"
	"github.com/LXXero/xerotty/internal/config"
	"github.com/LXXero/xerotty/internal/daemon"
	"github.com/LXXero/xerotty/internal/terminal"
	"github.com/LXXero/xerotty/internal/testutil"
)

// TestSourceMouseModeMirrored: the mouse tracking an app turns on in a
// daemon tab reaches the client Source over TabState, so the GUI can
// report mouse events to it, and turning it off is mirrored too.
func TestSourceMouseModeMirrored(t *testing.T) {
	sockPath := filepath.Join(testutil.SockDir(t), "xerottyd.sock")
	cfg := config.Default()
	d := daemon.New(&cfg, sockPath)
	doneRun := make(chan error, 1)
	go func() { doneRun <- d.Run() }()
	defer func() { _ = d.Stop(); <-doneRun }()
	time.Sleep(50 * time.Millisecond)

	cli, err := clientproto.Dial(sockPath)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer cli.Close()
	if _, err := cli.Hello("mouse-test"); err != nil {
		t.Fatalf("hello: %v", err)
	}
	go cli.Run()
	if err := cli.Attach("", false); err != nil {
		t.Fatalf("attach: %v", err)
	}
	<-cli.Attached()

	hub := NewHub(cli)
	defer hub.Stop()
	src, err := hub.NewTab(80, 24, "")
	if err != nil {
		t.Fatalf("new tab: %v", err)
	}
	time.Sleep(300 * time.Millisecond)

	// What Claude Code's fullscreen mode sends, then the reset on exit.
	cmd := `printf '\033[?1000h\033[?1002h\033[?1003h\033[?1006h'; sleep 2; printf '\033[?1003l\033[?1006l'; sleep 5` + "\r"
	if _, err := src.Write([]byte(cmd)); err != nil {
		t.Fatalf("write: %v", err)
	}
	waitFor := func(want terminal.MouseMode) {
		deadline := time.Now().Add(4 * time.Second)
		for src.MouseMode() != want {
			if time.Now().After(deadline) {
				t.Fatalf("MouseMode = %+v, never became %+v", src.MouseMode(), want)
			}
			select {
			case <-src.DataChan():
			case <-time.After(50 * time.Millisecond):
			}
		}
	}
	waitFor(terminal.MouseMode{Tracking: 1003, SGR: true})
	waitFor(terminal.MouseMode{})
}
