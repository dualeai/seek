package main

import (
	"context"
	"log/slog"
)

// lockBuild takes the build lock of the store, then a build slot of this
// process, then repairs a swap that a crash left (recoverIncompleteSwap). held
// is ctx marked with both: the build runs with it. With acquired false a peer
// builds: the caller serves the current shards, or peerReady found the peer's
// result enough. A store with no shard waits for the peer, so its first build
// is not skipped. The slot comes after the build lock. A node that waits for a
// peer's build holds no slot, so the other nodes of the command can build. The
// cost: when a command has more nodes to build than slots, each queued node
// holds its build lock. A second process then serves the old shards of that
// node, or waits for its build when it has no shard. Two processes with
// --lexical-only on the same 160 cold folders, twice the build slots of the
// host, took 3.5 to 4.0 s. The code before this lock module, which took the
// slot first, took 4.2 to 4.5 s.
//
// peerReady, when not nil, is a check that needs only a peer's result. A folder
// search uses it when its text index holds the walk state and its vectors miss
// (semanticDemand). The current shards give it no vectors, and the build lock
// lets one process at a time build the index. So while a peer holds the build
// lock, the search waits for that build with a shared hold. Then it runs
// peerReady under that hold, and every such waiter checks at the same time when
// the peer ends. peerReady writes nothing that a build writes. When it reports
// false, the search waits for the build lock and builds. A search with no
// peerReady serves the current shards only while a build runs, not while a peer
// checks.
func (store corpusStore) lockBuild(ctx context.Context, peerReady func(context.Context) bool) (unlock func(), held context.Context, acquired bool, err error) {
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
		switch {
		case peerReady != nil:
			peer, peerCtx, err := buildLock.wait(ctx, store.cacheDir, lockShared)
			if err != nil {
				return nil, ctx, false, err
			}
			ready := peerReady(peerCtx)
			peer.release()
			if ready {
				return nil, ctx, false, nil
			}
		case shardsExist(store.indexDir):
			// Only a peer check holds the build lock shared. A shared try
			// that works proves that no build runs: wait and build, as a
			// store with no shard does. Old shards would serve old text.
			check, ok, err := buildLock.try(store.cacheDir, lockShared)
			if err != nil || !ok {
				slog.Debug("Another process is indexing; serving current index", "lock", buildLock.path(store.cacheDir))
				return nil, ctx, false, nil
			}
			check.release()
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
	// the search. evictCorpus compares .used with the time of its list.
	touchUsed(store.cacheDir)
	slot, ctx, err := buildSlot.wait(ctx, buildSlotWeight(ctx))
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
