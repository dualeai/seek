package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	// gcStampFile is the stamp of the last GC in the cache root. Its mtime
	// throttles the next opportunistic run.
	gcStampFile = ".last-gc"

	// usedFile is the marker of one corpus. Its mtime records the last
	// access, because most file systems mount with noatime or relatime, which
	// keep no current atime.
	usedFile          = ".used"
	defaultGCInterval = 24 * time.Hour
	// gcRunTimeout bounds the automatic GC after a command, so the command
	// ends soon after its output (fireOpportunisticGC).
	gcRunTimeout = 5 * time.Second

	gcLocalCacheHint = "File locks there can fail to exclude other hosts that share the cache. " +
		"Set SEEK_CACHE_DIR to a local directory. " +
		"On Linux, you can instead unset SEEK_CACHE_DIR and set XDG_CACHE_HOME"
)

// corpusDirEntry is one eviction candidate: a corpus directory
// (enumerateCorpusDirs) or a unit-store segment (semanticUnitsSegments).
// usedAt is its last use, which orders the eviction.
type corpusDirEntry struct {
	name   corpusID
	path   string
	usedAt time.Time
}

// gcAction is the outcome of one corpus eviction. It fills the ACTION column
// of the manual `seek gc` table. The words are in the past tense: a live row
// tells what happened, and a dry-run row tells what would happen.
type gcAction uint8

const (
	actionKept    gcAction = iota // not planned, or used again since the plan
	actionEvicted                 // the rename to .trash and RemoveAll worked
	actionLocked                  // a search or build has .lock or .build.lock
	actionGone                    // the corpus directory went away
	actionTrashed                 // renamed; drainTrash retries the RemoveAll
	actionFailed                  // a lock open, lock check, or rename failed
)

// gcRowResult is what evictCorpus returns. action fills the ACTION column. err
// is set only for trashed and failed; evictIfPlanned logs it with slog.Warn.
type gcRowResult struct {
	action gcAction
	err    error
}

// String renders the ACTION cell. trashed and failed carry a short error, so
// the table alone shows the cause.
func (r gcRowResult) String() string {
	switch r.action {
	case actionKept:
		return "kept"
	case actionEvicted:
		return "evicted"
	case actionLocked:
		return "locked"
	case actionGone:
		return "gone"
	case actionTrashed:
		return "trashed: " + shortErr(r.err)
	default: // actionFailed
		return "failed: " + shortErr(r.err)
	}
}

// shortErr renders an error for the ACTION cell. It keeps the first line and
// at most 60 bytes, cut on a rune boundary (utf8Prefix). So a
// "trashed: <reason>" or "failed: <reason>" row stays on one terminal line.
func shortErr(err error) string {
	s := err.Error()
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	const max = 60
	if len(s) > max {
		s = utf8Prefix(s, max) + "..."
	}
	return s
}

// gcOptions sets one runGC run.
//   - skipThrottle skips the .last-gc mtime gate (`seek gc --force` or
//     `--all`).
//   - evictAll evicts every corpus that no search holds (`seek gc --all`).
//     Else GC evicts every corpus of another layout, and the least recently
//     used corpora only while the cache is over its budget
//     (gcEvictionMode). Age alone never evicts a corpus.
//   - writer, when not nil, makes runGC stream a table of the corpora to it
//     (the manual path). Nil is silent (the opportunistic path after a run).
//   - sortKey orders the streamed table (`seek gc --sort`). runGC reads it
//     only when writer is not nil. The zero value keeps the hash order.
type gcOptions struct {
	skipThrottle bool
	evictAll     bool
	writer       io.Writer
	sortKey      gcSortKey
}

// fireOpportunisticGC runs runFn in a goroutine with a timeout. The caller
// waits until the goroutine ends or until the timeout fires. It is a function
// of its own, not inline in main(). So unit tests can check the goroutine, the
// timeout, and the context cleanup in the test process. main() can call
// os.Exit, so a test runs main() only in a child process
// (TestCLIProcessHelper). TestGC_Integration_RunFlowEvictsStale runs a search
// in such a process and checks the GC after it.
func fireOpportunisticGC(runFn func(context.Context), timeout time.Duration) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		runFn(ctx)
	}()
	select {
	case <-done:
	case <-ctx.Done():
	}
}

// runOpportunisticGC is the automatic GC that main() runs after each search
// command, successful or not (shouldRunOpportunisticGC). It logs every failure
// and a panic, and returns no error, so it never changes the exit code. ctx
// bounds it (gcRunTimeout).
func runOpportunisticGC(ctx context.Context) {
	defer func() {
		if r := recover(); r != nil {
			slog.Warn("GC panicked", "error", r)
		}
	}()
	runGC(ctx, gcOptions{})
}

// runGC is the GC body that two callers share:
//   - runOpportunisticGC: writer nil, a silent eviction sweep after a run.
//   - runGCCommandCmd (`seek gc`, `--force`, `--all`): writer os.Stdout. It
//     streams the same banner, table, and summary as `--dry-run`, and the
//     ACTION column shows the real outcome of each corpus.
//
// Order of operations:
//  1. the throttle gate (`.last-gc` mtime), unless skipThrottle
//  2. the NFS check: GC does not run on a network file system
//  3. the global gc.lock: when another GC holds it, skip (and tell a
//     streaming caller)
//  4. make and empty the trash (openTrash)
//  5. remove the paths that the allow-list does not hold (seekCacheTree),
//     the corpus folders aside
//  6. list the corpora in hash order, so the table order is fixed
//  7. plan the eviction (planCorpusEviction): every corpus with --all, else
//     the least recently used corpora while the cache is over its budget;
//     and every corpus of another layout (evictForGC)
//  8. streaming with --sort=age|size: sweep and measure all rows (each step
//     on all entries at the same time), sort, then evict and render in table
//     order (see the comment of that branch for a cancel). The default name
//     order makes one pass per entry: sweep, measure, and evict. Rows stream
//     as they come. The silent path sweeps and evicts the entries at the same
//     time. The sweep (sweepCorpus) is for a corpus of this layout that the
//     plan keeps.
//  9. evict the unit-store segments of the plan
//  10. print the count of unused paths (streaming)
//  11. stamp .last-gc to throttle the next opportunistic run
func runGC(ctx context.Context, opts gcOptions) {
	cacheRoot, err := seekUserCacheRoot()
	if err != nil {
		slog.Debug("Skipped the GC: no cache root", "error", err)
		return
	}

	// The throttle gate comes first. On the warm path it returns after one
	// stat() of .last-gc, with no MkdirAll and no Statfs on each run of Seek.
	if !opts.skipThrottle && !shouldRunGC(cacheRoot, gcIntervalFromEnv()) {
		// The opportunistic path (writer nil) does nothing and stays silent.
		// A manual `seek gc` (writer not nil) gets a one-line hint: nothing
		// ran, and --force runs it.
		if opts.writer != nil {
			_, _ = fmt.Fprintln(opts.writer, "seek gc: throttled — pass --force to run anyway")
		}
		return
	}

	if err := os.MkdirAll(cacheRoot, 0o755); err != nil {
		slog.Debug("Skipped the GC: cannot make the cache root", "error", err)
		return
	}

	if cacheOnNetworkFS() {
		warnNFSOnce(cacheRoot)
		return
	}

	gc, ok, err := gcLock.try(cacheRoot, lockExclusive)
	if err != nil {
		slog.Debug("Skipped the GC: cannot open the GC lock", "error", err) // the error names gc.lock
		return
	}
	if !ok {
		// Tell the manual caller about the other GC. Else `seek gc --force`
		// would exit with no message and no sign that another GC took the lock.
		// The opportunistic path (writer nil) gets the held-try debug line
		// only.
		if opts.writer != nil {
			_, _ = fmt.Fprintf(opts.writer, "seek gc: another gc is already running on %s; skipping\n", cacheRoot)
		}
		return
	}
	defer gc.release()

	trashPath, err := openTrash(cacheRoot)
	if err != nil {
		slog.Warn("GC cannot make the trash folder", "error", err)
		return
	}

	// The allow-list sweep comes before the eviction plan, so the space that
	// it frees counts as free space for the budget. It leaves the corpus
	// folders to the loop below.
	now := time.Now()
	streaming := opts.writer != nil
	unusedCount, unusedBytes := 0, int64(0)
	sweepCacheDir(ctx, cacheRoot, seekCacheTree(cacheRoot), now, func(path string) {
		var size int64
		if streaming {
			size, _ = corpusDirSize(path)
		}
		// One rename takes the path away whole. A killed GC then leaves the
		// path or nothing, never a part of a folder. A part of a compile would
		// fail every Core ML session. A path on another volume goes in place.
		target, err := moveToTrash(trashPath, "unused", path)
		if err != nil {
			target = path
		}
		if err := os.RemoveAll(target); err != nil {
			slog.Debug("GC cannot remove an unused path", "path", path, "error", err)
			if target == path {
				return
			}
		}
		unusedCount++
		unusedBytes += size
	})

	entries, err := enumerateCorpusDirs(cacheCorporaDir(cacheRoot))
	if err != nil {
		slog.Warn("GC cannot list the corpora", "error", err)
		// Update the stamp all the same, to throttle the next run.
		touchStamp(cacheRoot)
		return
	}

	evict, units, err := planCorpusEviction(cacheRoot, entries, evictionPlan{mode: gcEvictionMode(opts.evictAll), record: true})
	if err != nil {
		slog.Warn("GC cannot compute the cache budget", "error", err)
	}
	if streaming {
		printGCTableBanner(opts.writer, cacheRoot, len(entries))
	}
	stats := &gcTableStats{}
	if streaming && opts.sortKey != sortByName {
		// Sorted table (--sort=age|size): sweep, measure every corpus, sort,
		// then evict in table order. The sort needs all rows first, and the
		// size and display info must come before the eviction. This order has
		// two results, which a manual command accepts. The eviction follows
		// the sort, so a canceled run evicts a part that depends on the sort.
		// A cancel during the measurement evicts nothing (run again with
		// --force). With --sort=age, a corpus with no .used marker takes the
		// time of its directory, read before the sweep. The sweep can move
		// that time (a lock file, a moved entry), so a later run can show
		// such a corpus as young.
		runEach(len(entries), hostWork, func(at int) {
			if e := entries[at]; ctx.Err() == nil && !evict[e.name] {
				sweepCorpus(ctx, e, trashPath, now)
			}
		})
		rows := buildGCRows(ctx, entries)
		sortGCRows(rows, opts.sortKey)
		for _, r := range rows {
			if ctx.Err() != nil {
				break
			}
			emitGCRow(opts.writer, stats, r, now, evictIfPlanned(r.entry, trashPath, evict))
		}
	} else if streaming {
		// The default name order makes one pass per entry: sweep, measure,
		// evict, and render. Rows stream as they come, and a Ctrl-C keeps the
		// evictions done so far.
		for _, e := range entries {
			if ctx.Err() != nil {
				break
			}
			if !evict[e.name] {
				sweepCorpus(ctx, e, trashPath, now)
			}
			r := measureGCRow(e)
			emitGCRow(opts.writer, stats, r, now, evictIfPlanned(e, trashPath, evict))
		}
	} else {
		// The silent path has no row order, so the passes run at the same
		// time. Each corpus has its own locks and its own trash names, so two
		// passes do not touch the same files. A command waits for this GC
		// before it exits. With 100 small corpora, the whole GC took 22 ms in
		// place of 66 ms in series. With 100 evictions, it took 84 ms in place
		// of 334 ms. Both ran on an 18-core Mac at load 28 to 39 (n=8,
		// p<0.001).
		runEach(len(entries), hostWork, func(at int) {
			if ctx.Err() != nil {
				return
			}
			e := entries[at]
			if !evict[e.name] {
				sweepCorpus(ctx, e, trashPath, now)
			}
			evictIfPlanned(e, trashPath, evict)
		})
	}
	if ctx.Err() == nil {
		evictPlannedUnits(units, evict)
	}
	if streaming && stats.rendered > 0 {
		// The summary counts the rendered rows, not len(entries). A Ctrl-C or
		// a cancel can stop the loop part way, and the summary tells what the
		// run saw.
		stats.summary(opts.writer, "evicted")
	}
	if streaming && unusedCount > 0 {
		_, _ = fmt.Fprintf(opts.writer, "unused files removed: %d (%s)\n", unusedCount, humanBytes(unusedBytes))
	}

	// Update the stamp last, also after a partial failure. Else a lasting
	// error would make GC run again on each run of Seek.
	touchStamp(cacheRoot)
}

// touchStamp updates the .last-gc modification time (touchCacheMarker).
func touchStamp(cacheRoot string) {
	_ = touchCacheMarker(gcStampPath(cacheRoot))
}

// warnNetworkCache writes the one warning of a cache on a network file
// system: the GC kind what ("auto-GC" or "gc") does not run there.
func warnNetworkCache(cacheRoot, what string) {
	slog.Warn("Seek cache is on a network file system; "+what+" disabled. "+gcLocalCacheHint, "path", cacheRoot)
}

// warnNFSOnce logs a warning the first time GC finds the cache on a network
// file system. It then writes .last-gc, and while that file exists, later
// runs log at Debug level only.
func warnNFSOnce(cacheRoot string) {
	stampPath := gcStampPath(cacheRoot)
	if _, err := os.Stat(stampPath); errors.Is(err, fs.ErrNotExist) {
		warnNetworkCache(cacheRoot, "auto-GC")
		touchStamp(cacheRoot)
		return
	}
	slog.Debug("Skipped the GC: the cache is on a network file system", "path", cacheRoot)
}

// gcIntervalFromEnv returns the interval of SEEK_GC_INTERVAL, or
// defaultGCInterval when the variable is not set or not valid.
func gcIntervalFromEnv() time.Duration {
	if v := strings.TrimSpace(os.Getenv(envGCInterval)); v != "" {
		if d, err := parseGCDuration(v); err == nil && d >= 0 {
			return d
		}
		slog.Debug("SEEK_GC_INTERVAL is not valid; using the default", "value", v)
	}
	return defaultGCInterval
}

// parseGCDuration adds a `d` (days) suffix to time.ParseDuration. It reads
// `14d` or `7d` as multiples of 24h. Any other value goes to time.ParseDuration
// (ns, us, ms, s, m, h, and compounds such as `1h30m`). Seek does not support a
// compound with `d`. `1d2h` is an error, and `2h1d` gives a wrong value. Give
// such a value in hours.
func parseGCDuration(s string) (time.Duration, error) {
	if n := len(s); n > 1 && s[n-1] == 'd' {
		days, err := time.ParseDuration(s[:n-1] + "h")
		if err != nil {
			return 0, err
		}
		return days * 24, nil
	}
	return time.ParseDuration(s)
}

// shouldRunGC reports whether interval has passed since the .last-gc stamp,
// or whether no stamp exists.
func shouldRunGC(cacheRoot string, interval time.Duration) bool {
	st, err := os.Stat(gcStampPath(cacheRoot))
	if err != nil {
		return true
	}
	return time.Since(st.ModTime()) >= interval
}

// enumerateCorpusDirs returns the cache's corpora in hash order, because
// os.ReadDir sorts by name. So the live table has the order of the dry-run
// table.
func enumerateCorpusDirs(corporaPath string) ([]corpusDirEntry, error) {
	entries, err := os.ReadDir(corporaPath)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	out := make([]corpusDirEntry, 0, len(entries))
	for _, ent := range entries {
		// isCorpusHashName rejects .trash and the unit store.
		name := ent.Name()
		if !ent.IsDir() || !isCorpusHashName(name) {
			continue
		}
		path := filepath.Join(corporaPath, name)
		used, ok := readUsedAt(path)
		if !ok {
			// A corpus with no .used marker takes the mtime of its
			// directory.
			st, err := os.Stat(path)
			if err != nil {
				continue
			}
			used = st.ModTime()
		}
		out = append(out, corpusDirEntry{name: corpusID(name), path: path, usedAt: used})
	}
	return out, nil
}

// isCorpusHashName checks for the exact hex form that newCorpusID makes:
// corpusHashHexLen lowercase hex characters. It is the corpus name of the
// allow-list. In corpora/ the GC keeps only these names, .trash, and the unit
// store, so a looser check would keep other names there.
func isCorpusHashName(name string) bool {
	return len(name) == corpusHashHexLen && strings.Trim(name, "0123456789abcdef") == ""
}

func readUsedAt(cacheDir string) (time.Time, bool) {
	st, err := os.Stat(corpusUsedPath(cacheDir))
	if err != nil {
		return time.Time{}, false
	}
	return st.ModTime(), true
}

// sweepCorpus removes from a corpus of this layout every name that
// corpusCacheNode does not hold. These are the leftovers of a killed process
// and the records of another format. It first lists the corpus with no lock, so
// a clean corpus is never locked. A search then never finds a build lock that
// no build holds. When the list has a name to remove, it takes the corpus lock,
// then the build lock, both with no wait, as evictCorpus does. It then lists
// again under both locks. Then no read, build, or publish of the corpus runs,
// so each name that it removes is a leftover. A held corpus waits for the next
// GC. Each entry moves into the trash under the locks, and the removal runs
// after the release. So a search that waits for the corpus lock waits only for
// the renames. A corpus that another process evicted fails the corpus lock, and
// the sweep returns. On 200 corpora, 10 with a leftover, the first list with no
// lock cut the sweep time by 37 % (45.85 to 28.76 ms). A clean corpus took
// 125 µs in place of 221 µs. A corpus with a leftover took 493 µs in place of
// 366 µs, because it lists twice.
func sweepCorpus(ctx context.Context, e corpusDirEntry, trashDir string, now time.Time) {
	leftover := false
	sweepCacheDir(ctx, e.path, corpusCacheNode, now, func(string) { leftover = true })
	if !leftover {
		return
	}
	corpus, ok, err := corpusLock.try(e.path, lockExclusive)
	if err != nil || !ok {
		return
	}
	defer corpus.release() // the release before RemoveAll makes this call do nothing
	build, ok, err := buildLock.try(e.path, lockExclusive)
	if err != nil || !ok {
		return
	}
	defer build.release()
	var moved []string
	sweepCacheDir(ctx, e.path, corpusCacheNode, now, func(path string) {
		target, err := moveToTrash(trashDir, string(e.name), path)
		if err != nil {
			slog.Debug("GC cannot move a corpus entry to the trash", "path", path, "error", err)
			return
		}
		moved = append(moved, target)
	})
	build.release()
	corpus.release()
	for _, target := range moved {
		_ = os.RemoveAll(target) // openTrash removes what stays
	}
}

// evictIfPlanned applies the eviction plan to one corpus and logs a failed or
// partial eviction. The loops of runGC and enforceCacheBudget share it.
func evictIfPlanned(e corpusDirEntry, trashDir string, evict map[corpusID]bool) gcRowResult {
	if !evict[e.name] {
		return gcRowResult{action: actionKept}
	}
	res := evictCorpus(e, trashDir)
	switch res.action {
	case actionFailed:
		slog.Warn("GC eviction failed", "path", e.path, "error", res.err)
	case actionTrashed:
		slog.Warn("GC evicted part of a corpus", "path", e.path, "error", res.err)
	}
	return res
}

// gcEvictionMode is the plan of a GC run: every corpus with --all, else the
// budget and every corpus of another layout.
func gcEvictionMode(all bool) evictionMode {
	if all {
		return evictAll
	}
	return evictForGC
}

// evictCorpus deletes a corpus in two steps (rename, then RemoveAll) under a
// non-blocking lock of the corpus. Its gcRowResult tells the outcome:
//   - actionLocked: another Seek holds the corpus .lock or .build.lock.
//   - actionKept: .used is newer than e.usedAt, the time of the list (a new
//     use since the list).
//   - actionGone: the corpus directory went away (another process).
//   - actionEvicted: the rename and RemoveAll worked.
//   - actionTrashed: the rename worked and RemoveAll failed; drainTrash
//     finishes it.
//   - actionFailed: the lock open, a flock error that is not "held", the
//     build-lock check, or the rename gave an error other than ENOENT.
//
// Budget eviction runs with no gc.lock, so two evictors can try one corpus. The
// corpus lock checks its path after each lock. The second evictor then opens
// again and finds no folder (actionGone). Or it locks the .lock of a new corpus
// at the path, which excludes the readers of that corpus.
func evictCorpus(e corpusDirEntry, trashDir string) gcRowResult {
	corpus, ok, err := corpusLock.try(e.path, lockExclusive)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return gcRowResult{action: actionGone}
	case err != nil:
		return gcRowResult{action: actionFailed, err: err}
	case !ok:
		return gcRowResult{action: actionLocked}
	}
	defer corpus.release() // the release before RemoveAll makes this call do nothing

	// A temp-swap build holds the build lock, not the corpus lock above.
	// Skip eviction while a build is in progress, so the builder keeps its
	// corpus directory.
	build, ok, err := buildLock.try(e.path, lockExclusive)
	if err != nil {
		return gcRowResult{action: actionFailed, err: err}
	}
	if !ok {
		return gcRowResult{action: actionLocked}
	}
	build.release()

	if used, ok := readUsedAt(e.path); ok && used.After(e.usedAt) {
		return gcRowResult{action: actionKept}
	}

	target, err := moveToTrash(trashDir, string(e.name), e.path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return gcRowResult{action: actionGone}
		}
		return gcRowResult{action: actionFailed, err: fmt.Errorf("rename to trash: %w", err)}
	}

	// Release the corpus lock before RemoveAll. The path holds no corpus now,
	// so a process that locks .lock there checks its path and opens again.
	// A reader that finds no folder then reports index damage, and its
	// command builds the corpus again.
	corpus.release()

	if err := os.RemoveAll(target); err != nil {
		// A part stays; drainTrash finishes it on the next run.
		return gcRowResult{action: actionTrashed, err: fmt.Errorf("remove trash entry: %w", err)}
	}
	return gcRowResult{action: actionEvicted}
}

// pickDisplayShard chooses the shard whose metadata the table reads. It takes
// a committed shard first, so Repository.Source comes from the committed
// corpus when there is one. Repository.Name is an opaque name, so the table
// reads Source. When all shards are uncommitted, it returns shards[0]: their
// Source is the repository path too.
func pickDisplayShard(shards []string) string {
	for _, s := range shards {
		if !isUncommittedShard(filepath.Base(s)) {
			return s
		}
	}
	return shards[0]
}

// corpusDisplayInfo is a corpus summary for the ROOT column of the seek gc
// table. `--dry-run` (reportGCPlan) and a live `seek gc` (the streaming path
// of runGC) use it. source is the absolute root on disk (Zoekt
// Repository.Source). gone is true when the source path is not on disk.
type corpusDisplayInfo struct {
	source string
	gone   bool
}

// readCorpusDisplayInfo reads Repository.Source from a committed shard when one
// exists. It uses an uncommitted shard when that is the only available shard.
//
// It returns an empty value when no readable shard exists. The table then
// shows "[empty]" in the ROOT column (formatRoot).
func readCorpusDisplayInfo(corpusDir string) corpusDisplayInfo {
	indexDir := corpusIndexDirOf(corpusDir)
	shards, err := filepath.Glob(filepath.Join(indexDir, "*.zoekt"))
	if err != nil || len(shards) == 0 {
		return corpusDisplayInfo{}
	}
	pick := pickDisplayShard(shards)
	repos, err := zoektReadMetadata(pick)
	if err != nil || len(repos) == 0 {
		return corpusDisplayInfo{}
	}
	source := strings.TrimSpace(repos[0].Source)
	if source == "" {
		return corpusDisplayInfo{}
	}
	info := corpusDisplayInfo{source: source}
	if _, err := os.Stat(source); errors.Is(err, fs.ErrNotExist) {
		info.gone = true
	}
	return info
}

// drainTrash removes all entries under trashDir. It finishes a RemoveAll that
// a kill -9 stopped, and a second run does no harm.
func drainTrash(trashDir string) {
	entries, err := os.ReadDir(trashDir)
	if err != nil {
		return
	}
	for _, ent := range entries {
		if err := os.RemoveAll(filepath.Join(trashDir, ent.Name())); err != nil {
			slog.Warn("GC cannot remove a trash entry", "path", filepath.Join(trashDir, ent.Name()), "error", err)
		}
	}
}

// openTrash makes the trash folder of the corpora and empties it, so an entry
// that an earlier run could not remove goes now. It returns the folder.
func openTrash(cacheRoot string) (string, error) {
	trash := cacheTrashDir(cacheRoot)
	if err := os.MkdirAll(trash, 0o755); err != nil {
		return "", err
	}
	drainTrash(trash)
	return trash, nil
}

// moveToTrash renames path into the trash under a new name that starts with
// name, and returns the new path. A rename is atomic: no process sees a half
// removed entry at path. The trash and every corpus are in the corpora
// folder, so the rename of a corpus or of a corpus entry stays on one volume.
// The rename of another unused path can fail; runGC then removes it in place.
func moveToTrash(trashDir, name, path string) (string, error) {
	target := filepath.Join(trashDir, fmt.Sprintf("%s-%d", name, time.Now().UnixNano()))
	return target, os.Rename(path, target)
}

// touchUsed updates <cacheDir>/.used. It logs errors at Debug level and skips
// caches on network filesystems. Scoped and unscoped searches of one
// repository read one index, so both keep it recent for LRU eviction.
func touchUsed(cacheDir string) {
	if cacheOnNetworkFS() {
		return
	}
	if err := touchCacheMarker(corpusUsedPath(cacheDir)); err != nil {
		slog.Debug("Cannot mark the corpus as used", "path", cacheDir, "error", err)
	}
}
