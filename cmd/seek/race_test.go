package main

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// The tests of this file run searches, GC, and an eviction while a node builds
// again. The shard swap and the shared read lock (LOCK_SH) must keep search
// results stable, and GC must not remove a node that a build holds. An
// eviction can move the cache directory away during a build. Then the Git
// node must recover in the same command, and the folder node in the next
// search.

// TestFix_NoShardGapDuringReindexing edits a dirty file twice. A search of a
// Git node refreshes the dirty content before it reads the shards. So each
// search finds the new marker, and the old marker is gone.
func TestFix_NoShardGapDuringReindexing(t *testing.T) {
	requireTools(t)

	dir := initGitRepo(t, "app.go", "package main\n// committed_aaa\n")

	// Create uncommitted edit
	if err := os.WriteFile(filepath.Join(dir, "app.go"), []byte("package main\n// uncommitted_v1\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	ctx := t.Context()
	_, plan := planGitTestCorpus(t, dir)

	results, err := runSeekInPlannedGitCorpus(ctx, "uncommitted_v1", plan)
	if err != nil {
		t.Fatalf("initial search failed: %v", err)
	}
	if len(results) == 0 {
		t.Fatal("precondition: uncommitted_v1 must be findable after initial indexing")
	}

	if err := os.WriteFile(filepath.Join(dir, "app.go"), []byte("package main\n// uncommitted_v2\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	results, err = runSeekInPlannedGitCorpus(ctx, "uncommitted_v2", plan)
	if err != nil {
		t.Fatalf("post-reindex search failed: %v", err)
	}
	if len(results) == 0 {
		t.Fatal("FIX FAILED: uncommitted_v2 not findable after re-indexing")
	}

	results, err = runSeekInPlannedGitCorpus(ctx, "uncommitted_v1", plan)
	if err != nil {
		t.Fatalf("old marker search failed: %v", err)
	}
	if len(results) != 0 {
		t.Fatalf("old uncommitted content should be tombstoned, got %d results", len(results))
	}
}

// TestFix_SharedLockBlocksSearchDuringIndexing holds the corpus lock
// exclusive while a read takes it shared: the read waits until the exclusive
// lock is free. The shared corpus lock is the lock of every node read
// (openNodeRead), so a search waits for a publish to end before it reads
// shards.
func TestFix_SharedLockBlocksSearchDuringIndexing(t *testing.T) {
	lockDir := t.TempDir()

	// Take the lock exclusive, as a publish does.
	release := holdLock(t, corpusLock, lockDir, lockExclusive)
	_, waiting := signalLockWait(t, slog.LevelWarn, corpusLock, lockDir, lockShared)

	var released, acquiredAfterRelease atomic.Bool
	done := make(chan error, 1)

	// The reader waits for the shared lock until the exclusive lock is free.
	go func() {
		hold, _, err := corpusLock.wait(t.Context(), lockDir, lockShared)
		acquiredAfterRelease.Store(released.Load())
		hold.release()
		done <- err
	}()

	// The debug line of the wait shows that the shared lock waits while the
	// holder keeps the exclusive lock.
	select {
	case <-waiting:
	case err := <-done:
		release()
		t.Fatalf("LOCK_SH should block while LOCK_EX is held (err=%v)", err)
	}

	released.Store(true)
	release()

	if err := <-done; err != nil {
		t.Fatalf("LOCK_SH should have been acquired after LOCK_EX release: %v", err)
	}
	if !acquiredAfterRelease.Load() {
		t.Fatal("LOCK_SH acquired before LOCK_EX was released")
	}
}

// TestFix_ConcurrentSearchDuringReindex_Stress runs 20 searches of a Git node
// while a writer edits 20 files and builds the node after each edit. Each
// search must find the committed marker with no error. At the end, the last
// dirty marker is searchable.
func TestFix_ConcurrentSearchDuringReindex_Stress(t *testing.T) {
	requireTools(t)

	const iterations = 20
	dir := initGitRepo(t, "stable.go", "package main\n// always_findable_fix_test\n")
	for iter := range iterations {
		name := fmt.Sprintf("changing_%d.go", iter)
		content := fmt.Sprintf("package main\n// committed_changing_%d\n", iter)
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	gitRunIn(t, dir, "add", ".")
	gitRunIn(t, dir, "commit", "-m", "add changing fixtures")

	ctx := t.Context()
	paths, plan := planGitTestCorpus(t, dir)

	reindexGit(t, ctx, paths, plan)

	// Verify baseline
	results, err := searchPlannedCorpusForTest(ctx, plan, "always_findable_fix_test")
	if err != nil || len(results) == 0 {
		t.Fatal("precondition: committed content must be findable")
	}

	// The writer and the searches report with t.Errorf, which is safe in any
	// goroutine.
	var wg sync.WaitGroup
	start := make(chan struct{})
	wg.Go(func() {
		<-start
		for iter := range iterations {
			marker := fmt.Sprintf("uncommitted_fix_iter_%d", iter)
			content := fmt.Sprintf("package main\n// %s\n", marker)
			if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("changing_%d.go", iter)), []byte(content), 0o644); err != nil {
				t.Errorf("FIX REGRESSION: write dirty fixture %q: %v", marker, err)
				return
			}
			state, err := gitRepoStateIn(ctx, dir)
			if err != nil {
				t.Errorf("FIX REGRESSION: read repository state for %q: %v", marker, err)
				return
			}
			if err := runIndexingWithCache(ctx, paths, plan.corpusStore, state, gitCorpusStateHash(paths, state)); err != nil {
				t.Errorf("FIX REGRESSION: concurrent indexing of %q failed: %v", marker, err)
				return
			}
		}
	})
	for range iterations {
		wg.Go(func() {
			<-start
			res, err := searchPlannedCorpusForTest(ctx, plan, "always_findable_fix_test")
			if err != nil {
				t.Errorf("FIX REGRESSION: a search during reindexing failed: %v", err)
			} else if len(res) == 0 {
				t.Error("FIX REGRESSION: a search missed committed content during concurrent reindexing")
			}
		})
	}
	close(start)
	wg.Wait()

	latestMarker := fmt.Sprintf("uncommitted_fix_iter_%d", iterations-1)
	latestFiles, err := runSeekInPlannedGitCorpus(ctx, latestMarker, plan)
	if err != nil {
		t.Fatalf("final dirty search failed: %v", err)
	}
	if len(latestFiles) == 0 {
		t.Fatalf("latest dirty marker should be searchable after contention settles")
	}
}

// TestFix_ConcurrentSearchDuringCommittedSwap holds a read of the node while
// a new commit builds. Its publish swaps the committed family: swapFiles moves
// the live family aside, then renames the new files in. The swap is not
// atomic, so the publish must wait for the read (LOCK_EX against LOCK_SH). The
// wait writes its debug line before any shard moves. While the publish waits,
// the held read finds the committed marker. When the read ends, the publish
// runs and the new commit is searchable. The other TestFix_* tests only edit
// the working tree (HEAD stays), so they never test this path.
//
// The publish must also hold its lock when it starts the swap. The lock
// module writes the end line of the wait in the publisher's goroutine after
// it took the lock, and the probe runs there: a shared lock must fail. The
// probe runs when the publish takes the lock; the publish keeps the hold to
// its return, so the swap runs under it.
func TestFix_ConcurrentSearchDuringCommittedSwap(t *testing.T) {
	requireTools(t)
	dir := initGitRepo(t, "stable.go", "package main\n// always_committed_marker\n")
	ctx := t.Context()
	paths, plan := planGitTestCorpus(t, dir)

	reindexGit(t, ctx, paths, plan)
	lockPath := corpusLock.path(plan.cacheDir)
	waiting := make(chan struct{}, 1)
	var probe struct {
		held bool
		err  error
	}
	installTestLogHandler(t, &testLogHandler{
		recorder: &testLogRecorder{}, minLevel: slog.LevelWarn,
		signal: corpusLock.waitLine(lockExclusive), signalLock: lockPath, signaled: waiting,
		action: "Waited for the lock", actionLock: lockPath,
		act: sync.OnceFunc(func() {
			// The publisher holds the publish lock now, before its swap.
			hold, ok, err := corpusLock.try(plan.cacheDir, lockShared)
			if ok {
				hold.release()
			}
			probe.held, probe.err = !ok, err
		}),
	})
	read, readCtx, err := openNodeRead(ctx, plan, nil)
	if err != nil {
		t.Fatal(err)
	}
	writeTrackedFile(t, dir, "c.go", "package main\n// new_commit_marker\n")
	s := mustGitRepoStateIn(t, ctx, dir)
	built := make(chan error, 1)
	go func() {
		built <- runIndexingWithCache(ctx, paths, plan.corpusStore, s, gitCorpusStateHash(paths, s))
	}()
	select {
	case <-waiting:
	case err := <-built:
		read.close()
		t.Fatalf("the build published while a read held the node (err=%v)", err)
	}
	marker, err := parseSearchQuery("always_committed_marker")
	if err != nil {
		t.Fatal(err)
	}
	files, err := read.search(readCtx, marker, defaultSearchConfig())
	read.close()
	if err != nil || len(files) == 0 {
		t.Fatalf("the held read lost the committed marker while the publish waited: files=%d err=%v", len(files), err)
	}
	if err := <-built; err != nil {
		t.Fatalf("build after the read: %v", err)
	}
	if probe.err != nil || !probe.held {
		t.Fatalf("a shared lock when the publish took its lock: held=%v err=%v, want held", probe.held, probe.err)
	}
	if files, err := searchPlannedCorpusForTest(ctx, plan, "new_commit_marker"); err != nil || len(files) == 0 {
		t.Fatalf("the new commit is not searchable after the publish: files=%d err=%v", len(files), err)
	}
}

// TestDescriptionReadDuringRepublish_Stress runs description reads in 8
// readers while commits republish the committed family, one publish per
// commit. Every read must find the strict hit, a committed file. The test
// model makes every row a scan hit. target.go and dirty.go hold no query word:
// they are the scan hits of the base and the overlay. A read that binds
// vectors binds the base and the overlay of one state, so it finds both scan
// hits. A read that meets a peer's build reads text only, with neither.
// The test counts a read that sees the state move (errGitIndexStateChanged)
// and does not fail it. Each reader stops after 2 reads, so a publish that
// waits for the readers runs.
//
// After each publish, the test takes the publish lock and moves the committed
// family aside. A swap does the same before it renames the new family in. Then
// two reads start, and a read must wait for the publish lock before it reads,
// which its debug line shows. A read whose prepare builds the node waits to
// publish instead, so the test starts two reads. A read that does not wait
// reads the torn family and finds no committed file. The test fails when that
// wait is missing or no read found both scan hits. Each publish builds
// vectors, so 8 commits keep the run near 20 s with -race.
func TestDescriptionReadDuringRepublish_Stress(t *testing.T) {
	requireTools(t)
	dir := initGitRepo(t, "stable.go", "package main\n// zqstress anchor committed\n")
	writeTrackedFile(t, dir, "target.go", "package main\n// committed\n")
	writeFileAt(t, dir, "dirty.go", "package main\n// dirty\n")
	paths, plan := planGitTestCorpus(t, dir)
	execution := testSemanticSearchExecution(t, modelFactory(&hybridTestScorer{mode: payloadAccept}))
	qp, err := planQuery("zqstress anchor file:go", semanticSearch)
	if err != nil || qp.model == nil || len(qp.model.filters) == 0 {
		t.Fatalf("the query must plan a filtered model route: err=%v", err)
	}
	ctx := t.Context()
	// found reports the strict hit (stable.go), the base hit (target.go) and
	// the overlay hit (dirty.go).
	found := func(hits []nodeHit) (strict, base, overlay bool) {
		for _, hit := range hits {
			strict = strict || hit.path == "stable.go"
			base = base || hit.path == "target.go"
			overlay = overlay || hit.path == "dirty.go"
		}
		return strict, base, overlay
	}
	hits, _, err := retrieveNode(ctx, plan, qp, defaultSearchConfig(), execution)
	if strict, base, overlay := found(hits); err != nil || !strict || !base || !overlay {
		t.Fatalf("the first read must find the strict and both scan hits: strict=%t base=%t overlay=%t err=%v", strict, base, overlay, err)
	}
	_, publishWaits := signalLockWait(t, slog.LevelWarn, corpusLock, plan.cacheDir, lockShared)

	var mu sync.Mutex
	var failures []error
	report := func(err error) {
		mu.Lock()
		defer mu.Unlock()
		failures = append(failures, err)
	}
	var consistent, moved atomic.Int32
	// read runs one description read, as one command does: it has its own
	// record of prepared nodes.
	read := func() {
		reader := execution
		reader.opened = &openedNodes{}
		hits, _, err := retrieveNode(ctx, plan, qp, defaultSearchConfig(), reader)
		switch strict, base, overlay := found(hits); {
		case errors.Is(err, errGitIndexStateChanged):
			moved.Add(1)
		case err != nil:
			report(fmt.Errorf("read: %w", err))
		case !strict:
			// The committed family holds stable.go in every commit.
			report(errors.New("a read found no committed file: it read a torn family"))
		case base && overlay:
			consistent.Add(1)
		case base || overlay:
			report(fmt.Errorf("the read bound one generation of two: base=%t overlay=%t", base, overlay))
		}
	}
	for i := range 8 {
		writeTrackedFile(t, dir, fmt.Sprintf("c_%d.go", i), fmt.Sprintf("package main\n// commit_%d\n", i))
		state := mustGitRepoStateIn(t, ctx, dir)
		preState := gitCorpusStateHash(paths, state)
		var readers sync.WaitGroup
		for range 8 {
			readers.Go(func() {
				for range 2 {
					read()
				}
			})
		}
		// A reader's build can hold the build lock, so this build serves the
		// current shards. Build until this build or a reader's publishes the
		// commit, and wait for the build lock between tries.
		for readStateFile(plan.cacheDir) != preState {
			peer, err := (&gitNode{paths: paths}).build(ctx, plan.corpusStore, state, preState, execution)
			if err != nil {
				t.Fatalf("build %d: %v", i, err)
			}
			if peer {
				waitForBuildLock(t, plan.cacheDir)
			}
		}
		readers.Wait()

		pub, _, err := corpusLock.waitExisting(ctx, plan.cacheDir, lockExclusive)
		if err != nil {
			t.Fatal(err)
		}
		restore := tearFamily(t, plan, familyCommitted)
		// Drop the signal of a read that waited and ended before the tear.
		select {
		case <-publishWaits:
		default:
		}
		ended := make(chan struct{}, 2)
		for range 2 {
			go func() {
				read()
				ended <- struct{}{}
			}()
		}
		pending := 2
		select {
		case <-publishWaits:
		case <-ended:
			pending--
			report(fmt.Errorf("commit %d: a read ended while the test held the publish lock", i))
		}
		restore()
		pub.release()
		for range pending {
			<-ended
		}
	}
	for _, err := range failures {
		t.Error(err)
	}
	if consistent.Load() == 0 {
		t.Fatalf("consistent reads=%d moved=%d: the test proves nothing", consistent.Load(), moved.Load())
	}
}

// waitForBuildLock waits until no build holds the build lock of the node in
// cacheDir. The wait ends when the build that holds the lock ends, and it
// frees the lock at once.
func waitForBuildLock(t *testing.T, cacheDir string) {
	t.Helper()
	build, _, err := buildLock.wait(t.Context(), cacheDir, lockExclusive)
	if err != nil {
		t.Fatalf("wait for the build lock: %v", err)
	}
	build.release()
}

// TestGC_SkipsCorpusWithBuildInProgress checks that GC keeps a corpus over the
// budget while a build holds its .build.lock. A temp-swap build holds that
// lock, not the publish lock.
func TestGC_SkipsCorpusWithBuildInProgress(t *testing.T) {
	root := cacheRootForTest(t)
	// Over the budget, so the GC would evict the corpus unless the guard
	// under test holds it.
	t.Setenv(envCacheBudget, "1")
	dir := seedCorpus(t, root, fakeCorpusHash(91), time.Now().Add(-30*24*time.Hour))

	// Hold the build lock, as a running build does.
	holdLock(t, buildLock, dir, lockExclusive)

	runGC(t.Context(), gcOptions{})

	if _, err := os.Stat(dir); err != nil {
		t.Fatalf("corpus with build in progress must survive gc, got %v", err)
	}
}

// TestEvictionDuringBuildPerKind evicts the node's cache directory during its
// build, as gc does (a rename to a trash name). It checks the result for each
// node kind. The test holds a lock that the build waits for, evicts the
// node when the wait writes its debug line, then frees the lock. Git: the
// first search of the node waits for the build lock. The build then makes the
// index directory again, and its publish sees the eviction: the build returns
// nil. The read finds an index with no shard, which is damage. So the repair
// prepares the node again in the same command and finds the file. Folder: the
// publish of an edit waits for a read lock. The publish sees the eviction
// when it checks the path of its lock, so it makes no path again. The read
// cannot open its lock, so the search skips the node with one warning whose
// cause is that open (it names .lock). A publish that misses the eviction fails
// the build, and the cause of the skip is then the build's error. The next
// search builds again and finds the edit.
func TestEvictionDuringBuildPerKind(t *testing.T) {
	requireTools(t)
	for _, kind := range []string{"git", "folder"} {
		t.Run(kind, func(t *testing.T) {
			setTestUserCache(t)
			root := t.TempDir()
			writeFileAt(t, root, "a.txt", "zqevict alpha\n")
			if kind == "git" {
				gitInitCommitAll(t, root)
			}
			search := func() (string, error) {
				t.Helper()
				return seek(t, "--lexical-only", "zqevict", root)
			}
			plans, err := planCorpora(t.Context(), []string{root})
			if err != nil || len(plans) != 1 {
				t.Fatalf("plans=%d err=%v", len(plans), err)
			}
			cacheDir := plans[0].cacheDir
			var release func()
			waitLock, waitMode := buildLock, lockExclusive
			if kind == "git" {
				release = holdLock(t, buildLock, cacheDir, lockExclusive)
			} else {
				if _, err := search(); err != nil {
					t.Fatal(err)
				}
				writeFileAt(t, root, "a.txt", "zqevict alpha edited\n")
				release = holdLock(t, corpusLock, cacheDir, lockShared)
				waitLock = corpusLock
			}
			logs, waiting := signalLockWait(t, slog.LevelWarn, waitLock, cacheDir, waitMode)
			acted := onLockWait(t, waiting, func() error { return os.Rename(cacheDir, cacheDir+".trash") }, release)
			before := nodePreparations.Load()
			out, err := search()
			preparations := nodePreparations.Load() - before
			lockWaitActed(t, acted)
			var skipped, damage int
			var causes []string
			for _, record := range logs.Records() {
				switch {
				case strings.Contains(record.Message, "Skipped a search node"):
					skipped++
					causes = append(causes, fmt.Sprint(testLogAttrs(record)["cause"]))
				case strings.Contains(record.Message, "Index damage detected"):
					damage++
				}
			}
			switch kind {
			case "git":
				if err != nil || !strings.Contains(out, "zqevict alpha") || preparations != 2 || damage != 1 || skipped != 0 {
					t.Fatalf("git: err=%v preparations=%d damage=%d skipped=%d output:\n%s", err, preparations, damage, skipped, out)
				}
				if _, err := os.Stat(filepath.Join(cacheDir, lockFile)); err != nil {
					t.Fatalf("git: the repair must make .lock again: %v", err)
				}
			case "folder":
				_, lockErr := os.Stat(filepath.Join(cacheDir, lockFile))
				if skipped != 1 || !strings.Contains(causes[0], filepath.Join(cacheDir, lockFile)) || !os.IsNotExist(lockErr) {
					t.Fatalf("folder: err=%v skipped=%d causes=%q lock=%v output:\n%s", err, skipped, causes, lockErr, out)
				}
				if out, err = search(); err != nil || !strings.Contains(out, "edited") {
					t.Fatalf("the next search must find the edit: err=%v output:\n%s", err, out)
				}
			}
		})
	}
}
