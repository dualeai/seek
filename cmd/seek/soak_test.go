package main

import (
	"fmt"
	"path/filepath"
	"runtime"
	"testing"
)

// TestSoak_LargeFolderStaysFresh makes a 4 GiB sparse folder (1024 files of
// 4 MiB) and runs ensureFolderCorpusFresh on it 60 times. The first call
// builds the index, and each later call finds it current. It reads the heap
// after each call.
//
// It asserts:
//   - each call ends with no error;
//   - at the end, the index has a shard;
//   - the live heap after a GC grows by at most 400 KiB from call 10 to the
//     end;
//   - the HeapAlloc peak stays at or below 1500 MiB;
//   - readSemaphore has its start weight again at the end.
func TestSoak_LargeFolderStaysFresh(t *testing.T) {
	requireTools(t)
	testReadSemMu.Lock()
	defer testReadSemMu.Unlock()

	before := availableWeight(readSemaphore)

	root := t.TempDir()
	const totalFiles = 1024
	const fileSize int64 = 4 * 1024 * 1024 // 4 MiB, so 4 GiB in all
	for i := range totalFiles {
		writeSparseFile(t, filepath.Join(root, fmt.Sprintf("f%05d.bin", i)), fileSize)
	}

	plan := planSynthCorpus(t, root)

	const iterations, warmCalls = 60, 10
	var peakHeap uint64
	// The first GC only moves the items of each sync.Pool aside, and the second
	// GC frees them. With one GC, the buffers of the first build can stay in the
	// live heap of call 10 and hide a leak.
	liveHeap := func() uint64 {
		runtime.GC()
		runtime.GC()
		var ms runtime.MemStats
		runtime.ReadMemStats(&ms)
		return ms.HeapAlloc
	}
	var warmHeap uint64
	for i := range iterations {
		if _, err := ensureFolderCorpusFresh(t.Context(), plan); err != nil {
			t.Fatalf("ensureFolderCorpusFresh %d: %v", i, err)
		}
		if i == warmCalls-1 {
			warmHeap = liveHeap()
		}
		var ms runtime.MemStats
		runtime.ReadMemStats(&ms)
		peakHeap = max(peakHeap, ms.HeapAlloc)
	}
	endHeap := liveHeap()
	t.Logf("soak: %d calls, peak heap %d MiB, live heap after call %d %d KiB, at the end %d KiB", iterations, peakHeap/1024/1024, warmCalls, warmHeap/1024, endHeap/1024)
	// The live heap after a GC must not grow over the warm calls. A ceiling of
	// 400 KiB over 50 calls finds a leak of about 8 KiB per call.
	const liveGrowthCeiling = 400 << 10
	if endHeap > warmHeap+liveGrowthCeiling {
		t.Errorf("live heap grew from %d KiB to %d KiB over %d warm calls", warmHeap/1024, endHeap/1024, iterations-warmCalls)
	}
	if n := repositoryShardCount(plan.indexDir, folderRepoName(plan)); n == 0 {
		t.Fatal("no shards produced")
	}

	// This ceiling is no resource limit: low resource use is no goal of Seek. A
	// build that keeps the content of the folder passes it. A large working set
	// stays below it. The check of the live heap finds a small leak.
	const heapCeiling = 1500 * 1024 * 1024
	if peakHeap > heapCeiling {
		t.Errorf("peak HeapAlloc %d MiB > ceiling %d MiB", peakHeap/1024/1024, heapCeiling/1024/1024)
	}
	if got := availableWeight(readSemaphore); got != before {
		t.Errorf("semaphore leak: before=%d after=%d", before, got)
	}
}
