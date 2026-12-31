package terminal

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/LXXero/xerotty/internal/config"
)

// newCatTerminal runs cat on a PTY: the tty echoes what is typed and
// nothing else ever appears.
func newCatTerminal(t *testing.T) *Terminal {
	t.Helper()
	cfg := config.Default()
	term, err := NewWithCmd(&cfg, 80, 24, "", &LaunchCmd{Argv: []string{"cat"}})
	if err != nil {
		t.Skipf("PTY unavailable: %v", err)
	}
	t.Cleanup(term.Close)
	return term
}

func wireText(s Screen) string {
	var sb strings.Builder
	for _, row := range s.Grid {
		for _, c := range row {
			sb.WriteString(c.Content)
		}
	}
	return sb.String()
}

func waitScreen(t *testing.T, term *Terminal, want string) Screen {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if s := term.Screen(); strings.Contains(wireText(s), want) {
			return s
		}
	}
	t.Fatalf("%q never appeared on screen", want)
	return Screen{}
}

func TestWriteCheckedUnchangedTab(t *testing.T) {
	term := newCatTerminal(t)
	s := term.Screen()
	written, seq, err := term.WriteChecked(nil, s.InputSeq, s.ScreenSeq, []byte("report"))
	if err != nil || !written || seq != s.InputSeq+1 {
		t.Fatalf("WriteChecked = %v, %d, %v; want true, %d, nil", written, seq, err, s.InputSeq+1)
	}
	after := waitScreen(t, term, "report")
	if after.InputSeq != seq {
		t.Errorf("input counter %d after the write, want the returned %d", after.InputSeq, seq)
	}
	if after.ScreenSeq <= s.ScreenSeq {
		t.Errorf("screen counter %d did not go up from %d", after.ScreenSeq, s.ScreenSeq)
	}
}

// Each change alone must stop the write: the other counter is always
// passed with its current value.
func TestWriteCheckedRefusesAChangedTab(t *testing.T) {
	for _, tc := range []struct {
		name   string
		input  bool
		change func(*Terminal)
	}{
		{"typed key", true, func(tm *Terminal) { tm.Write([]byte("k")) }},
		{"queued input", true, func(tm *Terminal) { _, _ = tm.WriteCancel(nil, []byte("k"), nil) }},
		{"paste", true, func(tm *Terminal) { tm.Paste("k") }},
		{"output", false, func(tm *Terminal) { tm.FeedOutput([]byte("k")) }},
		{"resize", false, func(tm *Terminal) { tm.Resize(70, 20) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			term := newCatTerminal(t)
			s := term.Screen()
			tc.change(term)
			if tc.input {
				s.ScreenSeq = waitScreen(t, term, "k").ScreenSeq
			} else {
				s.InputSeq = term.InputSeq()
			}
			before := term.InputSeq()
			written, _, err := term.WriteChecked(nil, s.InputSeq, s.ScreenSeq, []byte("report"))
			if written || err != nil {
				t.Fatalf("WriteChecked = %v, %v; want false, nil", written, err)
			}
			if term.InputSeq() != before {
				t.Error("a refused write was counted as input")
			}
			term.Write([]byte("END"))
			if text := wireText(waitScreen(t, term, "END")); strings.Contains(text, "report") {
				t.Errorf("a refused write reached the program: %q", strings.TrimSpace(text))
			}
		})
	}
}

// A key that is still waiting for the write slot already stops a
// checked write, whichever of the two gets the slot first.
func TestWriteCheckedRefusesBehindAWaitingKey(t *testing.T) {
	term := newCatTerminal(t)
	s := term.Screen()
	slot := term.writeSlot()
	slot <- struct{}{}
	go term.Write([]byte("k"))
	for deadline := time.Now().Add(5 * time.Second); term.InputSeq() == s.InputSeq; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the waiting key was never counted")
		}
	}
	result := make(chan bool, 1)
	go func() {
		written, _, _ := term.WriteChecked(nil, s.InputSeq, s.ScreenSeq, []byte("report"))
		result <- written
	}()
	<-slot
	if <-result {
		t.Fatal("wrote although a key was waiting")
	}
}

func TestWriteCheckedTooLargeOrCancelled(t *testing.T) {
	term := newCatTerminal(t)
	s := term.Screen()
	if written, _, err := term.WriteChecked(nil, s.InputSeq, s.ScreenSeq, make([]byte, MaxCheckedWrite+1)); written || !errors.Is(err, ErrCheckedWriteTooLarge) {
		t.Errorf("oversized: %v, %v", written, err)
	}
	slot := term.writeSlot()
	slot <- struct{}{}
	cancel := make(chan struct{})
	close(cancel)
	written, _, err := term.WriteChecked(cancel, s.InputSeq, s.ScreenSeq, []byte("report"))
	<-slot
	if written || !errors.Is(err, ErrWriteCancelled) {
		t.Errorf("cancelled: %v, %v", written, err)
	}
	if term.InputSeq() != s.InputSeq {
		t.Error("a write that never happened was counted as input")
	}
}

// WriteCancel frees the write slot between chunks. A checked write whose
// counters were read after it began must not land in the gap.
func TestWriteCheckedRefusesBetweenChunks(t *testing.T) {
	cfg := config.Default()
	cmd := &LaunchCmd{Argv: []string{"sh", "-c", "stty raw -echo; echo ready; exec cat >/dev/null"}}
	term, err := NewWithCmd(&cfg, 80, 24, "", cmd)
	if err != nil {
		t.Skipf("PTY unavailable: %v", err)
	}
	t.Cleanup(term.Close)
	waitScreen(t, term, "ready")

	chunks := 0
	_, err = term.WriteCancel(nil, make([]byte, 2*inputWriteChunk), func(int) {
		chunks++
		if chunks != 1 {
			return
		}
		s := term.Screen()
		if written, _, err := term.WriteChecked(nil, s.InputSeq, s.ScreenSeq, []byte("report")); written || err != nil {
			t.Errorf("between chunks: WriteChecked = %v, %v; want false, nil", written, err)
		}
	})
	if err != nil || chunks != 2 {
		t.Fatalf("WriteCancel wrote %d chunks, %v; want 2, nil", chunks, err)
	}
	s := term.Screen()
	if written, _, err := term.WriteChecked(nil, s.InputSeq, s.ScreenSeq, []byte("report")); !written || err != nil {
		t.Fatalf("after the write: WriteChecked = %v, %v; want true, nil", written, err)
	}
}

// A held write slot refuses at once: waiting would let the write happen
// after the caller stopped waiting for it.
func TestWriteCheckedRefusesABusySlot(t *testing.T) {
	term := newCatTerminal(t)
	s := term.Screen()
	slot := term.writeSlot()
	slot <- struct{}{}
	defer func() { <-slot }()
	result := make(chan error, 1)
	go func() {
		written, _, err := term.WriteChecked(nil, s.InputSeq, s.ScreenSeq, []byte("report"))
		if written {
			err = errors.New("wrote without the slot")
		}
		result <- err
	}()
	select {
	case err := <-result:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("WriteChecked waited for the slot")
	}
	if term.InputSeq() != s.InputSeq {
		t.Error("a refused write was counted as input")
	}
}

// The target is compared only when the counters match, a refusal by it
// is not counted as input, and it is released once per write.
func TestWriteCheckedTarget(t *testing.T) {
	term := newCatTerminal(t)
	s := term.Screen()
	compared, released := 0, make(chan struct{}, 4)
	target := func(ok bool) Target {
		return func() (func(), bool) {
			compared++
			return func() { released <- struct{}{} }, ok
		}
	}
	if written, _, err := term.WriteCheckedTarget(nil, s.InputSeq+1, s.ScreenSeq, target(true), []byte("report")); written || err != nil || compared != 0 {
		t.Fatalf("moved counter: %v, %v, compared %d times; want false, nil, 0", written, err, compared)
	}
	if written, _, err := term.WriteCheckedTarget(nil, s.InputSeq, s.ScreenSeq, target(false), []byte("report")); written || err != nil || compared != 1 {
		t.Fatalf("other target: %v, %v, compared %d times; want false, nil, 1", written, err, compared)
	}
	if term.InputSeq() != s.InputSeq || len(released) != 0 {
		t.Fatal("a refused write was counted as input, or released a target it doesn't hold")
	}
	if written, seq, err := term.WriteCheckedTarget(nil, s.InputSeq, s.ScreenSeq, target(true), []byte("report")); !written || seq != s.InputSeq+1 || err != nil {
		t.Fatalf("matching target: %v, %d, %v; want true, %d, nil", written, seq, err, s.InputSeq+1)
	}
	waitScreen(t, term, "report")
	if len(released) != 1 {
		t.Errorf("released %d times, want once", len(released))
	}
}

// A program that has stopped reading blocks the write for ever. The
// target must not stay held with it: the PTY reader may need it.
func TestWriteCheckedTargetReleasesAStalledWrite(t *testing.T) {
	cfg := config.Default()
	term, err := NewWithCmd(&cfg, 80, 24, "", &LaunchCmd{Argv: []string{"sh", "-c", "stty raw -echo; echo ready; exec sleep 60"}})
	if err != nil {
		t.Skipf("PTY unavailable: %v", err)
	}
	t.Cleanup(term.Close)
	waitScreen(t, term, "ready")
	for i := 0; i < 64; i++ {
		s := term.Screen()
		released, finished, cancel := make(chan struct{}), make(chan struct{}), make(chan struct{})
		go func() {
			defer close(finished)
			_, _, _ = term.WriteCheckedTarget(cancel, s.InputSeq, s.ScreenSeq,
				func() (func(), bool) { return func() { close(released) }, true }, make([]byte, MaxCheckedWrite))
		}()
		select {
		case <-released:
		case <-time.After(5 * time.Second):
			t.Fatal("the target is still held")
		}
		select {
		case <-finished:
			continue
		case <-time.After(200 * time.Millisecond):
			close(cancel)
			<-finished
			return // stalled, and released
		}
	}
	t.Fatal("no write ever stalled")
}
