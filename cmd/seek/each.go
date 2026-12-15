package main

import (
	"fmt"
	"runtime"
	"runtime/debug"
	"sync"
	"sync/atomic"

	"golang.org/x/sync/errgroup"
	"golang.org/x/sys/unix"
)

// workKind is the kind of work of the items of runEach. It sets how many items
// run at once.
type workKind uint8

const (
	// callWork is an item that mostly waits on system calls or on a Git
	// process, and that removes no files. A rename, the open of a file or a
	// shard, and the walk of a corpus are such items. Up to callWorkLimit
	// items run at once, so the waits overlap. These times are from an 18-core
	// Mac. In a benchmark of 200 renames between two folders, all at once took
	// 9.8 ms, and 18 at once took 13.2 ms. That run had load 99 to 107 (n=16,
	// p<0.001). The ledger reads of 500 corpora, each with a walk, took
	// 27.1 ms with no bound and 33.6 ms with 18 at once. That run had load 28
	// to 64 (n=24, p=0.001). With 100 corpora, the run showed no change at
	// this noise (±18%). The gc table rows of 500 corpora took 75 ms with no
	// bound and 129 ms with 18 at once. That run had load 38 to 44 (n=6,
	// p=0.002). On Linux, renames between two folders cannot overlap, so
	// renameEach runs them one after another there.
	callWork workKind = iota
	// hostWork is an item that computes, or that removes files or folder
	// trees. At most GOMAXPROCS items run at once. More items get no more
	// CPUs, and more removals ran slower. A whole GC that evicted 100 corpora
	// took 125 ms with 18 at once, and 231 ms with 100. That ran on an 18-core
	// Mac at load 56 to 112 (n=12, p<0.001).
	hostWork
)

// runEach runs item for each index of [0, n) at the same time, as kind allows,
// and returns when every item has ended. It is for a fan-out of one task per
// item, in which every item runs to its end. An item that must stop on a
// cancel checks its context. Some fan-outs have another form and do not use
// it. A group that stops at the first error uses errgroup.WithContext
// (searchNodes). Workers that each take a share of the items run one task per
// worker (cloneFileMatches, fileReadWorkerCount). In plannedCacheBytes, a node
// that keeps its index, or whose estimate fails with no cancel, starts a ledger
// read when its estimate ends. The read waits for the first rebuild or for the
// last estimate, and reads only when a node rebuilds.
//
// When n is 1, the item runs on the caller's goroutine. A panic in an item
// panics again in the caller after every item ends, so the recover of the
// caller sees it (runOpportunisticGC). The new panic is an itemPanic, which
// keeps the stack of the item: a crash then still shows where the item failed.
func runEach(n int, kind workKind, item func(i int)) {
	if n == 1 {
		item(0)
		return
	}
	var group errgroup.Group
	limit := runtime.GOMAXPROCS(0)
	if kind == callWork && n > 0 {
		limit = callWorkLimit()
	}
	if n > limit {
		group.SetLimit(limit)
	}
	var panicked atomic.Pointer[itemPanic]
	for i := range n {
		group.Go(func() error {
			defer func() {
				if r := recover(); r != nil {
					panicked.CompareAndSwap(nil, &itemPanic{value: r, stack: debug.Stack()})
				}
			}()
			item(i)
			return nil
		})
	}
	_ = group.Wait()
	if p := panicked.Load(); p != nil {
		panic(p)
	}
}

// itemPanic is the panic of an item of runEach, with the stack of the item.
// The runtime prints a panic value through its String method.
type itemPanic struct {
	value any
	stack []byte
}

func (p *itemPanic) String() string {
	return fmt.Sprintf("%v\n\nitem stack:\n%s", p.value, p.stack)
}

// goThreadLimit is the thread count at which the Go runtime stops the process
// (runtime/debug.SetMaxThreads). Seek keeps that default.
const goThreadLimit = 10000

// callWorkLimit is the most callWork items of one runEach call that run at
// once (callWorkBound). It reads the host limits at its first call, once for
// each process, so it does not see a later change. A search starts the first
// call on another goroutine when it begins (runSearchCommand).
var callWorkLimit = sync.OnceValue(callWorkBound)

// callWorkBound is half of the lowest of three limits, and at least 1. An item
// that waits in a system call holds an OS thread. A walk or a ledger read also
// holds one descriptor at a time. Without a bound, a cache of many thousands of
// corpora starts one walk for each corpus at once. Past a thread limit the
// process stops: the Go limit (goThreadLimit) or the host limit
// (hostThreadLimit). Past the open-file limit an open fails with EMFILE. The
// other half is for the other threads and files of this process. The bound
// holds for one call only. Other fan-outs that run at the same time add their
// own threads, such as the shard opens of many nodes. On Linux, the host limits
// also count other tasks. These are the other processes of the user or of the
// cgroup, and the Git and ctags processes of Seek. For a cgroup, the bound
// starts from the room that is left at the first call. For RLIMIT_NPROC, it
// starts from the whole limit: no single file gives the task count of the user.
// The open-file limit is the soft limit. At the start of the process, the
// syscall package raises it to the hard limit less 1, and on macOS to at most
// kern.maxfilesperproc. On the test Mac the bound is 5,000, half of the Go
// limit. There, the ledger reads of 5,000 corpora on a disk image with a cold
// cache made up to 3,630 threads (n=12, load 17 to 26). With a warm cache, they
// made at most 123 (n=16, load 27 to 48).
func callWorkBound() int {
	limit := min(uint64(goThreadLimit), hostThreadLimit())
	var files unix.Rlimit
	if unix.Getrlimit(unix.RLIMIT_NOFILE, &files) == nil {
		limit = min(limit, files.Cur)
	}
	return int(max(1, limit/2))
}
