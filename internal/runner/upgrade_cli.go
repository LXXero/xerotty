// `xerotty serve --upgrade`: find what owns the daemon socket, make
// it run the binary now installed, and only then say it worked. Three
// shapes of daemon can own the socket:
//
//   - a supervisor that handles SIGUSR2 (it writes a pidfile saying
//     so): it asks its child to hand off, starts the new binary, and
//     re-execs itself;
//   - a supervisor that predates that (no pidfile; it ignores
//     SIGUSR2): its daemon child gets SIGUSR2 and execs the new
//     binary in place with a full handoff. Only a child that does not
//     is SIGKILLed, so the crash-resume path restarts it from the
//     binary on disk, which restores less;
//   - an unsupervised daemon: SIGUSR2 execs it in place, and the new
//     image adopts it into a supervisor.
//
// "Worked" is checked against the kernel, not inferred from the pid
// being alive: the processes must map the target binary's inode.
// A daemon that already runs the target is left alone unless --force.

package runner

import (
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/LXXero/xerotty/internal/clientproto"
	"github.com/LXXero/xerotty/internal/handoff"
	"github.com/LXXero/xerotty/internal/supervise"
)

const upgradeMsg = "xerotty serve --upgrade: "

// defaultUpgradeWait bounds how long --upgrade waits for the new code
// to be serving; XEROTTY_UPGRADE_TIMEOUT (a Go duration) overrides it.
const defaultUpgradeWait = 30 * time.Second

var errNoMaps = errors.New("this system cannot show which binary a process runs")

// fileID identifies a binary on disk the way /proc/<pid>/maps does.
type fileID struct {
	dev, ino uint64
	path     string
}

func statFile(path string) (fileID, error) {
	fi, err := os.Stat(path)
	if err != nil {
		return fileID{}, err
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return fileID{}, fmt.Errorf("stat %s: no inode", path)
	}
	return fileID{dev: uint64(st.Dev), ino: uint64(st.Ino), path: path}, nil
}

// isDaemonChildArgv matches the argv a supervisor gives its daemon
// child: `<bin> serve --child ...`.
func isDaemonChildArgv(args []string) bool {
	serve := false
	for _, a := range args {
		switch a {
		case "serve":
			serve = true
		case "--child":
			return serve
		}
	}
	return false
}

// procInfo is what the CLI needs to know about a process to tell a
// daemon child from the daemon that owns the socket.
type procInfo struct {
	ppid int
	argv []string
}

// socketOwner resolves the pid at the other end of a connection to
// the daemon socket to the daemon that owns it, and to its daemon
// child when the peer is that child (0: not known yet). The peer is
// not the same process everywhere: Linux's SO_PEERCRED names the
// process that called listen() — the supervisor when there is one —
// while macOS's LOCAL_PEERPID names the one that accepted, which
// under a supervisor is the daemon child holding the inherited
// listener. Taking that child for an unsupervised daemon sends it
// down the adoption path, which waits for a supervisor that never
// appears. A daemon child orphaned to init has no supervisor left
// and is treated as the owner.
func socketOwner(peer int, info func(int) (procInfo, error)) (owner, child int) {
	pi, err := info(peer)
	if err != nil || pi.ppid <= 1 || !isDaemonChildArgv(pi.argv) {
		return peer, 0
	}
	return pi.ppid, peer
}

func upgradeCLI(socketPath string, force bool) int {
	conn, err := net.Dial("unix", socketPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, upgradeMsg+"no daemon on %s: %v\n", socketPath, err)
		return 1
	}
	uc, ok := conn.(*net.UnixConn)
	if !ok {
		conn.Close()
		fmt.Fprintln(os.Stderr, upgradeMsg+"not a unix socket connection")
		return 1
	}
	peer, err := peerPID(uc)
	conn.Close()
	if err != nil {
		fmt.Fprintf(os.Stderr, upgradeMsg+"peer pid: %v\n", err)
		return 1
	}
	pid, child := socketOwner(peer, procInfoOf)

	target := os.Getenv("XEROTTY_UPGRADE_BINARY")
	if target == "" {
		if target, err = exePath(pid); err != nil {
			target = upgradeTargetBinary()
		}
	}
	target = resolveTarget(target, upgradeTargetBinary)
	id, err := statFile(target)
	if err != nil {
		fmt.Fprintf(os.Stderr, upgradeMsg+"target binary: %v\n", err)
		return 1
	}
	u := &upgrader{sock: socketPath, pid: pid, target: target, id: id, wait: defaultUpgradeWait, force: force}
	if d, err := time.ParseDuration(os.Getenv("XEROTTY_UPGRADE_TIMEOUT")); err == nil && d > 0 {
		u.wait = d
	}

	// A supervisor between children has none for a moment.
	for deadline := time.Now().Add(time.Second); child == 0 && time.Now().Before(deadline); {
		if child = daemonChild(pid); child == 0 {
			time.Sleep(50 * time.Millisecond)
		}
	}
	pf, pfErr := supervise.ReadPIDFile(socketPath)
	switch {
	case pfErr == nil && pf.PID == pid && pf.Upgrade:
		return u.supervised(child)
	case child > 0:
		return u.oldSupervisor(child)
	default:
		return u.unsupervised()
	}
}

// resolveTarget turns the chosen target into an absolute path. A
// bare name (no separator) is a PATH lookup, never a file in the cwd:
// os.Stat would accept ./xerotty while exec.Command then fails to
// find "xerotty" on PATH. A bare name that is not on PATH falls back
// to fallback (the CLI's own executable, re-stat'd). A relative path
// with a separator is made absolute so messages and the handoff name
// one file.
func resolveTarget(target string, fallback func() string) string {
	if !strings.ContainsRune(target, os.PathSeparator) {
		if p, err := exec.LookPath(target); err == nil {
			target = p
		} else if fb := fallback(); strings.ContainsRune(fb, os.PathSeparator) {
			target = fb
		} else {
			return target // let statFile report it
		}
	}
	if abs, err := filepath.Abs(target); err == nil {
		return abs
	}
	return target
}

type upgrader struct {
	sock   string
	pid    int // owner of the socket
	target string
	id     fileID
	wait   time.Duration
	force  bool // upgrade even what already runs the target
}

// already reports whether every pid provably maps the target already.
// Where maps cannot be read it is false: upgrade rather than guess.
func (u *upgrader) already(pids ...int) bool {
	for _, pid := range pids {
		if ok, _, err := mapsFile(pid, u.id); err != nil || !ok {
			return false
		}
	}
	return true
}

// validate runs the target's handoff gate before anything is
// signalled. The supervisor gates its own upgrades, but on the paths
// where the CLI acts directly a broken install would otherwise be
// what the daemon child restarts from, and every session would go
// with it.
func (u *upgrader) validate() error {
	dir, err := os.MkdirTemp("", "xerotty-upgrade-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	probe := filepath.Join(dir, "probe")
	st := &handoff.State{WireListenFD: -1, MCPListenFD: -1}
	if err := st.WriteFile(probe); err != nil {
		return err
	}
	out, err := exec.Command(u.target, "serve", "--validate-handoff", probe).CombinedOutput()
	if err != nil {
		return fmt.Errorf("%s rejected handoff v%d (%v: %s)", u.target, handoff.Version, err, strings.TrimSpace(string(out)))
	}
	return nil
}

// runs reports whether pid maps the target binary. Where that cannot
// be read, it is true: the caller's other checks (a new pid) are all
// there is.
func (u *upgrader) runs(pid int) bool {
	ok, _, err := mapsFile(pid, u.id)
	return ok || errors.Is(err, errNoMaps)
}

// describe says what pid runs, for failure messages.
func (u *upgrader) describe(pid int) string {
	ok, mapped, err := mapsFile(pid, u.id)
	switch {
	case err != nil:
		return "an unknown binary (" + err.Error() + ")"
	case ok:
		return u.target
	}
	return describeMapped(mapped)
}

func describeMapped(mapped string) string {
	if mapped == "" {
		return "an old binary"
	}
	return "the old binary " + mapped
}

func (u *upgrader) platformNote() string {
	if _, _, err := mapsFile(os.Getpid(), u.id); errors.Is(err, errNoMaps) {
		return " (" + err.Error() + ": checked that the daemon restarted, not which binary it runs)"
	}
	return ""
}

// until polls cond until it holds or u.wait passes. A non-nil error
// from cond ends the wait at once.
func (u *upgrader) until(cond func() (bool, error)) error {
	deadline := time.Now().Add(u.wait)
	for time.Now().Before(deadline) {
		ok, err := cond()
		if err != nil {
			return err
		}
		if ok {
			return nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	return errTimeout
}

var errTimeout = errors.New("timed out")

func (u *upgrader) alive() error {
	if err := syscall.Kill(u.pid, 0); err != nil {
		return fmt.Errorf("daemon %d died during the upgrade — check its log; sessions may be lost", u.pid)
	}
	return nil
}

// serving reports whether a daemon answers the wire handshake.
// Dialing alone proves nothing: the listener outlives every child.
func (u *upgrader) serving() bool {
	conn, err := net.DialTimeout("unix", u.sock, time.Second)
	if err != nil {
		return false
	}
	c := clientproto.Wrap(conn)
	defer c.Close()
	done := make(chan error, 1)
	go func() {
		_, err := c.Hello("serve-upgrade")
		done <- err
	}()
	select {
	case err := <-done:
		// A daemon that refuses only this build's protocol version
		// (it speaks the previous one) did answer the handshake.
		var refused *clientproto.VersionRefusedError
		return err == nil || (errors.As(err, &refused) && refused.Retryable())
	case <-time.After(3 * time.Second):
		return false
	}
}

// supervised: the supervisor hands off its child and re-execs itself.
func (u *upgrader) supervised(child int) int {
	if child == 0 {
		fmt.Fprintf(os.Stderr, upgradeMsg+"supervisor %d has no daemon child right now; try again in a moment\n", u.pid)
		return 1
	}
	if !u.force && u.already(u.pid, child) {
		fmt.Fprintf(os.Stderr, upgradeMsg+"supervisor %d and daemon child %d already run %s; nothing to do (--force upgrades anyway)\n", u.pid, child, u.target)
		return 0
	}
	if err := syscall.Kill(u.pid, syscall.SIGUSR2); err != nil {
		fmt.Fprintf(os.Stderr, upgradeMsg+"signal supervisor %d: %v\n", u.pid, err)
		return 1
	}
	fmt.Fprintf(os.Stderr, upgradeMsg+"asked supervisor %d to upgrade daemon child %d to %s\n", u.pid, child, u.target)
	var next int
	err := u.until(func() (bool, error) {
		if err := u.alive(); err != nil {
			return false, err
		}
		next = daemonChild(u.pid)
		return next > 0 && next != child && u.runs(next) && u.runs(u.pid) && u.serving(), nil
	})
	if err == nil {
		fmt.Fprintf(os.Stderr, upgradeMsg+"upgraded: supervisor %d and daemon child %d run %s%s\n", u.pid, next, u.target, u.platformNote())
		return 0
	}
	if err != errTimeout {
		fmt.Fprintln(os.Stderr, upgradeMsg+"FAILED: "+err.Error())
		return 1
	}
	next = daemonChild(u.pid)
	switch {
	case next == child:
		fmt.Fprintf(os.Stderr, upgradeMsg+"FAILED: daemon child %d was never replaced and still runs %s — the supervisor refused the upgrade; its log says why\n", child, u.describe(child))
	case next == 0:
		fmt.Fprintf(os.Stderr, upgradeMsg+"FAILED: supervisor %d has no daemon child after %s — check its log\n", u.pid, u.wait)
	default:
		fmt.Fprintf(os.Stderr, upgradeMsg+"FAILED: within %s: daemon child %d runs %s; supervisor %d runs %s\n", u.wait, next, u.describe(next), u.pid, u.describe(u.pid))
	}
	return 1
}

// oldSupervisor: a supervisor that ignores SIGUSR2. Its daemon child
// does not: every supervised child arms SIGUSR2, and one whose
// supervisor never announced that it runs upgrades (CapsMsg) answers
// it as an unsupervised daemon does — a full handoff (screens, modes,
// margins, scrollback index) and an exec of the new binary in place.
// The pid stays, so the shells stay its children, and the control fd
// rides through, so it stays supervised. Only when that does not
// happen, and the child provably still maps another binary, is it
// SIGKILLed: the supervisor's crash resume then
// restarts it from the binary at its path with whatever state it last
// streamed, which on supervisors this old means no screens.
func (u *upgrader) oldSupervisor(child int) int {
	if !u.force && u.already(child) {
		fmt.Fprintf(os.Stderr, upgradeMsg+"daemon child %d already runs %s (--force upgrades it anyway). Supervisor %d predates in-place upgrades and keeps its old code until `xerotty serve` is restarted (which loses the sessions).\n", child, u.target, u.pid)
		return 0
	}
	if err := u.validate(); err != nil {
		fmt.Fprintf(os.Stderr, upgradeMsg+"FAILED: %v — nothing was signalled, daemon child %d untouched\n", err, child)
		return 1
	}
	fmt.Fprintf(os.Stderr, upgradeMsg+"supervisor %d predates in-place upgrades (it ignores SIGUSR2), or its pidfile %s was deleted (then its child ignores SIGUSR2 too and gets killed and crash-resumed).\n", u.pid, supervise.PIDFilePath(u.sock))
	fmt.Fprintf(os.Stderr, upgradeMsg+"sending SIGUSR2 to its daemon child %d: it hands off its sessions and execs %s in place.\n", child, u.target)
	next, err := u.childExec(child)
	switch {
	case err == nil && next == child:
		fmt.Fprintf(os.Stderr, upgradeMsg+"daemon child %d re-executed in place, runs %s and is serving%s. Supervisor %d still runs its old code until `xerotty serve` is restarted.\n", child, u.target, u.platformNote(), u.pid)
		return 0
	case err == nil:
		fmt.Fprintf(os.Stderr, upgradeMsg+"daemon child %d exited instead of re-executing; supervisor %d resumed its sessions in daemon child %d, which runs %s%s.\n"+crashResumeWarning, child, u.pid, next, u.target, u.platformNote())
		return 0
	case errors.Is(err, errSupervisorDied):
		fmt.Fprintln(os.Stderr, upgradeMsg+"FAILED: "+err.Error())
		return 1
	}
	return u.noHandoff(child, err)
}

// childVerdict is what one last look at a daemon child shows after
// the wait for its handoff ran out.
type childVerdict int

const (
	childGone    childVerdict = iota // no longer the supervisor's daemon child
	childServing                     // maps the target and answers the handshake
	childUnsure                      // cannot be shown to run the old binary
	childStuck                       // provably maps a binary that is not the target
)

// judgeChild decides from that look. Only positive evidence that the
// child still runs another binary makes it childStuck: failing to
// observe something (no lsof, no handshake) never leads to a SIGKILL.
func judgeChild(isChild, mapsTarget bool, mapsErr error, serving func() bool) childVerdict {
	switch {
	case !isChild:
		return childGone
	case mapsErr != nil:
		return childUnsure
	case !mapsTarget:
		return childStuck
	case serving():
		return childServing
	}
	return childUnsure
}

// noHandoff follows a wait that saw no handoff from child. The wait
// can miss one that happened (macOS once failed to find a child that
// had exec'd in place), so the child is looked at again, and is
// SIGKILLed only when it provably still runs another binary.
func (u *upgrader) noHandoff(child int, waitErr error) int {
	ok, mapped, mapsErr := mapsFile(child, u.id)
	switch judgeChild(daemonChild(u.pid) == child, ok, mapsErr, u.serving) {
	case childServing:
		fmt.Fprintf(os.Stderr, upgradeMsg+"daemon child %d runs %s and is serving, but its handoff was not seen (%v); left running. Supervisor %d still runs its old code until `xerotty serve` is restarted.\n", child, u.target, waitErr, u.pid)
		return 0
	case childGone:
		if next := daemonChild(u.pid); next > 0 && next != child && u.runs(next) && u.serving() {
			fmt.Fprintf(os.Stderr, upgradeMsg+"daemon child %d exited instead of re-executing; supervisor %d resumed its sessions in daemon child %d, which runs %s%s.\n"+crashResumeWarning, child, u.pid, next, u.target, u.platformNote())
			return 0
		}
		fmt.Fprintf(os.Stderr, upgradeMsg+"FAILED: daemon child %d is gone and supervisor %d has no daemon child serving %s (%v) — check its log\n", child, u.pid, u.target, waitErr)
		return 1
	case childUnsure:
		what := "runs " + u.target + " but does not answer the handshake"
		if mapsErr != nil {
			what = "cannot be shown to run the old binary (" + mapsErr.Error() + ")"
		}
		fmt.Fprintf(os.Stderr, upgradeMsg+"FAILED: daemon child %d did not confirm a re-exec (%v) and %s; not killing it — check its log\n", child, waitErr, what)
		return 1
	}
	fmt.Fprintf(os.Stderr, upgradeMsg+"daemon child %d did not re-execute (%v) and still runs %s.\n", child, waitErr, describeMapped(mapped))
	return u.killChild(child)
}

// crashResumeWarning follows any upgrade that went through the crash
// resume of a supervisor predating in-place upgrades.
const crashResumeWarning = upgradeMsg + "WARNING: that supervisor's crash resume does not restore screens, and an old daemon child streamed no terminal modes to it either: full-screen apps (mutt, vim, less, htop) may show a blank or stale screen, scroll wrongly or misread arrow keys until they redraw. Restart the ones that misbehave.\n"

var errSupervisorDied = errors.New("supervisor died")

// childExec signals child to exec the target in place and waits for
// proof. A same-pid exec is proved by the wire connection held across
// it dropping (the handoff disconnects every client first) followed
// by that pid mapping the target and answering the handshake — the
// mapping alone proves nothing when the target is the binary already
// running (--force). Returns the daemon child serving afterwards:
// child itself, or a new one when child exited and the supervisor
// resumed it.
func (u *upgrader) childExec(child int) (int, error) {
	dropped, err := u.holdConn()
	if err != nil {
		return 0, fmt.Errorf("cannot watch the handoff: %w", err)
	}
	if err := syscall.Kill(child, syscall.SIGUSR2); err != nil {
		return 0, fmt.Errorf("signal: %w", err)
	}
	var next int
	err = u.until(func() (bool, error) {
		if err := u.alive(); err != nil {
			return false, fmt.Errorf("%w: %v", errSupervisorDied, err)
		}
		if next = daemonChild(u.pid); next == 0 {
			return false, nil
		}
		if next != child {
			return u.runs(next) && u.serving(), nil
		}
		select {
		case <-dropped:
			return u.runs(child) && u.serving(), nil
		default:
			return false, nil
		}
	})
	if err == errTimeout {
		return 0, fmt.Errorf("no handoff within %s", u.wait)
	}
	return next, err
}

// holdConn opens a wire connection that stays open until the daemon
// closes it; the returned channel closes when it does.
func (u *upgrader) holdConn() (<-chan struct{}, error) {
	conn, err := net.DialTimeout("unix", u.sock, time.Second)
	if err != nil {
		return nil, err
	}
	type helloResult struct {
		conn net.Conn
		err  error
	}
	hello := make(chan helloResult, 1)
	// One absolute deadline covers both the first handshake and the
	// fallback redial, so the goroutine always ends by itself and the
	// connection it hands back (original or replacement) is the one that
	// gets closed on failure.
	deadline := time.Now().Add(3 * time.Second)
	_ = conn.SetDeadline(deadline)
	go func(conn net.Conn) {
		_, err := clientproto.Wrap(conn).Hello("serve-upgrade-watch")
		// The daemon being upgraded may speak the previous protocol
		// version: it refuses this build's Hello and closes. Reconnect
		// and speak its version, or the handoff cannot be watched and
		// the upgrade falls back to killing the child.
		var refused *clientproto.VersionRefusedError
		if errors.As(err, &refused) && refused.Retryable() {
			conn.Close()
			d := net.Dialer{Deadline: deadline}
			c2, derr := d.Dial("unix", u.sock)
			if derr != nil {
				hello <- helloResult{conn, derr}
				return
			}
			conn = c2
			_ = conn.SetDeadline(deadline)
			_, err = clientproto.Wrap(conn).HelloVersion("serve-upgrade-watch", refused.Server)
		}
		hello <- helloResult{conn, err}
	}(conn)
	r := <-hello
	conn, err = r.conn, r.err
	if err != nil {
		conn.Close()
		return nil, err
	}
	_ = conn.SetDeadline(time.Time{})
	dropped := make(chan struct{})
	go func() {
		defer close(dropped)
		defer conn.Close()
		_, _ = io.Copy(io.Discard, conn)
	}()
	return dropped, nil
}

// killChild is the last resort: SIGKILL the child so the supervisor's
// crash-resume path restarts it from the binary at its path (a clean
// exit would make the supervisor stop and drop every session).
func (u *upgrader) killChild(child int) int {
	fmt.Fprintf(os.Stderr, upgradeMsg+"falling back to SIGKILLing daemon child %d: supervisor %d restarts it from %s and resumes every session (shells and scrollback survive).\n", child, u.pid, u.target)
	if err := syscall.Kill(child, syscall.SIGKILL); err != nil {
		fmt.Fprintf(os.Stderr, upgradeMsg+"kill daemon child %d: %v\n", child, err)
		return 1
	}
	var next int
	err := u.until(func() (bool, error) {
		if err := u.alive(); err != nil {
			return false, err
		}
		next = daemonChild(u.pid)
		return next > 0 && next != child && u.runs(next) && u.serving(), nil
	})
	if err == nil {
		fmt.Fprintf(os.Stderr, upgradeMsg+"daemon child %d runs %s and is serving%s. Supervisor %d still runs its old code until `xerotty serve` is restarted.\n"+crashResumeWarning, next, u.target, u.platformNote(), u.pid)
		return 0
	}
	if err != errTimeout {
		fmt.Fprintln(os.Stderr, upgradeMsg+"FAILED: "+err.Error())
		return 1
	}
	if next = daemonChild(u.pid); next == 0 {
		fmt.Fprintf(os.Stderr, upgradeMsg+"FAILED: supervisor %d started no new daemon child within %s — check its log\n", u.pid, u.wait)
	} else {
		fmt.Fprintf(os.Stderr, upgradeMsg+"FAILED: within %s: daemon child %d runs %s\n", u.wait, next, u.describe(next))
	}
	return 1
}

// unsupervised: SIGUSR2 makes the daemon exec the new binary in place;
// that image adopts the sessions into a supervisor and starts a child.
func (u *upgrader) unsupervised() int {
	if err := syscall.Kill(u.pid, syscall.SIGUSR2); err != nil {
		fmt.Fprintf(os.Stderr, upgradeMsg+"signal daemon %d: %v\n", u.pid, err)
		return 1
	}
	fmt.Fprintf(os.Stderr, upgradeMsg+"triggered hot upgrade of daemon %d\n", u.pid)
	var child int
	err := u.until(func() (bool, error) {
		if err := u.alive(); err != nil {
			return false, err
		}
		// The child is the proof the exec happened even when the
		// target is the binary that was already running.
		child = daemonChild(u.pid)
		return child > 0 && u.runs(u.pid) && u.runs(child) && u.serving(), nil
	})
	if err == nil {
		fmt.Fprintf(os.Stderr, upgradeMsg+"daemon %d upgraded to %s and serving%s (now supervised: daemon child %d)\n", u.pid, u.target, u.platformNote(), child)
		return 0
	}
	if err != errTimeout {
		fmt.Fprintln(os.Stderr, upgradeMsg+"FAILED: "+err.Error())
		return 1
	}
	if child = daemonChild(u.pid); child == 0 {
		fmt.Fprintf(os.Stderr, upgradeMsg+"FAILED: within %s: daemon %d runs %s and started no daemon child — check its log\n", u.wait, u.pid, u.describe(u.pid))
	} else {
		fmt.Fprintf(os.Stderr, upgradeMsg+"FAILED: within %s: daemon %d runs %s; its daemon child %d runs %s\n", u.wait, u.pid, u.describe(u.pid), child, u.describe(child))
	}
	return 1
}
