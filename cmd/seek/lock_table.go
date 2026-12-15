package main

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"golang.org/x/sync/semaphore"
)

// Every lock of seek is one row. A row names the lock file (or the in-process
// gate), its folder, and its rank in the lock order. It also names the debug
// line of a wait in each mode. For a lock file that GC can move, it also names
// the error of a lost file. lock.go opens, takes, waits for, and releases a
// lock from its row, so a call names only the row, the folder, and the mode.
// The comment of each row gives its job, its holders, the check after a wait,
// and the writer that keeps two holders safe. The rows live in this file. A
// row that only one build target reads lives in the file of that target
// (compileLock). declareLock adds each lock file row to lockDecls, so the GC
// keeps its file (isLockFile). Lint reports a row variable that no code of a
// target reads.

// lockRank is the place of a lock in the lock order. A goroutine waits for a
// lock only when every lock that it holds has a lower rank. So each edge "holds
// A, waits for B" goes up the ranks. Then the wait-for graph of all seek
// processes on a host has no cycle. Every process of this binary uses these
// ranks, and the kernel shares the lock objects. Every wait call checks its
// rank against the highest rank that its context holds (checkRank), and fails a
// wrong wait as a seek defect (errLockOrder). A file or gate wait checks it
// before its first try, also when the lock is free. A retry wait checks it at
// its first held result, because its call (the open of a work-tree file) is a
// hot path. A try never waits: it adds no edge and checks no rank. So an
// eviction can hold the corpus lock and then try the build lock.
//
// flock keeps no queue: a publish waits while reads overlap. During that wait
// the publisher's own search waits too. A peer serves the current shards while
// another process holds the build lock (lockBuild). The exception is a folder
// search whose text index holds the walk state and whose vectors miss. The
// build lock lets one process at a time build an index. So that search waits
// for the peer's build and checks its result under a shared build hold. A
// folder preparation can take the read lock to check its vectors
// (semanticDemand.ready). It takes it with no lock held, under that shared
// hold, or under the build lock. On a hit it hands the read lock to the node
// read (warmNodeRead) with no wait between. So a peer's publish waits for the
// check and the read. On a miss it releases the read lock before any build
// wait. The end line of each wait records its time.
type lockRank uint8

const (
	// rankTryOnly: a lock that only a try takes (gcLock). It has no place in
	// the order. It is also the rank of a context that holds no lock
	// (heldRank).
	rankTryOnly lockRank = iota
	// rankWalk: the walk lock of a cold Git index copy, taken with no other
	// lock held. Its holder waits only for the corpus lock (shared), for a
	// lease on the index file (rankLease), and for its Git process. So its
	// waiters delay no publish and no GC.
	rankWalk
	// rankBuild: the build lock, for the whole build (lockBuild), or shared
	// while a folder search waits for a peer's build to check its result.
	rankBuild
	// rankSlot: the build slot of this process, after the build lock. A node
	// that waits for a peer's build holds no slot, so the other nodes of the
	// command can build.
	rankSlot
	// rankCorpus: the corpus lock. Shared for a read, and for a Git status on
	// the index copy. Exclusive for a publish, and for the swap repair of a
	// build when a .swapping marker exists. An exclusive holder waits for no
	// other seek lock. Only a lease wait (rankLease) can come under it: the
	// uncommitted delta reads work-tree files under the publish lock.
	rankCorpus
	// rankCompile: the Core ML compile lock (compileLock). Its holder takes no
	// other lock. The first-encoder build of a model (lateOnModel.first, a lazy
	// value) counts as this rank. It runs with the model's context and waits
	// only for this lock. So a caller that waits for that build waits as for
	// this rank.
	rankCompile
	// rankLease: the Linux file lease of another program on a work-tree file.
	// That program never waits for a seek lock. So a wait for it closes no
	// cycle, and it can come under any lock.
	rankLease
)

// String names the rank in the error of a wait that breaks the lock order
// (checkRank).
func (r lockRank) String() string {
	switch r {
	case rankTryOnly:
		return "try only"
	case rankWalk:
		return "walk"
	case rankBuild:
		return "build"
	case rankSlot:
		return "build slot"
	case rankCorpus:
		return "corpus"
	case rankCompile:
		return "compile"
	case rankLease:
		return "lease"
	}
	return fmt.Sprintf("lockRank(%d)", uint8(r))
}

// lockFolder is the kind of folder that holds a lock file. The GC keeps every
// lock file of a folder that it sweeps. With a new file at the path, a second
// holder would lock another inode.
type lockFolder uint8

const (
	inCacheRoot lockFolder = iota + 1 // the cache root (seekUserCacheRoot)
	inCorpus                          // corpora/<id>
	inCoreMLKey                       // reranker/coreml/mlprogram-static/<key>
)

// fileLock declares a flock(2) on a regular file with a fixed name. Linux NFS
// takes an exclusive flock only on a descriptor open for writing, and the macOS
// NFS client takes no lock on a folder. So every lock is a regular file that
// the module opens read-write.
type fileLock struct {
	name   string // the file name in its folder
	folder lockFolder
	rank   lockRank
	waitSH string        // the debug line of a shared wait
	waitEX string        // the debug line of an exclusive wait
	poll   time.Duration // the longest sleep of a poll wait (network file system)
	// gone, when not nil, is the error of a lock file that GC moved with its
	// folder. After each lock the module checks that the path still names the
	// locked file (lockHold.checkPath). An acquire that may create the file
	// opens it again; one on a file that must exist (waitExisting) returns
	// gone.
	gone error
}

// gateLock declares a gate of this process in the lock order: a weighted
// semaphore whose wait follows the one wait rule (beginWait).
type gateLock struct {
	name string // the "lock" attribute of its lines, and its errors
	rank lockRank
	line string // the debug line of a wait
	sem  *semaphore.Weighted
	size int64 // the weight of sem
}

// retryWait declares a wait for another program that seek sees only as a failed
// call. The call fails with a held error (lockHeld) while the other program
// keeps its hold. The wait polls the call under the one wait rule, with a sleep
// from lockPollFirst, doubling up to poll.
type retryWait struct {
	name string
	rank lockRank
	line string        // the debug line of a wait
	poll time.Duration // the longest sleep of the poll
}

// lockDecl is a lock file row (declareLock).
type lockDecl interface {
	// holdsFile reports whether name, in a folder of kind folder, is the lock
	// file of the row.
	holdsFile(folder lockFolder, name string) bool
}

func (l *fileLock) holdsFile(folder lockFolder, name string) bool {
	return l.folder == folder && l.name == name
}

// keyedLock declares a lock file per key: the name is the key and suffix, and
// every key starts with prefix. key gives the fileLock of one key.
type keyedLock struct {
	prefix, suffix string
	lock           fileLock // every field but name
}

func (k *keyedLock) holdsFile(folder lockFolder, name string) bool {
	return k.lock.folder == folder && len(name) > len(k.prefix)+len(k.suffix) &&
		strings.HasPrefix(name, k.prefix) && strings.HasSuffix(name, k.suffix)
}

// key returns the lock of the key name, which starts with k.prefix.
func (k *keyedLock) key(name string) *fileLock {
	l := k.lock
	l.name = name + k.suffix
	return &l
}

// lockDecls are the lock file rows. declareLock adds a row where it is
// declared, as flag.String adds a flag, so no second list can miss one.
var lockDecls []lockDecl

// declareLock adds the row l to lockDecls and returns it.
func declareLock[T lockDecl](l T) T {
	lockDecls = append(lockDecls, l)
	return l
}

// isLockFile reports whether name, in a folder of kind folder, is the file of
// a lock row. A sweep of a lock folder (sweepCacheDir) never removes one: with
// a new file at the path, a second holder would lock another inode.
func isLockFile(folder lockFolder, name string) bool {
	return slices.ContainsFunc(lockDecls, func(l lockDecl) bool { return l.holdsFile(folder, name) })
}

// The names of the lock files of the rows below.
const (
	lockFile      = ".lock"
	buildLockFile = ".build.lock"
	gcLockFile    = "gc.lock"
)

// The sleeps of a poll wait. On a local file system the kernel wakes a wait at
// the release (kernelLockWait). On a network or FUSE file system no local event
// comes for a release on another client. So a wait polls, as the wait for a
// file lease does (leaseBreak). A poll sleeps from lockPollFirst, doubling up
// to the row's poll, with jitter up to half the sleep. It sees a free lock at
// most one sleep, plus jitter, late. Each try costs about 30 to 70 µs of CPU,
// most of it the timer wakeup. Two processes on an 18-core Mac gave these
// numbers (100 waits each, 20 s for the CPU):
//
//   - buildLockPollMax sees the free lock 6.5 ms late (median), 15 ms at
//     most, and uses 0.35% of one core. It is for a holder that runs long (a
//     build on every core, a compile, a lease) while the waiter's own process
//     builds: a 2 ms maximum sees the lock 5 ms sooner but uses 1.2% of one
//     core, and on 18 cores that CPU delays a build of 11 s or more by more
//     than the 5 ms that it saves.
//   - readLockPollMax sees it 1.4 ms late (median), 3.5 ms at most, and uses
//     1.2% of one core. It is for a holder of some milliseconds: a publish, a
//     read, a git status.
const (
	lockPollFirst    = time.Millisecond
	buildLockPollMax = 10 * time.Millisecond
	readLockPollMax  = 2 * time.Millisecond
)

var (
	// walkLock stops duplicate work. A git status on a cold index copy opens
	// every folder of the work tree. Only the process that locks the copy
	// saves the result (lockIndexWalk). The holder walks and saves; the others
	// wait, then check the copy again and walk the saved copy. lockIndexWalk
	// takes it with no other lock held. Two holders walk twice, and Git's own
	// lock of the copy lets one of them save.
	walkLock = declareLock(&keyedLock{prefix: gitIndexCopyPrefix, suffix: gitIndexWalkSuffix, lock: fileLock{
		folder: inCorpus, rank: rankWalk,
		waitEX: "Waiting for another git status of the node", poll: readLockPollMax,
	}})

	// buildLock stops duplicate builds: one process builds a node, and the
	// others serve its current shards or wait (lockBuild). Each build writes a
	// folder of its own (newBuildDir) and publishes it under corpusLock, so
	// two holders build twice and no more. After a wait, the build reads the
	// state again (.state): a peer that published leaves no work. A shared
	// hold waits for a peer's build only to check its result.
	buildLock = declareLock(&fileLock{
		name: buildLockFile, folder: inCorpus, rank: rankBuild,
		waitSH: "Waiting for another build of the node, to check its result",
		waitEX: "Waiting for another build of the node", poll: buildLockPollMax,
	})

	// buildSlot keeps the deadlock proof of the read budget (caps.go). Its size
	// is the read budget less two maximum-weight documents, which stay free.
	// Each build takes the two windows of its command (the lexical and the
	// semantic consumer). So the running builds of every command in the
	// process keep the proof. A build takes its slot after its build lock
	// (lockBuild). The preparation of a ready node and every search take none.
	buildSlot = func() *gateLock {
		size := max(readBudgetBytes-2*maxReadWeightBytes, 1)
		return &gateLock{
			name: "build slot", rank: rankSlot, line: "Waiting for a build slot of this process",
			sem: semaphore.NewWeighted(size), size: size,
		}
	}()

	// corpusLock keeps the output correct and fails closed. Shared: a node read
	// (openNodeRead), and a git status on the private index copy of a Git node
	// (gitRepoStateOnCopy). The status gives its hold to Git (passTo).
	// Exclusive: a publish, the swap repair (recoverIncompleteSwap), the vector
	// and family repairs, an eviction, and the prune of old index copies
	// (pruneIndexCopies). GC moves a corpus folder to its trash under it, so
	// each acquire checks the path: a lost file is an evicted corpus.
	corpusLock = declareLock(&fileLock{
		name: lockFile, folder: inCorpus, rank: rankCorpus,
		waitSH: "Waiting for a publish of the node", waitEX: "Waiting for the readers of the node",
		poll: readLockPollMax, gone: errCorpusEvicted,
	})

	// gcLock stops duplicate work: one GC at a time, and a second GC skips.
	// Two holders remove only what the corpus locks allow, and a second
	// removal of a removed path does nothing. Try only.
	gcLock = declareLock(&fileLock{name: gcLockFile, folder: inCacheRoot})

	// leaseBreak waits while another program (a Samba oplock, an NFS
	// delegation) keeps a write lease on a work-tree file. Linux fails the open
	// with EWOULDBLOCK and starts the break of the lease (openWorkTreeFile).
	// The same open works when the holder releases the lease, or when the
	// kernel removes it after its lease-break time. That time is 45 s by
	// default; 0 means never. No kernel event reports the release, so the wait
	// polls. macOS never fails this open with EWOULDBLOCK.
	leaseBreak = &retryWait{
		name: "lease break", rank: rankLease,
		line: "Waiting for another program to release its lease on the file",
		poll: buildLockPollMax,
	}
)
