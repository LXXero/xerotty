package supervise

import (
	"encoding/json"
	"os"
	"sync"
	"time"
)

// PIDFile is what a supervisor that handles SIGUSR2 upgrades writes
// next to its wire socket. `serve --upgrade` reads it to tell such a
// supervisor from one that predates the feature: both own the socket
// (SO_PEERCRED names either), but an old one ignores SIGUSR2, and
// the CLI has to take its crash-resume path instead.
type PIDFile struct {
	PID     int  `json:"pid"`
	Upgrade bool `json:"upgrade"`
}

// PIDFilePath is the pidfile for the supervisor serving socketPath.
func PIDFilePath(socketPath string) string { return socketPath + ".supervisor" }

// ReadPIDFile reads the supervisor pidfile for socketPath. A stale
// file is the caller's problem: compare PID with the socket's peer.
func ReadPIDFile(socketPath string) (PIDFile, error) {
	var pf PIDFile
	b, err := os.ReadFile(PIDFilePath(socketPath))
	if err != nil {
		return pf, err
	}
	err = json.Unmarshal(b, &pf)
	return pf, err
}

func writePIDFile(socketPath string) error {
	b, _ := json.Marshal(PIDFile{PID: os.Getpid(), Upgrade: true})
	tmp := PIDFilePath(socketPath) + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, PIDFilePath(socketPath))
}

// pidFileRefresh is how often a running supervisor rewrites its
// pidfile. macOS's daily tmp_cleaner deletes regular files in /tmp
// (where the socket lives there) that nothing has touched for 3 days,
// but leaves sockets alone: a supervisor up longer than that lost its
// pidfile, and every `serve --upgrade` after took it for one that
// cannot upgrade and fell back to SIGKILLing its child. Rewriting it
// also brings back one deleted by anything else.
const pidFileRefresh = time.Hour

// keepPIDFile rewrites the pidfile every interval until the returned
// stop func is called; stop returns only once no rewrite is running,
// so a removePIDFile after it cannot be undone by a late write.
func keepPIDFile(socketPath string, interval time.Duration, logf func(string, ...any)) (stop func()) {
	done := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		t := time.NewTicker(interval)
		defer t.Stop()
		for {
			select {
			case <-done:
				return
			case <-t.C:
				if err := writePIDFile(socketPath); err != nil {
					logf("rewrite pidfile: %v", err)
				}
			}
		}
	}()
	var once sync.Once
	return func() {
		once.Do(func() { close(done) })
		wg.Wait()
	}
}

// removePIDFile removes the pidfile only if it is still ours.
func removePIDFile(socketPath string) {
	if pf, err := ReadPIDFile(socketPath); err == nil && pf.PID == os.Getpid() {
		_ = os.Remove(PIDFilePath(socketPath))
	}
}
