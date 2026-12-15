package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// Every lock of seek, and every wait for a hold of another process or for a
// gate in the lock order, goes through this module. The module is lock.go,
// lock_table.go, lock_corpus.go, lock_wait_darwin.go, lock_wait_linux.go, and
// lock_netfs_*.go. Each lock is a row (lock_table.go). The calls in this file
// take it, wait for it, and release it. No other file calls flock, opens a
// lock file, or waits for a hold of another process.
//
// The primitive is flock(2) on a regular file in the cache. The kernel releases
// a flock when the last descriptor of its open file closes, also when the
// holder crashes or gets SIGKILL. A power loss leaves no lock. So seek has no
// lock server, no lease, and no check for a stale lock, and its processes share
// no state other than the cache. A lock excludes the processes of one kernel.
//
// A lock has one of two jobs, and the comment of its row says which. A lock
// that stops duplicate work can fail to exclude. Examples are a network file
// system with local locks, a lost NFS lock, and a lock file that GC moved. Its
// holders then do the same work twice and no more. Each holder writes a file or
// folder of its own and publishes it with one rename or link. A lock that keeps
// the output correct (corpusLock) fails closed. A flock error that is not
// "held" stops the step. Each acquire checks that the lock file still has its
// path (lockHold.checkPath). The corpus ID holds the device and inode of the
// root. So two kernels share a corpus folder only when both give the root the
// same device and inode.
//
// Every wait follows one rule (beginWait). It starts only after a try finds the
// lock held, counts itself, and then writes its line. It ends when it gets the
// lock, or at the first interrupt that comes while it runs. It also ends when
// the command ends, or when its caller's context ends. It has no time limit:
// only the user can tell a slow holder from a hung one. The kernel wakes a
// lock file wait at the release (kernelLockWait). On a network file system,
// where no local event comes, it polls (pollUntil), as a lease wait always
// does.
//
// A caller never holds an unlocked lock file: one call opens and locks, and
// after any error this module closes the file. A hold releases once.
//
// Some mechanisms look like locks but are not lock rows. The in-process
// budgets and pools (readSemaphore, dynamicCPUGate, lateOnTokenizers) share
// memory and CPU among the goroutines of one process. No holder waits for a
// lock or for a hold of another process while it holds one. So they add no
// edge to the lock order. Marker files beside their data (.used,
// .swapping, the manifests) are data that a lock guards. Git's own lock files
// (index.lock) belong to Git: seek never takes them.

// lockMode is the mode of a flock.
type lockMode int

const (
	lockShared    lockMode = syscall.LOCK_SH
	lockExclusive lockMode = syscall.LOCK_EX
)

// lockWaits lets the user end the lock waits of one command. A wait has no
// deadline: another process can hold a lock until the user stops it. The
// command prints after every node returns, so one wait would hide the results
// of every other node. So the first interrupt ends the waits that run at that
// time (watchInterrupts). The search skips each such node with one warning, as
// it skips a failed node, and the others print. A node that can answer
// without its wait still answers. For example, a folder search serves its text
// index, and a Git status reads the user's index (gitRepoState). A wait that
// starts later, such as the publish of a build that was running, waits as
// usual. ended records that a wait ended this way (noMatchOrInterrupted). The
// end of the command ends every wait, also a wait whose context has no cancel
// (context.WithoutCancel).
type lockWaits struct {
	mu      sync.Mutex
	command context.Context         // SIGTERM, and an interrupt that ends no wait, cancel it
	end     context.Context         // a child of command; the first interrupt during a wait cancels it
	cancel  context.CancelCauseFunc // cancels end
	running int
	ended   atomic.Bool
}

// newLockWaits returns the lock waits of the command whose context is
// command.
func newLockWaits(command context.Context) *lockWaits {
	waits := &lockWaits{command: command}
	waits.end, waits.cancel = context.WithCancelCause(command)
	return waits
}

// start counts a wait and returns the context that ends it. The first interrupt
// that comes while it runs ends it (cause errLockWaitEnded), and so does the
// end of the command.
func (waits *lockWaits) start() context.Context {
	waits.mu.Lock()
	defer waits.mu.Unlock()
	waits.running++
	return waits.end
}

// stop ends the count of a wait that start counted.
func (waits *lockWaits) stop() {
	waits.mu.Lock()
	defer waits.mu.Unlock()
	waits.running--
}

// endRunning ends the waits that run now, and reports whether one ran. Later
// waits get a new context.
func (waits *lockWaits) endRunning() bool {
	waits.mu.Lock()
	defer waits.mu.Unlock()
	if waits.running == 0 {
		return false
	}
	waits.cancel(errLockWaitEnded)
	waits.end, waits.cancel = context.WithCancelCause(waits.command)
	return true
}

// noMatchOrInterrupted is the error of a command that wrote no result: the
// user's interrupt when an interrupt ended one of its lock waits, else
// errNoMatch. With no result to print, the command ends as the interrupt
// asked.
func noMatchOrInterrupted(ctx context.Context) error {
	if waits := lockWaitsOf(ctx); waits != nil && waits.ended.Load() {
		return context.Canceled
	}
	return errNoMatch
}

// errLockWaitEnded is the error of a lock wait that the user ended. It fails
// the node only.
var errLockWaitEnded = errors.New("the user ended the wait for the lock")

type lockWaitsKey struct{}

// withLockWaits gives ctx the lock waits of the command.
func withLockWaits(ctx context.Context, waits *lockWaits) context.Context {
	return context.WithValue(ctx, lockWaitsKey{}, waits)
}

// lockWaitsOf returns the lock waits of ctx's command, or nil.
func lockWaitsOf(ctx context.Context) *lockWaits {
	waits, _ := ctx.Value(lockWaitsKey{}).(*lockWaits)
	return waits
}

// errCorpusEvicted is the gone error of corpusLock: the error of
// corpusLock.waitExisting, and so of publishGeneration, when the corpus folder
// no longer holds the locked .lock. GC can move the folder to its trash during
// a build, outside the corpus lock. The caller discards its temporary build and
// does not make the lock file again. The read of a Git node opens .lock with
// O_CREATE, finds no shard, and repairs. So the same command builds the node
// again, with an "Index damage detected" warning. The search skips a folder
// node whose read cannot open .lock, with a warning, and the next search builds
// it (TestEvictionDuringBuildPerKind). A read that waited for its lock while GC
// moved the folder gets this error too. openNodeRead reports it as index
// damage, and the same command builds the node again
// (TestReadAcrossEvictionRepairsTheNode).
var errCorpusEvicted = errors.New("corpus evicted during build")

// errLockOrder is the error of a wait that could wait forever: its goroutine
// holds a lock of the same or a later rank. It is a seek defect.
var errLockOrder = fmt.Errorf("%w: a lock wait at or below the rank of a held lock", errInvariant)

type heldRankKey struct{}

// heldRank returns the highest rank that ctx holds (lockHold.held).
func heldRank(ctx context.Context) lockRank {
	rank, _ := ctx.Value(heldRankKey{}).(lockRank)
	return rank
}

// checkRank fails a wait for name at rank when ctx holds that rank or a later
// one.
func checkRank(ctx context.Context, name string, rank lockRank) error {
	if held := heldRank(ctx); held >= rank {
		return fmt.Errorf("%w: a wait for %s (rank %s) while rank %s is held", errLockOrder, name, rank, held)
	}
	return nil
}

// lockHold is a held lock: a flock on an open lock file, or a weight of a gate.
// Only the lock files read its fields. Release it once, with defer h.release()
// on the line after the error check; a second release, and a release of nil, do
// nothing. One owner holds it at a time. The owner can keep it in a struct, or
// give it to another owner in this process (move). The new owner marks its
// context with held.
type lockHold struct {
	name   string // the lock path, or the gate's name: lines and errors name it
	rank   lockRank
	f      *os.File // nil for a gate
	gone   error    // the row's gone
	gate   *gateLock
	weight int64
	done   bool
	child  bool // passTo gave the file to a child process
}

// release frees the lock of h. The kernel also frees a flock when the file
// closes, so a crash of the owner leaves no lock. After passTo it only closes
// the file.
func (h *lockHold) release() {
	if h == nil || h.done {
		return
	}
	h.done = true
	if h.gate != nil {
		h.gate.sem.Release(h.weight)
		return
	}
	if h.child {
		_ = h.f.Close()
		return
	}
	_ = syscall.Flock(int(h.f.Fd()), syscall.LOCK_UN)
	_ = h.f.Close()
}

// held returns ctx marked with the rank of h. The work under h runs with it,
// so a wait in that work that breaks the lock order fails (errLockOrder). A
// wait returns its context marked; a try hold, and a hold from another owner
// (move), need this call.
func (h *lockHold) held(ctx context.Context) context.Context {
	if h.rank <= heldRank(ctx) {
		return ctx
	}
	return context.WithValue(ctx, heldRankKey{}, h.rank)
}

// move gives h to a new owner: it returns a hold of the same lock. h holds
// nothing after it, so a deferred h.release() does nothing.
func (h *lockHold) move() *lockHold {
	moved := *h
	h.done = true
	return &moved
}

// checkPath returns an error that wraps the row's gone when the lock's path no
// longer names the locked file. Then GC moved its folder to the trash, or a
// person removed it. Another stat error returns with the path.
//
// The check takes 2.1 µs of the 47.56 µs of an uncontended node read, and one
// of its 10 allocations (BenchmarkLargeRepo_Phases). unix.Stat makes that
// allocation: a C string of the path. A move shows only in a stat of the path:
// the path is gone, or it names a file other than the held one.
func (h *lockHold) checkPath() error {
	var held, now unix.Stat_t
	if err := unix.Fstat(int(h.f.Fd()), &held); err != nil {
		return fmt.Errorf("lock %s: %w", h.name, err)
	}
	err := unix.Stat(h.name, &now)
	switch {
	case errors.Is(err, unix.ENOENT), errors.Is(err, unix.ENOTDIR):
		return fmt.Errorf("lock %s: %w", h.name, h.gone)
	case err != nil:
		return fmt.Errorf("lock %s: %w", h.name, err)
	case held.Dev != now.Dev || held.Ino != now.Ino:
		return fmt.Errorf("lock %s: %w", h.name, h.gone)
	}
	return nil
}

// passTo gives the lock file to cmd as its next extra file. Call it before
// cmd.Start. flock acts on the open file, which the child then shares: a
// LOCK_UN by the parent would end the child's hold too. So after passTo,
// release only closes the parent's descriptor. The lock stays until the child,
// and any process that inherits the descriptor from it, exits.
func (h *lockHold) passTo(cmd *exec.Cmd) {
	cmd.ExtraFiles = append(cmd.ExtraFiles, h.f)
	h.child = true
}

// path returns the lock file of l in dir.
func (l *fileLock) path(dir string) string { return filepath.Join(dir, l.name) }

// waitLine returns the debug line of a wait in mode; "" when the row has none.
func (l *fileLock) waitLine(mode lockMode) string {
	if mode == lockShared {
		return l.waitSH
	}
	return l.waitEX
}

// try takes l in mode at dir with no wait. ok is false, with no error, when
// another open file holds a lock that excludes mode. The module then writes one
// debug line with the path. Any other error names the path. A try takes no
// context: it cannot block, and it checks no lock order.
func (l *fileLock) try(dir string, mode lockMode) (h *lockHold, ok bool, err error) {
	return l.take(context.Background(), dir, mode, false, false)
}

// wait takes l in mode at dir. It fails with errLockOrder when ctx holds l's
// rank or a later one, also when the lock is free. It tries once; when
// another holder has the lock, it waits under the one wait rule (beginWait).
// held is ctx marked with l's rank. On error the module owns and closes the
// file.
func (l *fileLock) wait(ctx context.Context, dir string, mode lockMode) (h *lockHold, held context.Context, err error) {
	h, _, err = l.take(ctx, dir, mode, true, false)
	if err != nil {
		return nil, ctx, err
	}
	return h, h.held(ctx), nil
}

// waitExisting is wait on a lock file that must exist. A missing or moved file
// returns an error that wraps l.gone (the publish of a corpus that GC evicted).
func (l *fileLock) waitExisting(ctx context.Context, dir string, mode lockMode) (*lockHold, context.Context, error) {
	h, _, err := l.take(ctx, dir, mode, true, true)
	if err != nil {
		return nil, ctx, err
	}
	return h, h.held(ctx), nil
}

// makeFile makes the lock file of l in dir, with no lock, when it is missing.
// An exclusive create fails at the lookup of a file that exists, with no open
// of that file. Each build calls it. On an 18-core Mac, an open and close of
// an existing lock file took 115 µs, and this failed create took 2 µs.
func (l *fileLock) makeFile(dir string) error {
	f, err := os.OpenFile(l.path(dir), os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o644)
	if errors.Is(err, fs.ErrExist) {
		return nil
	}
	if err != nil {
		return err
	}
	return f.Close()
}

// NOTE: each hold opens its lock file. On a loaded 18-core Mac, the open and
// the close took 115 to 314 µs, and openLockFile took 3.9% of a warm search
// profile. A warm search of a Git node opens .lock two times: the shared hold
// of git status (gitRepoStateOnCopy) and openNodeRead. A table of open lock
// files for the process, or a hand-over of the status hold to the node read,
// would save one open. Both change who holds a flock. An unlock by one holder
// ends the hold of another holder on the same open file, and passTo needs a
// descriptor of its own. The owner decides; no run measured the gain.
//
// take is the one body of try, wait, and waitExisting. With wait it checks the
// rank first, then tries, then waits after a held try. With existing it opens
// the file with no create. For a row with gone it checks the path after each
// lock. A moved file of an acquire that may create the file opens again. When
// no folder is at the path, that open returns an error that wraps both gone and
// fs.ErrNotExist.
func (l *fileLock) take(ctx context.Context, dir string, mode lockMode, wait, existing bool) (*lockHold, bool, error) {
	path := l.path(dir)
	if wait {
		if err := checkRank(ctx, path, l.rank); err != nil {
			return nil, false, err
		}
	}
	moved := false // a lock of this call found its file moved
	for {
		f, err := openLockFile(path, !existing)
		if err != nil {
			gone := l.gone != nil && errors.Is(err, fs.ErrNotExist)
			switch {
			case gone && existing:
				return nil, false, fmt.Errorf("lock %s: %w", path, l.gone)
			case gone && moved:
				// It wraps fs.ErrNotExist too: an evictor's try reads it as
				// a corpus that another evictor removed.
				return nil, false, fmt.Errorf("%w: %w", l.gone, err)
			}
			return nil, false, err // *fs.PathError: it names the path
		}
		ok, err := flockTry(f, mode)
		switch {
		case err != nil:
			_ = f.Close()
			return nil, false, fmt.Errorf("lock %s: %w", path, err)
		case !ok && !wait:
			_ = f.Close()
			slog.Debug("Skipped a lock that another holder has", "lock", path)
			return nil, false, nil
		case !ok:
			waitCtx, done := beginWait(ctx, l.waitLine(mode), path)
			err = awaitFlock(waitCtx, f, mode, l.poll) // owns f on error
			done(err)
			if err != nil {
				return nil, false, fmt.Errorf("lock %s: %w", path, err)
			}
		}
		h := &lockHold{name: path, rank: l.rank, f: f, gone: l.gone}
		if l.gone == nil {
			return h, true, nil
		}
		err = h.checkPath()
		if err == nil {
			return h, true, nil
		}
		h.release()
		if existing || !errors.Is(err, l.gone) {
			return nil, false, err
		}
		// GC moved the folder between the open and the lock: open again. The
		// open locks the file of a new folder, or, when no folder is at the
		// path, returns an error that wraps l.gone.
		moved = true
	}
}

// wait takes weight of g, at least 1 and at most g.size, under the one wait
// rule. It fails with errLockOrder when ctx holds g's rank or a later one.
// held is ctx marked with g's rank.
func (g *gateLock) wait(ctx context.Context, weight int64) (*lockHold, context.Context, error) {
	weight = min(max(weight, 1), g.size)
	if err := checkRank(ctx, g.name, g.rank); err != nil {
		return nil, ctx, err
	}
	if !g.sem.TryAcquire(weight) {
		wait, done := beginWait(ctx, g.line, g.name)
		err := g.sem.Acquire(wait, weight)
		if err != nil {
			err = context.Cause(wait) // Acquire returns ctx.Err(), which loses the cause
		}
		done(err)
		if err != nil {
			return nil, ctx, fmt.Errorf("%s: %w", g.name, err)
		}
	}
	h := &lockHold{name: g.name, rank: g.rank, gate: g, weight: weight}
	return h, h.held(ctx), nil
}

// retry calls call until it returns nil or an error that lockHeld does not
// report as held. After the first held error it waits under the one wait
// rule; path is the "lock" attribute of its lines. A call error returns as it
// is; an ended wait returns its cause with the row's name and path.
func (w *retryWait) retry(ctx context.Context, path string, call func() error) error {
	err := call()
	if err == nil || !lockHeld(err) {
		return err
	}
	if err := checkRank(ctx, path, w.rank); err != nil {
		return err
	}
	wait, done := beginWait(ctx, w.line, path)
	err = pollUntil(wait, w.poll, call)
	ended := err != nil && wait.Err() != nil
	done(err)
	if ended {
		return fmt.Errorf("%s %s: %w", w.name, path, err)
	}
	return err
}

// beginWait starts a wait that a try found held. It counts the wait in the
// command's lock waits, then writes line with name in its "lock" attribute. So
// an interrupt sent after a reader sees the line ends this wait. The returned
// context ends with ctx, or at the first interrupt that comes while the wait
// runs (cause errLockWaitEnded). It also ends when the command ends, also when
// ctx has no cancel (context.WithoutCancel). done ends the count and writes the
// end line with the wait time and err.
func beginWait(ctx context.Context, line, name string) (wait context.Context, done func(err error)) {
	wait, cancel := context.WithCancelCause(ctx)
	stop := func() bool { return false }
	waits := lockWaitsOf(ctx)
	if waits != nil {
		end := waits.start()
		stop = context.AfterFunc(end, func() { cancel(context.Cause(end)) })
	}
	slog.Debug(line, "lock", name)
	start := time.Now()
	return wait, func(err error) {
		stop()
		if waits != nil {
			if errors.Is(err, errLockWaitEnded) {
				waits.ended.Store(true)
			}
			waits.stop()
		}
		cancel(nil)
		if err != nil {
			slog.Debug("Waited for the lock", "lock", name, "waited", time.Since(start), "error", err)
			return
		}
		slog.Debug("Waited for the lock", "lock", name, "waited", time.Since(start))
	}
}

// openLockFile opens the lock file at path read-write: Linux NFS takes an
// exclusive flock only on a descriptor open for writing. With create it makes
// the file.
func openLockFile(path string, create bool) (*os.File, error) {
	flag := os.O_RDWR
	if create {
		flag |= os.O_CREATE
	}
	return os.OpenFile(path, flag, 0o644)
}

// flockTry takes mode on f with no wait. ok is false, with no error, when the
// lock is held (lockHeld). Any other error (ENOLCK or ENOTSUP on a mount with
// no lock support, EIO) returns.
func flockTry(f *os.File, mode lockMode) (bool, error) {
	err := syscall.Flock(int(f.Fd()), int(mode)|syscall.LOCK_NB)
	switch {
	case err == nil:
		return true, nil
	case lockHeld(err):
		return false, nil
	}
	return false, err
}

// lockHeld reports an error that means another holder, or a signal: the only
// errors that a wait retries. It reads the error of a flock, and of an open
// that a lease stops (leaseBreak). Any other error (ENOLCK on a mount with no
// lock support, EIO) returns with the path.
func lockHeld(err error) bool {
	return errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) || errors.Is(err, syscall.EINTR)
}

// awaitFlock waits for mode on f after a try found it held. It returns nil
// only with mode held, and context.Cause(wait) at once when wait ends. On
// error it owns f: it closes f now, or, for a Linux kernel wait that it left,
// when that wait returns.
func awaitFlock(wait context.Context, f *os.File, mode lockMode, poll time.Duration) error {
	if !cacheOnNetworkFS() {
		return kernelLockWait(wait, f, mode)
	}
	err := pollUntil(wait, poll, func() error {
		return syscall.Flock(int(f.Fd()), int(mode)|syscall.LOCK_NB)
	})
	if err != nil {
		_ = f.Close()
	}
	return err
}

// pollUntil calls try until it returns nil or an error that lockHeld does not
// report as held, or until wait ends (context.Cause). It sleeps from
// lockPollFirst, doubling up to longest, with jitter up to half the sleep. So
// processes that poll one lock do not try at the same time.
func pollUntil(wait context.Context, longest time.Duration, try func() error) error {
	backoff := lockPollFirst
	for {
		err := try()
		if err == nil || !lockHeld(err) {
			return err
		}
		jitter := time.Duration(rand.Int64N(int64(backoff)/2 + 1))
		select {
		case <-wait.Done():
			return context.Cause(wait)
		case <-time.After(backoff + jitter):
		}
		backoff = min(2*backoff, longest)
	}
}

// cacheOnNetworkFS reports whether the cache root is on a network or FUSE file
// system (onNetworkFS), once per process. It decides the policy (no GC, no
// budget eviction, no .used) and the wait engine. No local event reports a
// release there, so a lock wait polls. A root that seek cannot find counts as
// local. Tests replace it.
var cacheOnNetworkFS = sync.OnceValue(checkCacheOnNetworkFS)

// checkCacheOnNetworkFS reports whether the cache root is on a network or
// FUSE file system.
func checkCacheOnNetworkFS() bool {
	root, err := seekUserCacheRoot()
	return err == nil && onNetworkFS(root)
}
