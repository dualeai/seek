package main

import (
	"context"
	"log/slog"
)

// lockBuild takes the build lock of the store, then a build slot of this
// process, then repairs a swap that a crash left (recoverIncompleteSwap).
// held is ctx marked with both: the build runs with it. With acquired false a
// peer builds and shards exist: the caller serves the current shards. A store
// with no shard waits for the peer, so its first build is not skipped. The
// slot comes after the build lock: a node that waits for a peer's build holds
// no slot, so the other nodes of the command can build.
func (store corpusStore) lockBuild(ctx context.Context) (unlock func(), held context.Context, acquired bool, err error) {
	if err := checkRank(ctx, buildLock.path(store.cacheDir), rankBuild); err != nil {
		return nil, ctx, false, err
	}
	build, ok, err := buildLock.try(store.cacheDir, lockExclusive)
	if err != nil {
		return nil, ctx, false, err
	}
	if ok {
		ctx = build.held(ctx)
	} else {
		if shardsExist(store.indexDir) {
			slog.Debug("Another process is indexing; serving current index", "lock", buildLock.path(store.cacheDir))
			return nil, ctx, false, nil
		}
		if build, ctx, err = buildLock.wait(ctx, store.cacheDir, lockExclusive); err != nil {
			return nil, ctx, false, err
		}
	}
	defer build.release() // every failed step below frees the build lock
	// The publish opens .lock with no create, so it tells a first build (the
	// file exists) from a corpus that GC evicted (no file).
	_ = corpusLock.makeFile(store.cacheDir)
	// Mark the corpus as used when the build starts. Then a GC does not evict
	// it between the release of the build lock and the next open of .lock by
	// the search (evictCorpus compares .used with the time of its list).
	touchUsed(store.cacheDir)
	slot, ctx, err := buildSlot.wait(ctx, 2*indexWindow(ctx))
	if err != nil {
		return nil, ctx, false, err
	}
	defer slot.release()
	if err := store.recoverIncompleteSwap(ctx); err != nil {
		return nil, ctx, false, err
	}
	build, slot = build.move(), slot.move()
	return func() { slot.release(); build.release() }, ctx, true, nil
}
