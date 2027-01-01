package supervise

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// A pidfile deleted under a running supervisor (macOS tmp_cleaner)
// comes back, and none is left behind once the supervisor stops.
func TestKeepPIDFileRestoresDeleted(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "d.sock")
	if err := writePIDFile(sock); err != nil {
		t.Fatal(err)
	}
	stop := keepPIDFile(sock, 5*time.Millisecond, t.Logf)
	if err := os.Remove(PIDFilePath(sock)); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		pf, err := ReadPIDFile(sock)
		if err == nil {
			if pf.PID != os.Getpid() || !pf.Upgrade {
				t.Fatalf("pidfile = %+v", pf)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("pidfile not rewritten after deletion")
		}
		time.Sleep(time.Millisecond)
	}
	stop()
	removePIDFile(sock)
	time.Sleep(20 * time.Millisecond)
	if _, err := os.Stat(PIDFilePath(sock)); !os.IsNotExist(err) {
		t.Fatalf("pidfile back after stop: %v", err)
	}
}
