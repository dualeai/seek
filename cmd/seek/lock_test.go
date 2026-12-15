package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"golang.org/x/sync/errgroup"
)

// TestTryReportsAHeldLock tries a lock that another open file holds: the try
// reports it held, with no error. After the release the same try works.
func TestTryReportsAHeldLock(t *testing.T) {
	dir := t.TempDir()
	release := holdLock(t, corpusLock, dir, lockExclusive)
	if h, ok, err := corpusLock.try(dir, lockExclusive); err != nil || ok {
		h.release()
		t.Fatalf("try of a held lock: ok=%v err=%v, want held with no error", ok, err)
	}
	release()
	h, ok, err := corpusLock.try(dir, lockExclusive)
	if err != nil || !ok {
		t.Fatalf("try after the release: ok=%v err=%v", ok, err)
	}
	h.release()
}

// TestLockBuildServesShardsWhileHeld takes the build lock of a store. A
// second builder does not get it. With shards, a second lockBuild serves them
// (acquired false) and does not wait for the peer's build. After unlock the
// lock is free.
func TestLockBuildServesShardsWhileHeld(t *testing.T) {
	dir := t.TempDir()
	indexDir := filepath.Join(dir, "index")
	store := corpusStore{cacheDir: dir, indexDir: indexDir}
	unlock, _, acquired, err := store.lockBuild(t.Context(), nil)
	if err != nil || !acquired {
		t.Fatalf("first lockBuild: acquired=%v err=%v", acquired, err)
	}
	defer unlock()
	if h, ok, err := buildLock.try(dir, lockExclusive); err != nil || ok {
		h.release()
		t.Fatalf("try of the build lock during a build: ok=%v err=%v, want held", ok, err)
	}
	if err := os.MkdirAll(indexDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(indexDir, "x_v16.00000.zoekt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	second, _, acquired, err := store.lockBuild(t.Context(), nil)
	if err != nil || acquired {
		if second != nil {
			second()
		}
		t.Fatalf("second lockBuild with shards: acquired=%v err=%v, want the current shards", acquired, err)
	}
	unlock()
	h, ok, err := buildLock.try(dir, lockExclusive)
	if err != nil || !ok {
		t.Fatalf("try after unlock: ok=%v err=%v", ok, err)
	}
	h.release()
}

// TestCorpusLockWaitExisting_EvictedReturnsErrCorpusEvicted waits for the
// corpus lock of a folder with no .lock, as the publish of an evicted corpus
// does: the error wraps errCorpusEvicted. With the file present, the publish
// gets the lock.
func TestCorpusLockWaitExisting_EvictedReturnsErrCorpusEvicted(t *testing.T) {
	dir := t.TempDir()
	if _, _, err := corpusLock.waitExisting(t.Context(), dir, lockExclusive); !errors.Is(err, errCorpusEvicted) {
		t.Fatalf("publish with no lock file: %v, want errCorpusEvicted", err)
	}
	if err := corpusLock.makeFile(dir); err != nil {
		t.Fatal(err)
	}
	pub, _, err := corpusLock.waitExisting(t.Context(), dir, lockExclusive)
	if err != nil {
		t.Fatalf("publish with the lock file: %v", err)
	}
	pub.release()
}

// TestCorpusLockReadsHoldAtOnce takes two shared holds of one corpus lock at
// the same time.
func TestCorpusLockReadsHoldAtOnce(t *testing.T) {
	dir := t.TempDir()
	first, _, err := corpusLock.wait(t.Context(), dir, lockShared)
	if err != nil {
		t.Fatalf("first read: %v", err)
	}
	defer first.release()
	second, _, err := corpusLock.wait(t.Context(), dir, lockShared)
	if err != nil {
		t.Fatalf("second read during the first: %v", err)
	}
	second.release()
}

// TestCorpusLockReadWaitsForPublishUntilCancel holds the corpus lock as a
// publish that does not end would. A node read (openNodeRead) waits until its
// context ends, with no unlocked read of the remaining shards. Once the publish
// ends, the same wait gets the lock, however long the publish took. The test
// runs in a synctest bubble. The hold before the publish ends lasts
// lockWaitProof of fake time: a wait deadline fails the test. The hold before
// the cancel lasts one second, which is many times the longest poll interval.
// The wait polls (forcePollWait), because fake time does not pass during a
// kernel wait.
func TestCorpusLockReadWaitsForPublishUntilCancel(t *testing.T) {
	forcePollWait(t)
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		indexDir := corpusIndexDirOf(dir)
		if err := os.MkdirAll(indexDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(indexDir, "x_v16.00000.zoekt"), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		release := holdLock(t, corpusLock, dir, lockExclusive)
		_, waiting := signalLockWait(t, slog.LevelWarn, corpusLock, dir, lockShared)
		type result struct {
			read *nodeRead
			err  error
		}
		read := make(chan result, 1)
		// holdAgainst starts a read with ctx, and holds the publish lock for
		// hold after the read writes the debug line of its wait.
		holdAgainst := func(ctx context.Context, hold time.Duration) {
			t.Helper()
			go func() {
				opened, _, err := openNodeRead(ctx, node{cacheDir: dir, indexDir: indexDir}, nil)
				read <- result{read: opened, err: err}
			}()
			<-waiting
			time.Sleep(hold)
			synctest.Wait()
			select {
			case got := <-read:
				t.Fatalf("the read ended while the publish held the lock: %v", got.err)
			default:
			}
		}
		ctx, cancel := context.WithCancel(t.Context())
		holdAgainst(ctx, time.Second)
		cancel()
		if got := <-read; !errors.Is(got.err, context.Canceled) {
			t.Fatalf("read under a wedged publish: %v, want the context's end", got.err)
		}
		holdAgainst(t.Context(), lockWaitProof)
		release()
		got := <-read
		if got.err != nil {
			t.Fatalf("read after the publish: %v", got.err)
		}
		got.read.close()
	})
}

// lockWaitProof is how long a lock test holds a lock that another wait needs,
// in the fake time of a synctest bubble. So a lock wait with a deadline of 10
// minutes or less fails the test. A longer hold costs real time. The wait tries
// the real lock every 2 to 15 ms of fake time: the poll maximum (2 or 10 ms)
// and its jitter. So an hour of fake time makes 240,000 to 1,800,000 real
// tries.
const lockWaitProof = 10 * time.Minute

// TestLockBuildWaitsForAnotherBuildUntilCancel holds the build lock of a node
// with no shard, as another build does. It holds the lock through a second
// open file. flock locks an open file, so one process can hold the lock
// against itself. The build waits until its context ends, with no deadline.
// Once the other build ends, the same wait gets the lock, however long that
// build took. The test runs in a synctest bubble, so each hold lasts
// lockWaitProof of fake time: a wait deadline fails the test. The wait polls
// (forcePollWait), because fake time does not pass during a kernel wait.
func TestLockBuildWaitsForAnotherBuildUntilCancel(t *testing.T) {
	forcePollWait(t)
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		store := corpusStore{cacheDir: dir, indexDir: filepath.Join(dir, "index")}
		release := holdLock(t, buildLock, dir, lockExclusive)
		_, waiting := signalLockWait(t, slog.LevelWarn, buildLock, dir, lockExclusive)
		type result struct {
			unlock   func()
			acquired bool
			err      error
		}
		built := make(chan result, 1)
		// holdAgainst starts a build wait with ctx, and holds the build lock
		// for lockWaitProof after the wait writes its debug line.
		holdAgainst := func(ctx context.Context) {
			t.Helper()
			go func() {
				unlock, _, acquired, err := store.lockBuild(ctx, nil)
				built <- result{unlock: unlock, acquired: acquired, err: err}
			}()
			<-waiting
			time.Sleep(lockWaitProof)
			synctest.Wait()
			select {
			case got := <-built:
				t.Fatalf("the build wait ended while another build held the lock: acquired=%t err=%v", got.acquired, got.err)
			default:
			}
		}
		ctx, cancel := context.WithCancel(t.Context())
		holdAgainst(ctx)
		cancel()
		if got := <-built; got.acquired || !errors.Is(got.err, context.Canceled) {
			t.Fatalf("build wait after a cancel: acquired=%t err=%v, want context.Canceled", got.acquired, got.err)
		}
		holdAgainst(t.Context())
		release()
		got := <-built
		if !got.acquired || got.err != nil {
			t.Fatalf("build wait after the other build: acquired=%t err=%v", got.acquired, got.err)
		}
		got.unlock()
	})
}

// TestLockWaitSignalNamesTheLock holds the corpus locks of two nodes, and a
// read of each node waits. The signal of the first lock does not come for
// the wait on the second lock, and comes for the wait on its own lock. So a
// test that acts at a lock wait acts only at the wait for the lock it holds.
// The stderr line of the second wait, as a CLI process writes it with
// --verbose (newCLILogger), matches lockWaitLine for its own lock only. The
// waits poll (forcePollWait), because fake time does not pass during a kernel
// wait.
func TestLockWaitSignalNamesTheLock(t *testing.T) {
	forcePollWait(t)
	synctest.Test(t, func(t *testing.T) {
		root := t.TempDir()
		dirs := []string{filepath.Join(root, "a"), filepath.Join(root, "b")}
		for _, dir := range dirs {
			holdLock(t, corpusLock, dir, lockExclusive)
		}
		logs, waiting := signalLockWait(t, slog.LevelDebug, corpusLock, dirs[0], lockShared)
		ctx, cancel := context.WithCancel(t.Context())
		reads := make(chan error, 2)
		read := func(dir string) {
			hold, _, err := corpusLock.wait(ctx, dir, lockShared)
			hold.release()
			reads <- err
		}
		go read(dirs[1])
		synctest.Wait()
		select {
		case <-waiting:
			t.Fatal("a wait on another lock sent the signal")
		default:
		}
		records := logs.Records()
		if len(records) != 1 {
			t.Fatalf("records=%d, want the debug line of one wait", len(records))
		}
		var stderr bytes.Buffer
		if err := newCLILogger(&stderr, true).Handler().Handle(ctx, records[0]); err != nil {
			t.Fatal(err)
		}
		line := stderr.String()
		reason := corpusLock.waitLine(lockShared)
		if lockWaitLine(reason, corpusLock.path(dirs[0]))(line) || !lockWaitLine(reason, corpusLock.path(dirs[1]))(line) {
			t.Fatalf("the stderr line %q matches the wrong lock", line)
		}
		go read(dirs[0])
		<-waiting
		cancel()
		for range 2 {
			if err := <-reads; !errors.Is(err, context.Canceled) {
				t.Fatalf("read after a cancel: %v, want context.Canceled", err)
			}
		}
	})
}

// TestLockWaitLineMatchesOneMode writes the shared wait line of buildLock as a
// CLI process writes it with --verbose (newCLILogger). The exclusive wait line
// of buildLock starts that line, but only the shared matcher accepts it. So a
// process test that acts at an exclusive wait never acts at a shared one.
func TestLockWaitLineMatchesOneMode(t *testing.T) {
	lock := buildLock.path(t.TempDir())
	var stderr bytes.Buffer
	newCLILogger(&stderr, true).Debug(buildLock.waitLine(lockShared), "lock", lock)
	line := stderr.String()
	if lockWaitLine(buildLock.waitLine(lockExclusive), lock)(line) || !lockWaitLine(buildLock.waitLine(lockShared), lock)(line) {
		t.Fatalf("the stderr line %q matches the wrong mode", line)
	}
}

// TestLockWaitBelowAHeldRankFails proves that a wait at or below the rank of
// a held lock fails as a seek defect, also when the lock is free. So any
// route that breaks the lock order fails the suite. Under a read: a publish,
// a build, a build slot, and a second read fail. Under a build slot: a build
// fails. A try never waits, so it checks no rank. With no held lock the same
// publish works.
func TestLockWaitBelowAHeldRankFails(t *testing.T) {
	root := t.TempDir()
	readDir, otherDir := filepath.Join(root, "read"), filepath.Join(root, "other")
	for _, dir := range []string{readDir, otherDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := corpusLock.makeFile(dir); err != nil {
			t.Fatal(err)
		}
	}
	read, readCtx, err := corpusLock.wait(t.Context(), readDir, lockShared)
	if err != nil {
		t.Fatal(err)
	}
	defer read.release()
	other := corpusStore{cacheDir: otherDir, indexDir: filepath.Join(otherDir, "index")}
	build := func(ctx context.Context) error {
		unlock, _, _, err := other.lockBuild(ctx, nil)
		if unlock != nil {
			unlock()
		}
		return err
	}
	for name, wait := range map[string]func() error{
		"publish under a read": func() error {
			pub, _, err := corpusLock.waitExisting(readCtx, otherDir, lockExclusive)
			pub.release()
			return err
		},
		"build under a read": func() error { return build(readCtx) },
		"slot under a read": func() error {
			slot, _, err := buildSlot.wait(readCtx, 1)
			slot.release()
			return err
		},
		"read under a read": func() error {
			second, _, err := corpusLock.wait(readCtx, otherDir, lockShared)
			second.release()
			return err
		},
		"build under a slot": func() error {
			slot, slotCtx, err := buildSlot.wait(t.Context(), 1)
			if err != nil {
				return err
			}
			defer slot.release()
			return build(slotCtx)
		},
	} {
		if err := wait(); !errors.Is(err, errLockOrder) || !errors.Is(err, errInvariant) {
			t.Errorf("%s: %v, want errLockOrder", name, err)
		}
	}
	try, ok, err := buildLock.try(otherDir, lockExclusive)
	if err != nil || !ok {
		t.Fatalf("try of a build lock under a read: ok=%v err=%v", ok, err)
	}
	try.release()
	pub, _, err := corpusLock.waitExisting(t.Context(), otherDir, lockExclusive)
	if err != nil {
		t.Fatalf("publish with no held lock: %v", err)
	}
	pub.release()
}

// TestCorpusLockFollowsItsPath holds the corpus lock while a publish or a read
// waits for it. At the wait, the test moves the corpus folder away, as GC does.
// It makes a new folder with a new .lock at the path, and releases the old
// lock. The publish then fails with errCorpusEvicted, and the read holds the
// new .lock: an exclusive try there finds it held.
func TestCorpusLockFollowsItsPath(t *testing.T) {
	for _, test := range []struct {
		name string
		mode lockMode
	}{
		{"publish", lockExclusive},
		{"read", lockShared},
	} {
		t.Run(test.name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "corpus")
			release := holdLock(t, corpusLock, dir, lockExclusive)
			_, waiting := signalLockWait(t, slog.LevelWarn, corpusLock, dir, test.mode)
			acted := onLockWait(t, waiting, func() error {
				if err := os.Rename(dir, dir+".trash"); err != nil {
					return err
				}
				if err := os.MkdirAll(dir, 0o755); err != nil {
					return err
				}
				return corpusLock.makeFile(dir)
			}, release)
			var hold *lockHold
			var err error
			if test.mode == lockExclusive {
				hold, _, err = corpusLock.waitExisting(t.Context(), dir, lockExclusive)
			} else {
				hold, _, err = corpusLock.wait(t.Context(), dir, lockShared)
			}
			defer hold.release()
			lockWaitActed(t, acted)
			if test.mode == lockExclusive {
				if !errors.Is(err, errCorpusEvicted) {
					t.Fatalf("publish on a moved corpus: %v, want errCorpusEvicted", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("read on a moved corpus: %v", err)
			}
			if probe, ok, err := corpusLock.try(dir, lockExclusive); err != nil || ok {
				probe.release()
				t.Fatalf("exclusive try on the new .lock: ok=%v err=%v, want held by the read", ok, err)
			}
		})
	}
}

// TestFirstInterruptEndsABuildSlotWait holds every build slot while a build
// slot wait runs. The wait is counted, so the first interrupt ends it with
// errLockWaitEnded and marks the command's waits as ended.
func TestFirstInterruptEndsABuildSlotWait(t *testing.T) {
	holdGate(t, buildSlot)
	waits := newLockWaits(t.Context())
	ctx, cancel := context.WithCancel(withLockWaits(t.Context(), waits))
	defer cancel()
	_, waiting := captureTestLogsWithSignal(t, slog.LevelWarn, buildSlot.line, buildSlot.name)
	ended := false
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		select {
		case <-waiting:
		case <-ctx.Done():
			return
		}
		if ended = waits.endRunning(); !ended {
			// The interrupt cannot end a wait that is not counted: the
			// context ends it, so the test fails instead of hanging.
			cancel()
		}
	}()
	slot, _, err := buildSlot.wait(ctx, 1)
	slot.release()
	cancel()
	<-stopped
	if !ended || !errors.Is(err, errLockWaitEnded) || !waits.ended.Load() {
		t.Fatalf("slot wait at an interrupt: ended=%v err=%v marked=%v, want errLockWaitEnded", ended, err, waits.ended.Load())
	}
}

// TestSearchBuildsWhileAPeerChecksItsResult holds the build lock shared, as
// a peer that checks a build result does, and changes a file of a warm
// folder. The text search finds that no build runs. It waits for the lock and
// builds, so it prints the new text and not the old shards.
func TestSearchBuildsWhileAPeerChecksItsResult(t *testing.T) {
	requireTools(t)
	setTestUserCache(t)
	folder := t.TempDir()
	writeFileAt(t, folder, "a.txt", "zqpeercheck old\n")
	if out, err := seek(t, "--lexical-only", "zqpeercheck", folder); err != nil || !strings.Contains(out, "zqpeercheck old") {
		t.Fatalf("warm-up search: %v\n%s", err, out)
	}
	plans, err := planCorpora(t.Context(), []string{folder})
	if err != nil || len(plans) != 1 {
		t.Fatalf("plans=%d err=%v", len(plans), err)
	}
	writeFileAt(t, folder, "a.txt", "zqpeercheck new\n")
	release := holdLock(t, buildLock, plans[0].cacheDir, lockShared)
	_, waiting := signalLockWait(t, slog.LevelWarn, buildLock, plans[0].cacheDir, lockExclusive)
	acted := onLockWait(t, waiting, func() error { return nil }, release)
	out, err := seek(t, "--lexical-only", "zqpeercheck", folder)
	lockWaitActed(t, acted)
	if err != nil || !strings.Contains(out, "zqpeercheck new") || strings.Contains(out, "zqpeercheck old") {
		t.Fatalf("search while a peer checks: %v\n%s", err, out)
	}
}

// TestKernelWaitWakesAtHolderDeath starts a process that holds the build
// lock, waits for that lock, and kills the holder with SIGKILL at the wait.
// The kernel releases a flock when its holder dies, and the wait returns with
// the lock. The kernel wait has no safety wake in this test, so only the
// release can end it.
func TestKernelWaitWakesAtHolderDeath(t *testing.T) {
	noKernelWaitSafetyWake(t)
	dir := t.TempDir()
	holder := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestLockHolderHelper$")
	holder.Env = append(os.Environ(), lockHolderHelperEnv+"="+dir)
	stdin, err := holder.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := holder.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := holder.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = stdin.Close()
		_ = holder.Wait()
	}()
	if line, err := bufio.NewReader(stdout).ReadString('\n'); strings.TrimSpace(line) != "held" {
		t.Fatalf("holder process: %q %v", line, err)
	}
	_, waiting := signalLockWait(t, slog.LevelWarn, buildLock, dir, lockExclusive)
	go func() {
		select {
		case <-waiting:
			_ = holder.Process.Kill() // SIGKILL: the holder runs no code at its end
		case <-t.Context().Done():
		}
	}()
	hold, _, err := buildLock.wait(t.Context(), dir, lockExclusive)
	if err != nil {
		t.Fatalf("wait for the lock of a killed holder: %v", err)
	}
	hold.release()
}

// TestLockHolderHelper is the child process of
// TestKernelWaitWakesAtHolderDeath. It takes the build lock of the folder in
// lockHolderHelperEnv, writes "held", and keeps the lock until it dies.
func TestLockHolderHelper(t *testing.T) {
	dir := os.Getenv(lockHolderHelperEnv)
	if dir == "" {
		t.Skip("the child process of TestKernelWaitWakesAtHolderDeath")
	}
	if _, ok, err := buildLock.try(dir, lockExclusive); err != nil || !ok {
		fmt.Println("lock:", ok, err)
		os.Exit(1)
	}
	fmt.Println("held")
	_, _ = io.Copy(io.Discard, os.Stdin)
	os.Exit(0)
}

// TestCommandEndEndsAWaitUnderWithoutCancel waits for a held build lock with
// a context that has no cancel (context.WithoutCancel). The end of the
// command still ends the wait.
func TestCommandEndEndsAWaitUnderWithoutCancel(t *testing.T) {
	dir := t.TempDir()
	holdLock(t, buildLock, dir, lockExclusive)
	command, endCommand := context.WithCancel(t.Context())
	defer endCommand()
	ctx := context.WithoutCancel(withLockWaits(command, newLockWaits(command)))
	_, waiting := signalLockWait(t, slog.LevelWarn, buildLock, dir, lockExclusive)
	go func() {
		select {
		case <-waiting:
			endCommand()
		case <-t.Context().Done():
		}
	}()
	hold, _, err := buildLock.wait(ctx, dir, lockExclusive)
	hold.release()
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("wait at the end of the command: %v, want context.Canceled", err)
	}
}

// TestPeerBuildWaitHoldsNoBuildSlot holds the build lock of a cold folder
// node. Its build waits for that lock with no build slot: at the wait, the
// test takes every slot. Then it releases the lock, and the build ends.
func TestPeerBuildWaitHoldsNoBuildSlot(t *testing.T) {
	requireTools(t)
	folder := t.TempDir()
	writeFileAt(t, folder, "a.txt", "zqpeerslot\n")
	setTestUserCache(t)
	plans, err := planCorpora(t.Context(), []string{folder})
	if err != nil || len(plans) != 1 {
		t.Fatalf("plans=%d err=%v", len(plans), err)
	}
	plan := plans[0]
	release := holdLock(t, buildLock, plan.cacheDir, lockExclusive)
	_, waiting := signalLockWait(t, slog.LevelWarn, buildLock, plan.cacheDir, lockExclusive)
	acted := onLockWait(t, waiting, func() error {
		if !buildSlot.sem.TryAcquire(buildSlot.size) {
			return errors.New("the build that waits for a peer holds a build slot")
		}
		buildSlot.sem.Release(buildSlot.size)
		return nil
	}, release)
	if _, err := ensureFolderCorpusFresh(t.Context(), plan); err != nil {
		t.Fatal(err)
	}
	lockWaitActed(t, acted)
}

// TestSharedWaitersGoOnTogether holds a corpus lock exclusive while four
// reads wait for it. At the release all four get their shared lock: each
// keeps it until all four hold it. A wait that wakes one waiter per release
// would hang here.
func TestSharedWaitersGoOnTogether(t *testing.T) {
	dir := t.TempDir()
	release := holdLock(t, corpusLock, dir, lockExclusive)
	_, waiting := signalLockWait(t, slog.LevelWarn, corpusLock, dir, lockShared)
	const readers = 4
	var together sync.WaitGroup
	together.Add(readers)
	errs := make(chan error, readers)
	for range readers {
		go func() {
			hold, _, err := corpusLock.wait(t.Context(), dir, lockShared)
			together.Done()
			if err != nil {
				errs <- err
				return
			}
			together.Wait()
			hold.release()
			errs <- nil
		}()
		<-waiting
	}
	release()
	for range readers {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
}

// TestCancelledWaitReleasesItsLateLock cancels a wait for a held lock, then
// releases the holder. The cancelled wait leaves no lock: a try gets the lock
// after the wait's own cleanup ends.
func TestCancelledWaitReleasesItsLateLock(t *testing.T) {
	dir := t.TempDir()
	release := holdLock(t, corpusLock, dir, lockExclusive)
	_, waiting := signalLockWait(t, slog.LevelWarn, corpusLock, dir, lockExclusive)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go func() {
		select {
		case <-waiting:
			cancel()
		case <-t.Context().Done():
		}
	}()
	if hold, _, err := corpusLock.wait(ctx, dir, lockExclusive); !errors.Is(err, context.Canceled) {
		hold.release()
		t.Fatalf("wait after a cancel: %v, want context.Canceled", err)
	}
	release()
	for {
		hold, ok, err := corpusLock.try(dir, lockExclusive)
		if err != nil {
			t.Fatal(err)
		}
		if ok {
			hold.release()
			return
		}
		runtime.Gosched()
	}
}

// TestTwoColdSearchesSameNode runs two searches of one cold node at the same
// time, in one process: both answer. The second build waits for the build
// lock of the first, then finds its index current
// (TestColdSearchWaitsForAnotherProcessBuild checks that wait in a second
// process).
func TestTwoColdSearchesSameNode(t *testing.T) {
	requireTools(t)
	folder := t.TempDir()
	for index := range 50 {
		writeFileAt(t, folder, fmt.Sprintf("f%02d.txt", index), fmt.Sprintf("zqtwocold %d\n", index))
	}
	setTestUserCache(t)
	// seekRoot writes to os.Stdout, which one swap covers for both searches.
	discardStdout(t)
	var group errgroup.Group
	for range 2 {
		group.Go(func() error {
			return seekRoot(context.Background(), t, nil, "--lexical-only", "zqtwocold", folder)
		})
	}
	if err := group.Wait(); err != nil {
		t.Fatalf("a search failed: %v", err)
	}
}

// TestColdSearchWaitsForAnotherProcessBuild holds the build lock of a cold
// node while a search process reads the node. The test frees the lock only at
// the debug line of the process's lock wait: the process waits on the lock,
// then builds and answers. The search runs in a second process, so its
// stderr shows the wait line (--verbose).
func TestColdSearchWaitsForAnotherProcessBuild(t *testing.T) {
	requireTools(t)
	folder := t.TempDir()
	writeFileAt(t, folder, "a.txt", "zqprocesswait\n")
	cacheDir := t.TempDir()
	t.Setenv("SEEK_CACHE_DIR", cacheDir)
	plans, err := planCorpora(context.Background(), []string{folder})
	if err != nil || len(plans) != 1 {
		t.Fatalf("plans=%d err=%v", len(plans), err)
	}
	release := holdLock(t, buildLock, plans[0].cacheDir, lockExclusive)
	result, waited := runCLIProcessOnLine(t, cacheDir, folder, []string{"--lexical-only", "--verbose", "zqprocesswait"},
		lockWaitLine(buildLock.waitLine(lockExclusive), buildLock.path(plans[0].cacheDir)), func(*os.Process) { release() })
	if !waited || result.code != 0 || !strings.Contains(result.stdout, "a.txt") {
		t.Fatalf("waited=%t code=%d stdout=%q stderr=%q", waited, result.code, result.stdout, result.stderr)
	}
}

// TestLockBuildTouchesUsedAtStart proves that a build touches the .used file
// of the corpus when it starts. So a concurrent gc cannot evict the corpus
// between the lock release of the build and the next open by the search.
func TestLockBuildTouchesUsedAtStart(t *testing.T) {
	dir := t.TempDir()
	indexDir := filepath.Join(dir, "index")
	if err := os.MkdirAll(indexDir, 0o755); err != nil {
		t.Fatal(err)
	}
	unlock, _, acquired, err := corpusStore{cacheDir: dir, indexDir: indexDir}.lockBuild(t.Context(), nil)
	if err != nil || !acquired {
		t.Fatalf("lockBuild: acquired=%v err=%v", acquired, err)
	}
	defer unlock()

	info, err := os.Stat(filepath.Join(dir, usedFile))
	if err != nil {
		t.Fatalf(".used must be created at build start: %v", err)
	}
	if d := time.Since(info.ModTime()); d > 30*time.Second {
		t.Fatalf(".used should be fresh after build-start touch, age=%v", d)
	}
}

// TestPollRetriesOnlyAHeldLock retries EWOULDBLOCK, EAGAIN, and EINTR until
// the call works, and returns any other error at once.
func TestPollRetriesOnlyAHeldLock(t *testing.T) {
	for _, held := range []error{syscall.EWOULDBLOCK, syscall.EAGAIN, syscall.EINTR} {
		calls := 0
		err := pollUntil(t.Context(), time.Millisecond, func() error {
			if calls++; calls == 1 {
				return held
			}
			return nil
		})
		if err != nil || calls != 2 {
			t.Fatalf("%v: err=%v calls=%d, want a retry then success", held, err, calls)
		}
	}
	for _, lasting := range []error{syscall.ENOLCK, syscall.EIO} {
		calls := 0
		err := pollUntil(t.Context(), time.Millisecond, func() error {
			calls++
			return lasting
		})
		if !errors.Is(err, lasting) || calls != 1 {
			t.Fatalf("%v: err=%v calls=%d, want one call", lasting, err, calls)
		}
	}
}

// TestReaderDoesNotWaitForAFullRebuild holds a full uncommitted rebuild in
// this process until a search in another process ends. The hold is in the
// debug line of the failed open of locked.txt, a dirty file of mode 000. The
// family builds before the publish lock, so the search reads the live index at
// once. A search that waits for a lock writes the debug line of its wait. The
// test then ends the hold, so it fails and does not hang.
func TestReaderDoesNotWaitForAFullRebuild(t *testing.T) {
	requireTools(t)
	f := newGraphFixture(t)
	repo := f.GitRepo("repo", "a.txt", "committed\n")
	for _, name := range []string{"a.txt", "b.txt", "locked.txt"} {
		writeFixtureFile(t, filepath.Join(repo, name), "zqreader "+name+"\n")
	}
	chmodUnreadableOrFatal(t, filepath.Join(repo, "locked.txt"), 0)
	cacheDir := t.TempDir()
	t.Setenv("SEEK_CACHE_DIR", cacheDir)
	if _, err := seek(t, "--lexical-only", "zqreader", repo); err != nil {
		t.Fatal(err)
	}
	plans, err := planCorpora(context.Background(), []string{repo})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(plans[0].cacheDir, stateFile)); err != nil {
		t.Fatal(err)
	}
	reading, held := make(chan struct{}), make(chan struct{})
	endHold := sync.OnceFunc(func() { close(held) })
	t.Cleanup(endHold)
	captureTestLogsWithAction(t, slog.LevelWarn, "Indexing an unreadable uncommitted file by name only", func() {
		close(reading)
		<-held
	})
	built := make(chan error, 1)
	go func() {
		_, err := seek(t, "--lexical-only", "zqreader", repo)
		built <- err
	}()
	select {
	case <-reading:
	case err := <-built:
		t.Fatalf("the rebuild ended before it read locked.txt: %v", err)
	}
	// Each lock wait ends the hold, so a reader that waits fails the test.
	waitLines := []string{buildLock.waitLine(lockExclusive), corpusLock.waitLine(lockExclusive), corpusLock.waitLine(lockShared)}
	anyWait := func(line string) bool {
		return slices.ContainsFunc(waitLines, func(reason string) bool {
			return strings.Contains(line, reason)
		})
	}
	result, waited := runCLIProcessOnLine(t, cacheDir, repo, []string{"--lexical-only", "--verbose", "zqreader"},
		anyWait, func(*os.Process) { endHold() })
	endHold()
	if err := <-built; err != nil {
		t.Fatal(err)
	}
	if waited || result.code != 0 || !strings.Contains(result.stdout, "b.txt") {
		t.Fatalf("reader: waited=%t code=%d, want the live index at once:\n%s%s", waited, result.code, result.stdout, result.stderr)
	}
}

// TestOpenNodeReadLock opens a read on a cache with no .lock: the read makes
// the file and marks only its own context. Its lock is shared: an exclusive
// try finds it held, and a second read opens. Close releases the lock, and a
// second close does nothing.
func TestOpenNodeReadLock(t *testing.T) {
	cacheDir := t.TempDir()
	plan := node{cacheDir: cacheDir, indexDir: filepath.Join(cacheDir, "index")}
	read, readCtx, err := openNodeRead(t.Context(), plan, nil)
	if err != nil {
		t.Fatal(err)
	}
	if heldRank(readCtx) != rankCorpus || heldRank(t.Context()) != rankTryOnly {
		t.Fatal("only the read's context must be marked")
	}
	if _, err := os.Stat(filepath.Join(cacheDir, lockFile)); err != nil {
		t.Fatalf("the read must make .lock: %v", err)
	}
	if probe, ok, err := corpusLock.try(cacheDir, lockExclusive); err != nil || ok {
		probe.release()
		t.Fatalf("exclusive try during the read: ok=%v err=%v, want held", ok, err)
	}
	// The lock is shared: a second read opens while the first one holds it.
	// A second read that waits ends at the debug line of its wait, so the
	// test fails instead of hanging.
	_, waiting := signalLockWait(t, slog.LevelWarn, corpusLock, cacheDir, lockShared)
	secondCtx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go func() {
		select {
		case <-waiting:
			cancel()
		case <-secondCtx.Done():
		}
	}()
	second, _, err := openNodeRead(secondCtx, plan, nil)
	if err != nil {
		t.Fatalf("a second read during the first: %v", err)
	}
	second.close()
	read.close()
	read.close()
	probe, ok, err := corpusLock.try(cacheDir, lockExclusive)
	if err != nil || !ok {
		t.Fatalf("exclusive try after close: ok=%v err=%v", ok, err)
	}
	probe.release()
}

// holdLock holds l in mode from a second open file, as another process does.
// flock excludes two open files of one process as it excludes two processes. It
// makes dir. The returned release runs once, from any goroutine; the test
// cleanup runs it too.
func holdLock(t *testing.T, l *fileLock, dir string, mode lockMode) (release func()) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	h, ok, err := l.try(dir, mode)
	if err != nil || !ok {
		t.Fatalf("hold %s: ok=%v, err=%v", l.path(dir), ok, err)
	}
	release = sync.OnceFunc(h.release)
	t.Cleanup(release)
	return release
}

// holdGate takes all of g, so the code under test waits for it. The returned
// release runs once, from any goroutine; the test cleanup runs it too.
func holdGate(t *testing.T, g *gateLock) (release func()) {
	t.Helper()
	h, _, err := g.wait(t.Context(), g.size)
	if err != nil {
		t.Fatal(err)
	}
	release = sync.OnceFunc(h.release)
	t.Cleanup(release)
	return release
}

// signalLockWait is captureTestLogsWithSignal for the wait of l in mode at dir.
func signalLockWait(t *testing.T, minLevel slog.Level, l *fileLock, dir string, mode lockMode) (*testLogRecorder, <-chan struct{}) {
	t.Helper()
	return captureTestLogsWithSignal(t, minLevel, l.waitLine(mode), l.path(dir))
}

// forcePollWait makes every lock wait of the test poll, as on a network file
// system. A synctest bubble needs it: a kernel wait blocks in a system call,
// which the bubble does not count as durably blocked. So fake time would not
// pass, but the poll sleeps on timers.
func forcePollWait(t *testing.T) {
	t.Helper()
	old := cacheOnNetworkFS
	cacheOnNetworkFS = func() bool { return true }
	t.Cleanup(func() { cacheOnNetworkFS = old })
}

// onLockWait waits in a new goroutine for a value on waiting: the debug line
// of a lock wait (captureTestLogsWithSignal). Then it runs act and sends its
// error on the returned channel. Only then does it call release, which ends
// the hold that the wait is for. So when the waiting command returns, the
// channel holds the error of act (lockWaitActed). The goroutine stops when the
// test ends first.
func onLockWait(t *testing.T, waiting <-chan struct{}, act func() error, release func()) <-chan error {
	t.Helper()
	acted := make(chan error, 1)
	go func() {
		select {
		case <-waiting:
		case <-t.Context().Done():
			return
		}
		acted <- act()
		release()
	}()
	return acted
}

// lockWaitActed fails the test when act of onLockWait did not run or failed.
// Call it after the command that waits for the lock returns. If the command
// waited, release ran after the send, so the receive cannot miss it.
func lockWaitActed(t *testing.T, acted <-chan error) {
	t.Helper()
	select {
	case err := <-acted:
		if err != nil {
			t.Fatalf("act at the lock wait: %v", err)
		}
	default:
		t.Fatal("the command did not wait for the lock of the test, so the test did not act")
	}
}
