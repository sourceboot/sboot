// ONE RUN AT A TIME PER PROJECT (G5177 to G5180, sboot-v0.25.0).
//
// Every run of a project builds and grades in one folder, <course>/work/<repo-key> (cache.go
// stageRun). Two at once spoiled each other there: the second one's pruneStagingRoot deleted
// lint-target/ under the first one's clippy (a point lost on correct code), and both used one
// build/verdict.lbx ("could not run the grader", exit 2). So `sboot test` and `sboot submit` hold
// the project from before they read the saved state until they are done, and a second one WAITS,
// with two lines. It waits rather than stops because the first always ends by itself, and the
// second then runs as if typed a moment later. `sboot debug` and `sboot run` end when the learner
// ends them, so nothing waits for one: a test beside a debug session stops, exit 2.
//
// THE LOCK is a file beside the folder, <repo-key>.lock-<number>, made with O_CREATE|O_EXCL,
// which every system we ship for refuses when the name exists (ledger G3149: exclusivity comes
// from the create, not from a check before it). No flock: Windows has none.
//
//   - The file with the highest number is the lock. It is free when it says "released", or when
//     whoever wrote it is gone.
//   - Taking a free one is creating the NEXT number: of any number that try, one succeeds. A
//     holder removes the lower numbers and never its own, so the highest number only ever rises,
//     and one that acted on an old listing finds a higher number after its create and steps back.
//     (Deleting a dead lock and creating it again would let two in: the second deletes the first
//     one's new lock.)
//   - "Gone" is asked in two ways. No process has its id: at once. Or the file has not been
//     renewed for lockSilence, whatever the id: after a restart another program can have it, and
//     Windows can keep an ended process's id. A holder renews its file every second.
//
// A run stopped with Ctrl-Z renews nothing either. If another takes the project meanwhile, the
// stopped one finds that out when it goes on (lost), and reports no result.
package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const lockBroken = 5 * time.Second // how long a create may fail before that is an answer

// lockSilence is how long a waiter watches a lock nothing renews before it takes it over.
// Counted in its own polls, so a laptop that slept does not count the night. A holder renews its lock every lockRenew.
// lockTell is how long a run waits for a removal before it says so. Tests shorten all four.
var (
	lockRenew   = time.Second
	lockSilence = 30 * time.Second
	lockPoll    = 100 * time.Millisecond
	lockTell    = time.Second
)

const lockReleased = "released\n"

// waitingLine is what a run says, once, when it starts to wait. These words and those below are
// the product manager's.
const waitingLine = "sboot: another sboot command is running on this project. This one starts by itself when that one ends.\n" +
	"sboot: if that one seems stuck, press Ctrl-C in its terminal."

// removalLine is what a run says, once, when it waits for a removal (awaitRemoval).
const removalLine = "sboot: another sboot command is clearing old course files on this machine. " +
	"This one starts by itself when that one ends, or within about %d seconds if it was stopped.\n"

// errSession is lockRun's answer when the holder is a session the learner ends herself.
type errSession struct {
	verb string
	pid  int
}

func (e *errSession) Error() string {
	if e.verb == "debug" {
		return fmt.Sprintf("`sboot debug` is still open on this project (process %d).\n"+
			"sboot: quit it in its own terminal with Ctrl-C, then run this command again. Nothing was built or graded.", e.pid)
	}
	// One text for both kinds: a shell ends on Ctrl-], once it runs; a run that saves a picture
	// does not listen to it and ends by itself.
	return fmt.Sprintf("`sboot run` is still open on this project (process %d). If it is saving a picture, it ends by itself.\n"+
		"sboot: if not, press Ctrl-] in its terminal once your kernel has started. Then run this command again. Nothing was built.", e.pid)
}

type runLock struct {
	run  string
	n    int
	stop chan struct{}
	done chan struct{}
}

func lockPath(run string, n int) string { return fmt.Sprintf("%s.lock-%d", run, n) }

// lockLine is what a holder writes: its process, its command, its machine (a data directory
// can be on a disk two machines share, where the other's process ids say nothing).
func lockLine(verb string) string {
	host, _ := os.Hostname()
	return fmt.Sprintf("%d %s %s\n", os.Getpid(), verb, host)
}

// lockNumbers lists the numbers of this folder's lock files, in no order.
func lockNumbers(run string) []int {
	var out []int
	prefix := filepath.Base(run) + ".lock-"
	for _, name := range dirEntries(filepath.Dir(run)) {
		if n, err := strconv.Atoi(strings.TrimPrefix(name, prefix)); err == nil && n > 0 && strings.HasPrefix(name, prefix) {
			out = append(out, n)
		}
	}
	return out
}

// newestLock is the highest number and what its file says; 0 when there is none.
func newestLock(run string) (int, string) {
	top := 0
	for _, n := range lockNumbers(run) {
		top = max(top, n)
	}
	if top == 0 {
		return 0, ""
	}
	b, _ := readPlain(lockPath(run, top))
	return top, string(b)
}

// lockRun takes the project whose staging root is `run`, waiting for whoever holds it. `waiting`
// is called once, when there is a wait.
func lockRun(run, verb string, waiting func()) (*runLock, error) {
	if err := ownDir(filepath.Dir(run)); err != nil {
		return nil, err
	}
	host, _ := os.Hostname()
	var w lockWatch
	var failing time.Duration
	said := false
	for {
		n, holder := newestLock(run)
		if n > 0 && holder != lockReleased {
			var pid int
			var by, on string
			// A file that says nothing was just created and is about to be written; if its writer
			// was killed there, it is one nothing renews.
			_, err := fmt.Sscan(holder, &pid, &by, &on)
			if gone := err == nil && on == host && !processAlive(pid); !gone {
				if !w.silent(run, n) {
					if (by == "debug" || by == "run") && time.Since(w.renewed) < 3*lockRenew {
						return nil, &errSession{by, pid}
					}
					if !said {
						said = true
						waiting()
					}
					w.sleep()
					continue
				}
			}
		}
		l, err := takeLock(run, verb, n+1)
		if l != nil {
			return l, nil
		}
		if err != nil && !errors.Is(err, os.ErrExist) {
			// Windows refuses a name that is being deleted: try again for a while.
			if failing += lockPoll; failing > lockBroken {
				return nil, fmt.Errorf("could not mark this project as in use: %w", err)
			}
			time.Sleep(lockPoll)
		}
	}
}

// lockWatch is a wait for one lock: which, when it was last renewed, and for how long this process
// has seen nothing renew it. That is counted in its own polls: the clock can be set back.
type lockWatch struct {
	n       int
	renewed time.Time
	quiet   time.Duration
}

// silent: nothing has renewed lock n for lockSilence.
func (w *lockWatch) silent(run string, n int) bool {
	var at time.Time // stays zero when a newer lock replaced it: the next look sees that one
	if st, err := os.Lstat(lockPath(run, n)); err == nil {
		at = st.ModTime()
	}
	if n != w.n || !at.Equal(w.renewed) {
		*w = lockWatch{n: n, renewed: at}
	}
	return w.quiet >= lockSilence
}

func (w *lockWatch) sleep() {
	time.Sleep(lockPoll)
	w.quiet += lockPoll
}

// takeLock creates lock number n; nil when another run has it, or a higher one.
func takeLock(run, verb string, n int) (*runLock, error) {
	f, err := os.OpenFile(lockPath(run, n), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		return nil, err
	}
	_, err = f.WriteString(lockLine(verb))
	err = errors.Join(err, f.Close())
	l := &runLock{run: run, n: n, stop: make(chan struct{}), done: make(chan struct{})}
	if err != nil || l.lost() {
		_ = os.Remove(lockPath(run, n))
		return nil, err
	}
	for _, old := range lockNumbers(run) {
		if old < n && dropLink(lockPath(run, old)) == nil {
			_ = os.Remove(lockPath(run, old))
		}
	}
	go func() {
		defer close(l.done)
		tick := time.NewTicker(lockRenew)
		defer tick.Stop()
		for {
			select {
			case <-l.stop:
				return
			case now := <-tick.C:
				_ = os.Chtimes(lockPath(run, n), now, now)
			}
		}
	}()
	return l, nil
}

// tryLockRun takes the project only if nothing has it: nil when something does, or got there first.
func tryLockRun(run, verb string) *runLock {
	if ownDir(filepath.Dir(run)) != nil {
		return nil
	}
	n, _ := newestLock(run)
	if runningNow(run) {
		return nil
	}
	l, _ := takeLock(run, verb, n+1)
	return l
}

// runningNow reports whether a command has this project: its lock is not given back, its
// process has not ended, and it was renewed lately.
func runningNow(run string) bool {
	n, holder := newestLock(run)
	if n == 0 || holder == lockReleased {
		return false
	}
	var pid int
	var by, on string
	host, _ := os.Hostname()
	if _, err := fmt.Sscan(holder, &pid, &by, &on); err == nil && on == host && !processAlive(pid) {
		return false
	}
	st, err := os.Stat(lockPath(run, n))
	return err != nil || time.Since(st.ModTime()) < lockSilence
}

// ── a removal and the runs of a course ──────────────────────────────────────────────
//
// The projects of a course share its tests, so clearing them (cache.go tidyCourse, pruneOldSpecs)
// keeps every run of the course out (G5287). Each writes its own mark first and then looks for the
// other's: a removal takes work/removal.lock-<n> and gives up when a run of another project has a
// lock; a run takes its project's lock and then waits while a removal goes on. So whichever is
// second sees the first, and when both see each other the removal gives way. A removal takes a second
// or two at most, and the wait for one says nothing. One that was killed is waited for only while
// its process seems to run (another program can have its id): for lockSilence, and that is said (G5336).

func removalLock(work string) string { return filepath.Join(work, "removal") }

// beginRemoval is nil when a run goes on; `own` is the staging root the caller itself holds.
func beginRemoval(work, own string) *runLock {
	mark := removalLock(work)
	l := tryLockRun(mark, "removal")
	if l == nil {
		return nil
	}
	for _, name := range dirEntries(work) {
		if name, _, ok := strings.Cut(name, ".lock-"); ok {
			if run := filepath.Join(work, name); run != own && run != mark && runningNow(run) {
				l.release()
				return nil
			}
		}
	}
	return l
}

// awaitRemoval is for a run that has its project and has not yet looked at the course's tests.
func awaitRemoval(run string) {
	mark, host := removalLock(filepath.Dir(run)), ""
	var w lockWatch
	said := false
	for waited := time.Duration(0); ; waited += lockPoll {
		n, holder := newestLock(mark)
		if n == 0 || holder == lockReleased {
			return
		}
		if host == "" {
			host, _ = os.Hostname()
		}
		var pid int
		var by, on string
		if _, err := fmt.Sscan(holder, &pid, &by, &on); err == nil && on == host && !processAlive(pid) || w.silent(mark, n) {
			return
		}
		if waited >= lockTell && !said {
			said = true
			fmt.Fprintf(os.Stderr, removalLine, int(lockSilence/time.Second))
		}
		w.sleep()
	}
}

// lost reports whether another run took the project over: this one was stopped too long.
func (l *runLock) lost() bool {
	n, _ := newestLock(l.run)
	return n > l.n
}

func (l *runLock) release() {
	close(l.stop)
	<-l.done
	if !l.lost() {
		_ = putFile(lockPath(l.run, l.n), []byte(lockReleased), 0o644)
	}
}

// ── the project a command holds ─────────────────────────────────────────────────────

// projectHeld is what this process holds, or nil; exitWith gives it back, since os.Exit runs no
// defer.
var projectHeld *runLock

func releaseProject() {
	if projectHeld != nil {
		projectHeld.release()
		projectHeld = nil
	}
}

// holdProject takes the staging root for one command, or prints why not and exits 2.
func holdProject(run string, err error, verb string) {
	if err == nil {
		projectHeld, err = lockRun(run, verb, func() { fmt.Fprintln(os.Stderr, waitingLine) })
	}
	if err == nil {
		awaitRemoval(run)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "sboot: %v\n", err)
		exitWith(2)
	}
}

// projectLost says so when another run took the project over while this one was stopped: what
// it built and graded may be a mix of the two.
func projectLost() bool {
	if projectHeld == nil || !projectHeld.lost() {
		return false
	}
	fmt.Fprintln(os.Stderr, "sboot: this run was paused, and another sboot command used this project meanwhile. Ignore any result above: it does not count.")
	fmt.Fprintln(os.Stderr, "sboot: run it again.")
	return true
}
