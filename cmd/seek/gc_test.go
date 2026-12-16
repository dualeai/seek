package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"
)

// fakeCorpusHash returns a hex string of corpusHashHexLen characters made
// from id: the same shape as newCorpusID, but cheap to make. It is a corpus of
// this layout, so the GC keeps it unless the budget evicts it. It returns a
// plain string, so callers use it as a path part and convert it with
// corpusID(...) where they need a corpusID. Distinct ids give distinct hashes
// (zero-padded hex).
func fakeCorpusHash(id int) string {
	return corpusLayoutKey(corpusKindFolder) + fmt.Sprintf("%0*x", corpusHashHexLen-corpusLayoutKeyHexLen, id)
}

// seededCorpusBytes is the ledger size of a seeded corpus.
const seededCorpusBytes = 1 << 20

// seedCorpus creates corpora/<hash>/ with an empty index directory, a .used
// marker whose modification time is usedAt, and a ledger entry of
// seededCorpusBytes. It returns the corpus directory. It uses the path
// functions and the writers of the cache, so the fixture follows the layout
// that the GC reads.
func seedCorpus(tb testing.TB, cacheRoot, hash string, usedAt time.Time) string {
	tb.Helper()
	dir := corpusCacheDir(cacheRoot, corpusID(hash))
	if err := os.MkdirAll(corpusIndexDirOf(dir), 0o755); err != nil {
		tb.Fatalf("mkdir corpus: %v", err)
	}
	if err := writeCacheFile(dir, corpusSizeFile, strconv.Itoa(seededCorpusBytes)); err != nil {
		tb.Fatalf("write size: %v", err)
	}
	usedPath := corpusUsedPath(dir)
	if err := touchCacheMarker(usedPath); err != nil {
		tb.Fatalf("write used: %v", err)
	}
	if err := os.Chtimes(usedPath, usedAt, usedAt); err != nil {
		tb.Fatalf("chtimes used: %v", err)
	}
	return dir
}

// leftoverTemp makes the temporary file that writeCacheFileAtomic leaves for
// dir/name when its writer stops before the publish. The file gets the
// modification time at. The writer names the file, so the fixture follows the
// name shape that the collector reads. It returns the path.
func leftoverTemp(t *testing.T, dir, name string, at time.Time) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	stop := errors.New("stop before the publish")
	var path string
	if err := writeCacheFileAtomic(dir, name, 0o600, publishReplace, func(f *os.File) error {
		path = f.Name()
		return stop
	}); !errors.Is(err, stop) {
		t.Fatalf("write the temporary file of %s: %v", name, err)
	}
	// The failed write removed its file. A killed writer leaves it.
	writeFixtureFile(t, path, "x")
	if err := os.Chtimes(path, at, at); err != nil {
		t.Fatal(err)
	}
	return path
}

// buildDirIn makes a build folder in indexDir with newBuildDir, the one maker
// of build folders, and returns its path.
func buildDirIn(t *testing.T, indexDir string) string {
	t.Helper()
	dir, err := newBuildDir(indexDir)
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

// cacheRootForTest gives the test a new user cache with the default GC
// interval and a cache budget of 1P (setTestUserCache). It creates the cache
// root and returns it. A test that needs a corpus over the budget sets a
// smaller budget.
func cacheRootForTest(tb testing.TB) string {
	tb.Helper()
	tb.Setenv(envGCInterval, "")
	setTestUserCache(tb)
	root, err := seekUserCacheRoot()
	if err != nil {
		tb.Fatalf("seekUserCacheRoot: %v", err)
	}
	if err := os.MkdirAll(root, 0o755); err != nil {
		tb.Fatalf("mkdir cache root: %v", err)
	}
	return root
}

// resetNFSCheck clears the network check that touchUsed does once per
// process (cacheOnNetworkFS), now and when the test ends.
func resetNFSCheck(tb testing.TB) {
	tb.Helper()
	cacheOnNetworkFS = sync.OnceValue(checkCacheOnNetworkFS)
	tb.Cleanup(func() { cacheOnNetworkFS = sync.OnceValue(checkCacheOnNetworkFS) })
}

// captureStdoutGC is captureStdout for a function with no error.
func captureStdoutGC(tb testing.TB, fn func()) string {
	tb.Helper()
	out, _ := captureStdout(tb, func() error { fn(); return nil })
	return out
}

// requireRow asserts that the captured table output has a row for the corpus
// (found by its truncated hash) that ends with action. A substring match does
// not depend on the column widths.
func requireRow(tb testing.TB, out, hash, action string) {
	tb.Helper()
	short := truncateHash(corpusID(hash))
	for _, line := range strings.Split(out, "\n") {
		if !strings.Contains(line, short) {
			continue
		}
		if strings.HasSuffix(strings.TrimSpace(line), action) {
			return
		}
		tb.Fatalf("row for %s found but action mismatch: %q (want suffix %q)\nfull output:\n%s",
			short, line, action, out)
	}
	tb.Fatalf("no row for corpus %s (action %q) in output:\n%s", short, action, out)
}

// runGCCapture runs `seek gc <args>` and returns everything it wrote to
// stdout. It fails the test when the command returns an error.
func runGCCapture(tb testing.TB, args ...string) string {
	tb.Helper()
	return captureStdoutGC(tb, func() {
		if err := runGCCommand(context.Background(), args); err != nil {
			tb.Fatalf("gc %v: %v", args, err)
		}
	})
}

func TestGC_ThrottleGate_SkipsWhenStampFresh(t *testing.T) {
	root := cacheRootForTest(t)
	// Over the budget, so the GC would evict the corpus unless the guard
	// under test holds it.
	t.Setenv(envCacheBudget, "1")
	dir := seedCorpus(t, root, fakeCorpusHash(1), time.Now().Add(-30*24*time.Hour))

	// A fresh stamp (now) must block GC.
	if err := os.WriteFile(filepath.Join(root, gcStampFile), nil, 0o644); err != nil {
		t.Fatalf("write stamp: %v", err)
	}

	runGC(context.Background(), gcOptions{})

	if _, err := os.Stat(dir); err != nil {
		t.Fatalf("stale corpus removed despite fresh stamp: %v", err)
	}
}

func TestGC_ThrottleGate_RunsWhenStampMissing(t *testing.T) {
	root := cacheRootForTest(t)
	// Over the budget, so GC evicts every corpus that no search holds.
	t.Setenv(envCacheBudget, "1")
	dir := seedCorpus(t, root, fakeCorpusHash(2), time.Now().Add(-30*24*time.Hour))

	runGC(context.Background(), gcOptions{})

	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("stale corpus should be evicted: err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(root, gcStampFile)); err != nil {
		t.Fatalf("stamp should be written after run: %v", err)
	}
}

func TestGC_ThrottleGate_RunsWhenStampOld(t *testing.T) {
	root := cacheRootForTest(t)
	// Over the budget, so GC evicts every corpus that no search holds.
	t.Setenv(envCacheBudget, "1")
	dir := seedCorpus(t, root, fakeCorpusHash(3), time.Now().Add(-30*24*time.Hour))

	stamp := filepath.Join(root, gcStampFile)
	if err := os.WriteFile(stamp, nil, 0o644); err != nil {
		t.Fatalf("write stamp: %v", err)
	}
	old := time.Now().Add(-25 * time.Hour)
	if err := os.Chtimes(stamp, old, old); err != nil {
		t.Fatalf("chtimes stamp: %v", err)
	}

	runGC(context.Background(), gcOptions{})

	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("stale corpus should be evicted with old stamp: err=%v", err)
	}
}

func TestGC_GlobalLockContention_SkipsWhenHeld(t *testing.T) {
	root := cacheRootForTest(t)
	// Over the budget, so the GC would evict the corpus unless the guard
	// under test holds it.
	t.Setenv(envCacheBudget, "1")
	dir := seedCorpus(t, root, fakeCorpusHash(4), time.Now().Add(-30*24*time.Hour))

	// Externally hold gc.lock.
	holdLock(t, gcLock, root, lockExclusive)

	runGC(context.Background(), gcOptions{})

	if _, err := os.Stat(dir); err != nil {
		t.Fatalf("stale corpus should survive when gc.lock contended: %v", err)
	}
}

// TestGC_EvictsLRUOverBudget puts the cache over its budget: GC evicts the
// least recently used corpus and keeps the newer one.
func TestGC_EvictsLRUOverBudget(t *testing.T) {
	root := cacheRootForTest(t)
	t.Setenv(envCacheBudget, strconv.Itoa(seededCorpusBytes*3/2))
	// Both are only days old, so the eviction comes from the budget, not
	// from age.
	old := seedCorpus(t, root, fakeCorpusHash(5), time.Now().Add(-2*24*time.Hour))
	recent := seedCorpus(t, root, fakeCorpusHash(6), time.Now().Add(-1*time.Hour))

	runGC(context.Background(), gcOptions{})

	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Fatalf("least recently used corpus should be evicted: err=%v", err)
	}
	if _, err := os.Stat(recent); err != nil {
		t.Fatalf("recent corpus should be kept: %v", err)
	}
}

// TestGC_KeepsOldCorpusWithinBudget checks that age alone never evicts a
// corpus; only the budget does.
func TestGC_KeepsOldCorpusWithinBudget(t *testing.T) {
	root := cacheRootForTest(t)
	dir := seedCorpus(t, root, fakeCorpusHash(6), time.Now().Add(-90*24*time.Hour))

	runGC(context.Background(), gcOptions{})

	if _, err := os.Stat(dir); err != nil {
		t.Fatalf("an old corpus within the budget should be kept: %v", err)
	}
}

func TestGC_CrashRecovery_DrainsTrash(t *testing.T) {
	root := cacheRootForTest(t)
	trashEntry := filepath.Join(root, corporaDir, gcTrashDir, "leftover-12345")
	if err := os.MkdirAll(filepath.Join(trashEntry, "index"), 0o755); err != nil {
		t.Fatalf("seed trash: %v", err)
	}
	// The entry holds a file, so only a recursive removal drains it.
	if err := os.WriteFile(filepath.Join(trashEntry, "marker"), []byte("x"), 0o644); err != nil {
		t.Fatalf("seed trash marker: %v", err)
	}

	runGC(context.Background(), gcOptions{})

	if _, err := os.Stat(trashEntry); !os.IsNotExist(err) {
		t.Fatalf("trash should be drained: err=%v", err)
	}
}

func TestGC_TouchUsed_UpdatesMtime(t *testing.T) {
	root := cacheRootForTest(t)
	resetNFSCheck(t)
	dir := filepath.Join(root, corporaDir, fakeCorpusHash(7))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir corpus: %v", err)
	}

	before := time.Now()
	touchUsed(dir)
	st, err := os.Stat(filepath.Join(dir, usedFile))
	if err != nil {
		t.Fatalf("stat .used: %v", err)
	}
	if st.ModTime().Before(before.Add(-time.Second)) {
		t.Fatalf(".used mtime %v older than before %v", st.ModTime(), before)
	}

	// Second touch updates mtime.
	earlier := time.Now().Add(-time.Hour)
	if err := os.Chtimes(filepath.Join(dir, usedFile), earlier, earlier); err != nil {
		t.Fatalf("chtimes back-date: %v", err)
	}
	touchUsed(dir)
	st2, err := os.Stat(filepath.Join(dir, usedFile))
	if err != nil {
		t.Fatalf("stat .used: %v", err)
	}
	if !st2.ModTime().After(earlier.Add(time.Minute)) {
		t.Fatalf(".used not re-touched: %v", st2.ModTime())
	}
}

func TestGC_BackwardCompat_NoUsedFile_UsesDirMtime(t *testing.T) {
	root := cacheRootForTest(t)
	// Over the budget, so GC evicts every corpus that no search holds.
	t.Setenv(envCacheBudget, "1")
	dir := filepath.Join(root, corporaDir, fakeCorpusHash(8))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir corpus: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "shard"), make([]byte, 64), 0o644); err != nil {
		t.Fatalf("write shard: %v", err)
	}
	// No .used marker. Set dir mtime to 15d ago.
	old := time.Now().Add(-15 * 24 * time.Hour)
	if err := os.Chtimes(dir, old, old); err != nil {
		t.Fatalf("chtimes dir: %v", err)
	}

	// The AGE cell of the plan shows the dir mtime: 15 days.
	rows := gcTableRows(runGCCapture(t, "--dry-run"))
	if len(rows) != 1 || strings.Fields(rows[0])[2] != "15d" {
		t.Fatalf("plan rows = %q, want one row with AGE 15d (dir mtime)", rows)
	}

	runGC(context.Background(), gcOptions{})

	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("corpus without .used should fall back to dir mtime and evict: err=%v", err)
	}
}

func TestGC_PerCorpusActive_SkipsLockedCorpus(t *testing.T) {
	root := cacheRootForTest(t)
	// Over the budget, so the GC would evict the corpus unless the guard
	// under test holds it.
	t.Setenv(envCacheBudget, "1")
	dir := seedCorpus(t, root, fakeCorpusHash(9), time.Now().Add(-30*24*time.Hour))

	// Hold the corpus .lock exclusive, as a publish does.
	holdLock(t, corpusLock, dir, lockExclusive)

	runGC(context.Background(), gcOptions{})

	if _, err := os.Stat(dir); err != nil {
		t.Fatalf("locked corpus should not be evicted: %v", err)
	}
}

func TestGC_TOCTOU_RefreshedUsedUnderLock_SkipsEvict(t *testing.T) {
	root := cacheRootForTest(t)
	hash := fakeCorpusHash(10)
	dir := seedCorpus(t, root, hash, time.Now().Add(-30*24*time.Hour))

	// A search can touch .used after enumerateCorpusDirs read the old time
	// and before evictCorpus takes the corpus lock. evictCorpus reads .used
	// again under the lock and must keep the corpus.
	//
	// An in-process race is hard to time. So the test calls evictCorpus
	// directly with a corpusDirEntry that holds the old time, while .used on
	// disk is fresh.
	entry := corpusDirEntry{name: corpusID(hash), path: dir, usedAt: time.Now().Add(-30 * 24 * time.Hour)}
	now := time.Now()
	if err := os.Chtimes(filepath.Join(dir, usedFile), now, now); err != nil {
		t.Fatalf("chtimes used: %v", err)
	}

	trashDir := filepath.Join(root, corporaDir, gcTrashDir)
	if err := os.MkdirAll(trashDir, 0o755); err != nil {
		t.Fatalf("mkdir trash: %v", err)
	}
	res := evictCorpus(entry, trashDir)
	if res.action != actionKept {
		t.Fatalf("expected actionKept after .used refresh under lock, got %s err=%v", res.String(), res.err)
	}
	if _, err := os.Stat(dir); err != nil {
		t.Fatalf("corpus should remain after TOCTOU skip: %v", err)
	}
}

func TestGC_TrashDir_NotEnumeratedAsCorpus(t *testing.T) {
	root := cacheRootForTest(t)
	// Place a non-hex name and the .trash dir; enumerateCorpusDirs must skip
	// both.
	if err := os.MkdirAll(filepath.Join(root, corporaDir, gcTrashDir, "leftover"), 0o755); err != nil {
		t.Fatalf("mkdir trash entry: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(root, corporaDir, "not-a-hash"), 0o755); err != nil {
		t.Fatalf("mkdir invalid: %v", err)
	}
	valid := seedCorpus(t, root, fakeCorpusHash(13), time.Now())

	entries, err := enumerateCorpusDirs(filepath.Join(root, corporaDir))
	if err != nil {
		t.Fatalf("enumerate: %v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("expected exactly 1 valid corpus, got %d: %+v", len(entries), entries)
	}
	if entries[0].path != valid {
		t.Fatalf("wrong corpus surfaced: %s", entries[0].path)
	}
}

func TestGC_TouchUsed_NFSGate_SkipsWhenCached(t *testing.T) {
	root := cacheRootForTest(t)
	resetNFSCheck(t)
	dir := filepath.Join(root, corporaDir, fakeCorpusHash(15))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	// Pretend cache is on NFS.
	cacheOnNetworkFS = func() bool { return true }

	touchUsed(dir)

	if _, err := os.Stat(filepath.Join(dir, usedFile)); !os.IsNotExist(err) {
		t.Fatalf(".used should not be created on NFS: err=%v", err)
	}
}

func TestGCCmd_DryRun_NoEvictions(t *testing.T) {
	root := cacheRootForTest(t)
	// Over the budget, so the plan evicts the corpus and a live run would
	// remove it.
	t.Setenv(envCacheBudget, "1")
	hash := fakeCorpusHash(16)
	dir := seedCorpus(t, root, hash, time.Now().Add(-30*24*time.Hour))

	out := runGCCapture(t, "--dry-run")

	if _, err := os.Stat(dir); err != nil {
		t.Fatalf("dry-run should not evict: %v", err)
	}
	requireRow(t, out, hash, "evicted")
	// Dry-run summary verb is "evictable" (the live path says "evicted").
	if !strings.Contains(out, "evictable (") {
		t.Fatalf("dry-run summary should say 'evictable'; got: %q", out)
	}
}

// TestGCCmd_DryRun_TableLayout compares the header and the row of a one-corpus
// dry-run table with hand-written lines. In both lines the columns start at
// byte 2 (CORPUS), 14 (ROOT), 68 (AGE), 76 (SIZE) and 84 (ACTION). The other
// table tests find rows by their hash and action only. So only this test pins
// the header text and the column widths.
func TestGCCmd_DryRun_TableLayout(t *testing.T) {
	root := cacheRootForTest(t)
	seedCorpus(t, root, fakeCorpusHash(1), time.Now().Add(-49*time.Hour))

	out := runGCCapture(t, "--dry-run")

	header := "  CORPUS      ROOT" + strings.Repeat(" ", 50) + "AGE     SIZE    ACTION"
	// The seeded corpus has no shard, so ROOT shows [empty]. Its files are
	// the size ledger, which the size skips, and an empty .used marker.
	row := "  00000...01  [empty]" + strings.Repeat(" ", 45) + "  2d      0B      kept"
	if lines := strings.Split(out, "\n"); len(lines) < 3 || lines[1] != header || lines[2] != row {
		t.Fatalf("table lines\n%q\nwant header and row\n%q\n%q", lines, header, row)
	}
}

// TestGCCmd_DryRun_DoesNotCreateMissingCacheRoot checks the user-facing
// promise that a dry run does not change the filesystem.
func TestGCCmd_DryRun_DoesNotCreateMissingCacheRoot(t *testing.T) {
	t.Setenv(envGCInterval, "")
	root := filepath.Join(t.TempDir(), "missing-cache")
	t.Setenv("SEEK_CACHE_DIR", root)

	out := runGCCapture(t, "--dry-run")
	if !strings.Contains(out, "no corpora") {
		t.Fatalf("missing cache plan should report no corpora; got:\n%s", out)
	}
	if _, err := os.Lstat(root); !os.IsNotExist(err) {
		t.Fatalf("dry-run created missing cache root: %v", err)
	}
}

func TestGCCmd_Force_BypassesThrottle(t *testing.T) {
	root := cacheRootForTest(t)
	// Over the budget, so GC evicts every corpus that no search holds.
	t.Setenv(envCacheBudget, "1")
	hash := fakeCorpusHash(17)
	dir := seedCorpus(t, root, hash, time.Now().Add(-30*24*time.Hour))
	if err := os.WriteFile(filepath.Join(root, gcStampFile), nil, 0o644); err != nil {
		t.Fatalf("write stamp: %v", err)
	}

	out := runGCCapture(t, "--force")

	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("--force should bypass throttle and evict: err=%v", err)
	}
	requireRow(t, out, hash, "evicted")
}

func TestGCCmd_All_EvictsEverything(t *testing.T) {
	root := cacheRootForTest(t)
	staleHash := fakeCorpusHash(18)
	freshHash := fakeCorpusHash(19)
	stale := seedCorpus(t, root, staleHash, time.Now().Add(-30*24*time.Hour))
	fresh := seedCorpus(t, root, freshHash, time.Now())

	out := runGCCapture(t, "--all", "--force")

	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Fatalf("stale corpus should evict under --all: err=%v", err)
	}
	if _, err := os.Stat(fresh); !os.IsNotExist(err) {
		t.Fatalf("fresh corpus should also evict under --all: err=%v", err)
	}
	requireRow(t, out, staleHash, "evicted")
	requireRow(t, out, freshHash, "evicted")
}

// TestGCCmd_All_BypassesThrottle checks that `seek gc --all` (without
// --force) evicts every corpus even when .last-gc is fresh.
func TestGCCmd_All_BypassesThrottle(t *testing.T) {
	root := cacheRootForTest(t)
	hash := fakeCorpusHash(20)
	dir := seedCorpus(t, root, hash, time.Now().Add(-1*time.Hour))
	if err := os.WriteFile(filepath.Join(root, gcStampFile), nil, 0o644); err != nil {
		t.Fatalf("write stamp: %v", err)
	}
	out := runGCCapture(t, "--all")
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("--all must bypass throttle and evict: err=%v", err)
	}
	requireRow(t, out, hash, "evicted")
}

// TestGCCmd_Force_PrintsLiveTable checks that `seek gc --force` prints the
// banner, the column header, a row for the evicted corpus, and the summary
// line.
func TestGCCmd_Force_PrintsLiveTable(t *testing.T) {
	root := cacheRootForTest(t)
	// Over the budget, so GC evicts every corpus that no search holds.
	t.Setenv(envCacheBudget, "1")
	hash := fakeCorpusHash(40)
	seedCorpus(t, root, hash, time.Now().Add(-30*24*time.Hour))

	out := runGCCapture(t, "--force")

	if !strings.Contains(out, "seek gc: cache root") {
		t.Fatalf("live table missing banner; got:\n%s", out)
	}
	if !strings.Contains(out, "CORPUS") || !strings.Contains(out, "ACTION") {
		t.Fatalf("live table missing column header; got:\n%s", out)
	}
	if !strings.Contains(out, "evicted (") {
		t.Fatalf("live table missing summary line; got:\n%s", out)
	}
	requireRow(t, out, hash, "evicted")
}

// TestGCCmd_LiveTable_ShowsLockedAction holds the .lock of a corpus, as a
// publish does. The live table must show the corpus with the action "locked",
// and not leave out its row.
func TestGCCmd_LiveTable_ShowsLockedAction(t *testing.T) {
	root := cacheRootForTest(t)
	// Over the budget, so GC evicts every corpus that no search holds.
	t.Setenv(envCacheBudget, "1")
	hash := fakeCorpusHash(41)
	dir := seedCorpus(t, root, hash, time.Now().Add(-30*24*time.Hour))

	holdLock(t, corpusLock, dir, lockExclusive)

	out := runGCCapture(t, "--force")

	if _, err := os.Stat(dir); err != nil {
		t.Fatalf("locked corpus must survive: %v", err)
	}
	requireRow(t, out, hash, "locked")
}

// TestGCCmd_LiveTable_NoCorpora runs `seek gc --force` on a cache with no
// corpus. The output has the banner and the "no corpora" line, and the run
// writes .last-gc. reportGCPlan returns after the banner. A live run that did
// the same would skip the stamp, and GC would run again at every search.
func TestGCCmd_LiveTable_NoCorpora(t *testing.T) {
	root := cacheRootForTest(t)
	out := runGCCapture(t, "--force")
	if !strings.Contains(out, "seek gc: cache root") {
		t.Fatalf("expected banner even with empty cache; got:\n%s", out)
	}
	if !strings.Contains(out, "no corpora") {
		t.Fatalf("expected 'no corpora' line; got:\n%s", out)
	}
	if _, err := os.Stat(filepath.Join(root, gcStampFile)); err != nil {
		t.Fatalf("empty-cache live run must still stamp .last-gc: %v", err)
	}
}

// TestGCCmd_OpportunisticPath_StaysSilent checks that the GC that main runs
// after a search (runOpportunisticGC) writes nothing to stdout. Only
// `seek gc` prints.
func TestGCCmd_OpportunisticPath_StaysSilent(t *testing.T) {
	root := cacheRootForTest(t)
	seedCorpus(t, root, fakeCorpusHash(42), time.Now().Add(-30*24*time.Hour))

	out := captureStdoutGC(t, func() {
		runOpportunisticGC(context.Background())
	})
	if out != "" {
		t.Fatalf("opportunistic GC must stay silent on stdout; got:\n%s", out)
	}
}

// TestGCCmd_LockContention_PrintsSkipMessage confirms the manual `seek gc
// --force` path tells the user that another gc holds gc.lock, so a skipped
// run does not return in silence.
func TestGCCmd_LockContention_PrintsSkipMessage(t *testing.T) {
	root := cacheRootForTest(t)
	seedCorpus(t, root, fakeCorpusHash(60), time.Now().Add(-30*24*time.Hour))

	holdLock(t, gcLock, root, lockExclusive)

	out := runGCCapture(t, "--force")

	if !strings.Contains(out, "another gc is already running") {
		t.Fatalf("expected contention message; got:\n%s", out)
	}
}

// TestGCCmd_CtxCanceled_SummaryUsesRenderedCount runs `seek gc --force` with a
// context canceled before the call. The loop must stop before it evicts or
// measures a row, so every corpus stays on disk. The summary counts the
// printed rows (gcTableStats.rendered), not the corpora found. With no row,
// runGC prints no summary line.
func TestGCCmd_CtxCanceled_SummaryUsesRenderedCount(t *testing.T) {
	root := cacheRootForTest(t)
	// Over the budget, so an uncanceled run evicts every corpus.
	t.Setenv(envCacheBudget, "1")
	dirs := make([]string, 5)
	for i := 0; i < 5; i++ {
		dirs[i] = seedCorpus(t, root, fakeCorpusHash(70+i), time.Now().Add(-30*24*time.Hour))
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	out := captureStdoutGC(t, func() {
		if err := runGCCommand(ctx, []string{"--force"}); err != nil {
			t.Fatalf("runGCCommand: %v", err)
		}
	})

	// GC evicts no corpus.
	for i, dir := range dirs {
		if _, err := os.Stat(dir); err != nil {
			t.Fatalf("ctx pre-cancel should have prevented eviction of corpus %d: %v", i, err)
		}
	}
	// The summary does not count corpora that the loop did not reach.
	if strings.Contains(out, "5 corpora") {
		t.Fatalf("summary must not name unprocessed corpora; got:\n%s", out)
	}
	if strings.Contains(out, "0 corpora") {
		t.Fatalf("summary line should be omitted when no row is rendered; got:\n%s", out)
	}
}

func TestGC_ParseGCDuration(t *testing.T) {
	cases := []struct {
		in      string
		want    time.Duration
		wantErr bool
	}{
		{"14d", 14 * 24 * time.Hour, false},
		{"1d", 24 * time.Hour, false},
		{"30m", 30 * time.Minute, false},
		{"1h30m", 90 * time.Minute, false},
		{"500ms", 500 * time.Millisecond, false},
		{"0s", 0, false},
		// Plain "d" has no number: parseGCDuration passes it to
		// time.ParseDuration unchanged, which errors.
		{"d", 0, true},
		{"abc", 0, true},
	}
	for _, c := range cases {
		got, err := parseGCDuration(c.in)
		if c.wantErr {
			if err == nil {
				t.Errorf("parseGCDuration(%q) want error, got %v", c.in, got)
			}
			continue
		}
		if err != nil {
			t.Errorf("parseGCDuration(%q) err=%v", c.in, err)
			continue
		}
		if got != c.want {
			t.Errorf("parseGCDuration(%q) = %v, want %v", c.in, got, c.want)
		}
	}
}

func TestGCCmd_UnknownFlag_Errors(t *testing.T) {
	cacheRootForTest(t)
	if err := runGCCommand(context.Background(), []string{"--whoops"}); err == nil {
		t.Fatalf("expected error for unknown flag")
	}
}

func TestGC_IsCorpusHashName(t *testing.T) {
	cases := []struct {
		in   string
		want bool
	}{
		{strings.Repeat("a", corpusHashHexLen), true},
		{strings.Repeat("0", corpusHashHexLen), true},
		{strings.Repeat("f", corpusHashHexLen), true},
		{strings.Repeat("g", corpusHashHexLen), false},
		{strings.Repeat("a", corpusHashHexLen-1), false},
		{strings.Repeat("a", corpusHashHexLen+1), false},
		{"", false},
		{".trash", false},
	}
	for _, c := range cases {
		if got := isCorpusHashName(c.in); got != c.want {
			t.Errorf("isCorpusHashName(%q) = %v, want %v", c.in, got, c.want)
		}
	}
}

// TestRace_ConcurrentGCInvocations runs 20 GCs at the same time on corpora
// over the budget. gc.lock lets one GC run at a time, and a GC that finds it
// held skips; at the end no seeded corpus stays.
func TestRace_ConcurrentGCInvocations(t *testing.T) {
	root := cacheRootForTest(t)
	// Over the budget, so GC evicts every corpus that no search holds.
	t.Setenv(envCacheBudget, "1")
	const N = 20
	for i := 0; i < N; i++ {
		seedCorpus(t, root, fakeCorpusHash(100+i), time.Now().Add(-30*24*time.Hour))
	}

	var wg sync.WaitGroup
	for range N {
		wg.Go(func() {
			runGC(context.Background(), gcOptions{skipThrottle: true})
		})
	}
	wg.Wait()

	// All seeded corpora are gone, whichever runs took gc.lock.
	for i := 0; i < N; i++ {
		dir := filepath.Join(root, corporaDir, fakeCorpusHash(100+i))
		if _, err := os.Stat(dir); !os.IsNotExist(err) {
			t.Fatalf("corpus %d should be evicted: err=%v", i, err)
		}
	}
}

// TestGC_SearchReadLock_SkipsCorpus holds the shared lock on the corpus .lock,
// as a search does while it reads shards (openNodeRead). A GC over the
// budget must keep the corpus. TestGC_PerCorpusActive_SkipsLockedCorpus holds
// the exclusive lock of a publish, so it passes when GC takes a shared lock in
// place of the exclusive one. This test then fails.
func TestGC_SearchReadLock_SkipsCorpus(t *testing.T) {
	root := cacheRootForTest(t)
	// Over the budget, so the GC would evict the corpus unless the guard
	// under test holds it.
	t.Setenv(envCacheBudget, "1")
	dir := seedCorpus(t, root, fakeCorpusHash(200), time.Now().Add(-30*24*time.Hour))

	holdLock(t, corpusLock, dir, lockShared)

	runGC(context.Background(), gcOptions{skipThrottle: true})

	if _, err := os.Stat(dir); err != nil {
		t.Fatalf("GC evicted a corpus that a search reads: %v", err)
	}
}

// TestRace_TouchUsedConcurrent runs touchUsed from 50 goroutines at the same
// time: after its touch, each goroutine finds .used.
func TestRace_TouchUsedConcurrent(t *testing.T) {
	root := cacheRootForTest(t)
	resetNFSCheck(t)
	dir := filepath.Join(root, corporaDir, fakeCorpusHash(300))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}

	const N = 50
	var wg sync.WaitGroup
	var fails atomic.Int64
	for range N {
		wg.Go(func() {
			touchUsed(dir)
			if _, err := os.Stat(filepath.Join(dir, usedFile)); err != nil {
				fails.Add(1)
			}
		})
	}
	wg.Wait()
	if fails.Load() != 0 {
		t.Fatalf("%d concurrent touchUsed observed missing .used", fails.Load())
	}
}

// TestGC_DisplayName_EmptyCorpus checks that readCorpusDisplayInfo returns
// the zero value for a corpus whose index directory holds no shard.
func TestGC_DisplayName_EmptyCorpus(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(corpusIndexDirOf(dir), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	info := readCorpusDisplayInfo(dir)
	if info.source != "" || info.gone {
		t.Fatalf("empty corpus: want zero, got %+v", info)
	}
}

// TestGC_DisplayName_ReadsRepositorySourceFromShard builds a corpus with the
// production indexer and reads Repository.Source back from its shard.
func TestGC_DisplayName_ReadsRepositorySourceFromShard(t *testing.T) {
	requireTools(t)
	resetNFSCheck(t)

	dir := initGitRepo(t, "app.go", "package main\n// disp_name_marker\n")
	ctx := context.Background()
	_, plan := planGitTestCorpus(t, dir)

	if _, err := runSeekInPlannedGitCorpus(ctx, "disp_name_marker", plan); err != nil {
		t.Fatalf("runSeekInPlannedGitCorpus: %v", err)
	}

	info := readCorpusDisplayInfo(plan.cacheDir)
	if info.source == "" {
		t.Fatalf("Repository.Source not recovered from shard")
	}
	// canonicalCorpusPath resolves symlinks (on macOS, /var → /private/var),
	// so a match on the basename is more stable than equality.
	if !strings.Contains(info.source, filepath.Base(dir)) {
		t.Fatalf("Source %q does not contain repo basename %q", info.source, filepath.Base(dir))
	}
	if info.gone {
		t.Fatalf("real repo dir should not be flagged gone")
	}
}

// TestGC_PickDisplayShard checks that pickDisplayShard skips only a shard
// whose file name starts with `uncommitted_v` (isUncommittedShard). A
// repository name that contains "uncommitted", such as
// github.com/foo/uncommitted-tool, must not make it skip that shard.
func TestGC_PickDisplayShard(t *testing.T) {
	cases := []struct {
		name   string
		shards []string
		want   string
	}{
		{
			name:   "single non-uncommitted shard",
			shards: []string{"/c/index/github.com%2Ffoo%2Fbar_v17.00000.zoekt"},
			want:   "/c/index/github.com%2Ffoo%2Fbar_v17.00000.zoekt",
		},
		{
			name:   "single uncommitted shard",
			shards: []string{"/c/index/uncommitted_v17.00000.zoekt"},
			want:   "/c/index/uncommitted_v17.00000.zoekt",
		},
		{
			name: "real repo + uncommitted — pick real",
			shards: []string{
				"/c/index/github.com%2Ffoo%2Fbar_v17.00000.zoekt",
				"/c/index/uncommitted_v17.00000.zoekt",
			},
			want: "/c/index/github.com%2Ffoo%2Fbar_v17.00000.zoekt",
		},
		{
			name: "real repo name contains 'uncommitted' substring — picker must NOT skip",
			shards: []string{
				"/c/index/github.com%2Ffoo%2Funcommitted-tool_v17.00000.zoekt",
				"/c/index/uncommitted_v17.00000.zoekt",
			},
			want: "/c/index/github.com%2Ffoo%2Funcommitted-tool_v17.00000.zoekt",
		},
		{
			name: "uncommitted first in slice order — picker still prefers real",
			shards: []string{
				"/c/index/uncommitted_v17.00000.zoekt",
				"/c/index/github.com%2Ffoo%2Fbar_v17.00000.zoekt",
			},
			want: "/c/index/github.com%2Ffoo%2Fbar_v17.00000.zoekt",
		},
		{
			// A substring match skips both shards and falls back to
			// shards[0], the uncommitted shard. The prefix match skips
			// only the uncommitted shard.
			name: "uncommitted first + real has 'uncommitted' substring — picker must return real",
			shards: []string{
				"/c/index/uncommitted_v17.00000.zoekt",
				"/c/index/github.com%2Ffoo%2Funcommitted-tool_v17.00000.zoekt",
			},
			want: "/c/index/github.com%2Ffoo%2Funcommitted-tool_v17.00000.zoekt",
		},
	}
	for _, c := range cases {
		got := pickDisplayShard(c.shards)
		if got != c.want {
			t.Errorf("%s: pickDisplayShard = %q, want %q", c.name, got, c.want)
		}
	}
}

// TestGC_DisplayName_GoneFlag builds a corpus and removes its source folder.
// readCorpusDisplayInfo must then set gone and keep the source path.
func TestGC_DisplayName_GoneFlag(t *testing.T) {
	requireTools(t)
	resetNFSCheck(t)

	dir := initGitRepo(t, "app.go", "package main\n// gone_marker\n")
	ctx := context.Background()
	_, plan := planGitTestCorpus(t, dir)
	if _, err := runSeekInPlannedGitCorpus(ctx, "gone_marker", plan); err != nil {
		t.Fatalf("runSeekInPlannedGitCorpus: %v", err)
	}

	// Capture source before removing.
	infoBefore := readCorpusDisplayInfo(plan.cacheDir)
	if infoBefore.source == "" {
		t.Fatalf("precondition: source must be readable")
	}

	if err := os.RemoveAll(dir); err != nil {
		t.Fatalf("rm repo: %v", err)
	}

	infoAfter := readCorpusDisplayInfo(plan.cacheDir)
	if !infoAfter.gone {
		t.Fatalf("gone flag should be set after repo dir removed: %+v", infoAfter)
	}
	if infoAfter.source != infoBefore.source {
		t.Fatalf("source path should remain stable after deletion: before=%q after=%q",
			infoBefore.source, infoAfter.source)
	}
}

// TestGC_FormatRoot checks the ROOT cell: the [empty] and [gone] markers, and
// the cut of a long path to the column width (gcRootWidth, 52 bytes).
func TestGC_FormatRoot(t *testing.T) {
	cases := []struct {
		info corpusDisplayInfo
		want string
	}{
		{corpusDisplayInfo{}, "[empty]"},
		{corpusDisplayInfo{source: "/tmp/x"}, "/tmp/x"},
		{corpusDisplayInfo{source: "/tmp/x", gone: true}, "[gone] /tmp/x"},
		{corpusDisplayInfo{source: "/very/long/path/to/some/repo/inside/a/deeply/nested/workspace/folder"}, "...some/repo/inside/a/deeply/nested/workspace/folder"},
		{corpusDisplayInfo{source: "/exactly/fifty-two/bytes/of/path/for/the/root/column"}, "/exactly/fifty-two/bytes/of/path/for/the/root/column"},
	}
	for i, c := range cases {
		got := formatRoot(c.info)
		if got != c.want {
			t.Errorf("case %d: formatRoot(%+v) = %q, want %q", i, c.info, got, c.want)
		}
	}
}

// TestGC_FireOpportunisticGC_FastReturn checks that fireOpportunisticGC
// returns when runFn returns, not at the timeout. Without the done case of the
// select, each call would wait until the deadline.
func TestGC_FireOpportunisticGC_FastReturn(t *testing.T) {
	var called atomic.Int32
	runFn := func(_ context.Context) {
		called.Add(1)
	}
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		fireOpportunisticGC(runFn, 5*time.Second)
		if elapsed := time.Since(start); elapsed != 0 {
			t.Fatalf("fireOpportunisticGC should return as soon as runFn does; took %v of fake time", elapsed)
		}
	})
	if called.Load() != 1 {
		t.Fatalf("runFn should run exactly once, got %d", called.Load())
	}
}

// TestGC_FireOpportunisticGC_TimeoutBoundsHang gives a runFn that does not
// return: fireOpportunisticGC must return at the timeout. Without the ctx.Done
// case of the select, every goroutine of the synctest bubble blocks, and
// synctest.Test fails at once with a deadlock.
func TestGC_FireOpportunisticGC_TimeoutBoundsHang(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		released := make(chan struct{})
		defer close(released)
		runFn := func(_ context.Context) {
			<-released // The deferred close frees it when the test ends.
		}
		start := time.Now()
		fireOpportunisticGC(runFn, 100*time.Millisecond)
		if elapsed := time.Since(start); elapsed != 100*time.Millisecond {
			t.Fatalf("returned after %v of fake time, want the 100ms timeout", elapsed)
		}
	})
}

// TestGC_FireOpportunisticGC_PassesContextWithDeadline checks that runFn gets
// a context whose deadline is the timeout. Without a deadline, the ctx.Err()
// checks in runGC never stop a GC that runs too long.
func TestGC_FireOpportunisticGC_PassesContextWithDeadline(t *testing.T) {
	var observedDeadlineSet atomic.Bool
	var observedRemaining atomic.Int64
	runFn := func(ctx context.Context) {
		dl, ok := ctx.Deadline()
		if ok {
			observedDeadlineSet.Store(true)
			observedRemaining.Store(int64(time.Until(dl)))
		}
	}
	synctest.Test(t, func(t *testing.T) { fireOpportunisticGC(runFn, 200*time.Millisecond) })
	if !observedDeadlineSet.Load() {
		t.Fatalf("runFn must receive a context with a deadline")
	}
	rem := time.Duration(observedRemaining.Load())
	if rem != 200*time.Millisecond {
		t.Fatalf("deadline in %v of fake time, want 200ms", rem)
	}
}

// TestGC_RunGC_CtxCanceledBreaksLoop checks that the eviction loop stops when
// its context ends. Without this check, an opportunistic GC whose context ends
// would still evict every planned corpus and run past its 5 s limit
// (gcRunTimeout).
func TestGC_RunGC_CtxCanceledBreaksLoop(t *testing.T) {
	resetNFSCheck(t)
	root := cacheRootForTest(t)
	// Over the budget, so the GC would evict the corpora unless the guard
	// under test holds them.
	t.Setenv(envCacheBudget, "1")
	stale := time.Now().Add(-30 * 24 * time.Hour)
	for i := 0; i < 50; i++ {
		seedCorpus(t, root, fakeCorpusHash(i), stale)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // pre-canceled

	runGC(ctx, gcOptions{skipThrottle: true})

	// GC evicts no corpus: the loop checks ctx before the first entry.
	entries, err := enumerateCorpusDirs(filepath.Join(root, corporaDir))
	if err != nil {
		t.Fatalf("enumerate: %v", err)
	}
	if len(entries) != 50 {
		t.Fatalf("a canceled GC evicted %d of 50 corpora, want none", 50-len(entries))
	}
}

// TestGC_FireOpportunisticGC_Composition runs
// fireOpportunisticGC(runOpportunisticGC, timeout), the pair that main calls,
// on a corpus over the budget, and asserts the eviction ends before the
// timeout. The other fireOpportunisticGC tests use a stub runFn, and the
// runOpportunisticGC tests call it directly; only this test runs the two
// together.
func TestGC_FireOpportunisticGC_Composition(t *testing.T) {
	resetNFSCheck(t)
	root := cacheRootForTest(t)
	staleDir := seedCorpus(t, root, fakeCorpusHash(0), time.Now().Add(-30*24*time.Hour))

	// An interval of 0s lets the throttle gate pass whatever the stamp, and a
	// budget of 1 byte puts the corpus over the budget.
	t.Setenv(envGCInterval, "0s")
	t.Setenv(envCacheBudget, "1")

	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		fireOpportunisticGC(runOpportunisticGC, 5*time.Second)
		if elapsed := time.Since(start); elapsed != 0 {
			t.Fatalf("composition took %v of fake time, want none", elapsed)
		}
	})
	if _, err := os.Stat(staleDir); !os.IsNotExist(err) {
		t.Fatalf("stale corpus should be evicted via composition: err=%v", err)
	}
}

// TestGC_FireOpportunisticGC_ZeroTimeout gives a timeout of 0: the context
// ends at once, and fireOpportunisticGC must return with no fake time passed.
// runFn can run after the call returns; the bubble waits for it.
func TestGC_FireOpportunisticGC_ZeroTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		fireOpportunisticGC(func(ctx context.Context) {
			_ = ctx.Err()
		}, 0)
		if time.Since(start) != 0 {
			t.Fatalf("zero timeout should return immediately")
		}
	})
}

// TestGC_FireOpportunisticGC_RunFnReturnsAfterTimeout gives a runFn that runs
// past the deadline. fireOpportunisticGC must return at the timeout and not
// wait for the goroutine. The goroutine runs until runFn ends; that is correct
// while the caller does not wait for it. The test runs in a synctest bubble:
// a call that waits for runFn fails at once as a deadlock.
func TestGC_FireOpportunisticGC_RunFnReturnsAfterTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		completed := make(chan struct{})
		start := time.Now()
		fireOpportunisticGC(func(_ context.Context) {
			// runFn ends only when the test releases it, after the call
			// returns.
			<-release
			close(completed)
		}, 50*time.Millisecond)
		if elapsed := time.Since(start); elapsed != 50*time.Millisecond {
			t.Fatalf("returned after %v of fake time, want the 50ms timeout", elapsed)
		}
		close(release)
		<-completed
	})
}

// TestGC_FireOpportunisticGC_Sequential calls fireOpportunisticGC five times
// in a row: no state of one call (context, channel, goroutine) stops the next,
// so runFn runs five times. The synctest bubble moves time only when every
// goroutine blocks, so a slow scheduler cannot fire the timeout first.
func TestGC_FireOpportunisticGC_Sequential(t *testing.T) {
	var ran atomic.Int32
	runFn := func(_ context.Context) { ran.Add(1) }
	synctest.Test(t, func(t *testing.T) {
		for i := 0; i < 5; i++ {
			start := time.Now()
			fireOpportunisticGC(runFn, 200*time.Millisecond)
			if elapsed := time.Since(start); elapsed != 0 {
				t.Fatalf("call %d took %v of fake time, want none", i+1, elapsed)
			}
		}
	})
	if ran.Load() != 5 {
		t.Fatalf("want 5 runs, got %d", ran.Load())
	}
}

// TestGC_FireOpportunisticGC_RunFnReadsCtxMidExecution checks that runFn sees
// its context end when the timeout fires, as the ctx.Err() check in the
// eviction loop of runGC needs. The test runs in a synctest bubble: a runFn
// whose context does not end fails at once as a deadlock.
func TestGC_FireOpportunisticGC_RunFnReadsCtxMidExecution(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		observedCancel := make(chan struct{})
		runFn := func(ctx context.Context) {
			<-ctx.Done()
			close(observedCancel)
		}
		fireOpportunisticGC(runFn, 50*time.Millisecond)
		<-observedCancel
	})
}

// TestGC_RunGC_CtxCanceledEmptyCorpora runs runGC with a context canceled
// before the call on a cache with no corpus: runGC must return without a
// panic.
func TestGC_RunGC_CtxCanceledEmptyCorpora(t *testing.T) {
	resetNFSCheck(t)
	cacheRootForTest(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	runGC(ctx, gcOptions{skipThrottle: true})
}

// TestGC_RunGC_CtxCancelMidLoop cancels the context while the eviction loop
// runs: GC evicts some corpora, and the rest stay. Unlike a context that
// ends before the call, this is the order that a real timeout gives.
func TestGC_RunGC_CtxCancelMidLoop(t *testing.T) {
	resetNFSCheck(t)
	root := cacheRootForTest(t)
	// Over the budget, so GC evicts every corpus that no search holds.
	t.Setenv(envCacheBudget, "1")
	stale := time.Now().Add(-30 * 24 * time.Hour)
	const seeded = 100
	for i := 0; i < seeded; i++ {
		seedCorpus(t, root, fakeCorpusHash(i), stale)
	}
	corporaPath := filepath.Join(root, corporaDir)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Cancel on the first eviction that the poll sees, not on a timer. GC
	// setup on a loaded runner (lock, drainTrash, enumerate) can use up a
	// fixed delay, so a timer can fire before any eviction. The poll reads
	// the corpora count again and again. So it sees the count drop below the
	// seeded total before the sweep of 100 evictions ends.
	done := make(chan struct{})
	go func() {
		runGC(ctx, gcOptions{skipThrottle: true})
		close(done)
	}()
poll:
	for {
		select {
		case <-done:
			break poll
		default:
			if entries, _ := enumerateCorpusDirs(corporaPath); len(entries) < seeded {
				cancel()
				break poll
			}
		}
	}
	<-done

	entries, err := enumerateCorpusDirs(corporaPath)
	if err != nil {
		t.Fatalf("enumerate: %v", err)
	}
	// All seeded corpora are over the budget, so an uncanceled run evicts all
	// of them. A cancel at the first eviction must keep the rest.
	if len(entries) == 0 {
		t.Fatalf("mid-loop cancel should leave some corpora intact; all evicted")
	}
	if len(entries) == seeded {
		t.Fatalf("mid-loop cancel should evict at least some; none evicted")
	}
}

// TestGC_Integration_DryRunShowsRealPath builds a real corpus with a search,
// then runs `seek gc --dry-run`. The ROOT column must show the repository path
// from the shard, not [empty]. The display-name tests above call
// readCorpusDisplayInfo directly; only this test checks that the table prints
// it.
func TestGC_Integration_DryRunShowsRealPath(t *testing.T) {
	requireTools(t)
	resetNFSCheck(t)

	repoDir := initGitRepo(t, "app.go", "package main\n// dry_run_real_path\n")
	t.Chdir(repoDir)
	ensureTestUserCache(t)

	if _, err := runSeekInRepo(t, repoDir, "dry_run_real_path"); err != nil {
		t.Fatalf("runSeekInRepo: %v", err)
	}

	out := runGCCapture(t, "--dry-run")

	// Repository.Source holds the path with symlinks resolved (on macOS,
	// /var → /private/var), so the test matches the basename, not the full
	// path.
	base := filepath.Base(repoDir)
	if !strings.Contains(out, base) {
		t.Fatalf("dry-run output missing repo basename %q. output:\n%s", base, out)
	}
	if strings.Contains(out, "[empty]") {
		t.Fatalf("real corpus should not display as [empty]:\n%s", out)
	}
}

// TestOnNetworkFS_LocalTempDir_ReturnsFalse checks that onNetworkFS reports a
// local temporary folder as local. A true result turns off GC and the .used
// marker; the eviction tests then fail too, but this test names the cause.
func TestOnNetworkFS_LocalTempDir_ReturnsFalse(t *testing.T) {
	tmp := t.TempDir()
	if onNetworkFS(tmp) {
		t.Fatalf("onNetworkFS(%q) should be false on a local tempdir", tmp)
	}
}

// TestGC_IsCorpusHashName_AcceptsProductionHash checks that isCorpusHashName
// accepts an id from newCorpusID. If the two disagree on the length or the
// characters, enumerateCorpusDirs skips every real corpus and GC removes
// nothing.
func TestGC_IsCorpusHashName_AcceptsProductionHash(t *testing.T) {
	id := string(newCorpusID(corpusKindGit, "root", "/x", "extra", "y"))
	if !isCorpusHashName(id) {
		t.Fatalf("isCorpusHashName must accept production newCorpusID output %q (len=%d)", id, len(id))
	}
}

// TestGC_Integration_PrepareAndSearchTouchesUsed checks that a warm search
// marks its corpus as used, on both routes of the root command. The first
// search builds the text index and the vectors, and the build also touches
// .used. So the test ages .used before each warm search. A warm search builds
// nothing, so only the touch of its route can make .used fresh. That route is
// retrieveNode for a query that the model reads, and strictNode for
// --lexical-only.
func TestGC_Integration_PrepareAndSearchTouchesUsed(t *testing.T) {
	requireTools(t)
	resetNFSCheck(t)
	setTestUserCache(t)

	dir := initGitRepo(t, "app.go", "package main\n// integration_used_marker\n")
	plans, err := planCorpora(t.Context(), []string{dir})
	if err != nil || len(plans) != 1 {
		t.Fatalf("plans=%d err=%v", len(plans), err)
	}
	usedPath := filepath.Join(plans[0].cacheDir, usedFile)
	if out, _, err := stubSearch(t, payloadFar, "integration_used_marker", dir); err != nil || !strings.Contains(out, "app.go") {
		t.Fatalf("cold search: err=%v output:\n%s", err, out)
	}
	for _, route := range []struct {
		name   string
		search func() (string, error)
	}{
		{"model", func() (string, error) {
			out, _, err := stubSearch(t, payloadFar, "integration_used_marker", dir)
			return out, err
		}},
		{"lexical-only", func() (string, error) { return seek(t, "--lexical-only", "integration_used_marker", dir) }},
	} {
		old := time.Now().Add(-30 * 24 * time.Hour)
		if err := os.Chtimes(usedPath, old, old); err != nil {
			t.Fatalf("age .used: %v", err)
		}
		if out, err := route.search(); err != nil || !strings.Contains(out, "app.go") {
			t.Fatalf("%s warm search: err=%v output:\n%s", route.name, err, out)
		}
		st, err := os.Stat(usedPath)
		if err != nil {
			t.Fatalf("%s warm search: .used is missing: %v", route.name, err)
		}
		if time.Since(st.ModTime()) > time.Minute {
			t.Fatalf("the %s warm search did not touch .used (%v ago)", route.name, time.Since(st.ModTime()))
		}
	}
}

// TestGC_Integration_RunFlowEvictsStale runs searches as CLI processes, so
// main runs the automatic GC after each search, as for a user. A first search
// builds the corpus with a 1P budget. Then the cache gets a stale 1 MiB
// corpus. A warm search reads a GC interval of 0s and a 512K budget from its
// environment. It publishes nothing, so its budget check (enforceCacheBudget)
// evicts nothing. Only the GC of main can evict the stale corpus to fit the
// budget, and it must keep the corpus that the search used. main waits for
// the GC (fireOpportunisticGC), so the cache is final when the process exits.
func TestGC_Integration_RunFlowEvictsStale(t *testing.T) {
	requireTools(t)
	repoDir := initGitRepo(t, "app.go", "package main\n// e2e_marker\n")
	cacheRoot := t.TempDir()
	search := func(env ...string) {
		t.Helper()
		result := runCLIProcessWithCache(t, cacheRoot, repoDir, []string{"--lexical-only", "e2e_marker"}, env)
		if result.code != 0 || !strings.Contains(result.stdout, "e2e_marker") {
			t.Fatalf("search: code=%d stdout=%q stderr=%q", result.code, result.stdout, result.stderr)
		}
	}
	search(envCacheBudget + "=1P")
	staleDir := seedCorpus(t, cacheRoot, fakeCorpusHash(1), time.Now().Add(-2*time.Hour))
	// An interval of 0s lets GC run at every call. The budget holds the
	// searched corpus but not the 1 MiB stale one.
	search(envGCInterval+"=0s", envCacheBudget+"=512K")
	if _, err := os.Stat(staleDir); !os.IsNotExist(err) {
		t.Fatalf("the GC after the search kept the stale corpus: err=%v", err)
	}
	// The stale corpus is gone, so the one .used marker left is the marker
	// that the search wrote in its own corpus.
	used := cachePathsMatching(t, cacheRoot, func(name string) bool { return name == usedFile })
	if len(used) != 1 || filepath.Dir(filepath.Dir(used[0])) != corporaDir {
		t.Fatalf("corpus .used markers %v, want only the marker of the searched corpus", used)
	}
}

// TestRace_TrashDrainConcurrent puts 100 entries in the trash and runs 5 GCs at
// the same time: the trash must be empty at the end.
func TestRace_TrashDrainConcurrent(t *testing.T) {
	root := cacheRootForTest(t)
	trashDir := filepath.Join(root, corporaDir, gcTrashDir)
	if err := os.MkdirAll(trashDir, 0o755); err != nil {
		t.Fatalf("mkdir trash: %v", err)
	}
	for i := 0; i < 100; i++ {
		entry := filepath.Join(trashDir, fakeCorpusHash(i)+"-x")
		if err := os.MkdirAll(entry, 0o755); err != nil {
			t.Fatalf("seed trash %d: %v", i, err)
		}
	}

	var wg sync.WaitGroup
	for range 5 {
		wg.Go(func() {
			runGC(context.Background(), gcOptions{skipThrottle: true})
		})
	}
	wg.Wait()

	entries, err := os.ReadDir(trashDir)
	if err != nil {
		t.Fatalf("readdir trash: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("trash should be empty, got %d entries", len(entries))
	}
}

// TestGCRemovesWhatTheAllowListDoesNotHold seeds the cache with the paths of
// this binary and with paths that no process of this binary writes. A dry run
// lists the unused paths outside the corpora and removes nothing. The GC then
// removes every unused path, also in a corpus of this layout. It keeps every
// path of this binary and a young temporary file of a held name. It keeps every
// name of the root that Seek does not own. It keeps the leftovers of a corpus
// that a build holds, and evicts the corpus of another layout. A second GC over
// the budget evicts a corpus of another layout first, before any unit-store
// segment, so an older corpus of this layout stays.
func TestGCRemovesWhatTheAllowListDoesNotHold(t *testing.T) {
	root := cacheRootForTest(t)
	now := time.Now()
	aged := now.Add(-2 * time.Hour)
	write := func(at time.Time, parts ...string) string {
		t.Helper()
		path := filepath.Join(append([]string{root}, parts...)...)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, at, at); err != nil {
			t.Fatal(err)
		}
		return path
	}
	// ageDir gives a folder its old time after its files are written.
	ageDir := func(path string) string {
		t.Helper()
		if err := os.Chtimes(path, aged, aged); err != nil {
			t.Fatal(err)
		}
		return path
	}
	rel := func(path string) string {
		t.Helper()
		relative, err := filepath.Rel(root, path)
		if err != nil {
			t.Fatal(err)
		}
		return relative
	}
	bundle, err := lateOnRuntimeForPlatform()
	if err != nil {
		t.Fatal(err)
	}
	runtimeDir := rel(lateOnRuntimeDir(root, bundle))
	numkongDir := rel(semanticRuntimeDir(root, semanticNumKongDir, semanticNumKongAssetKey()))

	segment := write(now, rel(semanticUnitsDirFor(root)), "00000000000000000001-1.seg")
	kept := []string{
		write(now, "Cache.db"),
		write(now, "com.apple.e5rt.e5bundlecache", "26B131", "x"),
		write(now, "search-assets-upgrade", "x"),
		segment,
		write(now, runtimeDir, bundle.FileName),
		leftoverTemp(t, lateOnRuntimeDir(root, bundle), bundle.FileName, now),
		write(now, numkongDir, semanticNumKongRuntimeFileName),
		write(now, rel(lateOnModelDir(root)), lateOnModelFileName),
	}
	// rootGone are the paths that the dry run lists: the top of each unused
	// subtree outside the corpora. The Core ML row is apart: its top path
	// differs per target.
	rootGone := []string{
		write(now, corporaDir, "junk"),
		filepath.Dir(write(now, corporaDir, "not-a-hash", "x")),
		filepath.Dir(write(now, corporaDir, semanticUnitsDir, "00ff", "1-1.seg")),
		leftoverTemp(t, lateOnRuntimeDir(root, bundle), bundle.FileName, aged),
		write(now, runtimeDir, "junk"),
		// A marker of another stamp names a file that is gone.
		write(now, runtimeDir, bundle.FileName+"."+strings.Repeat("0", 32)+".ok"),
		filepath.Dir(write(now, rerankerDir, rerankerModelDir, strings.Repeat("0", 32), lateOnModelFileName)),
		filepath.Dir(write(now, rerankerDir, "0.0.1", "x")),
		filepath.Dir(write(now, rerankerDir, bundle.Version, "other-sha", "x")),
		filepath.Dir(write(now, rerankerDir, bundle.Version, ".discarding-x", "x")),
		filepath.Dir(write(now, semanticRuntimesDir, semanticNumKongDir, "0123", "x")),
		write(now, semanticRuntimesDir, "junk"),
	}
	gone := append(slices.Clone(rootGone),
		write(now, rerankerDir, "coreml", "mlprogram-static", strings.Repeat("0", 32), "model.txt"))

	// Corpus 1, used now: the records of this binary stay, the records of
	// another format and the leftovers go. Its ledger counts a few bytes.
	corpus1 := fakeCorpusHash(1)
	corpus1Dir := seedCorpus(t, root, corpus1, now)
	for _, name := range []string{stateFile, joinedGenerationFile, semanticLineageFile, bm25StatsFile, swappingMarkerFile} {
		kept = append(kept, write(now, corporaDir, corpus1, name))
	}
	// The temporary file of each record writer (writeCacheFileAtomic): a young
	// one can be a write in flight and stays. An aged one is the leftover of a
	// killed writer and goes.
	for _, name := range []string{
		stateFile, headFile, emptyFile, committedGitStateFile, lexicalMissingBlobsFile,
		semanticLineageFile, joinedGenerationFile, swappingMarkerFile,
	} {
		kept = append(kept, leftoverTemp(t, corpus1Dir, name, now))
		gone = append(gone, leftoverTemp(t, corpus1Dir, name, aged))
	}
	// A private Git index copy of any stamp, its walk lock, and a young
	// temporary file of the copy stay. The lock file of a killed Git and an
	// aged temporary file of the copy go.
	stamp := "git-index-" + strings.Repeat("ab", 16)
	kept = append(kept,
		write(now, corporaDir, corpus1, stamp),
		write(now, corporaDir, corpus1, stamp+".walk"),
		leftoverTemp(t, corpus1Dir, stamp, now),
	)
	gone = append(gone,
		write(now, corporaDir, corpus1, stamp+".lock"),
		leftoverTemp(t, corpus1Dir, stamp, aged),
	)
	kept = append(kept,
		write(now, corporaDir, corpus1, corpusIndexDir, "x_v16.00000"+shardSuffix),
		write(now, corporaDir, corpus1, corpusIndexDir, "x_v16.00000"+metaSuffix),
		write(now, corporaDir, corpus1, corpusIndexDir, familyManifestFile),
		write(now, rel(buildDirIn(t, corpusIndexDirOf(corpus1Dir))), "x"),
	)
	gone = append(gone,
		write(now, corporaDir, corpus1, ".bm25-v2"),
		write(now, corporaDir, corpus1, ".joined-v1"),
		leftoverTemp(t, corpus1Dir, folderManifestFileName, aged),
		ageDir(filepath.Dir(write(aged, rel(buildDirIn(t, corpusIndexDirOf(corpus1Dir))), "x"))),
		write(now, corporaDir, corpus1, corpusIndexDir, semanticGenerationPrefix+"0000", "x"),
		write(now, corporaDir, corpus1, corpusIndexDir, "junk"),
	)
	if err := os.WriteFile(filepath.Join(root, corporaDir, corpus1, corpusSizeFile), []byte("0"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Corpus 2, used now, under a build: its leftover waits for the next GC.
	corpus2 := fakeCorpusHash(2)
	holdLock(t, buildLock, seedCorpus(t, root, corpus2, now), lockExclusive)
	kept = append(kept, write(now, corporaDir, corpus2, "junk"))

	corpus3 := otherLayoutCorpusHash(t, 3)
	gone = append(gone, seedCorpus(t, root, corpus3, now.Add(-24*time.Hour)))
	corpus4 := fakeCorpusHash(4)
	kept = append(kept, seedCorpus(t, root, corpus4, now.Add(-48*time.Hour)))

	plan := runGCCapture(t, "--dry-run")
	if !strings.Contains(plan, "unused files to remove:") {
		t.Fatalf("the dry run lists no unused file:\n%s", plan)
	}
	for _, path := range rootGone {
		if !strings.Contains(plan, path+"\n") {
			t.Errorf("the dry run does not list %s:\n%s", path, plan)
		}
	}
	requireRow(t, plan, corpus3, "evicted")
	requireRow(t, plan, corpus4, "kept")
	for _, path := range append(slices.Clone(kept), gone...) {
		if _, err := os.Lstat(path); err != nil {
			t.Errorf("the dry run removed %s: %v", path, err)
		}
	}

	var out bytes.Buffer
	runGC(t.Context(), gcOptions{skipThrottle: true, writer: &out})
	for _, path := range kept {
		if _, err := os.Lstat(path); err != nil {
			t.Errorf("the GC removed %s: %v", path, err)
		}
	}
	for _, path := range gone {
		if _, err := os.Lstat(path); err == nil {
			t.Errorf("the GC kept %s", path)
		}
	}
	requireRow(t, out.String(), corpus3, "evicted")
	requireRow(t, out.String(), corpus4, "kept")
	if !strings.Contains(out.String(), "unused files removed:") {
		t.Errorf("the GC does not count the unused files:\n%s", out.String())
	}

	// Over the budget, the corpus of another layout goes first. The eviction
	// of corpus 5 makes the cache fit, so corpus 4, older, stays. Corpora 1
	// and 2 are used by this process, so the budget skips them.
	t.Setenv(envCacheBudget, strconv.Itoa(seededCorpusBytes*5/2))
	corpus5 := otherLayoutCorpusHash(t, 5)
	seedCorpus(t, root, corpus5, now.Add(-24*time.Hour))
	out.Reset()
	runGC(t.Context(), gcOptions{skipThrottle: true, writer: &out})
	requireRow(t, out.String(), corpus5, "evicted")
	requireRow(t, out.String(), corpus4, "kept")
	if _, err := os.Lstat(segment); err != nil {
		t.Fatalf("the second GC removed the unit-store segment before the corpus of another layout: %v", err)
	}
}

// TestGCRemovesAnAgedTempOfAHeldRootName writes temporary files at the cache
// root, which keeps every name that Seek does not own. An aged temporary file
// of a held name goes, a young one stays, and one of an unknown name stays.
func TestGCRemovesAnAgedTempOfAHeldRootName(t *testing.T) {
	root := cacheRootForTest(t)
	old := time.Now().Add(-2 * cacheTempMaxAge)
	aged := leftoverTemp(t, root, gcStampFile, old)
	young := leftoverTemp(t, root, gcStampFile, time.Now())
	foreign := leftoverTemp(t, root, "foreign", old)
	runGC(t.Context(), gcOptions{skipThrottle: true})
	if _, err := os.Stat(aged); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("aged temporary file of .last-gc: %v, want it removed", err)
	}
	for _, path := range []string{young, foreign} {
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("%s: %v, want it kept", filepath.Base(path), err)
		}
	}
}

// TestGCRemovesAnUnusedFolderWhole makes an unused folder that the GC
// cannot remove in place: a file in a folder with no write permission. The GC
// moves the folder into the trash first, so the path holds no part of it.
func TestGCRemovesAnUnusedFolderWhole(t *testing.T) {
	root := cacheRootForTest(t)
	unused := filepath.Join(root, rerankerDir, "unused")
	sub := filepath.Join(unused, "sub")
	writeFixtureFile(t, filepath.Join(sub, "x"), "x")
	if err := os.Chmod(sub, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = filepath.WalkDir(root, func(path string, entry fs.DirEntry, _ error) error {
			if entry != nil && entry.IsDir() {
				_ = os.Chmod(path, 0o700)
			}
			return nil
		})
	})
	runGC(t.Context(), gcOptions{skipThrottle: true})
	if _, err := os.Lstat(unused); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("unused folder after the GC: %v, want it moved away whole", err)
	}
}

// TestGCKeepsEveryFileOfThisVersion runs the writers of this binary. These are
// the installs of ONNX Runtime, the model, and NumKong, with their markers. A
// folder search builds text and vectors, then a text-only search runs after a
// change. The text-only build removes the descriptor and keeps the generation,
// which a later vector build can bind. A Git node adds an uncommitted family,
// an overlay generation, and a unit-store segment. The GC must keep every file
// that the writers made: it uses the keys of the writers.
func TestGCKeepsEveryFileOfThisVersion(t *testing.T) {
	requireTools(t)
	resetNFSCheck(t)
	root := cacheRootForTest(t)
	bundle, err := lateOnRuntimeForPlatform()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ensureLateOnRuntime(bundle); err != nil {
		t.Fatal(err)
	}
	if _, err := ensureLateOnModel(); err != nil {
		t.Fatal(err)
	}
	if _, err := extractSemanticNumKongRuntime(); err != nil {
		t.Fatal(err)
	}

	dir := t.TempDir()
	writeFileAt(t, dir, "a.go", "package a\n// zqallowlist one\n")
	if out, _, err := stubSearch(t, payloadFar, "zqallowlist", dir); err != nil || !strings.Contains(out, "a.go") {
		t.Fatalf("vector search: err=%v output:\n%s", err, out)
	}
	writeFileAt(t, dir, "a.go", "package a\n// zqallowlist two\n")
	if out, err := seek(t, "--lexical-only", "zqallowlist", dir); err != nil || !strings.Contains(out, "a.go") {
		t.Fatalf("text search: err=%v output:\n%s", err, out)
	}
	plans, err := planCorpora(t.Context(), []string{dir})
	if err != nil || len(plans) != 1 {
		t.Fatalf("plans=%d err=%v", len(plans), err)
	}
	if _, err := os.Stat(filepath.Join(plans[0].cacheDir, joinedGenerationFile)); err == nil {
		t.Fatal("the text-only build kept the descriptor")
	}
	if generations := semanticGenerationDirsIn(plans[0].indexDir); len(generations) == 0 {
		t.Fatal("the text-only build removed the generation")
	}

	// A Git node: a committed vector build, then one changed and one new
	// file (an uncommitted family and an overlay generation), then a second
	// change. Its bind writes the replaced windows to the unit store.
	repo := t.TempDir()
	writeFileAt(t, repo, "c.go", "package c\n// zqallowlist git one\n")
	gitInitCommitAll(t, repo)
	for _, change := range []func(){
		func() {},
		func() {
			writeFileAt(t, repo, "c.go", "package c\n// zqallowlist git two\n")
			writeFileAt(t, repo, "d.go", "package c\n// zqallowlist git new\n")
		},
		func() { writeFileAt(t, repo, "c.go", "package c\n// zqallowlist git three\n") },
	} {
		change()
		if out, _, err := stubSearch(t, payloadFar, "zqallowlist", repo); err != nil || !strings.Contains(out, "c.go") {
			t.Fatalf("Git vector search: err=%v output:\n%s", err, out)
		}
	}
	if units, _ := semanticUnitsSegments(root); len(units) == 0 {
		t.Fatal("no bind wrote a unit-store segment, so the test proves nothing for the store")
	}

	list := func() []string {
		return cachePathsMatching(t, root, func(name string) bool {
			return name != gcLockFile && name != gcStampFile && name != gcTrashDir
		})
	}
	before := list()
	runGC(t.Context(), gcOptions{skipThrottle: true})
	after := list()
	var missing []string
	for _, path := range before {
		if !slices.Contains(after, path) {
			missing = append(missing, path)
		}
	}
	if len(missing) != 0 {
		t.Fatalf("the GC removed paths of this version: %v", missing)
	}
}

// TestRunEachPanicsInTheCaller makes one item panic. The panic must reach the
// caller after every item ends, so the recover of runOpportunisticGC sees it
// and the exit code stays the same.
func TestRunEachPanicsInTheCaller(t *testing.T) {
	var ran atomic.Int32
	defer func() {
		p, ok := recover().(*itemPanic)
		if !ok || p.value != "pass" || !strings.Contains(p.String(), "TestRunEachPanicsInTheCaller") || ran.Load() != 3 {
			t.Fatalf("recover = %v after %d items, want the panic of the item, with its stack, after 3", p, ran.Load())
		}
	}()
	runEach(3, hostWork, func(at int) {
		ran.Add(1)
		if at == 1 {
			panic("pass")
		}
	})
	t.Fatal("runEach returned after a panic")
}

// TestRunEachBoundsCallWork runs callWorkLimit+64 callWork items. Each item
// waits until more than callWorkLimit items run, or until 100 ms pass. With
// the bound, no more than callWorkLimit items run at once. The bound is at
// most half of the runtime's thread limit and half of the open-file limit.
// The host thread limit has its own tests (TestHostThreadLimit...): the room
// of a cgroup can change after the first read of the bound.
func TestRunEachBoundsCallWork(t *testing.T) {
	limit := callWorkLimit()
	var files syscall.Rlimit
	if err := syscall.Getrlimit(syscall.RLIMIT_NOFILE, &files); err != nil {
		t.Fatal(err)
	}
	t.Logf("callWorkLimit %d, host thread limit %d, open-file limit %d", limit, hostThreadLimit(), files.Cur)
	if limit < 1 || limit > goThreadLimit/2 || uint64(limit) > max(1, files.Cur/2) {
		t.Fatalf("callWorkLimit = %d, open-file limit %d", limit, files.Cur)
	}
	var running, most atomic.Int64
	over := make(chan struct{})
	release := sync.OnceFunc(func() { close(over) })
	timer := time.AfterFunc(100*time.Millisecond, release)
	defer timer.Stop()
	runEach(limit+64, callWork, func(int) {
		now := running.Add(1)
		for seen := most.Load(); now > seen && !most.CompareAndSwap(seen, now); seen = most.Load() {
		}
		if now > int64(limit) {
			release()
		}
		<-over
		running.Add(-1)
	})
	if got := most.Load(); got > int64(limit) {
		t.Fatalf("%d callWork items ran at once, want at most %d", got, limit)
	}
}
